# Muse Router v5.0 (Satpam Area 51) — Langkah Bangun & Deploy STB

Panduan langkah demi langkah men-deploy **Muse Router v5.0** ke STB Linux (`arm64`) beserta koneksi ke bot Discord (`@satpam`, `@freiren`, `@budi`, `@claude`) dan Gemini API.

---

## Langkah 1 — Siapkan Bot Discord & Kanal

1. Di **Discord Developer Portal** (`https://discord.com/developers/applications`), pastikan 4 aplikasi bot sudah siap:
   - `satpam` (**aktifkan Message Content Intent**; opsional beri izin **Manage Messages** di server agar Satpam bisa otomatis mematikan preview link jika ada bot yang lupa).
   - `freiren` (Reviewer), `budi` (Pekerja 1), `claude` (Pekerja 2) — token masing-masing bot agent disimpan di sisi Muse masing-masing, **bukan** di STB.
2. Di server Discord **Area 51**, siapkan pemisahan kanal:
   - `#general` — tempat Owner memberi perintah santai.
   - `#room-agent` — tempat agent menaruh draf, `SELESAI`, `REVISI`, `USUL`/`ACC`, `KENDALA`, dan pengingat.
   - `#review` — khusus hasil akhir bersih & singkat dari `@freiren` untuk dibaca Owner.
3. Catat ID Discord (klik kanan → **Copy ID**):
   - User ID kamu (`OWNER_ID`)
   - User ID ketiga bot agent (`freiren`, `budi`, `claude`)
   - Channel ID `#room-agent` (`ROOM_CHANNEL_ID`) dan `#review` (`REVIEW_CHANNEL_ID`)

---

## Langkah 2 — Ambil Gemini API Key Gratis

1. Buka `https://aistudio.google.com/apikey` → klik **Create API key**.
2. Salin key (`AIzaSy...`) untuk ditempel ke `GEMINI_API_KEY` di file env STB.

---

## Langkah 3 — Build & Kirim ke STB (Cepat & Hemat RAM STB)

Compile binary `linux/arm64` langsung di laptop Windows agar STB tidak perlu kerja berat meng-compile SQLite:

```powershell
# Di PowerShell laptop (folder d:\Proyek\muse-router):
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="arm64"
go build -trimpath -ldflags="-s -w" -o muse-router-linux-arm64 .

# Kirim binary + installer ke STB:
scp muse-router-linux-arm64 pasang.sh muse-router.service contoh.env root@<IP_STB>:/root/
```

Lalu masuk ke STB dan jalankan `pasang.sh`:

```bash
ssh root@<IP_STB>
bash /root/pasang.sh
```

Apa yang dilakukan `pasang.sh` secara otomatis:
- Memasang binary ke `/root/proyek/muse-router/muse-router` dan menyiapkan `/mnt/data/area51`.
- Bila sebelumnya sudah ada `/root/.config/satpam-area51.env`, nilainya otomatis disalin ke `/root/.config/muse-router.env` dan ditambahkan variabel baru v5.0 (tidak menimpa token lama).
- Bila ada `/mnt/data/area51/state.json` lama, database SQLite `muse-router.db` otomatis mengimpor seluruh riwayat tugas saat pertama menyala.
- Mematikan service lama `satpam-area51` (bila aktif) agar tidak bentrok, lalu mendaftarkan `muse-router.service`.

Lengkapi placeholder `ISI_...` di env STB lalu nyalakan:

```bash
nano /root/.config/muse-router.env
systemctl enable --now muse-router
journalctl -u muse-router -n 30 --no-pager
```

---

## Langkah 4 — Cloudflare Tunnel & Pembaruan SOP Agent

1. Pastikan Cloudflare Tunnel mengarah ke `http://127.0.0.1:8091` (sama seperti sebelumnya).
2. Tempel isi terbaru [STANDAR-AGENT-MUSE.md](file:///d:/Proyek/muse-router/STANDAR-AGENT-MUSE.md) ke setiap agent Muse (`@freiren`, `@budi`, `@claude`) agar mereka memahami:
   - Pemisahan `#room-agent` vs `#review`.
   - Aturan output `#review` singkat + anti-preview link (`"flags": 4` dan `<https://...>`).
   - Protokol delegasi `USUL` → `ACC` berbasis *workload*, laporan `KENDALA`, serta penanda keamanan `verified_by_satpam`.
3. Contoh skrip hook polling tersedia di [hook-agent.sh](file:///d:/Proyek/muse-router/examples/hook-agent.sh).

---

## Langkah 5 — Uji Ujung-ke-Ujung di Discord

1. Ketik `!ping` dan `!workload` → pastikan ketiga agent (`freiren`, `budi`, `claude`) muncul dengan status `🟢 0/3 (kosong)` dan router Gemini aktif.
2. Uji multi-tugas langsung: `claude cek waktu tokyo, budi cek waktu london` → Satpam otomatis memecah menjadi 2 tugas terpisah.
3. Uji auto-routing tanpa nama: `tolong rangkum berita bitcoin hari ini` → Gemini memilih pekerja yang cocok & kosong.
4. Pastikan draf pekerja masuk ke `#room-agent`, dan hasil akhir `@freiren` di `#review` tampil ringkas dengan *bullet list* link bersih tanpa kotak preview gambar.
