package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type PackageFile struct {
	TargetRelPath string
	SourcePath    string
	Content       []byte
	Mode          int64
}

func main() {
	distDir := flag.String("dist", "dist", "Path to dist directory")
	version := flag.String("version", "2.3.20", "Package version")
	flag.Parse()

	absDist, err := filepath.Abs(*distDir)
	if err != nil {
		fmt.Printf("Error resolving dist dir: %v\n", err)
		os.Exit(1)
	}

	routerRoot := filepath.Dir(absDist)

	fmt.Printf("Building OpenWrt packages (.ipk and .apk) for Sirin v%s...\n", *version)

	// 1. Build luci-app-sirin (Architecture-independent: all / noarch)
	if err := buildLuciPackages(routerRoot, absDist, *version); err != nil {
		fmt.Printf("Error building luci packages: %v\n", err)
		os.Exit(1)
	}

	// 2. Build sirin-client & sirin-full for all 5 architectures
	archs := []string{"mips", "mipsle", "armv7", "arm64", "x86_64"}
	for _, arch := range archs {
		binName := fmt.Sprintf("sirin-client-%s", arch)
		binPath := filepath.Join(absDist, binName)
		if _, err := os.Stat(binPath); os.IsNotExist(err) {
			fmt.Printf("Binary %s not found in %s, skipping arch %s\n", binName, absDist, arch)
			continue
		}

		if err := buildClientPackages(routerRoot, absDist, arch, binPath, *version); err != nil {
			fmt.Printf("Error building client package for %s: %v\n", arch, err)
			os.Exit(1)
		}

		if err := buildFullPackages(routerRoot, absDist, arch, binPath, *version); err != nil {
			fmt.Printf("Error building full package for %s: %v\n", arch, err)
			os.Exit(1)
		}
	}

	fmt.Println("\nSuccessfully generated all OpenWrt packages (.ipk & .apk) in dist/")
}

func getLuciDataFiles(routerRoot string) []PackageFile {
	luciDir := filepath.Join(routerRoot, "luci-app-sirin")
	return []PackageFile{
		{
			TargetRelPath: "usr/share/luci/menu.d/luci-app-sirin.json",
			SourcePath:    filepath.Join(luciDir, "root", "usr", "share", "luci", "menu.d", "luci-app-sirin.json"),
			Mode:          0644,
		},
		{
			TargetRelPath: "usr/share/rpcd/acl.d/luci-app-sirin.json",
			SourcePath:    filepath.Join(luciDir, "root", "usr", "share", "rpcd", "acl.d", "luci-app-sirin.json"),
			Mode:          0644,
		},
		{
			TargetRelPath: "usr/libexec/rpcd/sirin",
			SourcePath:    filepath.Join(luciDir, "root", "usr", "libexec", "rpcd", "sirin"),
			Mode:          0755,
		},
		{
			TargetRelPath: "www/luci-static/resources/view/sirin/overview.js",
			SourcePath:    filepath.Join(luciDir, "htdocs", "luci-static", "resources", "view", "sirin", "overview.js"),
			Mode:          0644,
		},
	}
}

func getClientDataFiles(routerRoot, binPath string) []PackageFile {
	files := []PackageFile{
		{
			TargetRelPath: "usr/bin/sirin-client",
			SourcePath:    binPath,
			Mode:          0755,
		},
		{
			TargetRelPath: "etc/init.d/sirin",
			SourcePath:    filepath.Join(routerRoot, "init.d", "sirin"),
			Mode:          0755,
		},
		{
			TargetRelPath: "etc/init.d/sirin-assist",
			SourcePath:    filepath.Join(routerRoot, "init.d", "sirin-assist"),
			Mode:          0755,
		},
		{
			TargetRelPath: "etc/hotplug.d/iface/99-sirin",
			SourcePath:    filepath.Join(routerRoot, "hotplug.d", "99-sirin"),
			Mode:          0755,
		},
		{
			TargetRelPath: "etc/sirin/client.toml.example",
			SourcePath:    filepath.Join(routerRoot, "configs", "client.toml.example"),
			Mode:          0644,
		},
	}
	// Добавляем физически отдельный Out-of-Band бинарник /usr/bin/sirin-assist, если он собран рядом
	base := filepath.Base(binPath)
	if len(base) > len("sirin-client-") && base[:len("sirin-client-")] == "sirin-client-" {
		assistPath := filepath.Join(filepath.Dir(binPath), "sirin-assist-"+base[len("sirin-client-"):])
		if _, err := os.Stat(assistPath); err == nil {
			files = append(files, PackageFile{
				TargetRelPath: "usr/bin/sirin-assist",
				SourcePath:    assistPath,
				Mode:          0755,
			})
		}
	}
	return files
}

func buildLuciPackages(routerRoot, distDir, version string) error {
	dataFiles := getLuciDataFiles(routerRoot)

	// --- 1. IPK (opkg) ---
	controlContent := fmt.Sprintf(`Package: luci-app-sirin
Version: %s-1
Depends: luci-base, rpcd, sirin-client
Section: luci
Category: LuCI
Title: LuCI support for Sirin VPN
Maintainer: Sirin VPN Team <support@sirin.io>
Architecture: all
Description: LuCI Web interface for Sirin VPN client (TUN, RuDirect, XHTTP/VLESS, Port Split Tunneling)
`, version)

	postinstContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    rm -f /tmp/luci-indexcache /tmp/luci-modulecache/* 2>/dev/null || true
    /etc/init.d/rpcd reload 2>/dev/null || true
}
exit 0
`

	prermContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    rm -f /tmp/luci-indexcache /tmp/luci-modulecache/* 2>/dev/null || true
    /etc/init.d/rpcd reload 2>/dev/null || true
}
exit 0
`

	controlFiles := []PackageFile{
		{TargetRelPath: "control", Content: []byte(controlContent), Mode: 0644},
		{TargetRelPath: "postinst", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: "prerm", Content: []byte(prermContent), Mode: 0755},
	}

	ipkPath := filepath.Join(distDir, fmt.Sprintf("luci-app-sirin_%s-1_all.ipk", version))
	if err := createIPK(ipkPath, controlFiles, dataFiles); err != nil {
		return fmt.Errorf("create luci .ipk: %w", err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(ipkPath))

	// --- 2. APK (OpenWrt 25.x / Alpine) ---
	pkginfoContent := fmt.Sprintf(`# Generated by sirin packager
pkgname = luci-app-sirin
pkgver = %s-r1
pkgdesc = LuCI Web interface for Sirin VPN
url = https://github.com/goodbrat-lab/sirin-vpn
builddate = %d
packager = Sirin VPN Team <support@sirin.io>
size = %d
arch = noarch
license = MIT
depend = luci-base rpcd sirin-client
`, version, time.Now().Unix(), calcTotalSize(dataFiles))

	apkFiles := append([]PackageFile{
		{TargetRelPath: ".PKGINFO", Content: []byte(pkginfoContent), Mode: 0644},
		{TargetRelPath: ".post-install", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: ".post-deinstall", Content: []byte(prermContent), Mode: 0755},
	}, dataFiles...)

	apkPath := filepath.Join(distDir, fmt.Sprintf("luci-app-sirin-%s-r1.apk", version))
	if err := writeTarGzFile(apkPath, apkFiles); err != nil {
		return fmt.Errorf("create luci .apk: %w", err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(apkPath))

	return nil
}

func mapNativeArch(arch string) string {
	switch arch {
	case "mips":
		return "mips"
	case "mipsle":
		return "mipsel"
	case "armv7":
		return "armv7"
	case "arm64":
		return "aarch64"
	case "x86_64":
		return "x86_64"
	default:
		return arch
	}
}

func buildClientPackages(routerRoot, distDir, arch, binPath, version string) error {
	dataFiles := getClientDataFiles(routerRoot, binPath)
	nativeArch := mapNativeArch(arch)

	// --- 1. IPK (opkg) ---
	controlContent := fmt.Sprintf(`Package: sirin-client
Version: %s-1
Depends: ca-bundle, kmod-tun, nftables, ip-full
Section: net
Category: Network
Title: Sirin VPN Router Client (TUN, RuDirect, XHTTP/VLESS, Port Split)
Maintainer: Sirin VPN Team <support@sirin.io>
Architecture: %s
Description: Sirin VPN Router Client for OpenWrt. Supports full tunneling, RuDirect RIPE NCC bypass, and port-based split tunneling.
`, version, nativeArch)

	postinstContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    if [ ! -f /etc/sirin/client.toml ] && [ -f /etc/sirin/client.toml.example ]; then
        cp /etc/sirin/client.toml.example /etc/sirin/client.toml
    fi
    /etc/init.d/sirin enable
    /etc/init.d/sirin-assist enable 2>/dev/null || true
    /etc/init.d/sirin-assist restart 2>/dev/null || true
}
exit 0
`

	prermContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    /etc/init.d/sirin stop 2>/dev/null || true
    /etc/init.d/sirin disable 2>/dev/null || true
    /etc/init.d/sirin-assist stop 2>/dev/null || true
    /etc/init.d/sirin-assist disable 2>/dev/null || true
}
exit 0
`

	conffilesContent := "/etc/sirin/client.toml\n"

	controlFiles := []PackageFile{
		{TargetRelPath: "control", Content: []byte(controlContent), Mode: 0644},
		{TargetRelPath: "postinst", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: "prerm", Content: []byte(prermContent), Mode: 0755},
		{TargetRelPath: "conffiles", Content: []byte(conffilesContent), Mode: 0644},
	}

	ipkPath := filepath.Join(distDir, fmt.Sprintf("sirin-client_%s-1_%s.ipk", version, arch))
	if err := createIPK(ipkPath, controlFiles, dataFiles); err != nil {
		return fmt.Errorf("create client .ipk (%s): %w", arch, err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(ipkPath))

	// --- 2. APK (OpenWrt 25.x / Alpine) ---
	apkArch := nativeArch

	pkginfoContent := fmt.Sprintf(`# Generated by sirin packager
pkgname = sirin-client
pkgver = %s-r1
pkgdesc = Sirin VPN Router Client (TUN, RuDirect, XHTTP/VLESS)
url = https://github.com/goodbrat-lab/sirin-vpn
builddate = %d
packager = Sirin VPN Team <support@sirin.io>
size = %d
arch = %s
license = MIT
depend = ca-certificates kmod-tun nftables ip-full
`, version, time.Now().Unix(), calcTotalSize(dataFiles), apkArch)

	apkFiles := append([]PackageFile{
		{TargetRelPath: ".PKGINFO", Content: []byte(pkginfoContent), Mode: 0644},
		{TargetRelPath: ".post-install", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: ".pre-deinstall", Content: []byte(prermContent), Mode: 0755},
	}, dataFiles...)

	apkPath := filepath.Join(distDir, fmt.Sprintf("sirin-client-%s-r1-%s.apk", version, arch))
	if err := writeTarGzFile(apkPath, apkFiles); err != nil {
		return fmt.Errorf("create client .apk (%s): %w", arch, err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(apkPath))

	return nil
}

func buildFullPackages(routerRoot, distDir, arch, binPath, version string) error {
	clientFiles := getClientDataFiles(routerRoot, binPath)
	luciFiles := getLuciDataFiles(routerRoot)
	dataFiles := append(clientFiles, luciFiles...)
	nativeArch := mapNativeArch(arch)

	// --- 1. IPK (opkg) ---
	controlContent := fmt.Sprintf(`Package: sirin-full
Version: %s-1
Depends: ca-bundle, kmod-tun, nftables, ip-full, luci-base, rpcd
Section: net
Category: Network
Title: Sirin VPN Full Bundle (Client + LuCI Web UI)
Maintainer: Sirin VPN Team <support@sirin.io>
Architecture: %s
Description: Complete Sirin VPN package for OpenWrt, including daemon and LuCI Web UI.
`, version, nativeArch)

	postinstContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    if [ ! -f /etc/sirin/client.toml ] && [ -f /etc/sirin/client.toml.example ]; then
        cp /etc/sirin/client.toml.example /etc/sirin/client.toml
    fi
    /etc/init.d/sirin enable
    /etc/init.d/sirin-assist enable 2>/dev/null || true
    /etc/init.d/sirin-assist restart 2>/dev/null || true
    rm -f /tmp/luci-indexcache /tmp/luci-modulecache/* 2>/dev/null || true
    /etc/init.d/rpcd reload 2>/dev/null || true
}
exit 0
`

	prermContent := `#!/bin/sh
[ -n "$IPKG_INSTROOT" ] || {
    /etc/init.d/sirin stop 2>/dev/null || true
    /etc/init.d/sirin disable 2>/dev/null || true
    /etc/init.d/sirin-assist stop 2>/dev/null || true
    /etc/init.d/sirin-assist disable 2>/dev/null || true
    rm -f /tmp/luci-indexcache /tmp/luci-modulecache/* 2>/dev/null || true
    /etc/init.d/rpcd reload 2>/dev/null || true
}
exit 0
`

	conffilesContent := "/etc/sirin/client.toml\n"

	controlFiles := []PackageFile{
		{TargetRelPath: "control", Content: []byte(controlContent), Mode: 0644},
		{TargetRelPath: "postinst", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: "prerm", Content: []byte(prermContent), Mode: 0755},
		{TargetRelPath: "conffiles", Content: []byte(conffilesContent), Mode: 0644},
	}

	ipkPath := filepath.Join(distDir, fmt.Sprintf("sirin-full_%s-1_%s.ipk", version, arch))
	if err := createIPK(ipkPath, controlFiles, dataFiles); err != nil {
		return fmt.Errorf("create full .ipk (%s): %w", arch, err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(ipkPath))

	// --- 2. APK (OpenWrt 25.x / Alpine) ---
	apkArch := nativeArch

	pkginfoContent := fmt.Sprintf(`# Generated by sirin packager
pkgname = sirin-full
pkgver = %s-r1
pkgdesc = Sirin VPN Full Bundle (Client + LuCI Web UI)
url = https://github.com/goodbrat-lab/sirin-vpn
builddate = %d
packager = Sirin VPN Team <support@sirin.io>
size = %d
arch = %s
license = MIT
depend = ca-certificates kmod-tun nftables ip-full luci-base rpcd
`, version, time.Now().Unix(), calcTotalSize(dataFiles), apkArch)

	apkFiles := append([]PackageFile{
		{TargetRelPath: ".PKGINFO", Content: []byte(pkginfoContent), Mode: 0644},
		{TargetRelPath: ".post-install", Content: []byte(postinstContent), Mode: 0755},
		{TargetRelPath: ".pre-deinstall", Content: []byte(prermContent), Mode: 0755},
	}, dataFiles...)

	apkPath := filepath.Join(distDir, fmt.Sprintf("sirin-full-%s-r1-%s.apk", version, arch))
	if err := writeTarGzFile(apkPath, apkFiles); err != nil {
		return fmt.Errorf("create full .apk (%s): %w", arch, err)
	}
	fmt.Printf("Created: %s\n", filepath.Base(apkPath))

	return nil
}

func isTextPackageFile(relPath string) bool {
	p := filepath.ToSlash(relPath)
	if strings.HasPrefix(p, "usr/bin/") || strings.HasSuffix(p, ".tar.gz") || strings.HasSuffix(p, ".gz") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(p))
	switch ext {
	case ".sh", ".js", ".json", ".toml", ".example", ".conf", ".txt", ".css", ".html", ".lua":
		return true
	}
	if strings.HasPrefix(p, "etc/init.d/") ||
		strings.HasPrefix(p, "etc/hotplug.d/") ||
		strings.HasPrefix(p, "usr/libexec/rpcd/") ||
		p == "control" || p == "postinst" || p == "prerm" || p == "conffiles" ||
		p == ".PKGINFO" || p == ".post-install" || p == ".pre-deinstall" || p == ".post-deinstall" {
		return true
	}
	return false
}

func readPackageFileContent(f PackageFile) ([]byte, error) {
	var data []byte
	if len(f.Content) > 0 {
		data = f.Content
	} else if f.SourcePath != "" {
		var err error
		data, err = os.ReadFile(f.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("read file %s: %w", f.SourcePath, err)
		}
	}
	if isTextPackageFile(f.TargetRelPath) && len(data) > 0 {
		data = bytes.ReplaceAll(data, []byte("\r"), nil)
	}
	return data, nil
}

func calcTotalSize(files []PackageFile) int64 {
	var total int64
	for _, f := range files {
		if data, err := readPackageFileContent(f); err == nil {
			total += int64(len(data))
		}
	}
	return total
}

func createIPK(outputPath string, controlFiles, dataFiles []PackageFile) error {
	dataTarGz, err := makeTarGz(dataFiles)
	if err != nil {
		return fmt.Errorf("make data.tar.gz: %w", err)
	}

	controlTarGz, err := makeTarGz(controlFiles)
	if err != nil {
		return fmt.Errorf("make control.tar.gz: %w", err)
	}

	outerFiles := []PackageFile{
		{TargetRelPath: "debian-binary", Content: []byte("2.0\n"), Mode: 0644},
		{TargetRelPath: "control.tar.gz", Content: controlTarGz, Mode: 0644},
		{TargetRelPath: "data.tar.gz", Content: dataTarGz, Mode: 0644},
	}

	return writeTarGzFile(outputPath, outerFiles)
}

func makeTarGz(files []PackageFile) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	for _, f := range files {
		content, err := readPackageFileContent(f)
		if err != nil {
			return nil, err
		}
		size := int64(len(content))

		hdr := &tar.Header{
			Name:     filepath.ToSlash(f.TargetRelPath),
			Mode:     f.Mode,
			Size:     size,
			Uid:      0,
			Gid:      0,
			Uname:    "root",
			Gname:    "root",
			ModTime:  time.Unix(1762426800, 0),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatPAX,
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("tar write header %s: %w", f.TargetRelPath, err)
		}
		if _, err := tw.Write(content); err != nil {
			return nil, fmt.Errorf("tar write content %s: %w", f.TargetRelPath, err)
		}
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeTarGzFile(outputPath string, files []PackageFile) error {
	outFile, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer outFile.Close()

	gw := gzip.NewWriter(outFile)
	defer gw.Close()

	tw := tar.NewWriter(gw)
	defer tw.Close()

	for _, f := range files {
		content, err := readPackageFileContent(f)
		if err != nil {
			return err
		}
		size := int64(len(content))

		hdr := &tar.Header{
			Name:     filepath.ToSlash(f.TargetRelPath),
			Mode:     f.Mode,
			Size:     size,
			Uid:      0,
			Gid:      0,
			Uname:    "root",
			Gname:    "root",
			ModTime:  time.Unix(1762426800, 0),
			Typeflag: tar.TypeReg,
			Format:   tar.FormatPAX,
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("tar write header %s: %w", f.TargetRelPath, err)
		}
		if _, err := tw.Write(content); err != nil {
			return fmt.Errorf("tar write content %s: %w", f.TargetRelPath, err)
		}
	}

	return nil
}
