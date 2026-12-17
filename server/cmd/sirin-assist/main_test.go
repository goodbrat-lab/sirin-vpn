package main

import (
	"testing"
	"unicode/utf8"
)

func TestSanitizeDiagFilename(t *testing.T) {
	cases := map[string]string{
		"../../.bashrc":     ".bashrc",
		`C:\Windows\evil`:   "evil",
		"..":                "sirin-diag.txt",
		".":                 "sirin-diag.txt",
		"":                  "sirin-diag.txt",
		"foo\x00bar.txt":    "sirin-diag.txt",
		"foo\r\nbar.txt":    "sirin-diag.txt",
		"sirin-ax3600.txt":  "sirin-ax3600.txt",
	}
	for in, want := range cases {
		if got := sanitizeDiagFilename(in); got != want {
			t.Errorf("sanitizeDiagFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTruncUTF8(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"", 10, "—"},
		{"Привет", 6, "Привет"},
		{"Александр Иванов", 10, "Александр…"},
		{"Роутер-Кухня-ДлинноеИмя", 16, "Роутер-Кухня-Дл…"},
		{"HelloWorld", 5, "Hell…"},
		{"Кириллица", 1, "…"},
		{"Кириллица", 0, ""},
	}
	for _, tc := range cases {
		got := trunc(tc.in, tc.n)
		if !utf8.ValidString(got) {
			t.Errorf("trunc(%q, %d) produced invalid UTF-8: %q", tc.in, tc.n, got)
		}
		if got != tc.want {
			t.Errorf("trunc(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}
