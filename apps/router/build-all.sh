#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"
ROOT_DIR="$(pwd)"

OUT=dist
mkdir -p "$OUT"

VERSION=${VERSION:-2.3.20}
LDFLAGS="-s -w -X main.Version=$VERSION"

echo "Building sirin-client and standalone sirin-assist v$VERSION for 5 architectures..."

# MIPS (big-endian)
CGO_ENABLED=0 GOOS=linux GOARCH=mips GOMIPS=softfloat \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-client-mips" .
CGO_ENABLED=0 GOOS=linux GOARCH=mips GOMIPS=softfloat \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-assist-mips" ./cmd/sirin-assistd

# MIPSLE (little-endian, самый популярный для роутеров)
CGO_ENABLED=0 GOOS=linux GOARCH=mipsle GOMIPS=softfloat \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-client-mipsle" .
CGO_ENABLED=0 GOOS=linux GOARCH=mipsle GOMIPS=softfloat \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-assist-mipsle" ./cmd/sirin-assistd

# ARMv7
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-client-armv7" .
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-assist-armv7" ./cmd/sirin-assistd

# ARM64
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-client-arm64" .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-assist-arm64" ./cmd/sirin-assistd

# x86_64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-client-x86_64" .
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -ldflags="$LDFLAGS" -o "$OUT/sirin-assist-x86_64" ./cmd/sirin-assistd

echo ""
echo "Sizes:"
ls -lh "$OUT"/sirin-client-* "$OUT"/sirin-assist-* | grep -vE '\.tar\.gz|\.ipk|\.apk' | awk '{print $9, $5}'

# Упаковать в tar.gz (включаем client.toml.example как в корне архива, так и в configs/)
for bin in "$OUT"/sirin-client-*; do
    [ -f "$bin" ] || continue
    case "$bin" in
        *.tar.gz|*.ipk|*.apk) continue ;;
    esac
    arch=$(basename "$bin" | sed 's/sirin-client-//')
    if [ -f "$OUT/sirin-assist-$arch" ]; then
        tar -czf "$OUT/sirin-client-$VERSION-$arch.tar.gz" \
            -C "$OUT" "sirin-client-$arch" \
            -C "$OUT" "sirin-assist-$arch" \
            -C "$ROOT_DIR" "init.d/sirin" \
            -C "$ROOT_DIR" "init.d/sirin-assist" \
            -C "$ROOT_DIR" "hotplug.d/99-sirin" \
            -C "$ROOT_DIR/configs" "client.toml.example" \
            -C "$ROOT_DIR" "configs/client.toml.example" \
            -C "$ROOT_DIR" "luci-app-sirin"
    else
        tar -czf "$OUT/sirin-client-$VERSION-$arch.tar.gz" \
            -C "$OUT" "sirin-client-$arch" \
            -C "$ROOT_DIR" "init.d/sirin" \
            -C "$ROOT_DIR" "init.d/sirin-assist" \
            -C "$ROOT_DIR" "hotplug.d/99-sirin" \
            -C "$ROOT_DIR/configs" "client.toml.example" \
            -C "$ROOT_DIR" "configs/client.toml.example" \
            -C "$ROOT_DIR" "luci-app-sirin"
    fi

    # Универсальный rootfs-архив для безопасного атомарного обновления (OpenWrt 21..25.12+, opkg и apk v3)
    stage="$OUT/.stage-$arch"
    rm -rf "$stage"
    mkdir -p "$stage/usr/bin" \
             "$stage/etc/init.d" \
             "$stage/etc/hotplug.d/iface" \
             "$stage/etc/sirin" \
             "$stage/usr/libexec/rpcd" \
             "$stage/usr/share/rpcd/acl.d" \
             "$stage/usr/share/luci/menu.d" \
             "$stage/www/luci-static/resources/view/sirin"
    cp "$bin" "$stage/usr/bin/sirin-client"
    chmod 755 "$stage/usr/bin/sirin-client"
    if [ -f "$OUT/sirin-assist-$arch" ]; then
        cp "$OUT/sirin-assist-$arch" "$stage/usr/bin/sirin-assist"
        chmod 755 "$stage/usr/bin/sirin-assist"
    fi
    tr -d '\r' < "$ROOT_DIR/init.d/sirin" > "$stage/etc/init.d/sirin"
    chmod 755 "$stage/etc/init.d/sirin"
    tr -d '\r' < "$ROOT_DIR/init.d/sirin-assist" > "$stage/etc/init.d/sirin-assist"
    chmod 755 "$stage/etc/init.d/sirin-assist"
    tr -d '\r' < "$ROOT_DIR/hotplug.d/99-sirin" > "$stage/etc/hotplug.d/iface/99-sirin"
    chmod 755 "$stage/etc/hotplug.d/iface/99-sirin"
    tr -d '\r' < "$ROOT_DIR/configs/client.toml.example" > "$stage/etc/sirin/client.toml.example"
    chmod 644 "$stage/etc/sirin/client.toml.example"
    tr -d '\r' < "$ROOT_DIR/luci-app-sirin/root/usr/libexec/rpcd/sirin" > "$stage/usr/libexec/rpcd/sirin"
    chmod 755 "$stage/usr/libexec/rpcd/sirin"
    tr -d '\r' < "$ROOT_DIR/luci-app-sirin/root/usr/share/rpcd/acl.d/luci-app-sirin.json" > "$stage/usr/share/rpcd/acl.d/luci-app-sirin.json"
    chmod 644 "$stage/usr/share/rpcd/acl.d/luci-app-sirin.json"
    tr -d '\r' < "$ROOT_DIR/luci-app-sirin/root/usr/share/luci/menu.d/luci-app-sirin.json" > "$stage/usr/share/luci/menu.d/luci-app-sirin.json"
    chmod 644 "$stage/usr/share/luci/menu.d/luci-app-sirin.json"
    tr -d '\r' < "$ROOT_DIR/luci-app-sirin/htdocs/luci-static/resources/view/sirin/overview.js" > "$stage/www/luci-static/resources/view/sirin/overview.js"
    chmod 644 "$stage/www/luci-static/resources/view/sirin/overview.js"
    tar -czf "$OUT/sirin-full-$VERSION-$arch.tar.gz" -C "$stage" .
    rm -rf "$stage"
done

echo ""
echo "Archives:"
ls -lh "$OUT"/*.tar.gz

echo ""
echo "Building OpenWrt packages (.ipk and .apk)..."
go run packager/main.go -version "$VERSION" -dist "$OUT"

echo ""
echo "OpenWrt packages created successfully in $OUT/:"
ls -lh "$OUT"/*.ipk "$OUT"/*.apk
