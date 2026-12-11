package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

//go:embed sirin_pubkey.asc
var routerPubKeyASC []byte

const (
	routerGithubReleasesAPI = "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases?per_page=20"
	routerPendingMarkerPath = "/etc/sirin/update-pending.json"
	routerUpdateStatePath   = "/etc/sirin/update-state.json"
	routerBinaryPath        = "/usr/bin/sirin-client"
	routerPrevBinaryPath    = "/usr/bin/sirin-client.prev"
	routerRollbackTimeoutS  = 90
	routerMinOverlayFreeB   = 2 * 1024 * 1024 // запас 2 МБ поверх размера бинарника
)

// AutoUpdateConfig — секция [auto_update] в /etc/sirin/client.toml.
type AutoUpdateConfig struct {
	Enabled            *bool  `toml:"enabled,omitempty"`
	Channel            string `toml:"channel,omitempty"`              // "stable"
	CheckIntervalHours int    `toml:"check_interval_hours,omitempty"` // по умолчанию 12
	WindowStart        string `toml:"window_start,omitempty"`         // "03:00"
	WindowEnd          string `toml:"window_end,omitempty"`           // "05:00"
	JitterMinutes      int    `toml:"jitter_minutes,omitempty"`       // 0..60 (по умолчанию 30)
}

func DefaultAutoUpdateConfig() AutoUpdateConfig {
	disabled := false
	return AutoUpdateConfig{
		Enabled:            &disabled,
		Channel:            "stable",
		CheckIntervalHours: 12,
		WindowStart:        "03:00",
		WindowEnd:          "05:00",
		JitterMinutes:      30,
	}
}

func (c *Config) GetAutoUpdateConfig() AutoUpdateConfig {
	def := DefaultAutoUpdateConfig()
	if c.AutoUpdate == nil {
		return def
	}
	cfg := *c.AutoUpdate
	if cfg.Enabled == nil {
		cfg.Enabled = def.Enabled
	}
	if strings.TrimSpace(cfg.Channel) == "" {
		cfg.Channel = def.Channel
	}
	if cfg.CheckIntervalHours <= 0 {
		cfg.CheckIntervalHours = def.CheckIntervalHours
	}
	if strings.TrimSpace(cfg.WindowStart) == "" {
		cfg.WindowStart = def.WindowStart
	}
	if strings.TrimSpace(cfg.WindowEnd) == "" {
		cfg.WindowEnd = def.WindowEnd
	}
	if cfg.JitterMinutes < 0 || cfg.JitterMinutes > 180 {
		cfg.JitterMinutes = def.JitterMinutes
	}
	return cfg
}

func (c *Config) IsAutoUpdateEnabled() bool {
	cfg := c.GetAutoUpdateConfig()
	return cfg.Enabled != nil && *cfg.Enabled
}

// RouterUpdateInfo описывает доступный релиз router-v*.
type RouterUpdateInfo struct {
	Available      bool   `json:"available"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Tag            string `json:"tag"`
	Arch           string `json:"arch"`
	AssetName      string `json:"asset_name"`
	DownloadURL    string `json:"download_url"`
	ChecksumsURL   string `json:"checksums_url"`
	SignatureURL   string `json:"signature_url"`
	FailedVersion  string `json:"failed_version,omitempty"`
	LastError      string `json:"last_error,omitempty"`
}

type pendingUpdateMarker struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Timestamp int64  `json:"ts"`
}

type routerUpdateState struct {
	FailedVersion string `json:"failed_version,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	LastCheckTS   int64  `json:"last_check_ts,omitempty"`
	LastSuccessTS int64  `json:"last_success_ts,omitempty"`
}

// detectRouterArch возвращает имя архитектуры, используемое в релизах router-v*.
func detectRouterArch() string {
	switch runtime.GOARCH {
	case "arm64":
		return "arm64"
	case "arm":
		return "armv7"
	case "mipsle":
		return "mipsle"
	case "mips":
		return "mips"
	case "amd64":
		return "x86_64"
	default:
		return runtime.GOARCH
	}
}

// isNewerRouterVersion сравнивает семантические версии (например, "2.3.3" > "2.3.2").
func isNewerRouterVersion(remote, local string) bool {
	parse := func(v string) [3]int {
		v = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(v), "router-v"), "v")
		if idx := strings.IndexAny(v, "-+"); idx != -1 {
			v = v[:idx]
		}
		parts := strings.Split(v, ".")
		var out [3]int
		for i := 0; i < 3 && i < len(parts); i++ {
			n, _ := strconv.Atoi(parts[i])
			out[i] = n
		}
		return out
	}
	r := parse(remote)
	l := parse(local)
	for i := 0; i < 3; i++ {
		if r[i] > l[i] {
			return true
		}
		if r[i] < l[i] {
			return false
		}
	}
	return false
}

// isWithinMaintenanceWindow проверяет, попадает ли момент now в окно [startHHMM, endHHMM].
// Поддерживает переход через полночь (например, 23:00–02:00).
func isWithinMaintenanceWindow(now time.Time, startHHMM, endHHMM string) bool {
	parseMin := func(s string) (int, bool) {
		parts := strings.Split(strings.TrimSpace(s), ":")
		if len(parts) != 2 {
			return 0, false
		}
		h, err1 := strconv.Atoi(parts[0])
		m, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, false
		}
		return h*60 + m, true
	}
	startM, ok1 := parseMin(startHHMM)
	endM, ok2 := parseMin(endHHMM)
	if !ok1 || !ok2 {
		return true
	}
	curM := now.Hour()*60 + now.Minute()
	if startM == endM {
		return true
	}
	if startM < endM {
		return curM >= startM && curM <= endM
	}
	return curM >= startM || curM <= endM
}

// verifyOpenPGPDetachedSignature проверяет ASCII-armored подпись OpenPGP в чистом Go
// (без внешнего бинарника gpg, которого нет на большинстве OpenWrt-роутеров).
func verifyOpenPGPDetachedSignature(pubKeyASC, data, sigASC []byte) error {
	keyring, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(pubKeyASC))
	if err != nil {
		return fmt.Errorf("чтение встроенного OpenPGP ключа: %w", err)
	}
	signer, err := openpgp.CheckArmoredDetachedSignature(keyring, bytes.NewReader(data), bytes.NewReader(sigASC), nil)
	if err != nil {
		return fmt.Errorf("недействительная OpenPGP-подпись checksums.txt: %w", err)
	}
	if signer == nil {
		return errors.New("подписант OpenPGP не идентифицирован")
	}
	return nil
}

// parseSHA256FromChecksums извлекает ожидаемый hex SHA-256 для assetName из checksums.txt.
func parseSHA256FromChecksums(checksumsBody []byte, assetName string) (string, error) {
	for _, line := range strings.Split(string(checksumsBody), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		fileField := strings.TrimPrefix(fields[1], "*")
		if fileField == assetName {
			h := strings.ToLower(fields[0])
			if len(h) != 64 {
				return "", fmt.Errorf("некорректная длина SHA-256 для %s", assetName)
			}
			return h, nil
		}
	}
	return "", fmt.Errorf("контрольная сумма для %s не найдена в checksums.txt", assetName)
}

func isAllowedRouterReleaseURL(rawURL string) bool {
	if rawURL == "" || strings.Contains(rawURL, "..") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if strings.EqualFold(u.Host, "github.com") {
		return strings.HasPrefix(u.Path, "/goodbrat-lab/sirin-vpn/releases/download/")
	}
	return false
}

func loadRouterUpdateState(path string) routerUpdateState {
	var st routerUpdateState
	raw, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	_ = json.Unmarshal(raw, &st)
	return st
}

func saveRouterUpdateState(path string, st routerUpdateState) {
	_ = os.MkdirAll(filepath.Dir(path), 0755)
	if data, err := json.MarshalIndent(st, "", "  "); err == nil {
		_ = os.WriteFile(path, data, 0644)
	}
}

// ConfirmPendingUpdate подтверждает успешный запуск обновлённого бинарника после подъёма туннеля:
// удаляет /etc/sirin/update-pending.json, останавливая таймер автоотката watchdog.
func ConfirmPendingUpdate() {
	raw, err := os.ReadFile(routerPendingMarkerPath)
	if err != nil {
		return
	}
	var m pendingUpdateMarker
	_ = json.Unmarshal(raw, &m)
	if err := os.Remove(routerPendingMarkerPath); err == nil {
		log.Printf("[updater] Обновление %s -> %s подтверждено (туннель активен, автооткат отменён)", m.From, m.To)
		st := loadRouterUpdateState(routerUpdateStatePath)
		st.LastSuccessTS = time.Now().Unix()
		st.LastError = ""
		if st.FailedVersion == m.To {
			st.FailedVersion = ""
		}
		saveRouterUpdateState(routerUpdateStatePath, st)
	}
}

func httpGetWithMirrorFallback(ctx context.Context, client *http.Client, rawURL string, maxBytes int64) ([]byte, error) {
	candidates := []string{rawURL}
	if strings.HasPrefix(rawURL, "https://github.com/") {
		candidates = append(candidates, "https://ghproxy.net/"+rawURL)
	}
	var lastErr error
	for _, target := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "Sirin-Router-Updater/"+Version)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, target)
			continue
		}
		return body, nil
	}
	return nil, lastErr
}

// CheckRouterUpdate запрашивает последний релиз router-v* на GitHub.
func CheckRouterUpdate(ctx context.Context) (*RouterUpdateInfo, error) {
	arch := detectRouterArch()
	st := loadRouterUpdateState(routerUpdateStatePath)
	info := &RouterUpdateInfo{
		CurrentVersion: Version,
		LatestVersion:  Version,
		Arch:           arch,
		FailedVersion:  st.FailedVersion,
		LastError:      st.LastError,
	}

	client := &http.Client{Timeout: 15 * time.Second}
	body, err := httpGetWithMirrorFallback(ctx, client, routerGithubReleasesAPI, 1024*1024)
	if err != nil {
		return info, fmt.Errorf("ошибка запроса GitHub Releases: %w", err)
	}

	var releases []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return info, fmt.Errorf("ошибка разбора ответа GitHub API: %w", err)
	}

	suffix := fmt.Sprintf("-%s.tar.gz", arch)
	for _, rel := range releases {
		if rel.Draft || rel.Prerelease || !strings.HasPrefix(rel.TagName, "router-v") {
			continue
		}
		ver := strings.TrimPrefix(rel.TagName, "router-v")
		var assetName, assetURL, checksumsURL, sigURL string
		for _, a := range rel.Assets {
			switch {
			case a.Name == "checksums.txt":
				checksumsURL = a.BrowserDownloadURL
			case a.Name == "checksums.txt.asc":
				sigURL = a.BrowserDownloadURL
			case strings.HasPrefix(a.Name, "sirin-client-") && strings.HasSuffix(a.Name, suffix):
				assetName = a.Name
				assetURL = a.BrowserDownloadURL
			}
		}
		if assetURL == "" || checksumsURL == "" || sigURL == "" {
			continue
		}
		if !isAllowedRouterReleaseURL(assetURL) || !isAllowedRouterReleaseURL(checksumsURL) || !isAllowedRouterReleaseURL(sigURL) {
			continue
		}
		info.LatestVersion = ver
		info.Tag = rel.TagName
		info.AssetName = assetName
		info.DownloadURL = assetURL
		info.ChecksumsURL = checksumsURL
		info.SignatureURL = sigURL
		info.Available = isNewerRouterVersion(ver, Version)
		st.LastCheckTS = time.Now().Unix()
		saveRouterUpdateState(routerUpdateStatePath, st)
		return info, nil
	}

	return info, nil
}

// extractBinaryFromTarGz извлекает бинарник sirin-client из tar.gz в destPath.
func extractBinaryFromTarGz(tarGzData []byte, arch, destPath string) (int64, error) {
	gzr, err := gzip.NewReader(bytes.NewReader(tarGzData))
	if err != nil {
		return 0, fmt.Errorf("gzip reader: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	wantNames := map[string]bool{
		"sirin-client-" + arch: true,
		"sirin-client":         true,
	}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("tar next: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := filepath.Base(hdr.Name)
		if !wantNames[base] {
			continue
		}
		f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
		if err != nil {
			return 0, err
		}
		n, copyErr := io.Copy(f, io.LimitReader(tr, 48*1024*1024))
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(destPath)
			return 0, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(destPath)
			return 0, closeErr
		}
		return n, nil
	}
	return 0, fmt.Errorf("бинарник sirin-client-%s не найден в архиве", arch)
}

// ApplyRouterOTAUpdate выполняет безопасное fail-closed обновление:
//  1) Скачивает checksums.txt, checksums.txt.asc и tar.gz в RAM (/tmp)
//  2) Проверяет OpenPGP-подпись (чистый Go, sirin_pubkey.asc) + SHA-256
//  3) Распаковывает новый бинарник в /tmp/sirin-client.new и прогоняет pre-flight (-version и -check-config)
//  4) Проверяет свободное место на /overlay, делает бэкап .prev, пишет update-pending.json
//  5) Запускает фоновый 90s watchdog автоотката, подменяет бинарник и перезапускает /etc/init.d/sirin.
func ApplyRouterOTAUpdate(ctx context.Context, configPath string, info *RouterUpdateInfo) error {
	if info == nil || !info.Available {
		return errors.New("нет доступного обновления")
	}
	if !isAllowedRouterReleaseURL(info.DownloadURL) || !isAllowedRouterReleaseURL(info.ChecksumsURL) || !isAllowedRouterReleaseURL(info.SignatureURL) {
		return errors.New("недопустимый URL источника обновления")
	}

	client := &http.Client{Timeout: 60 * time.Second}

	checksumsData, err := httpGetWithMirrorFallback(ctx, client, info.ChecksumsURL, 512*1024)
	if err != nil {
		return fmt.Errorf("загрузка checksums.txt: %w", err)
	}
	sigData, err := httpGetWithMirrorFallback(ctx, client, info.SignatureURL, 64*1024)
	if err != nil {
		return fmt.Errorf("загрузка checksums.txt.asc: %w", err)
	}
	// Fail-closed проверка OpenPGP-подписи встроенным ключом
	if err := verifyOpenPGPDetachedSignature(routerPubKeyASC, checksumsData, sigData); err != nil {
		return err
	}
	expectedSHA, err := parseSHA256FromChecksums(checksumsData, info.AssetName)
	if err != nil {
		return err
	}

	tarGzData, err := httpGetWithMirrorFallback(ctx, client, info.DownloadURL, 40*1024*1024)
	if err != nil {
		return fmt.Errorf("загрузка архива %s: %w", info.AssetName, err)
	}
	sum := sha256.Sum256(tarGzData)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != expectedSHA {
		return fmt.Errorf("несовпадение SHA-256 для %s (ожидалось %s, получено %s)", info.AssetName, expectedSHA, actualSHA)
	}

	stagedBin := "/tmp/sirin-client.ota.new"
	_ = os.Remove(stagedBin)
	binSize, err := extractBinaryFromTarGz(tarGzData, info.Arch, stagedBin)
	if err != nil {
		return err
	}
	defer os.Remove(stagedBin)

	// Pre-flight smoke test: бинарник должен запуститься и принять текущий client.toml
	if out, err := exec.CommandContext(ctx, stagedBin, "-version").CombinedOutput(); err != nil {
		return fmt.Errorf("pre-flight -version failed: %w (%s)", err, bytes.TrimSpace(out))
	}
	if out, err := exec.CommandContext(ctx, stagedBin, "-check-config", "-config", configPath).CombinedOutput(); err != nil {
		return fmt.Errorf("pre-flight -check-config failed: %w (%s)", err, bytes.TrimSpace(out))
	}

	// Проверка свободного места на файловой системе /usr/bin (/overlay)
	if err := checkInstallFreeSpace(filepath.Dir(routerBinaryPath), uint64(binSize)+routerMinOverlayFreeB); err != nil {
		return err
	}

	// Бэкап текущего рабочего бинарника в .prev
	if err := copyFileAtomic(routerBinaryPath, routerPrevBinaryPath, 0755); err != nil {
		return fmt.Errorf("бэкап текущего бинарника: %w", err)
	}

	// Записываем маркер незавершённого обновления (снимается новым процессом после подъёма туннеля)
	marker := pendingUpdateMarker{
		From:      Version,
		To:        info.LatestVersion,
		Timestamp: time.Now().Unix(),
	}
	markerBytes, _ := json.Marshal(marker)
	if err := os.WriteFile(routerPendingMarkerPath, markerBytes, 0644); err != nil {
		return fmt.Errorf("запись update-pending.json: %w", err)
	}

	// Запускаем независимый 90-секундный watchdog отката ДО перезапуска сервиса
	if err := launchRollbackWatchdog(info.LatestVersion, routerRollbackTimeoutS); err != nil {
		_ = os.Remove(routerPendingMarkerPath)
		return fmt.Errorf("запуск watchdog отката: %w", err)
	}

	// Подмена бинарника (копируем в тот же FS и переименовываем атомарно)
	tmpTarget := routerBinaryPath + ".ota"
	if err := copyFileAtomic(stagedBin, tmpTarget, 0755); err != nil {
		_ = os.Remove(routerPendingMarkerPath)
		return fmt.Errorf("запись нового бинарника: %w", err)
	}
	if err := os.Rename(tmpTarget, routerBinaryPath); err != nil {
		_ = os.Remove(tmpTarget)
		_ = os.Remove(routerPendingMarkerPath)
		return fmt.Errorf("атомарная замена бинарника: %w", err)
	}

	log.Printf("[updater] Установлена версия %s (проверено OpenPGP+SHA256+pre-flight), перезапуск службы с 90s watchdog...", info.LatestVersion)
	return triggerServiceRestart()
}

func copyFileAtomic(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// RunAutoUpdateLoop периодически проверяет обновления в заданном ночном окне (с jitter по device_id).
func RunAutoUpdateLoop(ctx context.Context, cfg *Config, configPath string) {
	if cfg == nil || !cfg.IsAutoUpdateEnabled() {
		return
	}
	uCfg := cfg.GetAutoUpdateConfig()
	// Детерминированный jitter по device_id, чтобы роутеры не обновлялись одновременно
	h := fnv.New32a()
	_, _ = h.Write([]byte(cfg.DeviceID))
	jitterMin := 0
	if uCfg.JitterMinutes > 0 {
		jitterMin = int(h.Sum32()) % (uCfg.JitterMinutes + 1)
	}
	log.Printf("[updater] Фоновое автообновление включено (окно %s–%s, интервал %dч, jitter %dм)",
		uCfg.WindowStart, uCfg.WindowEnd, uCfg.CheckIntervalHours, jitterMin)

	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()

	var lastAttempt time.Time
	minInterval := time.Duration(uCfg.CheckIntervalHours) * time.Hour

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if !lastAttempt.IsZero() && now.Sub(lastAttempt) < minInterval {
				continue
			}
			if !isWithinMaintenanceWindow(now, uCfg.WindowStart, uCfg.WindowEnd) {
				continue
			}
			if jitterMin > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Duration(jitterMin) * time.Minute):
				}
			}
			lastAttempt = time.Now()
			info, err := CheckRouterUpdate(ctx)
			if err != nil {
				log.Printf("[updater] Ошибка проверки обновлений: %v", err)
				continue
			}
			if !info.Available {
				continue
			}
			if info.FailedVersion != "" && info.FailedVersion == info.LatestVersion {
				log.Printf("[updater] Версия %s ранее не прошла самопроверку и пропущена (anti-bootloop)", info.LatestVersion)
				continue
			}
			log.Printf("[updater] Найдено обновление %s -> %s, запуск безопасного OTA...", Version, info.LatestVersion)
			if err := ApplyRouterOTAUpdate(ctx, configPath, info); err != nil {
				log.Printf("[updater] Ошибка OTA-обновления до %s: %v", info.LatestVersion, err)
				st := loadRouterUpdateState(routerUpdateStatePath)
				st.LastError = err.Error()
				saveRouterUpdateState(routerUpdateStatePath, st)
			}
		}
	}
}
