package main

import "strings"

// GeoGuardFinding описывает один проверенный системный маркер геолокации / телеметрии (read-only).
type GeoGuardFinding struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Value          string `json:"value"`
	Severity       string `json:"severity"` // "ok", "medium", "high"
	Recommendation string `json:"recommendation"`
}

// GeoGuardReport — результат read-only аудита системных маркеров ОС (в стиле GeoGuard Anti-AI).
type GeoGuardReport struct {
	Platform     string            `json:"platform"`
	LocaleName   string            `json:"locale_name"`
	DeviceRegion string            `json:"device_region"`
	GeoID        string            `json:"geo_id"`
	TimeZone     string            `json:"time_zone"`
	SMHNRBlocked bool              `json:"smhnr_blocked"`
	DiagTrackRun bool              `json:"diagtrack_running"`
	Findings     []GeoGuardFinding `json:"findings"`
}

// GetGeoGuardAudit выполняет безопасный read-only аудит системных маркеров ОС
// (без изменения реестра или локали пользователя) и возвращает отчёт для UI.
func (a *App) GetGeoGuardAudit() GeoGuardReport {
	return collectGeoGuardAudit()
}

// evaluateGeoGuardFindings формирует диагностические предупреждения на основе собранных маркеров ОС.
func evaluateGeoGuardFindings(r *GeoGuardReport) []GeoGuardFinding {
	var out []GeoGuardFinding

	locLower := strings.ToLower(strings.TrimSpace(r.LocaleName))
	if strings.HasPrefix(locLower, "ru") || strings.HasSuffix(locLower, "-ru") {
		out = append(out, GeoGuardFinding{
			ID:             "locale_name",
			Title:          "Системная локаль (LocaleName)",
			Value:          r.LocaleName,
			Severity:       "medium",
			Recommendation: "Desktop/Electron AI-клиенты могут считывать LocaleName локально. При строгих проверках используйте браузерный профиль с языком en-US.",
		})
	} else if r.LocaleName != "" {
		out = append(out, GeoGuardFinding{
			ID:       "locale_name",
			Title:    "Системная локаль (LocaleName)",
			Value:    r.LocaleName,
			Severity: "ok",
		})
	}

	regUpper := strings.ToUpper(strings.TrimSpace(r.DeviceRegion))
	if regUpper == "RU" || r.GeoID == "203" {
		out = append(out, GeoGuardFinding{
			ID:             "device_region",
			Title:          "Регион устройства (DeviceRegion / GeoID)",
			Value:          strings.TrimSpace(r.DeviceRegion + " (GeoID=" + r.GeoID + ")"),
			Severity:       "high",
			Recommendation: "Регион Windows (GeoID=203 / RU) сохраняется в реестре с OOBE и читается нативными приложениями независимо от VPN.",
		})
	} else if r.DeviceRegion != "" || r.GeoID != "" {
		out = append(out, GeoGuardFinding{
			ID:       "device_region",
			Title:    "Регион устройства (DeviceRegion / GeoID)",
			Value:    strings.TrimSpace(r.DeviceRegion + " (GeoID=" + r.GeoID + ")"),
			Severity: "ok",
		})
	}

	if !r.SMHNRBlocked && r.Platform == "windows" {
		out = append(out, GeoGuardFinding{
			ID:             "smhnr",
			Title:          "Параллельные DNS-запросы Windows (SMHNR)",
			Value:          "enabled",
			Severity:       "medium",
			Recommendation: "Sirin автоматически снижает метрику Wintun (metric=3), но для полной изоляции рекомендуется политика DisableSmartNameResolution=1.",
		})
	} else if r.Platform == "windows" {
		out = append(out, GeoGuardFinding{
			ID:       "smhnr",
			Title:    "Параллельные DNS-запросы Windows (SMHNR)",
			Value:    "disabled (protected)",
			Severity: "ok",
		})
	}

	if r.DiagTrackRun {
		out = append(out, GeoGuardFinding{
			ID:             "diagtrack",
			Title:          "Служба телеметрии Windows (DiagTrack)",
			Value:          "running",
			Severity:       "medium",
			Recommendation: "Фоновая телеметрия может отправлять региональные метаданные. На роутере можно включить категорию dns_filter = [\"geoguard\"].",
		})
	}

	return out
}
