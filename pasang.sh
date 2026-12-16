#!/usr/bin/env bash
# =====================================================================
# pasang.sh — Installer & Upgrader Muse Router v5.0 untuk STB (arm64)
# =====================================================================
set -euo pipefail

APP_DIR="/root/proyek/muse-router"
DATA_DIR="/mnt/data/area51"
ENV_FILE="/root/.config/muse-router.env"
OLD_ENV="/root/.config/satpam-area51.env"
SRC_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

echo "==> [1/5] Menyiapkan direktori proyek & data..."
mkdir -p "$APP_DIR" "$DATA_DIR" "/root/.config"

echo "==> [2/5] Menyiapkan binary muse-router..."
if [[ -f "$SRC_DIR/muse-router-linux-arm64" ]]; then
    echo "    Menggunakan prebuilt binary muse-router-linux-arm64 (hemat RAM STB)..."
    cp -f "$SRC_DIR/muse-router-linux-arm64" "$APP_DIR/muse-router"
    chmod +x "$APP_DIR/muse-router"
else
    echo "    Menyalin kode sumber dan membangun dengan Go..."
    cp -rf "$SRC_DIR"/{main.go,main_test.go,go.mod,go.sum,internal} "$APP_DIR/"
    cd "$APP_DIR"
    GOTOOLCHAIN=auto CGO_ENABLED=0 go test ./...
    GOTOOLCHAIN=auto CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$APP_DIR/muse-router" .
fi

echo "==> [3/5] Memeriksa file environment ($ENV_FILE)..."
if [[ ! -f "$ENV_FILE" ]]; then
    if [[ -f "$OLD_ENV" ]]; then
        echo "    Menemukan env lama ($OLD_ENV), menyalin nilai dasar & menambahkan variabel v5.0..."
        cp "$OLD_ENV" "$ENV_FILE"
        cat >> "$ENV_FILE" <<'EOF'

# --- Tambahan Muse Router v5.0 ---
SERVER_NAME="Area 51"
ROOM_CHANNEL_ID=ISI_ID_KANAL_ROOM_AGENT
GEMINI_API_KEY=ISI_GEMINI_API_KEY
GEMINI_MODEL=gemini-3.5-flash-lite,gemini-3.1-flash-lite,gemma-4-31b-it
AGENT_SKILLS="budi:riset cepat, berita harian, data pasar;claude:analisis mendalam, koding, arsitektur"
MAX_LOAD_PER_AGENT=3
MAX_REMINDERS=3
EOF
    else
        echo "    Membuat $ENV_FILE baru dengan API_TOKEN acak..."
        RAND_TOK="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
        sed "s|ISI_TOKEN_API_ACAK_PANJANG|$RAND_TOK|g" "$SRC_DIR/contoh.env" > "$ENV_FILE"
    fi
    chmod 600 "$ENV_FILE"
else
    echo "    $ENV_FILE sudah ada (tidak ditimpa)."
    chmod 600 "$ENV_FILE"
fi

echo "==> [4/5] Memasang systemd service muse-router.service..."
if systemctl is-active --quiet satpam-area51 2>/dev/null; then
    echo "    Menghentikan service lama satpam-area51..."
    systemctl disable --now satpam-area51 || true
fi
cp -f "$SRC_DIR/muse-router.service" /etc/systemd/system/muse-router.service
systemctl daemon-reload

echo "==> [5/5] Pemeriksaan akhir..."
if grep -q "ISI_" "$ENV_FILE"; then
    echo ""
    echo "PERHATIAN: $ENV_FILE masih berisi placeholder 'ISI_...'."
    echo "Lengkapi dulu nilainya, lalu nyalakan service:"
    echo "  nano $ENV_FILE"
    echo "  systemctl enable --now muse-router"
    echo "  journalctl -u muse-router -n 30 --no-pager"
else
    systemctl enable muse-router
    systemctl restart muse-router
    sleep 2
    systemctl status muse-router --no-pager || true
fi
