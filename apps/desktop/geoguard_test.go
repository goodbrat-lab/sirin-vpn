package main

import "testing"

func TestEvaluateGeoGuardFindings(t *testing.T) {
	r := GeoGuardReport{
		Platform:     "windows",
		LocaleName:   "ru-RU",
		DeviceRegion: "RU",
		GeoID:        "203",
		SMHNRBlocked: false,
		DiagTrackRun: true,
	}
	findings := evaluateGeoGuardFindings(&r)
	if len(findings) != 4 {
		t.Fatalf("expected 4 findings, got %d: %+v", len(findings), findings)
	}
	byID := map[string]string{}
	for _, f := range findings {
		byID[f.ID] = f.Severity
	}
	if byID["locale_name"] != "medium" || byID["device_region"] != "high" || byID["smhnr"] != "medium" || byID["diagtrack"] != "medium" {
		t.Fatalf("unexpected severities: %+v", byID)
	}

	safe := GeoGuardReport{
		Platform:     "windows",
		LocaleName:   "en-US",
		DeviceRegion: "NL",
		GeoID:        "176",
		SMHNRBlocked: true,
		DiagTrackRun: false,
	}
	for _, f := range evaluateGeoGuardFindings(&safe) {
		if f.Severity != "ok" {
			t.Fatalf("expected ok severity for safe profile, got %+v", f)
		}
	}
}
