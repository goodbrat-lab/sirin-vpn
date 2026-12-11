//go:build windows

package main

import (
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows/registry"
)

func readRegString(root registry.Key, path, name string) string {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	val, _, err := k.GetStringValue(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(val)
}

func readRegDWORD(root registry.Key, path, name string) (uint64, bool) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE)
	if err != nil {
		return 0, false
	}
	defer k.Close()
	val, _, err := k.GetIntegerValue(name)
	if err != nil {
		return 0, false
	}
	return val, true
}

func isWindowsServiceRunning(name string) bool {
	cmd := exec.Command("sc", "query", name)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToUpper(string(out)), "RUNNING")
}

func collectGeoGuardAudit() GeoGuardReport {
	tzName, _ := time.Now().Zone()
	smhnrVal, ok := readRegDWORD(
		registry.LOCAL_MACHINE,
		`SOFTWARE\Policies\Microsoft\Windows NT\DNSClient`,
		"DisableSmartNameResolution",
	)
	report := GeoGuardReport{
		Platform:     "windows",
		LocaleName:   readRegString(registry.CURRENT_USER, `Control Panel\International`, "LocaleName"),
		DeviceRegion: readRegString(registry.CURRENT_USER, `Control Panel\International\Geo`, "Name"),
		GeoID:        readRegString(registry.CURRENT_USER, `Control Panel\International\Geo`, "Nation"),
		TimeZone:     tzName,
		SMHNRBlocked: ok && smhnrVal == 1,
		DiagTrackRun: isWindowsServiceRunning("DiagTrack"),
	}
	report.Findings = evaluateGeoGuardFindings(&report)
	return report
}
