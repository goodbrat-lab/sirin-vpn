package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const DesktopVersion = "2.3.21"

//go:embed sirin_pubkey.asc
var sirinPubKeyASC []byte

func isAllowedUpdateURL(rawURL string) bool {
	if rawURL == "" || strings.Contains(rawURL, "..") {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	if !strings.EqualFold(u.Host, "github.com") {
		return false
	}
	return strings.HasPrefix(u.Path, "/goodbrat-lab/sirin-vpn/releases/download/")
}

func fetchSHA256Checksum(client *http.Client, checksumsURL, assetName string) (string, []byte, error) {
	req, err := http.NewRequest("GET", checksumsURL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("User-Agent", "Sirin-Desktop-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("загрузка checksums.txt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("checksums.txt вернул HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", nil, err
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		fileField := strings.TrimPrefix(fields[1], "*")
		if fileField == assetName {
			return strings.ToLower(fields[0]), body, nil
		}
	}
	return "", body, fmt.Errorf("контрольная сумма для %s не найдена в checksums.txt", assetName)
}

func verifyGPGIfPresent(client *http.Client, sigURL string, data []byte) error {
	gpgBin, err := exec.LookPath("gpg")
	if err != nil {
		return nil // gpg не установлен в Windows по умолчанию; основная проверка через fail-closed SHA-256
	}
	req, err := http.NewRequest("GET", sigURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Sirin-Desktop-Updater")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("загрузка %s: %w", sigURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("подпись вернула HTTP %d", resp.StatusCode)
	}
	sigData, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp("", "sirin-gpg-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	pubPath := filepath.Join(tmpDir, "pub.asc")
	dataPath := filepath.Join(tmpDir, "checksums.txt")
	sigPath := filepath.Join(tmpDir, "checksums.txt.asc")
	keyringPath := filepath.Join(tmpDir, "pub.kbx")
	if err := os.WriteFile(pubPath, sirinPubKeyASC, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(dataPath, data, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(sigPath, sigData, 0600); err != nil {
		return err
	}

	dearmorCmd := exec.Command(gpgBin, "--batch", "--yes", "--homedir", tmpDir, "-o", keyringPath, "--dearmor", pubPath)
	dearmorCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := dearmorCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gpg dearmor: %w (%s)", err, bytes.TrimSpace(out))
	}

	verifyCmd := exec.Command(gpgBin, "--batch", "--homedir", tmpDir, "--no-default-keyring", "--keyring", keyringPath, "--verify", sigPath, dataPath)
	verifyCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := verifyCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("GPG-подпись checksums.txt недействительна: %w (%s)", err, bytes.TrimSpace(out))
	}
	return nil
}

// UpdateInfo содержит информацию о доступном обновлении
type UpdateInfo struct {
	Available      bool   `json:"available"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Tag            string `json:"tag"`
	DownloadURL    string `json:"download_url"`
	AssetName      string `json:"asset_name"`
	AssetSize      int64  `json:"asset_size"`
	ReleaseNotes   string `json:"release_notes"`
	PublishedAt    string `json:"published_at"`
}

type ghRelease struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// isNewerVersion сравнивает две семантические версии (например, "1.6.1" > "1.6.0")
func isNewerVersion(remote, local string) bool {
	clean := func(v string) []int {
		v = strings.TrimSpace(v)
		v = strings.TrimPrefix(v, "v")
		v = strings.TrimPrefix(v, "desktop-v")
		v = strings.TrimPrefix(v, "router-v")
		if idx := strings.Index(v, "-"); idx != -1 {
			v = v[:idx]
		}
		parts := strings.Split(v, ".")
		res := make([]int, len(parts))
		for i, p := range parts {
			val, _ := strconv.Atoi(p)
			res[i] = val
		}
		return res
	}

	r := clean(remote)
	l := clean(local)

	maxLen := len(r)
	if len(l) > maxLen {
		maxLen = len(l)
	}

	for i := 0; i < maxLen; i++ {
		rPart := 0
		if i < len(r) {
			rPart = r[i]
		}
		lPart := 0
		if i < len(l) {
			lPart = l[i]
		}
		if rPart > lPart {
			return true
		}
		if rPart < lPart {
			return false
		}
	}
	return false
}

// CheckDesktopUpdate обращается к GitHub Releases API для проверки обновлений
func CheckDesktopUpdate(currentVer string) (*UpdateInfo, error) {
	client := &http.Client{Timeout: 12 * time.Second}
	req, err := http.NewRequest("GET", "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases", nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "Sirin-Desktop-Updater")
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	var releases []ghRelease
	if err == nil && resp.StatusCode == http.StatusOK {
		defer resp.Body.Close()
		_ = json.NewDecoder(resp.Body).Decode(&releases)
	} else {
		if resp != nil {
			resp.Body.Close()
		}
		// Fallback to /releases/latest
		reqLatest, _ := http.NewRequest("GET", "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases/latest", nil)
		if reqLatest != nil {
			reqLatest.Header.Set("User-Agent", "Sirin-Desktop-Updater")
			reqLatest.Header.Set("Accept", "application/vnd.github+json")
			if respLatest, errLatest := client.Do(reqLatest); errLatest == nil && respLatest.StatusCode == http.StatusOK {
				defer respLatest.Body.Close()
				var single ghRelease
				if json.NewDecoder(respLatest.Body).Decode(&single) == nil {
					releases = append(releases, single)
				}
			} else if respLatest != nil {
				respLatest.Body.Close()
			}
		}
	}

	return selectDesktopUpdate(releases, currentVer), nil
}

// selectDesktopUpdate выбирает наиболее свежий релиз Desktop (строго по тегу desktop-v*).
func selectDesktopUpdate(releases []ghRelease, currentVer string) *UpdateInfo {
	if len(releases) == 0 {
		return &UpdateInfo{
			Available:      false,
			CurrentVersion: currentVer,
			LatestVersion:  currentVer,
		}
	}

	latestDesktopVer := currentVer
	foundDesktopRelease := false

	for _, rel := range releases {
		if rel.Draft {
			continue
		}

		tag := strings.TrimSpace(rel.TagName)
		if !strings.HasPrefix(tag, "desktop-v") {
			continue
		}
		verClean := strings.TrimPrefix(tag, "desktop-v")
		if idx := strings.Index(verClean, "-"); idx != -1 {
			verClean = verClean[:idx]
		}
		if !foundDesktopRelease && verClean != "" {
			latestDesktopVer = verClean
			foundDesktopRelease = true
		}

		if !isNewerVersion(verClean, currentVer) {
			continue
		}

		// Find Windows .exe asset (prefer standalone sirin.exe over *-Setup.exe installer)
		var chosenAsset *ghAsset
		for i := range rel.Assets {
			asset := &rel.Assets[i]
			lowerName := strings.ToLower(asset.Name)
			if strings.HasSuffix(lowerName, ".exe") {
				if chosenAsset == nil || !strings.Contains(lowerName, "setup") {
					chosenAsset = asset
				}
			}
		}
		if chosenAsset != nil {
			notes := strings.TrimSpace(rel.Body)
			if len(notes) > 500 {
				notes = notes[:497] + "..."
			}

			return &UpdateInfo{
				Available:      true,
				CurrentVersion: currentVer,
				LatestVersion:  verClean,
				Tag:            tag,
				DownloadURL:    chosenAsset.BrowserDownloadURL,
				AssetName:      chosenAsset.Name,
				AssetSize:      chosenAsset.Size,
				ReleaseNotes:   notes,
				PublishedAt:    rel.PublishedAt.Format("02.01.2006"),
			}
		}
	}

	return &UpdateInfo{
		Available:      false,
		CurrentVersion: currentVer,
		LatestVersion:  latestDesktopVer,
	}
}

// ApplyDesktopUpdate скачивает бинарник, проверяет SHA-256 и запускает безопасную замену текущего исполняемого файла.
func ApplyDesktopUpdate(downloadURL string, emitLog func(string, string), onBeforeExit func()) error {
	if !isAllowedUpdateURL(downloadURL) {
		return fmt.Errorf("недопустимый URL обновления (разрешены только официальные релизы GitHub)")
	}

	currentExe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("определение пути исполняемого файла: %w", err)
	}

	appData := os.Getenv("APPDATA")
	if appData == "" {
		appData = os.TempDir()
	}
	updatesDir := filepath.Join(appData, "Sirin", "updates")
	if err := os.MkdirAll(updatesDir, 0755); err != nil {
		return fmt.Errorf("создание каталога обновлений: %w", err)
	}

	tempExe := filepath.Join(updatesDir, "sirin_update.exe")
	_ = os.Remove(tempExe)

	emitLog(fmt.Sprintf("Загрузка обновления из %s...", downloadURL), "info")

	client := &http.Client{Timeout: 300 * time.Second}
	lastSlash := strings.LastIndex(downloadURL, "/")
	baseURL := downloadURL[:lastSlash]
	assetName := downloadURL[lastSlash+1:]
	checksumsURL := baseURL + "/checksums.txt"

	expectedSHA, checksumsRaw, err := fetchSHA256Checksum(client, checksumsURL, assetName)
	if err != nil {
		return fmt.Errorf("ошибка получения контрольной суммы SHA-256: %w", err)
	}
	if err := verifyGPGIfPresent(client, checksumsURL+".asc", checksumsRaw); err != nil {
		return fmt.Errorf("ошибка проверки GPG-подписи релиза: %w", err)
	}

	req, err := http.NewRequest("GET", downloadURL, nil)
	if err != nil {
		return fmt.Errorf("создание запроса: %w", err)
	}
	req.Header.Set("User-Agent", "Sirin-Desktop-Updater")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ошибка загрузки: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("сервер вернул статус %d", resp.StatusCode)
	}

	out, err := os.Create(tempExe)
	if err != nil {
		return fmt.Errorf("создание целевого файла: %w", err)
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, hasher), resp.Body)
	_ = out.Close()
	if err != nil {
		_ = os.Remove(tempExe)
		return fmt.Errorf("запись файла обновления: %w", err)
	}

	if written < 500*1024 {
		_ = os.Remove(tempExe)
		return fmt.Errorf("файл обновления слишком мал (%d байт), загрузка повреждена", written)
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if actualSHA != expectedSHA {
		_ = os.Remove(tempExe)
		return fmt.Errorf("ошибка проверки SHA-256 (ожидалось %s, получено %s)", expectedSHA, actualSHA)
	}

	// Проверяем PE заголовок ('M', 'Z')
	header := make([]byte, 2)
	f, err := os.Open(tempExe)
	if err == nil {
		_, _ = f.Read(header)
		_ = f.Close()
		if header[0] != 'M' || header[1] != 'Z' {
			_ = os.Remove(tempExe)
			return fmt.Errorf("загруженный файл не является валидным исполняемым файлом Windows")
		}
	}

	emitLog("Файл обновления проверен (SHA-256 OK). Подготовка к перезапуску...", "info")

	// Если скачан инсталлятор Inno Setup (*-Setup.exe), запускаем его в тихом режиме /SILENT
	isSetup := strings.Contains(strings.ToLower(downloadURL), "setup.exe")

	// Создаем batch-скрипт обновления (точный match по CSV PID, чтобы исключить ложные срабатывания)
	scriptPath := filepath.Join(updatesDir, "apply_update.cmd")
	var scriptContent string
	if isSetup {
		scriptContent = `@echo off
chcp 65001 >nul
setlocal
set PID=%1
set SRC=%~2
set DST=%~3

timeout /t 1 /nobreak >nul
:wait_loop
tasklist /fi "PID eq %PID%" /nh /fo csv 2>nul | findstr /c:",\"%PID%\"," >nul
if not errorlevel 1 (
    timeout /t 1 /nobreak >nul
    goto wait_loop
)

"%SRC%" /VERYSILENT /SUPPRESSMSGBOXES /NORESTART /CLOSEAPPLICATIONS
del /f /q "%SRC%" >nul 2>&1
if exist "%DST%" start "" "%DST%"
(goto) 2>nul & del "%~f0"
`
	} else {
		scriptContent = `@echo off
chcp 65001 >nul
setlocal
set PID=%1
set SRC=%~2
set DST=%~3

timeout /t 1 /nobreak >nul
:wait_loop
tasklist /fi "PID eq %PID%" /nh /fo csv 2>nul | findstr /c:",\"%PID%\"," >nul
if not errorlevel 1 (
    timeout /t 1 /nobreak >nul
    goto wait_loop
)

copy /y "%SRC%" "%DST%" >nul
if errorlevel 1 (
    timeout /t 2 /nobreak >nul
    copy /y "%SRC%" "%DST%" >nul
)

del /f /q "%SRC%" >nul 2>&1
start "" "%DST%"
(goto) 2>nul & del "%~f0"
`
	}
	if err := os.WriteFile(scriptPath, []byte(scriptContent), 0755); err != nil {
		return fmt.Errorf("создание скрипта применения обновления: %w", err)
	}

	pid := os.Getpid()
	cmd := exec.Command("cmd.exe", "/c", scriptPath, strconv.Itoa(pid), tempExe, currentExe)
	// CREATE_NO_WINDOW (0x08000000) | CREATE_NEW_PROCESS_GROUP (0x00000200)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x08000000 | 0x00000200,
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("запуск процесса обновления: %w", err)
	}

	emitLog("Обновление установлено. Приложение перезапускается через 2 секунды...", "info")

	go func() {
		time.Sleep(800 * time.Millisecond)
		if onBeforeExit != nil {
			onBeforeExit()
		}
		os.Exit(0)
	}()

	return nil
}
