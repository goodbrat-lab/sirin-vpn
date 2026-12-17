package main

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyIPK(t *testing.T) {
	distDir := t.TempDir()
	routerRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("Abs routerRoot: %v", err)
	}
	if err := buildLuciPackages(routerRoot, distDir, "1.4.0"); err != nil {
		t.Fatalf("buildLuciPackages: %v", err)
	}
	ipkPath := filepath.Join(distDir, "luci-app-sirin_1.4.0-1_all.ipk")

	f, err := os.Open(ipkPath)
	if err != nil {
		t.Fatalf("Open ipk: %v", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("Gzip reader: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	foundFiles := make(map[string]bool)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Tar next: %v", err)
		}
		foundFiles[hdr.Name] = true

		if hdr.Name == "control.tar.gz" {
			// Read and verify control
			subGz, err := gzip.NewReader(tr)
			if err != nil {
				t.Fatalf("Sub gz control: %v", err)
			}
			subTr := tar.NewReader(subGz)
			hasControl := false
			for {
				shdr, serr := subTr.Next()
				if serr == io.EOF {
					break
				}
				if serr != nil {
					t.Fatalf("Sub tar control: %v", serr)
				}
				if shdr.Name == "control" {
					hasControl = true
					data, _ := io.ReadAll(subTr)
					if !strings.Contains(string(data), "Package: luci-app-sirin") {
						t.Errorf("control does not contain Package: luci-app-sirin")
					}
				}
			}
			if !hasControl {
				t.Errorf("control file not found inside control.tar.gz")
			}
		}

		if hdr.Name == "data.tar.gz" {
			// Read and verify data files
			subGz, err := gzip.NewReader(tr)
			if err != nil {
				t.Fatalf("Sub gz data: %v", err)
			}
			subTr := tar.NewReader(subGz)
			hasMenu := false
			hasRPCD := false
			for {
				shdr, serr := subTr.Next()
				if serr == io.EOF {
					break
				}
				if serr != nil {
					t.Fatalf("Sub tar data: %v", serr)
				}
				if strings.Contains(shdr.Name, "menu.d/luci-app-sirin.json") {
					hasMenu = true
				}
				if strings.Contains(shdr.Name, "rpcd/sirin") {
					hasRPCD = true
					if shdr.Mode != 0755 {
						t.Errorf("Expected mode 0755 for rpcd/sirin, got %o", shdr.Mode)
					}
				}
			}
			if !hasMenu || !hasRPCD {
				t.Errorf("data.tar.gz missing expected files (hasMenu=%v, hasRPCD=%v)", hasMenu, hasRPCD)
			}
		}
	}

	if !foundFiles["debian-binary"] || !foundFiles["control.tar.gz"] || !foundFiles["data.tar.gz"] {
		t.Errorf("IPK missing standard sections: %v", foundFiles)
	}
}

func TestVerifyAPK(t *testing.T) {
	distDir := t.TempDir()
	routerRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("Abs routerRoot: %v", err)
	}
	if err := buildLuciPackages(routerRoot, distDir, "1.4.0"); err != nil {
		t.Fatalf("buildLuciPackages: %v", err)
	}
	apkPath := filepath.Join(distDir, "luci-app-sirin-1.4.0-r1.apk")

	f, err := os.Open(apkPath)
	if err != nil {
		t.Fatalf("Open apk: %v", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("Gzip reader: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	foundFiles := make(map[string]bool)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Tar next: %v", err)
		}
		foundFiles[hdr.Name] = true

		if hdr.Name == ".PKGINFO" {
			data, _ := io.ReadAll(tr)
			if !strings.Contains(string(data), "pkgname = luci-app-sirin") {
				t.Errorf(".PKGINFO missing pkgname = luci-app-sirin")
			}
		}
	}

	if !foundFiles[".PKGINFO"] || !foundFiles[".post-install"] {
		t.Errorf("APK missing metadata files: %v", foundFiles)
	}
}

func TestPackagerStripCRLFAndAPKDeps(t *testing.T) {
	// 1. Text/script files must strip \r, binaries must remain untouched
	scriptBytes, err := readPackageFileContent(PackageFile{
		TargetRelPath: "etc/init.d/sirin",
		Content:       []byte("#!/bin/sh\r\necho ok\r\n"),
	})
	if err != nil {
		t.Fatalf("readPackageFileContent script: %v", err)
	}
	if strings.Contains(string(scriptBytes), "\r") {
		t.Fatalf("expected CR stripped from init script, got %q", string(scriptBytes))
	}

	binInput := []byte{0x7f, 'E', 'L', 'F', '\r', '\n', 0x00}
	binBytes, err := readPackageFileContent(PackageFile{
		TargetRelPath: "usr/bin/sirin-client",
		Content:       binInput,
	})
	if err != nil {
		t.Fatalf("readPackageFileContent bin: %v", err)
	}
	if string(binBytes) != string(binInput) {
		t.Fatalf("binary content must not be modified")
	}

	// 2. Client APK must declare ip-full dependency
	distDir := t.TempDir()
	routerRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("Abs routerRoot: %v", err)
	}
	dummyBin := filepath.Join(distDir, "sirin-client-arm64")
	if err := os.WriteFile(dummyBin, binInput, 0755); err != nil {
		t.Fatalf("write dummy bin: %v", err)
	}
	if err := buildClientPackages(routerRoot, distDir, "arm64", dummyBin, "2.3.19"); err != nil {
		t.Fatalf("buildClientPackages: %v", err)
	}
	apkPath := filepath.Join(distDir, "sirin-client-2.3.19-r1-arm64.apk")
	f, err := os.Open(apkPath)
	if err != nil {
		t.Fatalf("open client apk: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	foundIPFull := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name == ".PKGINFO" {
			data, _ := io.ReadAll(tr)
			if strings.Contains(string(data), "ip-full") {
				foundIPFull = true
			}
		}
	}
	if !foundIPFull {
		t.Fatalf("client .apk .PKGINFO missing ip-full dependency")
	}
}
