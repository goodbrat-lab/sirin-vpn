//go:build !windows

package main

import (
	"os"
	"runtime"
	"time"
)

func collectGeoGuardAudit() GeoGuardReport {
	tzName, _ := time.Now().Zone()
	report := GeoGuardReport{
		Platform:   runtime.GOOS,
		LocaleName: os.Getenv("LANG"),
		TimeZone:   tzName,
	}
	report.Findings = evaluateGeoGuardFindings(&report)
	return report
}
