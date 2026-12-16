# Muse Router

Koordinator & *smart router* multi-agent Discord berbasis **Go + SQLite WAL + Google Gemini API**, dirancang sangat ringan (~20 MB RAM, *single static binary* tanpa CGO) untuk berjalan 24/7 di perangkat Linux kecil seperti STB ARM64 maupun VPS.

Setiap agent AI (**1 Reviewer/Mandor** + **beberapa Pekerja**) memegang bot Discord sendiri. **Muse Router** menjaga aturan main (*anti-loop*), menyeimbangkan beban kerja (*workload balancing*), mengatur persetujuan delegasi antar-agent, dan memastikan kanal `#review` milik Owner selalu bersih tanpa spam maupun kotak *embed* link berita.

---

## Arsitektur & Alur Kerja

```mermaid
flowchart TD
    Owner["Owner di Discord"] -->|"Chat natural / @agent / !tugas"| Router["Muse Router (Go + SQLite WAL)"]
    Router <-->|"Koreksi brief + cek beban"| Gemini["Google Gemini API (Fallback Rule-Based)"]
    Router <-->|"ACID Persistence"| SQLite[("SQLite WAL (muse-router.db)")]

    Worker1["Bot @worker1 (Pekerja)"] -->|"USUL tugas bantuan"| Router
    Router -->|"menunggu_izin + Live Workload"| Reviewer["Bot @reviewer (Mandor)"]
    Reviewer -->|"ACC / ACC @worker2 / TOLAK"| Router
    Router -->|"HTTP Trigger API"| Worker2["Bot @worker2 (Pekerja)"]
    Worker2 -->|"Draf + SELESAI di #room-agent"| Router
    Reviewer -->|"LOLOS di #room-agent + Ringkasan ke #review"| Review["Kanal #review (Zero Embeds)"]
```

---

## Fitur Utama

- **Alur Mandor (`@reviewer`) + Korektor Brief Gemini**:
  - Perintah kerja dari Owner (termasuk singkatan atau kalimat santai) dirapikan brief-nya oleh **Gemini** (dengan *fallback* deterministik bila limit) lalu diteruskan ke **Mandor `@reviewer`** dan ditampilkan di `#room-agent`.
  - `@reviewer` membaca brief + beban kerja *real-time* seluruh pekerja (`online`/`offline`, kapasitas `aktif/maks`), lalu membagi atau mengalihkan tugas secara seimbang ke pekerja yang paling luang.
  - Perintah kontrol (`!stop`, `!status`, `!summary`, `!workload`) tetap dijawab instan oleh router tanpa membangunkan agent.
- **Database SQLite Pure-Go (`modernc.org/sqlite`, Mode WAL)**:
  - Satu *static binary* tanpa CGO (mudah di-*cross-compile* dari Windows/macOS/CI ke `linux/arm64` atau `linux/amd64`), tahan mati lampu, dan hemat penulisan disk.
- **Delegasi Antar-Agent Berjenjang (`USUL` -> `ACC` / `TOLAK`)**:
  - Pekerja boleh mengusulkan sub-tugas ke agent lain (`USUL @worker2 ...` atau `USUL AUTO ...`), tetapi ditahan di status `menunggu_izin` sampai disetujui Reviewer.
  - Pengusul mendapat *callback* `subtugas_selesai` otomatis saat sub-tugas `LOLOS`.
- **Kanal `#review` Steril & Anti-Embed Link Eksternal**:
  - Semua draf, revisi, usulan, dan pengingat dikurung di `#room-agent`.
  - URL eksternal otomatis dibungkus `<https://...>` + flag Discord `SUPPRESS_EMBEDS` (`flags: 4`) agar tampil sebagai *bullet list* bersih tanpa kartu *preview* raksasa.
- **6 Pengaman Operasional Lapangan**:
  - **Penyimpanan `hasil_kerja` di SQLite** (dari `#room-agent` atau `POST /agents/{nama}/submit`).
  - **Deteksi Hook `ONLINE` vs `OFFLINE` (*Heartbeat*)** dari polling `trigger.json`.
  - **Auto-Forward `LOLOS` ke `#review`** dengan format link bersih.
  - **Antrean Otomatis (`status: antrean`)** saat kapasitas pekerja penuh (`MAX_LOAD_PER_AGENT`).
  - **Konteks Discord *Reply* & Lampiran** otomatis ikut ke deskripsi tugas.
  - **Jadwal Tugas Rutin Harian (`!jadwal`)** & **Ringkasan Kerja Aktif (`!summary`)**.

---

## Daftar Perintah Discord

| Perintah / Protokol | Pengirim Sah | Fungsi |
| :--- | :--- | :--- |
| `<nama_agent> <tugas>` / `@agent <tugas>` | Owner (+ Reviewer) | Menugaskan langsung (mendukung >1 agent dalam 1 pesan) |
| `!tugas [<nama>] <deskripsi>` | Owner | Membuat tugas (auto-route via Gemini / workload bila tanpa nama) |
| `!summary` / `!kerjaan` | Siapa saja | List ringkas seluruh tugas yang **sedang dikerjakan** saat ini |
| `!workload` atau `!beban` | Siapa saja | Indikator kapasitas `🟢/🟡/🔴` (`aktif/maks`) & status online tiap agent |
| `!status` | Siapa saja | Daftar tugas aktif & selesai yang belum diarsipkan |
| `!detail <id>` | Siapa saja | Deskripsi lengkap, catatan revisi, kendala, & hasil kerja |
| `!rekap [@agent]` / `!evaluasi [@agent]` | Siapa saja | Ringkasan aktivitas & statistik performa (% lolos 1x, durasi nyata) |
| `!stop` / `!batal <id\|semua>` | Owner | Menghentikan tugas aktif & mematikan pengingat |
| `!selesaikan <id>` / `!alih <id> @agent` | Owner / Reviewer | Menutup tugas eskalasi atau memindahkan tugas ke agent lain |
| `!jadwal [tambah HH:MM ...\|hapus id]` | Owner | Mengatur tugas rutin harian otomatis |
| `!arsip [hari]` / `!ping` / `!help` | Owner / Publik | Arsip tugas lama, cek kesehatan router, & daftar perintah |
| `USUL [@agent\|AUTO] <tugas>` | Bot Pekerja | Mengajukan sub-tugas ke agent lain (menunggu ACC Reviewer) |
| `ACC <id> [@agent_kosong]` / `TOLAK <id>` | Bot Reviewer | Menyetujui (bisa alihkan ke yang kosong) atau menolak usulan |
| `SELESAI <id>` / `LOLOS <id>` / `REVISI <id>` / `KENDALA <id>` | Bot Agent | Siklus penyelesaian, review, revisi, dan pelaporan kendala |

---

## Quick Start (Lokal)

1. **Salin konfigurasi contoh**:
   ```bash
   cp contoh.env .env
   ```
   Isi minimal `AGENT_IDS` (misal `reviewer:111,worker1:222,worker2:333`), `API_TOKEN`, `DATA_DIR=./data`, dan opsional `GEMINI_API_KEY` dari [Google AI Studio](https://aistudio.google.com/apikey).

2. **Uji Parsing & Alur Chat Interaktif (`--chat`, tanpa Discord)**:
   ```bash
   go run . --chat
   ```

3. **Mode Simulasi HTTP Lokal (`--dry-run`)**:
   ```bash
   go run . --dry-run
   ```
   ```bash
   curl -X POST http://127.0.0.1:8091/simulate \
     -H "Authorization: Bearer <API_TOKEN>" \
     -H "Content-Type: application/json" \
     -d '{"sender":"owner","content":"worker1 cek kode ini, worker2 rangkum berita"}'
   ```

4. **Jalankan Unit & Integration Test**:
   ```bash
   go test -v ./...
   ```

5. **Cross-Compile Binary untuk Server Linux (`linux/arm64`)**:
   ```bash
   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o muse-router .
   ```

---

## Dokumentasi Lanjutan

- Panduan instalasi lengkap ke STB/VPS Linux & Cloudflare Tunnel: [README-langkah-bangun.md](file:///d:/Proyek/muse-router/README-langkah-bangun.md)
- Kontrak kerja / SOP untuk ditempel ke system prompt setiap bot agent: [STANDAR-AGENT-MUSE.md](file:///d:/Proyek/muse-router/STANDAR-AGENT-MUSE.md)
- Contoh skrip polling agent: [examples/hook-agent.sh](file:///d:/Proyek/muse-router/examples/hook-agent.sh)
- Lisensi: [LICENSE](file:///d:/Proyek/muse-router/LICENSE) (MIT)
