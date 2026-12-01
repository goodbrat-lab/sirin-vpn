#!/usr/bin/env bash
# migrate.sh — миграция с systemd на Docker без простоя
# Использование: sudo ./migrate.sh
set -euo pipefail

echo "=== Sirin VPN: миграция systemd → Docker ==="
echo "ВАЖНО: этот скрипт остановит systemd-сервисы."
read -p "Продолжить? (y/N) " -n 1 -r
echo
if [[ ! $REPLY =~ ^[Yy]$ ]]; then
  echo "Отменено."
  exit 1
fi

cd "$(dirname "$0")"

SIRIN_DOMAIN="${SIRIN_DOMAIN:-crp.guseynovia.ru}"

# 1. Собрать образы ДО остановки сервисов (минимальный простой; при ошибке сборки прод остаётся в строю!)
echo ""
echo "Предварительная сборка Docker-образов..."
if [ -f "/etc/nginx/nginx.conf" ]; then
  docker compose --profile nginx build
else
  docker compose build
fi

# Права на /var/log/xray (xray в контейнере работает под UID 65532)
if [ -d "/var/log/xray" ]; then
  chown -R 65532:65532 /var/log/xray
  chmod 755 /var/log/xray
  echo "Fixed /var/log/xray permissions (UID 65532)"
fi

# 2. Остановить systemd-сервисы и мгновенно переключить на контейнеры
echo ""
echo "Остановка systemd-сервисов..."
systemctl stop nginx xray sirind sirinapi sirinbot 2>/dev/null || true
systemctl disable nginx xray sirind sirinapi sirinbot 2>/dev/null || true

# 3. Запустить compose
echo ""
echo "Запуск docker compose..."
if [ -f "/etc/nginx/nginx.conf" ]; then
  docker compose --profile nginx up -d
else
  docker compose up -d
fi

# 4. Проверить
sleep 3
echo ""
echo "Статус:"
docker compose ps

# 5. Smoke-тест
echo ""
echo "Smoke-тест:"
curl -sf --max-time 10 "https://${SIRIN_DOMAIN}/health" && echo " API OK" || curl -sf --max-time 5 "http://127.0.0.1:8080/health" && echo " LOCAL API OK" || echo " API FAIL"
ss -ulnp | grep 56005 && echo " UDP OK" || echo " UDP FAIL"
ss -tlnp | grep 443 && echo " TCP 443 OK" || echo " TCP 443 FAIL"

echo ""
echo "=== Migration complete ==="
echo "Откат: sudo systemctl start nginx xray sirind sirinapi sirinbot && docker compose down"
