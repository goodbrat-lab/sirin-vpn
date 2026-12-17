#!/bin/sh
# Универсальный установщик для OpenWrt 24.x (opkg) и 25.x (apk)
set -e

UI_MODE="auto"
ARCH=""
CONFIG_FIREWALL=""
STRICT_TUNNEL=0
for arg in "$@"; do
    case "$arg" in
        --with-ui) UI_MODE="with" ;;
        --no-ui)   UI_MODE="no" ;;
        --configure-firewall)    CONFIG_FIREWALL="1" ;;
        --no-configure-firewall) CONFIG_FIREWALL="0" ;;
        --strict-tunnel)         STRICT_TUNNEL=1 ;;
        mips|mipsle|armv7|arm64|x86_64) ARCH="$arg" ;;
    esac
done

if [ -z "$ARCH" ]; then
    echo "Detecting architecture..."
    M=$(uname -m)
    case "$M" in
        mips)      ARCH=mips ;;
        mipsel)    ARCH=mipsle ;;
        armv7l)    ARCH=armv7 ;;
        aarch64)   ARCH=arm64 ;;
        x86_64)    ARCH=x86_64 ;;
        *)         echo "Unknown arch: $M"; exit 1 ;;
    esac
    echo "Detected: $ARCH"
fi

VERSION=${VERSION:-2.3.0}
URL=${URL:-"https://github.com/goodbrat-lab/sirin-vpn/releases/download/router-v$VERSION/sirin-client-$VERSION-$ARCH.tar.gz"}

case "$URL" in
    *..*)
        echo "ERROR: недопустимый URL ($URL)"
        exit 1
        ;;
esac

# Определить пакетный менеджер
if command -v apk >/dev/null 2>&1; then
    PKG=apk
    PKG_INSTALL="apk add"
elif command -v opkg >/dev/null 2>&1; then
    PKG=opkg
    PKG_INSTALL="opkg install"
else
    echo "ERROR: ни apk, ни opkg не найдены"
    exit 1
fi
echo "Package manager: $PKG"

# 1. Скачать
if [ -s /tmp/sirin.tar.gz ]; then
    echo "Using existing /tmp/sirin.tar.gz"
else
    echo "Downloading $URL..."
    if ! wget -O /tmp/sirin.tar.gz "$URL"; then
        echo "Direct GitHub download failed (TSPU/timeout), trying mirror..."
        MIRROR_URL="https://ghproxy.net/$URL"
        echo "Downloading via mirror $MIRROR_URL..."
        wget -O /tmp/sirin.tar.gz "$MIRROR_URL"
    fi
fi

# Проверка SHA-256 по checksums.txt из релиза (fail-closed)
if ! command -v sha256sum >/dev/null 2>&1; then
    echo "ERROR: sha256sum не найден (невозможно проверить целостность пакета)"
    rm -f /tmp/sirin.tar.gz
    exit 1
fi
CHECKSUMS_URL="${URL%/*}/checksums.txt"
ASSET_NAME="${URL##*/}"
if { wget -qO /tmp/sirin_checksums.txt "$CHECKSUMS_URL" 2>/dev/null || wget -qO /tmp/sirin_checksums.txt "https://ghproxy.net/$CHECKSUMS_URL" 2>/dev/null; } && [ -s /tmp/sirin_checksums.txt ]; then
    EXPECTED_SHA=$(awk -v f="$ASSET_NAME" '$2 == f || $2 == "*" f { print $1; exit }' /tmp/sirin_checksums.txt)
    rm -f /tmp/sirin_checksums.txt
    if [ -z "$EXPECTED_SHA" ]; then
        echo "ERROR: контрольная сумма для $ASSET_NAME не найдена в checksums.txt"
        rm -f /tmp/sirin.tar.gz
        exit 1
    fi
    ACTUAL_SHA=$(sha256sum /tmp/sirin.tar.gz | awk '{print $1}')
    if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
        echo "ERROR: SHA-256 mismatch for $ASSET_NAME!"
        echo "  expected: $EXPECTED_SHA"
        echo "  actual:   $ACTUAL_SHA"
        rm -f /tmp/sirin.tar.gz
        exit 1
    fi
    echo "SHA-256 verified OK ($ACTUAL_SHA)"
else
    rm -f /tmp/sirin_checksums.txt /tmp/sirin.tar.gz
    echo "ERROR: не удалось загрузить checksums.txt для проверки целостности"
    exit 1
fi

tar -xzf /tmp/sirin.tar.gz -C /tmp/

# 2. Установить бинарник
mkdir -p /usr/bin /etc/sirin /etc/init.d || true

BIN_SRC=""
for p in "/tmp/sirin-client-$ARCH" "/tmp/sirin-client" "/tmp/dist/sirin-client-$ARCH"; do
    if [ -f "$p" ]; then
        BIN_SRC="$p"
        break
    fi
done
if [ -z "$BIN_SRC" ]; then
    BIN_SRC=$(find /tmp -name "sirin-client*" -type f ! -name "*.tar.gz" 2>/dev/null | head -n1)
fi

if [ -n "$BIN_SRC" ]; then
    rm -f /usr/bin/sirin-client 2>/dev/null || true
    cp -f "$BIN_SRC" /usr/bin/sirin-client
    chmod +x /usr/bin/sirin-client
    echo "Binary: /usr/bin/sirin-client (из $BIN_SRC)"
else
    echo "ERROR: бинарник sirin-client-$ARCH не найден в распакованном архиве"
    exit 1
fi

ASSIST_BIN_SRC=""
for p in "/tmp/sirin-assist-$ARCH" "/tmp/sirin-assist" "/tmp/dist/sirin-assist-$ARCH"; do
    if [ -f "$p" ]; then
        ASSIST_BIN_SRC="$p"
        break
    fi
done
if [ -n "$ASSIST_BIN_SRC" ]; then
    rm -f /usr/bin/sirin-assist 2>/dev/null || true
    cp -f "$ASSIST_BIN_SRC" /usr/bin/sirin-assist
    chmod +x /usr/bin/sirin-assist
    echo "Binary: /usr/bin/sirin-assist (из $ASSIST_BIN_SRC)"
fi

# 3. Конфиг (сохраняем существующий при обновлении)
if [ ! -f /etc/sirin/client.toml ]; then
    CONF_SRC=""
    for p in /tmp/client.toml.example /tmp/configs/client.toml.example /tmp/client.toml.template /tmp/configs/client.toml.template; do
        if [ -f "$p" ]; then
            CONF_SRC="$p"
            break
        fi
    done
    if [ -z "$CONF_SRC" ]; then
        CONF_SRC=$(find /tmp -name "client.toml*" -type f 2>/dev/null | head -n1)
    fi

    if [ -n "$CONF_SRC" ]; then
        cp "$CONF_SRC" /etc/sirin/client.toml
        chmod 600 /etc/sirin/client.toml 2>/dev/null || true
        echo "Config: /etc/sirin/client.toml (из $CONF_SRC)"
    else
        echo "WARNING: шаблон client.toml не найден, создайте /etc/sirin/client.toml вручную"
    fi
fi

# 4. Init-скрипт
INIT_SRC=""
for p in /tmp/init.d/sirin /tmp/sirin; do
    if [ -f "$p" ]; then
        INIT_SRC="$p"
        break
    fi
done
if [ -z "$INIT_SRC" ]; then
    INIT_SRC=$(find /tmp -name "sirin" -type f ! -name "*.tar.gz" ! -name "sirin-client*" 2>/dev/null | head -n1)
fi

if [ -n "$INIT_SRC" ]; then
    cp "$INIT_SRC" /etc/init.d/sirin
    chmod +x /etc/init.d/sirin
    echo "Service: /etc/init.d/sirin (из $INIT_SRC)"
else
    echo "WARNING: init-скрипт sirin не найден"
fi

ASSIST_INIT_SRC=""
for p in /tmp/init.d/sirin-assist; do
    if [ -f "$p" ]; then
        ASSIST_INIT_SRC="$p"
        break
    fi
done
if [ -n "$ASSIST_INIT_SRC" ]; then
    cp "$ASSIST_INIT_SRC" /etc/init.d/sirin-assist
    chmod +x /etc/init.d/sirin-assist
    echo "Service: /etc/init.d/sirin-assist (из $ASSIST_INIT_SRC)"
fi

# 4.5. Hotplug-хук для восстановления PBR при переподключении WAN / PPPoE
mkdir -p /etc/hotplug.d/iface || true
HOTPLUG_SRC=""
for p in /tmp/hotplug.d/99-sirin /tmp/99-sirin; do
    if [ -f "$p" ]; then
        HOTPLUG_SRC="$p"
        break
    fi
done
if [ -n "$HOTPLUG_SRC" ]; then
    cp "$HOTPLUG_SRC" /etc/hotplug.d/iface/99-sirin
    chmod 0755 /etc/hotplug.d/iface/99-sirin
    echo "Hotplug: /etc/hotplug.d/iface/99-sirin"
else
    cat > /etc/hotplug.d/iface/99-sirin << 'EOF'
#!/bin/sh
[ "$ACTION" = "ifup" ] || [ "$ACTION" = "ifupdate" ] || exit 0
[ "$INTERFACE" = "loopback" ] && exit 0
[ "$DEVICE" = "sirin0" ] && exit 0
if [ -x /usr/bin/sirin-client ]; then
    /usr/bin/sirin-client rpc reconcile >/dev/null 2>&1 || killall -HUP sirin-client 2>/dev/null || true
fi
EOF
    chmod 0755 /etc/hotplug.d/iface/99-sirin
    echo "Hotplug: /etc/hotplug.d/iface/99-sirin (generated)"
fi

# 5. Веб-интерфейс LuCI
HAS_LUCI=0
if [ -d /www/luci-static/resources ] && [ -d /usr/share/luci ]; then
    HAS_LUCI=1
fi

INSTALL_UI=0
case "$UI_MODE" in
    with)
        INSTALL_UI=1
        ;;
    no)
        INSTALL_UI=0
        ;;
    auto)
        if [ "$HAS_LUCI" = 1 ]; then
            INSTALL_UI=1
        fi
        ;;
esac

UI_INSTALLED=0
if [ "$INSTALL_UI" = 1 ]; then
    LUCI_DIR=""
    for p in /tmp/luci-app-sirin /tmp/*/luci-app-sirin; do
        if [ -d "$p" ]; then
            LUCI_DIR="$p"
            break
        fi
    done

    if [ -n "$LUCI_DIR" ]; then
        echo "Installing LuCI Web UI..."
        if [ -d "$LUCI_DIR/root" ]; then
            cp -r "$LUCI_DIR/root/"* / 2>/dev/null || true
        fi
        if [ -d "$LUCI_DIR/htdocs" ]; then
            mkdir -p /www
            cp -r "$LUCI_DIR/htdocs/"* /www/ 2>/dev/null || true
        fi
        chmod +x /usr/libexec/rpcd/sirin 2>/dev/null || true
        /etc/init.d/rpcd reload 2>/dev/null || /etc/init.d/rpcd restart 2>/dev/null || true
        rm -f /tmp/luci-indexcache /tmp/luci-modulecache/* 2>/dev/null || true
        UI_INSTALLED=1
        echo "UI: http://<router-ip>/cgi-bin/luci/admin/services/sirin"
    else
        echo "WARNING: каталог luci-app-sirin не найден в архиве"
    fi
else
    echo "UI: пропущен (LuCI не обнаружен или --no-ui)"
fi

# 6. Зависимости (kmod-tun + nftables)
echo "Installing dependencies..."
if [ "$PKG" = "apk" ]; then
    apk update 2>/dev/null || true
    apk add kmod-tun nftables ip-full wget-ssl 2>/dev/null || \
    apk add kmod-tun nftables ip-full 2>/dev/null || true
else
    opkg update 2>/dev/null || true
    opkg install kmod-tun nftables ip-full wget-ssl 2>/dev/null || \
    opkg install kmod-tun nftables ip-full 2>/dev/null || true
fi

# 7. Проверить, что TUN доступен
if [ ! -c /dev/net/tun ]; then
    echo "WARNING: /dev/net/tun не найден. Установите kmod-tun:"
    echo "  $PKG_INSTALL kmod-tun"
fi

# 8. Включить автозапуск и перезапустить службу (если уже была запущена или настроена)
/etc/init.d/sirin enable 2>/dev/null || true
if [ -x /etc/init.d/sirin-assist ] && [ -x /usr/bin/sirin-assist ]; then
    /etc/init.d/sirin-assist enable 2>/dev/null || true
    /etc/init.d/sirin-assist restart 2>/dev/null || true
fi
if pgrep -f "/usr/bin/sirin-client" >/dev/null 2>&1 || [ -f /etc/sirin/client.toml ]; then
    /etc/init.d/sirin restart 2>/dev/null || true
fi
rm -rf /tmp/sirin.tar.gz /tmp/luci-app-sirin "/tmp/sirin-client-$ARCH" "/tmp/sirin-assist-$ARCH" 2>/dev/null || true

# 9. Настройка Firewall (OpenWrt fw4 / uci)
if [ -z "$CONFIG_FIREWALL" ]; then
    if [ "$INSTALL_UI" = 1 ]; then
        CONFIG_FIREWALL=1
    else
        CONFIG_FIREWALL=0
    fi
fi

FIREWALL_CONFIGURED=0
if [ "$CONFIG_FIREWALL" = 1 ]; then
    if command -v uci >/dev/null 2>&1 && uci show firewall 2>/dev/null | grep -q "name='wan'"; then
        WAN_ZONE=$(uci show firewall 2>/dev/null | grep -E "\.name='wan'" | head -n1 | cut -d. -f2 | cut -d= -f1)
        [ -z "$WAN_ZONE" ] && WAN_ZONE="@zone[1]"

        # Идемпотентная проверка: не добавлять дубликат, если sirin0 уже в списке
        if ! uci get "firewall.$WAN_ZONE.device" 2>/dev/null | grep -qw "sirin0"; then
            uci add_list "firewall.$WAN_ZONE.device=sirin0" 2>/dev/null || true
        fi
        uci set "firewall.$WAN_ZONE.masq=1" 2>/dev/null || true
        uci set "firewall.$WAN_ZONE.mtu_fix=1" 2>/dev/null || true
        uci commit firewall 2>/dev/null || true
        FIREWALL_CONFIGURED=1
        echo "Firewall: sirin0 добавлен в зону wan (masq=1, mtu_fix=1)"
    else
        echo "Firewall: зона wan не найдена в uci firewall, пропуск"
    fi
else
    echo "Firewall: автонастройка пропущена (используйте --configure-firewall для включения)"
fi

# 10. Настройка DNS и предотвращение утечек IPv6 (--strict-tunnel)
STRICT_TUNNEL_CONFIGURED=0
if [ "$STRICT_TUNNEL" = 1 ]; then
    if command -v uci >/dev/null 2>&1; then
        echo "Configuring DNS and IPv6 (--strict-tunnel)..."
        uci set dhcp.@dnsmasq[0].noresolv='1' 2>/dev/null || true
        uci set dhcp.@dnsmasq[0].filter_aaaa='1' 2>/dev/null || true
        if ! uci get dhcp.@dnsmasq[0].server 2>/dev/null | grep -qw "1.1.1.1"; then
            uci add_list dhcp.@dnsmasq[0].server='1.1.1.1' 2>/dev/null || true
        fi
        if ! uci get dhcp.@dnsmasq[0].server 2>/dev/null | grep -qw "8.8.8.8"; then
            uci add_list dhcp.@dnsmasq[0].server='8.8.8.8' 2>/dev/null || true
        fi

        uci set dhcp.lan.ra='disabled' 2>/dev/null || true
        uci set dhcp.lan.dhcpv6='disabled' 2>/dev/null || true
        uci commit dhcp 2>/dev/null || true
        STRICT_TUNNEL_CONFIGURED=1
        echo "DNS/IPv6: серверы 1.1.1.1/8.8.8.8, filter_aaaa=1, IPv6 RA/DHCPv6 отключены"
    fi
fi

echo ""
echo "=== Sirin Router Client установлен ==="
echo "Конфигурация: /etc/sirin/client.toml"
if [ "$UI_INSTALLED" = 1 ]; then
    echo "Веб-интерфейс LuCI: http://<router-ip>/cgi-bin/luci/admin/services/sirin"
fi
if [ "$FIREWALL_CONFIGURED" = 1 ]; then
    echo "Для применения: /etc/init.d/firewall reload"
fi
if [ "$STRICT_TUNNEL_CONFIGURED" = 1 ]; then
    echo "Для применения: /etc/init.d/dnsmasq restart; /etc/init.d/odhcpd restart"
else
    echo "DNS/IPv6 не настроены. Если сайты не открываются — запустите install.sh --strict-tunnel"
fi
echo "1. Отредактируйте конфиг и вставьте ваш UUID из @sirin_crp_bot:"
echo "   vi /etc/sirin/client.toml"
echo "2. Запустите службу:"
echo "   /etc/init.d/sirin start"
echo "3. Проверьте журнал работы:"
echo "   logread -f | grep sirin"
