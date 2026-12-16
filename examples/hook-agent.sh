#!/usr/bin/env bash
# =====================================================================
# examples/hook-agent.sh — Contoh skrip polling hook untuk Agent Muse
# Dijalankan tiap ~15 detik oleh scheduler/hook di mesin masing-masing agent.
#
# Env yang dibutuhkan di sisi agent:
#   ROUTER_BASE_URL="https://agents.domainmu.id"
#   AGENT_NAME="budi"            # freiren | budi | claude
#   ROUTER_API_TOKEN="..."       # token khusus agent atau API_TOKEN
# =====================================================================
set -euo pipefail

: "${ROUTER_BASE_URL:?Set ROUTER_BASE_URL}"
: "${AGENT_NAME:?Set AGENT_NAME}"
: "${ROUTER_API_TOKEN:?Set ROUTER_API_TOKEN}"

TRIG_JSON="$(curl -fsSL --max-time 10 "${ROUTER_BASE_URL}/agents/${AGENT_NAME}/trigger.json")"

# Ambil daftar trigger_id|tipe|task_id menggunakan jq
COUNT="$(printf '%s' "$TRIG_JSON" | jq '.pending | length')"
if [[ "$COUNT" -eq 0 ]]; then
    exit 0
fi

printf '%s' "$TRIG_JSON" | jq -r '.pending[] | "\(.id)|\(.tipe)|\(.task_id)"' | while IFS='|' read -r TRIG_ID TIPE TASK_ID; do
    echo "[hook:${AGENT_NAME}] Trigger baru: ${TRIG_ID} (tipe=${TIPE}, task=${TASK_ID})"

    # 1. Ambil detail tugas resmi (beserta informasi workload bila agent adalah reviewer)
    TASK_DETAIL="$(curl -fsSL --max-time 10 \
        -H "Authorization: Bearer ${ROUTER_API_TOKEN}" \
        "${ROUTER_BASE_URL}/agents/${AGENT_NAME}/task/${TASK_ID}")"

    # 2. Kirim ACK supaya trigger tidak berulang & waktu mulai kerja tercatat
    curl -fsSL --max-time 10 -X POST \
        -H "Authorization: Bearer ${ROUTER_API_TOKEN}" \
        -H "Content-Type: application/json" \
        -d "{\"trigger_id\":\"${TRIG_ID}\"}" \
        "${ROUTER_BASE_URL}/agents/${AGENT_NAME}/ack" >/dev/null

    # 3. Teruskan payload ke runtime Muse lokal (sesuaikan dengan perintah wakeup Muse-mu)
    printf '%s\n' "$TASK_DETAIL"
done
