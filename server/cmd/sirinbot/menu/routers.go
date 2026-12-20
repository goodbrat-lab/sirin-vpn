package menu

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	tele "gopkg.in/telebot.v3"
)

type assistRouterInfo struct {
	UUID        string `json:"uuid"`
	Name        string `json:"name"`
	DeviceID    string `json:"device_id"`
	Hostname    string `json:"hostname"`
	Model       string `json:"model"`
	MAC         string `json:"mac"`
	Version     string `json:"version"`
	VPNUp       bool   `json:"vpn_up"`
	WANIP       string `json:"wan_ip"`
	LastSeenSec int64  `json:"last_seen_sec"`
	Online      bool   `json:"online"`
}

var (
	latestRouterVerMu     sync.Mutex
	latestRouterVerCached string
	latestRouterVerAt     time.Time
)

func fetchLatestRouterVersionCached() string {
	latestRouterVerMu.Lock()
	if latestRouterVerCached != "" && time.Since(latestRouterVerAt) < 5*time.Minute {
		v := latestRouterVerCached
		latestRouterVerMu.Unlock()
		return v
	}
	latestRouterVerMu.Unlock()

	req, _ := http.NewRequest(http.MethodGet, "https://api.github.com/repos/goodbrat-lab/sirin-vpn/releases?per_page=15", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "sirinbot")
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return latestRouterVerCached
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return latestRouterVerCached
	}
	var rels []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&rels); err != nil {
		return latestRouterVerCached
	}
	for _, r := range rels {
		if r.Draft || r.Prerelease {
			continue
		}
		if strings.HasPrefix(r.TagName, "router-v") {
			ver := strings.TrimPrefix(r.TagName, "router-v")
			latestRouterVerMu.Lock()
			latestRouterVerCached = ver
			latestRouterVerAt = time.Now()
			latestRouterVerMu.Unlock()
			return ver
		}
	}
	return latestRouterVerCached
}

func (m *Manager) fetchAssistRouters() ([]assistRouterInfo, error) {
	cfg := m.bot.Config()
	base := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	req, err := http.NewRequest(http.MethodGet, base+"/v1/admin/support/routers", nil)
	if err != nil {
		return nil, err
	}
	if cfg.APIAdminToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIAdminToken)
	}
	resp, err := (&http.Client{Timeout: 8 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Routers []assistRouterInfo `json:"routers"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	sort.Slice(out.Routers, func(i, j int) bool {
		if out.Routers[i].Online != out.Routers[j].Online {
			return out.Routers[i].Online
		}
		return strings.ToLower(out.Routers[i].Name) < strings.ToLower(out.Routers[j].Name)
	})
	return out.Routers, nil
}

func loadBotAssistEd25519Key(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	parsed, err := ssh.ParseRawPrivateKey(raw)
	if err != nil {
		return nil, err
	}
	switch k := parsed.(type) {
	case *ed25519.PrivateKey:
		return *k, nil
	case ed25519.PrivateKey:
		return k, nil
	default:
		return nil, fmt.Errorf("ключ %s не является Ed25519 (%T)", path, parsed)
	}
}

func signBotAssistTask(priv ed25519.PrivateKey, uuid, action, target string) (int64, string) {
	ts := time.Now().Unix()
	msg := fmt.Sprintf("sirin-assist-v1|%s|%s|%s|%d", uuid, action, target, ts)
	sig := ed25519.Sign(priv, []byte(msg))
	return ts, base64.StdEncoding.EncodeToString(sig)
}

func (m *Manager) requestAssistUpgrade(uuid, targetVer string, priv ed25519.PrivateKey) (string, error) {
	cfg := m.bot.Config()
	base := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	ts, sig := signBotAssistTask(priv, uuid, "upgrade", targetVer)
	payload, _ := json.Marshal(map[string]any{
		"uuid":   uuid,
		"action": "upgrade",
		"target": targetVer,
		"ts":     ts,
		"sig":    sig,
	})
	req, err := http.NewRequest(http.MethodPost, base+"/v1/admin/support/connect", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	if cfg.APIAdminToken != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.APIAdminToken)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 95 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Report string `json:"report"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", err
	}
	return out.Report, nil
}

func isRouterOutdated(curVer, latestVer string) bool {
	c := strings.TrimPrefix(strings.TrimSpace(curVer), "v")
	l := strings.TrimPrefix(strings.TrimSpace(latestVer), "v")
	return l != "" && c != "" && c != l
}

// ShowRoutersMenu выводит список всех роутеров Remote Assist с кнопками обновления.
func (m *Manager) ShowRoutersMenu(c tele.Context, edit bool) error {
	routers, err := m.fetchAssistRouters()
	if err != nil {
		markup := &tele.ReplyMarkup{}
		markup.Inline(markup.Row(markup.Data("🏠 В меню", "menu", "main")))
		text := fmt.Sprintf("❌ Не удалось получить список роутеров Remote Assist:\n`%v`", err)
		if edit {
			return EditOrSend(c, text, markup)
		}
		return c.Send(text, markup, tele.ModeMarkdown)
	}

	latestVer := fetchLatestRouterVersionCached()
	var sb strings.Builder
	sb.WriteString("🛰 *Роутеры (Remote Assist)*\n")
	if latestVer != "" {
		sb.WriteString(fmt.Sprintf("Последний релиз: `v%s`\n\n", latestVer))
	} else {
		sb.WriteString("\n")
	}

	var outdatedCount int
	markup := &tele.ReplyMarkup{}
	var rows []tele.Row

	if len(routers) == 0 {
		sb.WriteString("_Пока ни один роутер не выходил на связь с Remote Assist._")
	} else {
		for _, r := range routers {
			icon := "⚫"
			if r.Online {
				if r.VPNUp {
					icon = "🟢"
				} else {
					icon = "🟡"
				}
			}
			updMark := ""
			if r.Online && isRouterOutdated(r.Version, latestVer) {
				outdatedCount++
				updMark = " ⬆️"
			}
			name := r.Name
			if name == "" {
				name = r.UUID[:8]
			}
			sb.WriteString(fmt.Sprintf("%s *%s* — `v%s`%s\n   _%s_\n", icon, escapeMD(name), r.Version, updMark, escapeMD(r.Model)))

			if r.Online {
				btnLabel := fmt.Sprintf("%s %s (v%s)%s", icon, name, r.Version, updMark)
				rows = append(rows, markup.Row(markup.Data(btnLabel, "router", "view", r.UUID)))
			}
		}
	}

	if outdatedCount > 0 && latestVer != "" {
		btnAll := markup.Data(fmt.Sprintf("⬆️ Обновить все устаревшие (%d) → v%s", outdatedCount, latestVer), "router", "upgrade_all")
		rows = append([]tele.Row{markup.Row(btnAll)}, rows...)
	}

	rows = append(rows, markup.Row(
		markup.Data("🔄 Обновить список", "menu", "routers"),
		markup.Data("🏠 В меню", "menu", "main"),
	))
	markup.Inline(rows...)

	if edit {
		return EditOrSend(c, sb.String(), markup)
	}
	return c.Send(sb.String(), markup, tele.ModeMarkdown)
}

// ShowRouterCard показывает карточку конкретного роутера и кнопку его обновления.
func (m *Manager) ShowRouterCard(c tele.Context, uuid string, edit bool) error {
	routers, err := m.fetchAssistRouters()
	if err != nil {
		RespondAlert(c, "Ошибка загрузки списка роутеров")
		return nil
	}
	var found *assistRouterInfo
	for i := range routers {
		if routers[i].UUID == uuid {
			found = &routers[i]
			break
		}
	}
	if found == nil {
		RespondAlert(c, "Роутер не найден")
		return m.ShowRoutersMenu(c, true)
	}

	latestVer := fetchLatestRouterVersionCached()
	vpnStr := "DOWN"
	if found.VPNUp {
		vpnStr = "UP"
	}
	statusStr := fmt.Sprintf("offline (%ds)", found.LastSeenSec)
	if found.Online {
		statusStr = fmt.Sprintf("ONLINE (%ds)", found.LastSeenSec)
	}

	text := fmt.Sprintf(
		"🛰 *Роутер: %s*\n\n"+
			"• Модель: `%s`\n"+
			"• MAC: `%s`\n"+
			"• Версия: `v%s` (релиз: `v%s`)\n"+
			"• VPN: *%s* · Статус: `%s`",
		escapeMD(found.Name),
		found.Model,
		found.MAC,
		found.Version,
		latestVer,
		vpnStr,
		statusStr,
	)

	markup := &tele.ReplyMarkup{}
	var rows []tele.Row
	if found.Online {
		lbl := "⬆️ Обновить до последней версии"
		if latestVer != "" {
			lbl = fmt.Sprintf("⬆️ Обновить до v%s", latestVer)
		}
		rows = append(rows, markup.Row(markup.Data(lbl, "router", "upgrade", found.UUID)))
	}
	rows = append(rows, markup.Row(
		markup.Data("⬅️ К роутерам", "menu", "routers"),
		markup.Data("🏠 В меню", "menu", "main"),
	))
	markup.Inline(rows...)

	if edit {
		return EditOrSend(c, text, markup)
	}
	return c.Send(text, markup, tele.ModeMarkdown)
}

// HandleRouterUpgrade запускает удалённое обновление одного роутера в фоне.
func (m *Manager) HandleRouterUpgrade(c tele.Context, uuid string) error {
	priv, err := loadBotAssistEd25519Key(m.bot.Config().AssistKeyPath)
	if err != nil {
		RespondAlert(c, "Ключ подписи Ed25519 не найден на сервере")
		return c.Send(fmt.Sprintf("⚠️ Не удалось загрузить ключ подписи `%s`: `%v`\nПоложите приватный Ed25519 ключ в `%s`.",
			m.bot.Config().AssistKeyPath, err, m.bot.Config().AssistKeyPath), tele.ModeMarkdown)
	}

	latestVer := fetchLatestRouterVersionCached()
	RespondSafe(c)
	statusMsg, err := m.bot.TeleBot().Send(c.Chat(),
		fmt.Sprintf("⏳ Запускаю обновление роутера `%s` до `v%s` (до 90 сек)...", uuid[:8], latestVer), tele.ModeMarkdown)
	if err != nil {
		return err
	}

	go func() {
		report, uerr := m.requestAssistUpgrade(uuid, latestVer, priv)
		resText := ""
		if uerr == nil {
			resText = fmt.Sprintf("✅ *Обновление отправлено*\n`%s`", strings.TrimSpace(report))
		} else {
			// При 504 роутер часто успевает обновиться и перезапуститься — перепроверяем версию через 12 сек
			time.Sleep(12 * time.Second)
			if list, lerr := m.fetchAssistRouters(); lerr == nil {
				for _, r := range list {
					if r.UUID == uuid && latestVer != "" && r.Version == latestVer {
						resText = fmt.Sprintf("✅ *%s* успешно обновился до `v%s` (VPN: `%v`, online: `%v`).",
							escapeMD(r.Name), r.Version, r.VPNUp, r.Online)
						break
					}
				}
			}
			if resText == "" {
				resText = fmt.Sprintf("⚠️ Ответ от роутера не получен: `%v`", uerr)
			}
		}
		_, _ = m.bot.TeleBot().Edit(statusMsg, resText, tele.ModeMarkdown)
	}()
	return nil
}

// HandleRouterUpgradeAll обновляет все онлайн-роутеры с версией ниже последнего релиза.
func (m *Manager) HandleRouterUpgradeAll(c tele.Context) error {
	priv, err := loadBotAssistEd25519Key(m.bot.Config().AssistKeyPath)
	if err != nil {
		RespondAlert(c, "Ключ подписи Ed25519 не найден на сервере")
		return c.Send(fmt.Sprintf("⚠️ Не удалось загрузить ключ подписи `%s`: `%v`\nПоложите приватный Ed25519 ключ в `%s`.",
			m.bot.Config().AssistKeyPath, err, m.bot.Config().AssistKeyPath), tele.ModeMarkdown)
	}

	routers, err := m.fetchAssistRouters()
	if err != nil {
		RespondAlert(c, "Ошибка загрузки списка роутеров")
		return nil
	}
	latestVer := fetchLatestRouterVersionCached()
	var targets []assistRouterInfo
	for _, r := range routers {
		if r.Online && isRouterOutdated(r.Version, latestVer) {
			targets = append(targets, r)
		}
	}
	if len(targets) == 0 {
		RespondAlert(c, "Все онлайн-роутеры уже на актуальной версии!")
		return nil
	}

	RespondSafe(c)
	statusMsg, err := m.bot.TeleBot().Send(c.Chat(),
		fmt.Sprintf("⏳ Запускаю массовое обновление *%d* роутеров до `v%s`...", len(targets), latestVer), tele.ModeMarkdown)
	if err != nil {
		return err
	}

	go func() {
		var results []string
		for _, r := range targets {
			log.Printf("[SirinBot] Remote Assist upgrade %s (%s) -> v%s", r.Name, r.UUID, latestVer)
			_, uerr := m.requestAssistUpgrade(r.UUID, latestVer, priv)
			if uerr == nil {
				results = append(results, fmt.Sprintf("✅ *%s*: обновлён до `v%s`", escapeMD(r.Name), latestVer))
			} else {
				results = append(results, fmt.Sprintf("⏳ *%s*: команда отправлена (`%v`)", escapeMD(r.Name), uerr))
			}
		}
		time.Sleep(15 * time.Second)
		var finalLines []string
		finalLines = append(finalLines, fmt.Sprintf("🛰 *Итог массового обновления → `v%s`:*\n", latestVer))
		if list, lerr := m.fetchAssistRouters(); lerr == nil {
			byUUID := make(map[string]assistRouterInfo, len(list))
			for _, r := range list {
				byUUID[r.UUID] = r
			}
			for _, t := range targets {
				if cur, ok := byUUID[t.UUID]; ok {
					icon := "⚠️"
					if cur.Version == latestVer {
						icon = "✅"
					}
					vpn := "DOWN"
					if cur.VPNUp {
						vpn = "UP"
					}
					finalLines = append(finalLines, fmt.Sprintf("%s *%s*: `v%s` · VPN *%s*", icon, escapeMD(cur.Name), cur.Version, vpn))
				}
			}
		} else {
			finalLines = append(finalLines, results...)
		}
		_, _ = m.bot.TeleBot().Edit(statusMsg, strings.Join(finalLines, "\n"), tele.ModeMarkdown)
	}()
	return nil
}

func escapeMD(s string) string {
	r := strings.NewReplacer("_", "\\_", "*", "\\*", "`", "\\`", "[", "\\[")
	return r.Replace(s)
}
