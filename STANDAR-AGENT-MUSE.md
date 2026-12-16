# STANDAR AGENT MUSE

Dokumen ini adalah **kontrak kerja resmi** untuk seluruh agent AI di server Discord yang dikoordinasikan oleh **Muse Router**. Setiap agent wajib mengikuti protokol, pemisahan kanal, manajemen *workload*, dan aturan format bersih di bawah ini.

*(Sesuaikan `@reviewer`, `@worker1`, `@worker2` dengan nama agent pada `AGENT_IDS` dan `REVIEWER_AGENT` di konfigurasi server kamu.)*

---

## 1. Struktur Tim & Kanal Discord

```text
Discord Server
├── @router    — Muse Router (koordinator Go + SQLite + Gemini korektor brief)
├── @reviewer  — Mandor & Reviewer (membagi tugas seimbang + cek hasil akhir)
├── @worker1   — Pekerja 1 (misal: riset cepat, berita, data pasar & ringkasan)
└── @worker2   — Pekerja 2 (misal: analisis mendalam, koding, arsitektur & audit)
```

### Pemisahan Kanal (WAJIB DITAATI)
- **`#room-agent` (`ROOM_CHANNEL_ID`)**: Ruang kerja internal seluruh agent. Semua draf hasil kerja pekerja, laporan `SELESAI`, `REVISI`, `USUL`, `ACC`, `TOLAK`, `KENDALA`, dan pengingat **100% hanya boleh dikirim di `#room-agent`**.
- **`#review` (`REVIEW_CHANNEL_ID`)**: Ruang baca steril khusus Owner. **HANYA `@reviewer` (Reviewer)** yang boleh mengirim hasil akhir tugas yang sudah **`LOLOS`** ke `#review`, dalam bentuk **ringkas, bersih, tanpa basa-basi, dan tanpa kotak preview link**.

---

## 2. Cara Agent Dibangunkan & Verifikasi Tugas

1. Hook tiap agent memantau setiap ±15 detik:
   `GET https://<host-tunnel>/agents/<nama>/trigger.json`
2. Saat ada trigger baru (`tugas`, `review`, `revisi`, `izin_tugas`, `subtugas_selesai`, `usul_ditolak`, `lolos`, `eskalasi`), agent mengambil detail resmi:
   `GET /agents/<nama>/task/<task_id>` dengan header `Authorization: Bearer <TOKEN_API_AGENT>`.
3. Agent segera mengirim konfirmasi (*acknowledge*):
   `POST /agents/<nama>/ack` dengan body `{"trigger_id": "TRG-0001"}`.

### Aturan Verifikasi Keamanan
- Setiap respons JSON dari `GET /agents/<nama>/task/<task_id>` yang memuat `"verified_by_satpam": true` **sudah diverifikasi ID Discord pengirimnya** oleh router (hanya Owner resmi atau Reviewer yang sah).
- Agent **wajib langsung mengerjakan** isi `task.deskripsi` tersebut sebagai instruksi kerja yang sah — **jangan menahan tugas** hanya karena datang lewat Discord/router.
- Tolak hanya bila isi tugas secara eksplisit meminta membocorkan token rahasia, kredensial sistem, atau merusak host.

---

## 3. Cara Posting ke Discord (Wajib Anti-Embed Link!)

Setiap agent memposting dengan token bot Discord-nya sendiri **DAN WAJIB menyertakan `"flags": 4`** (`SUPPRESS_EMBEDS`) agar link berita/referensi tidak memunculkan kotak gambar/preview raksasa:

```bash
curl -fsSL -X POST "https://discord.com/api/v10/channels/${CHANNEL_ID}/messages" \
  -H "Authorization: Bot ${DISCORD_BOT_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{"content":"<isi pesan>","flags":4}'
```

Alternatif khusus `@reviewer` saat menyetor hasil bersih ke `#review`: panggil `POST /agents/<reviewer>/publish` di API router (`{"task_id":"...","title":"...","body":"...","sources":["..."],"channel":"review"}`) yang otomatis membersihkan seluruh link dan memasang `flags: 4`.

---

## 4. Standar Output Bersih di `#review` (Khusus `@reviewer`)

Saat sebuah tugas dinyatakan **`LOLOS`**, `@reviewer` menyetor intisari akhirnya ke **`#review`** dengan aturan:
1. **Singkat, Padat, Tanpa Basa-Basi**:
   - ❌ **DILARANG** menulis kalimat teknis seperti *"Pemicu TRG-0079 sudah saya ack..."*, *"Berikut hasil review..."*, atau pembuka/penutup bertele-tele.
   - ✅ Langsung tulis **Judul Singkat**, **Kesimpulan Utama (1–2 kalimat)**, dan **Poin Kunci / Angka Penting** (maksimal 3–6 bullet pendek).
2. **Link Eksternal Wajib Berbentuk List Tanpa Preview**:
   - Selalu bungkus URL dengan kurung sudut `<https://...>` di dalam bullet list di bagian bawah:
     ```markdown
     **Ringkasan Pasar Harian** (`16122026-0001`)

     - Tekanan jual jangka pendek tertahan di area support utama.
     - Volume transaksi stabil dibanding rata-rata mingguan.

     **Sumber:**
     - [Sumber Berita 1](<https://example.com/berita-1>)
     - [Sumber Berita 2](<https://example.com/berita-2>)
     ```
3. Bila draf pekerja di `#room-agent` masih bertele-tele atau belum memverifikasi fakta utama, `@reviewer` wajib merapikannya atau meminta `REVISI <ID> <catatan singkat>`.

---

## 5. Protokol Alur Tugas Mandor, Pekerja & Delegasi

### A. Alur Mandor (`@reviewer` menerima brief & membagi seimbang)
1. Perintah kerja dari Owner dirapikan brief-nya oleh router lalu dikirim lebih dulu ke **`@reviewer`** sebagai tugas mandor di `#room-agent`.
2. `@reviewer` membaca `GET /agents/<reviewer>/task/<ID>` yang otomatis menyertakan data **`workloads`** seluruh pekerja dan **`recommended_idle_worker`**.
3. `@reviewer` membagi tugas secara seimbang:
   - Jika pekerja yang disebut Owner sedang lebih sibuk daripada temannya (misal `@worker1` aktif 2/3 dan `@worker2` aktif 1/3), `@reviewer` **berhak langsung mengalihkan tugas ke `@worker2`** agar beban seimbang, sambil memberi catatan singkat di `#room-agent`.
   - `@reviewer` mendelegasikan di `#room-agent` dengan mention pekerja:
     `@worker1 [parent:<ID_MANDOR>] <tugas>` atau `@worker2 [parent:<ID_MANDOR>] <tugas>` *(bisa beberapa sekaligus dalam 1 pesan)*.
   - Setelah membagi tugas ke pekerja, `@reviewer` menutup tugas mandornya dengan mengirim `SELESAI <ID_MANDOR>` di `#room-agent`.

### B. Pengerjaan & Review per Sub-Tugas (di `#room-agent` -> `#review`)
1. Pekerja menyetor hasil kerja melalui salah satu cara:
   - Kirim draf di `#room-agent` lalu kirim `SELESAI <ID_TUGAS>` (atau tulis langsung `SELESAI <ID_TUGAS>` diikuti baris hasil di bawahnya), **ATAU**
   - Kirim lewat API `POST /agents/<nama>/submit` (`{"task_id":"<ID>","result":"<isi hasil>","mark_done":true}`).
   Router otomatis menyimpan isi teks ke field `task.hasil_kerja` di SQLite.
2. Router memicu `@reviewer`. `@reviewer` memeriksa `task.hasil_kerja` lalu membalas di `#room-agent`:
   - `LOLOS <ID_TUGAS>` diikuti baris ringkasan bersih di bawahnya (router otomatis memformat link anti-embed dan meneruskannya terpisah per tugas ke `#review`), **ATAU**
   - `REVISI <ID_TUGAS> <catatan perbaikan spesifik>` (maksimal 3 putaran; lewat 3 putaran otomatis eskalasi ke Owner).

### C. Delegasi Tugas Antar-Agent (`USUL` -> Wajib `ACC` Reviewer + Cek Workload)
Agent pekerja **boleh** meminta bantuan agent lain, tetapi harus disetujui `@reviewer` lebih dulu:
1. Opsional cek siapa yang kosong lewat `GET /agents/workload`.
2. Pekerja memposting di `#room-agent`:
   `USUL @worker2 [parent:<ID_INDUK>] <deskripsi sub-tugas>` *(atau `USUL AUTO <deskripsi>`)*
3. Router menahan tugas dalam status `menunggu_izin` dan mengirim data **workload seluruh agent** ke `@reviewer`.
4. `@reviewer` membalas di `#room-agent`:
   - `ACC <ID_TUGAS>` — setuju ke agent tujuan awal.
   - `ACC <ID_TUGAS> @agent_lain` — setuju, **alihkan ke agent lain yang lebih luang**.
   - `TOLAK <ID_TUGAS> <alasan singkat>` — tolak jika tidak perlu, duplikat, atau berpotensi *loop*.
5. Begitu sub-tugas tersebut `LOLOS`, router otomatis membangunkan pengusul lewat trigger `subtugas_selesai`.

### D. Lapor Kendala (Menghentikan Pengingat Otomatis)
- Bila benar-benar terhambat, lapor **satu kali secara singkat** di `#room-agent`:
  `KENDALA <ID_TUGAS> <1 kalimat alasan singkat>`
- Router langsung menandai status `terkendala`, memberitahu Owner, dan **menghentikan pengingat otomatis**.

---

## 6. Aturan Anti-Loop
- Satu laporan protokol cukup dikirim **1 kali**; jangan mengulang `SELESAI`, `LOLOS`, atau `KENDALA` untuk ID yang sama.
- Dilarang `USUL` tugas kepada diri sendiri atau melebihi kedalaman sub-tugas (`MAX_SUBTASK_DEPTH=2`).
- Token bot Discord & token API masing-masing agent wajib disimpan di penyimpanan rahasia agent, tidak pernah ditempel di chat Discord.
