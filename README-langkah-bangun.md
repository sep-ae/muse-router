# Muse Router — Langkah Bangun & Deploy ke Server Linux (STB / VPS)

Panduan langkah demi langkah men-deploy **Muse Router** ke Linux (`arm64` / `amd64`) beserta koneksi bot Discord (`@satpam` / router, `@reviewer`, `@worker1`, `@worker2`) dan Google Gemini API.

---

## Langkah 1 — Siapkan Bot Discord & Kanal

1. Di **Discord Developer Portal** (`https://discord.com/developers/applications`), siapkan aplikasi bot:
   - **1 Bot Router/Koordinator** (**aktifkan Message Content Intent**; opsional beri izin **Manage Messages** di server agar router bisa otomatis menekan *embed* link jika ada bot yang lupa).
   - **1 Bot Reviewer/Mandor** (misal `@reviewer`) + **beberapa Bot Pekerja** (misal `@worker1`, `@worker2`). Token bot masing-masing agent disimpan di sisi runtime agent tersebut, **bukan** di server router.
2. Di server Discord kamu, buat 3 kanal terpisah:
   - `#general` — tempat Owner memberi perintah santai.
   - `#room-agent` — tempat agent menaruh draf, `SELESAI`, `REVISI`, `USUL`/`ACC`, `KENDALA`, dan pengingat.
   - `#review` — khusus hasil akhir bersih & singkat dari `@reviewer` untuk dibaca Owner.
3. Aktifkan *Developer Mode* di Discord lalu salin ID berikut:
   - User ID kamu (`OWNER_ID`)
   - User ID bot Reviewer & seluruh Pekerja (`AGENT_IDS=reviewer:...,worker1:...,worker2:...`)
   - Channel ID `#room-agent` (`ROOM_CHANNEL_ID`) dan `#review` (`REVIEW_CHANNEL_ID`)

---

## Langkah 2 — Ambil Gemini API Key Gratis

1. Buka `https://aistudio.google.com/apikey` -> klik **Create API key**.
2. Salin key (`AIzaSy...`) untuk ditempel ke `GEMINI_API_KEY` di file env server.

---

## Langkah 3 — Build & Pasang di Server Linux

Compile binary statis dari laptop (agar server ARM/STB kecil tidak perlu meng-compile):

```bash
# Linux / macOS:
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o muse-router-linux-arm64 .

# Kirim binary + installer ke server:
scp muse-router-linux-arm64 pasang.sh muse-router.service contoh.env root@<IP_SERVER>:/root/
```

Lalu masuk ke server dan jalankan `pasang.sh`:

```bash
ssh root@<IP_SERVER>
bash /root/pasang.sh
```

Apa yang dilakukan `pasang.sh`:
- Memasang binary ke `/opt/muse-router/muse-router` dan membuat direktori data `/var/lib/muse-router`.
- Menyalin `contoh.env` ke `/etc/muse-router/muse-router.env` bila belum ada.
- Mendaftarkan layanan systemd `muse-router.service`.

Lengkapi placeholder `ISI_...` di env lalu nyalakan layanan:

```bash
nano /etc/muse-router/muse-router.env
systemctl enable --now muse-router
journalctl -u muse-router -n 30 --no-pager
```

---

## Langkah 4 — Cloudflare Tunnel & SOP Agent

1. Arahkan Cloudflare Tunnel (atau reverse proxy lokal) ke `http://127.0.0.1:8091`.
2. Tempel isi [STANDAR-AGENT-MUSE.md](file:///d:/Proyek/muse-router/STANDAR-AGENT-MUSE.md) ke masing-masing agent (sesuaikan nama role Reviewer & Pekerja) agar mereka memahami pemisahan `#room-agent` vs `#review`, format anti-embed (`flags: 4` dan `<https://...>`), serta protokol `USUL` -> `ACC` berbasis *workload*.
3. Contoh skrip hook polling tersedia di [examples/hook-agent.sh](file:///d:/Proyek/muse-router/examples/hook-agent.sh).

---

## Langkah 5 — Uji di Discord

1. Ketik `!ping` dan `!workload` -> pastikan semua agent muncul beserta status *online/offline* dan router Gemini aktif.
2. Ketik `!summary` untuk melihat daftar ringkas tugas yang sedang dikerjakan saat ini.
3. Uji multi-tugas langsung: `worker1 cek waktu tokyo, worker2 cek waktu london` -> router meneruskan ke `@reviewer` untuk dibagi seimbang ke kedua pekerja.
