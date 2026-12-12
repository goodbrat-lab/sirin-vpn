package main

import (
	"strings"
	"testing"
)

func TestRedactSensitiveConfig(t *testing.T) {
	in := `
gateway = "crp.guseynovia.ru"
password = "12345678-1234-4123-8123-123456789abc"
username = "proxyuser"
vk_hashes = ["secret_hash_1", "secret_hash_2"]
dion_slugs = ["abc-def-ghi"]
# log line with uuid aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee
`
	out := redactSensitiveConfig(in)
	for _, secret := range []string{
		"12345678-1234-4123-8123-123456789abc",
		"proxyuser",
		"secret_hash_1",
		"abc-def-ghi",
		"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q leaked into redacted output:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, `gateway = "crp.guseynovia.ru"`) {
		t.Fatalf("non-secret gateway was unexpectedly altered:\n%s", out)
	}
}

func TestSummarizeNftablesOutput(t *testing.T) {
	in := `table ip sirin {
    set split_cidrs {
        type ipv4_addr
        flags interval
        elements = { 1.1.1.0/24, 2.2.2.0/24, 3.3.3.0/24 }
    }
    set antidpi_cidrs {
        type ipv4_addr
        elements = { 142.250.74.14 }
    }
}`
	out := summarizeNftablesOutput(in)
	if strings.Contains(out, "2.2.2.0/24") {
		t.Fatalf("split_cidrs elements were not summarized:\n%s", out)
	}
	if !strings.Contains(out, "<3 entries omitted>") {
		t.Fatalf("expected entry count summary, got:\n%s", out)
	}
	if !strings.Contains(out, "142.250.74.14") {
		t.Fatalf("antidpi_cidrs elements should be preserved:\n%s", out)
	}

	multi := `table ip sirin {
	set split_cidrs {
		type ipv4_addr
		flags interval
		elements = { 1.1.1.0/24, 2.2.2.0/24,
			     3.3.3.0/24, 4.4.4.0/24,
			     5.5.5.0/24 }
	}
	chain prerouting {
		meta mark set 0x1
	}
}`
	outMulti := summarizeNftablesOutput(multi)
	if strings.Contains(outMulti, "3.3.3.0/24") || strings.Contains(outMulti, "5.5.5.0/24") {
		t.Fatalf("multiline split_cidrs elements were not collapsed:\n%s", outMulti)
	}
	if !strings.Contains(outMulti, "<5 entries omitted>") {
		t.Fatalf("expected 5 entries omitted, got:\n%s", outMulti)
	}
	if !strings.Contains(outMulti, "chain prerouting") {
		t.Fatalf("chains after split_cidrs should be preserved:\n%s", outMulti)
	}
}
