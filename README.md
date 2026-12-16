# Muse Router v5.0 (Satpam Area 51)

Koordinator & *smart router* multi-agent Discord berbasis **Go + SQLite WAL + Google Gemini API**, dirancang sangat ringan (~20 MB RAM, *single static binary* `linux/arm64`) untuk berjalan 24/7 di perangkat **STB Linux** di balik Cloudflare Tunnel.

Setiap agent AI **Muse** (`@freiren` sebagai Reviewer, `@budi` dan `@claude` sebagai Pekerja) memegang bot Discord sendiri. **Muse Router (`@satpam`)** menjaga aturan main (*anti-loop*), menyeimbangkan beban kerja (*workload balancing*), mengatur persetujuan delegasi antar-agent, dan memastikan kanal `#review` milik Owner selalu bersih tanpa spam maupun kotak *embed* link berita.

---

## Arsitektur & Alur Kerja

```mermaid
flowchart TD
    Owner["Owner di Discord"] -->|"Chat natural / nama langsung / !tugas"| Router["Muse Router (Go Binary di STB)"]
    Router <-->|"Routing kalimat bebas + cek beban"| Gemini["Gemini 2.5 Flash API (Fallback Rule-Based)"]
    Router <-->|"ACID Persistence"| SQLite[("SQLite WAL (muse-router.db)")]

    Budi["Bot @budi (Pekerja)"] -->|"USUL tugas bantuan"| Router
    Router -->|"menunggu_izin + Live Workload"| Freiren["Bot @freiren (Reviewer)"]
    Freiren -->|"ACC / ACC @claude / TOLAK"| Router
    Router -->|"HTTP Trigger API"| Claude["Bot @claude (Pekerja)"]
    Claude -->|"Draf + SELESAI di #room-agent"| Router
    Freiren -->|"LOLOS di #room-agent + Ringkasan Bersih ke #review"| Review["Kanal #review (Zero Embeds)"]
```

---

## Fitur Utama v5.0

- **Alur Mandor (`@freiren`) + Korektor Brief Gemini**:
  - Semua perintah kerja dari Owner (termasuk yang menyebut `budi`/`claude`, singkatan, atau typo seperti `fre suruh budi dan clod`) dirapikan brief-nya oleh **Gemini** (dengan *fallback* deterministik bila limit) lalu diteruskan ke **Mandor `@freiren`** dan ditampilkan di `#room-agent`.
  - `@freiren` membaca brief + beban kerja *real-time* seluruh pekerja, lalu membagi atau mengalihkan tugas secara seimbang ke `@budi` dan `@claude`.
  - Bila `@freiren` sedang *offline* (hook mati), Satpam langsung mengabari Owner di Discord dan menahan tugas.
  - Perintah kontrol (`!stop`, `stop semua`, `!status`, `!workload`, `cek freiren`) tetap dijawab instan oleh Satpam tanpa membangunkan `@freiren`.
- **Database SQLite Pure-Go (`modernc.org/sqlite`, Mode WAL)**:
  - Satu file binary tanpa CGO (mudah di-*cross-compile* dari Windows/CI ke `linux/arm64`), tahan mati lampu, awet untuk eMMC/SD Card STB, dan otomatis memigrasikan `state.json` lama (v4.x) saat pertama dijalankan.
- **Delegasi Antar-Agent Berjenjang + Workload Balancing (`USUL` → `ACC` / `TOLAK`)**:
  - Pekerja boleh mengusulkan tugas ke agent lain (`USUL @claude ...` atau `USUL AUTO ...`), tetapi ditahan di status `menunggu_izin` sampai di-ACC Reviewer.
  - Reviewer mendapat data beban kerja *real-time* seluruh agent dan bisa mengalihkan target (`ACC <ID> @agent_kosong`) agar tidak *overload*, serta pengusul mendapat *callback* `subtugas_selesai` otomatis saat tugas `LOLOS`.
- **Kanal `#review` Steril & 2-Lapis Anti-Embed Link Eksternal**:
  - Semua proses draf, revisi, usulan, dan pengingat dikurung di `#room-agent`.
  - Seluruh URL eksternal otomatis dibungkus `<https://...>` + flag Discord `SUPPRESS_EMBEDS` (`flags: 4`) + auto-suppress embed di `#review` sehingga link berita tampil sebagai *bullet list* bersih tanpa kartu gambar raksasa.
- **Anti-Spam `KENDALA` & Kontrol Penuh Owner**:
  - Laporan `KENDALA <id> <alasan>` langsung menghentikan pengingat berulang (ditambah batas aman `MAX_REMINDERS=3`).
  - Dilengkapi perintah admin `!stop` / `!batal <id|semua>`, `!selesaikan <id>`, `!alih <id> @agent`, `!workload`, `!jadwal`, dan `!arsip`.
- **6 Pengaman Flow Lapangan Tambahan**:
  - **Penyimpanan `hasil_kerja` di SQLite**: Teks draf agent otomatis tertangkap dari `#room-agent` atau via `POST /agents/{nama}/submit`, sehingga Reviewer/Pengusul langsung mendapat isi hasil lengkap lewat JSON `/task/{id}`.
  - **Deteksi Hook `ONLINE` vs `OFFLINE` (*Heartbeat*)**: Polling `trigger.json` mencatat detak jantung tiap agent; agent yang hook-nya mati (>2 menit) otomatis ditandai `⚫ offline` dan dilewati oleh Gemini Router.
  - **Auto-Forward `LOLOS` ke `#review`**: Bila Reviewer menulis ringkasan di bawah `LOLOS <id>`, Satpam otomatis membersihkan link dan mempostingnya ke `#review`.
  - **Antrean Otomatis (`status: antrean`)**: Saat kapasitas pekerja penuh (`3/3`), tugas baru masuk antrean tunggu dan jalan otomatis begitu slot kosong.
  - **Konteks Discord *Reply* & Lampiran**: Kutipan pesan yang di-*reply* dan link gambar/file otomatis disertakan ke deskripsi tugas.
  - **Jadwal Tugas Rutin Harian (`!jadwal`)**: Eksekusi tugas otomatis tiap hari pada jam `HH:MM` yang ditentukan.

---

## Daftar Perintah Discord

| Perintah / Protokol | Pengirim Sah | Fungsi |
| :--- | :--- | :--- |
| `<nama_agent> <tugas>` / `@agent <tugas>` | Owner (+ Reviewer) | Menugaskan langsung (mendukung >1 agent dalam 1 pesan) |
| `!tugas [<nama>] <deskripsi>` | Owner | Membuat tugas (auto-route via Gemini / workload bila tanpa nama) |
| `!workload` atau `!beban` | Siapa saja | Menampilkan indikator kapasitas `🟢/🟡/🔴` (`aktif/maks`) tiap agent |
| `!summary` / `!kerjaan` | Siapa saja | List ringkas seluruh tugas yang **sedang dikerjakan** saat ini |
| `!status` | Siapa saja | Daftar tugas aktif & selesai yang belum diarsipkan |
| `!detail <id>` | Siapa saja | Lihat deskripsi lengkap, catatan revisi, kendala, & hasil kerja |
| `!help` / `!bantuan` | Siapa saja | Menampilkan ringkasan semua perintah Discord |
| `!rekap [@agent]` | Siapa saja | Ringkasan beban & aktivitas terakhir tiap agent |
| `!evaluasi [@agent]` | Siapa saja | Statistik performa (% lolos 1x, rata-rata revisi, durasi kerja nyata) |
| `!stop` atau `!batal semua` | Owner | Menghentikan seluruh tugas aktif & mematikan semua pengingat |
| `!batal <id> [alasan]` | Owner | Membatalkan satu tugas spesifik |
| `!selesaikan <id> [catatan]` | Owner | Menutup selesai tugas yang berstatus `eskalasi` / `terkendala` |
| `!alih <id> @agent_baru` | Owner / Reviewer | Memindahkan tugas ke agent lain |
| `!jadwal [tambah HH:MM ...\|hapus id]` | Owner | Mengatur tugas rutin harian otomatis (contoh: `!jadwal tambah 07:00 budi ringkas BTC`) |
| `!arsip [hari]` | Owner | Mengarsipkan tugas selesai/batal dari daftar aktif |
| `!ping` | Siapa saja | Cek status router, database, dan mode LLM |
| `USUL [@agent\|AUTO] <tugas>` | Bot Agent Pekerja | Mengajukan sub-tugas ke agent lain (menunggu ACC Reviewer) |
| `ACC <id> [@agent_kosong]` | Bot Reviewer | Menyetujui usulan (opsional belokkan ke agent yang kosong) |
| `TOLAK <id> <alasan>` | Bot Reviewer | Menolak usulan tugas antar-agent |
| `SELESAI <id>` | Bot Pemilik Tugas | Melaporkan draf di `#room-agent` siap direview |
| `LOLOS <id>` / `REVISI <id> <catatan>` | Bot Reviewer | Menutup tugas atau meminta perbaikan |
| `KENDALA <id> <alasan>` | Bot Pemilik / Reviewer | Menandai tugas terhambat & menghentikan pengingat otomatis |

---

## Endpoint HTTP API

| Method & Path | Auth | Keterangan |
| :--- | :--- | :--- |
| `GET /health` | Publik | Cek status server & versi |
| `GET /agents/{nama}/trigger.json` | Publik | Antrean pemicu belum di-*ack* (hanya metadata `id`, `tipe`, `task_id`) |
| `GET /agents/workload` | Bearer | Kapasitas *real-time* semua agent & rekomendasi pekerja paling luang |
| `GET /agents/{nama}/task/{id}` | Bearer Agent | Detail tugas + `verified_by_satpam` (+ *live workload* untuk Reviewer) |
| `POST /agents/{nama}/ack` | Bearer Agent | Konfirmasi `{"trigger_id":"TRG-0001"}` & catat waktu mulai kerja |
| `POST /agents/{nama}/submit` | Bearer Agent | Simpan teks `hasil_kerja` ke SQLite (`{"task_id":"...","result":"...","mark_done":true}`) |
| `POST /agents/{nama}/publish` | Bearer Agent | Publikasi pesan bersih anti-embed (`channel: "review"` khusus Reviewer) |
| `POST /simulate` | Bearer Master | Simulasi chat Discord lokal saat dijalankan dengan flag `--dry-run` |

---

## Testing Lokal di Windows / Laptop

1. **Mode Chat Interaktif Terminal (`--chat`, paling gampang buat ngetes parsing Gemini!)**:
   Isi `GEMINI_API_KEY` kamu di `.env`, lalu jalankan:
   ```powershell
   go run . --chat
   ```
   Ketik kalimat bebas langsung di prompt `Bos >` untuk melihat hasil JSON parsing Gemini dan balasan Satpam secara *real-time*!

2. **Jalankan seluruh Unit & Integration Test**:
   ```powershell
   go test -v ./...
   ```
2. **Mode Simulasi Lokal (`--dry-run`, tanpa menyalakan bot Discord)**:
   Salin [contoh.env](file:///d:/Proyek/muse-router/contoh.env) ke `.env` (isi `AGENT_IDS=freiren:111,budi:222,claude:333`, `API_TOKEN=tes123`, `DATA_DIR=./data`, dan opsional `GEMINI_API_KEY`), lalu jalankan:
   ```powershell
   go run . --dry-run
   ```
   Uji simulasi chat dari terminal lain:
   ```powershell
   Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:8091/simulate" `
     -Headers @{ Authorization = "Bearer tes123" } `
     -ContentType "application/json" `
     -Body '{"sender":"owner","content":"claude cek kode ini, budi rangkum berita btc"}'
   ```
3. **Cross-Compile Binary untuk STB (`linux/arm64`)**:
   ```powershell
   $env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="arm64"
   go build -trimpath -ldflags="-s -w" -o muse-router-linux-arm64 .
   ```

Panduan lengkap instalasi ke STB dan Cloudflare Tunnel ada di [README-langkah-bangun.md](file:///d:/Proyek/muse-router/README-langkah-bangun.md), sedangkan SOP untuk ditempel ke setiap agent Muse ada di [STANDAR-AGENT-MUSE.md](file:///d:/Proyek/muse-router/STANDAR-AGENT-MUSE.md).
