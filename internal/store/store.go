package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Task status constants.
const (
	StatusAntrean        = "antrean"
	StatusMenungguIzin   = "menunggu_izin"
	StatusDitugaskan     = "ditugaskan"
	StatusMenungguReview = "menunggu_review"
	StatusRevisi         = "revisi"
	StatusTerkendala     = "terkendala"
	StatusSelesai        = "selesai"
	StatusEskalasi       = "eskalasi"
	StatusDitolak        = "ditolak"
	StatusDibatalkan     = "dibatalkan"
)

// Trigger type constants.
const (
	TrigTugas         = "tugas"
	TrigReview        = "review"
	TrigRevisi        = "revisi"
	TrigLolos         = "lolos"
	TrigEskalasi      = "eskalasi"
	TrigIzinTugas     = "izin_tugas"
	TrigUsulDitolak   = "usul_ditolak"
	TrigSubtugasBeres = "subtugas_selesai"
)

// Task represents a unit of work coordinated by Muse Router.
type Task struct {
	ID                 string    `json:"id"`
	Agent              string    `json:"agent"`
	Proposer           string    `json:"proposer"`            // "owner", reviewer name, or proposing worker name
	ParentID           string    `json:"parent_id,omitempty"` // optional parent task ID for subtasks
	Depth              int       `json:"depth"`
	Deskripsi          string    `json:"deskripsi"`
	HasilKerja         string    `json:"hasil_kerja,omitempty"` // full draft/result text stored directly in DB
	Status             string    `json:"status"`
	Putaran            int       `json:"putaran_revisi"`
	JumlahPengingat    int       `json:"jumlah_pengingat"`
	Archived           bool      `json:"archived,omitempty"`
	ChannelID          string    `json:"channel_id"`
	SourceMessageURL   string    `json:"source_message_url,omitempty"`
	ResultMessageURL   string    `json:"result_message_url,omitempty"`
	Kendala            string    `json:"kendala,omitempty"`
	Catatan            []string  `json:"catatan,omitempty"`
	Dibuat             time.Time `json:"dibuat"`
	Diperbarui         time.Time `json:"diperbarui"`
	MulaiDikerjakan    time.Time `json:"mulai_dikerjakan,omitempty"`
	SelesaiPada        time.Time `json:"selesai_pada,omitempty"`
	TerakhirDiingatkan time.Time `json:"terakhir_diingatkan,omitempty"`
}

// Trigger represents a pending or acknowledged wakeup event for an agent hook.
type Trigger struct {
	ID       string    `json:"id"`
	Agent    string    `json:"agent,omitempty"`
	Tipe     string    `json:"tipe"`
	TaskID   string    `json:"task_id"`
	Detail   string    `json:"detail,omitempty"`
	Dibuat   time.Time `json:"dibuat"`
	SudahAck bool      `json:"sudah_ack"`
}

// Aktivitas records the most recent Discord message seen from an agent bot.
type Aktivitas struct {
	Agent string    `json:"agent"`
	Waktu time.Time `json:"waktu"`
	Kanal string    `json:"kanal"`
	Pesan string    `json:"pesan"`
}

// Schedule represents a recurring daily scheduled task (HH:MM).
type Schedule struct {
	ID            int    `json:"id"`
	JamMenit      string `json:"jam_menit"`    // "07:00"
	TargetAgent   string `json:"target_agent"` // specific agent or "" for auto-route
	Deskripsi     string `json:"deskripsi"`
	ChannelID     string `json:"channel_id"`
	Aktif         bool   `json:"aktif"`
	TerakhirJalan string `json:"terakhir_jalan,omitempty"` // "YYYY-MM-DD"
}

// AgentWorkload summarizes live capacity, load, and hook heartbeat status for a single agent.
type AgentWorkload struct {
	Agent            string     `json:"agent"`
	IsReviewer       bool       `json:"is_reviewer"`
	ActiveTasks      int        `json:"active_tasks"`      // ditugaskan + revisi
	QueuedTasks      int        `json:"queued_tasks"`      // antrean
	WaitingReview    int        `json:"waiting_review"`    // menunggu_review
	PendingProposals int        `json:"pending_proposals"` // menunggu_izin
	BlockedTasks     int        `json:"blocked_tasks"`     // terkendala
	CompletedTasks   int        `json:"completed_tasks"`   // selesai
	MaxLoad          int        `json:"max_load"`
	StatusLabel      string     `json:"status"`        // kosong | aktif | penuh
	Indicator        string     `json:"indicator"`     // 🟢 | 🟡 | 🔴
	OnlineStatus     string     `json:"online_status"` // online | offline | standby
	IsOffline        bool       `json:"is_offline"`    // true when hook missed heartbeat while fleet is active
	LastHeartbeat    *time.Time `json:"last_heartbeat,omitempty"`
	ActiveTaskIDs    []string   `json:"active_task_ids,omitempty"`
	LastActivity     *Aktivitas `json:"last_activity,omitempty"`
}

// Store manages ACID persistence using Pure-Go SQLite in WAL mode.
type Store struct {
	mu               sync.Mutex
	dir              string
	db               *sql.DB
	heartbeatTimeout time.Duration
}

// Open opens (or creates) muse-router.db inside dir, applies schema migrations,
// and imports legacy state.json automatically if present on first boot.
func Open(dir string, heartbeatTimeout ...time.Duration) (*Store, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("buat folder data: %w", err)
	}
	dbPath := filepath.Join(dir, "muse-router.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("buka sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("set pragma (%s): %w", p, err)
		}
	}

	hb := 2 * time.Minute
	if len(heartbeatTimeout) > 0 && heartbeatTimeout[0] > 0 {
		hb = heartbeatTimeout[0]
	}

	s := &Store{dir: dir, db: db, heartbeatTimeout: hb}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := s.migrateLegacyJSON(); err != nil {
		log.Printf("peringatan migrasi state.json lama: %v", err)
	}
	return s, nil
}

// Close cleanly closes the SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) initSchema() error {
	schema := `
CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	proposer TEXT NOT NULL DEFAULT 'owner',
	parent_id TEXT NOT NULL DEFAULT '',
	depth INTEGER NOT NULL DEFAULT 0,
	deskripsi TEXT NOT NULL,
	hasil_kerja TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	putaran_revisi INTEGER NOT NULL DEFAULT 0,
	jumlah_pengingat INTEGER NOT NULL DEFAULT 0,
	archived INTEGER NOT NULL DEFAULT 0,
	channel_id TEXT NOT NULL DEFAULT '',
	source_msg_url TEXT NOT NULL DEFAULT '',
	result_msg_url TEXT NOT NULL DEFAULT '',
	kendala TEXT NOT NULL DEFAULT '',
	catatan_json TEXT NOT NULL DEFAULT '[]',
	dibuat TEXT NOT NULL,
	diperbarui TEXT NOT NULL,
	mulai_dikerjakan TEXT NOT NULL DEFAULT '',
	selesai_pada TEXT NOT NULL DEFAULT '',
	terakhir_diingatkan TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_tasks_agent_status ON tasks(agent, status, archived);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status, archived);

CREATE TABLE IF NOT EXISTS triggers (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	tipe TEXT NOT NULL,
	task_id TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	dibuat TEXT NOT NULL,
	sudah_ack INTEGER NOT NULL DEFAULT 0,
	ack_pada TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_triggers_agent_ack ON triggers(agent, sudah_ack);

CREATE TABLE IF NOT EXISTS task_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	waktu TEXT NOT NULL,
	task_id TEXT NOT NULL,
	agent TEXT NOT NULL,
	peristiwa TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_task_events_task ON task_events(task_id);

CREATE TABLE IF NOT EXISTS agent_activities (
	agent TEXT PRIMARY KEY,
	waktu TEXT NOT NULL,
	kanal TEXT NOT NULL,
	pesan TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agent_heartbeats (
	agent TEXT PRIMARY KEY,
	last_poll TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS schedules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	jam_menit TEXT NOT NULL,
	target_agent TEXT NOT NULL DEFAULT '',
	deskripsi TEXT NOT NULL,
	channel_id TEXT NOT NULL DEFAULT '',
	aktif INTEGER NOT NULL DEFAULT 1,
	terakhir_jalan TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS counters (
	kunci TEXT PRIMARY KEY,
	nilai INTEGER NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Ensure column hasil_kerja exists if upgrading an earlier v5 DB.
	_, _ = s.db.Exec(`ALTER TABLE tasks ADD COLUMN hasil_kerja TEXT NOT NULL DEFAULT ''`)
	return nil
}

func (s *Store) migrateLegacyJSON() error {
	var count int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM tasks").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	legacyPath := filepath.Join(s.dir, "state.json")
	data, err := os.ReadFile(legacyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var legacy struct {
		Tasks     map[string]*Task      `json:"tasks"`
		Triggers  map[string][]*Trigger `json:"triggers"`
		Aktivitas map[string]*Aktivitas `json:"aktivitas"`
		SeqHari   map[string]int        `json:"seq_hari"`
		NextTrig  int                   `json:"next_trig"`
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("parse state.json: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, t := range legacy.Tasks {
		if t.Proposer == "" {
			t.Proposer = "owner"
		}
		if err := insertOrReplaceTaskTx(tx, t); err != nil {
			return err
		}
	}
	for agent, list := range legacy.Triggers {
		for _, tr := range list {
			ackInt := 0
			if tr.SudahAck {
				ackInt = 1
			}
			_, err := tx.Exec(`INSERT OR IGNORE INTO triggers(id, agent, tipe, task_id, detail, dibuat, sudah_ack)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				tr.ID, strings.ToLower(agent), tr.Tipe, tr.TaskID, tr.Detail, fmtTime(tr.Dibuat), ackInt)
			if err != nil {
				return err
			}
		}
	}
	for agent, ak := range legacy.Aktivitas {
		_, err := tx.Exec(`INSERT OR REPLACE INTO agent_activities(agent, waktu, kanal, pesan)
			VALUES (?, ?, ?, ?)`,
			strings.ToLower(agent), fmtTime(ak.Waktu), ak.Kanal, TruncateRunes(ak.Pesan, 120))
		if err != nil {
			return err
		}
	}
	for day, seq := range legacy.SeqHari {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO counters(kunci, nilai) VALUES (?, ?)`, "day:"+day, seq); err != nil {
			return err
		}
	}
	if legacy.NextTrig > 1 {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO counters(kunci, nilai) VALUES ('trig_seq', ?)`, legacy.NextTrig-1); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	log.Printf("migrasi state.json lama berhasil (%d tugas diimpor ke muse-router.db)", len(legacy.Tasks))
	return nil
}

func (s *Store) nextSeqTx(tx *sql.Tx, key string) (int, error) {
	var cur int
	err := tx.QueryRow(`SELECT nilai FROM counters WHERE kunci = ?`, key).Scan(&cur)
	if err != nil && err != sql.ErrNoRows {
		return 0, err
	}
	cur++
	_, err = tx.Exec(`INSERT INTO counters(kunci, nilai) VALUES (?, ?)
		ON CONFLICT(kunci) DO UPDATE SET nilai = excluded.nilai`, key, cur)
	return cur, err
}

// CreateTask creates a new task, records an audit event, and queues an initial trigger atomically.
func (s *Store) CreateTask(t Task, trigAgent, trigType, eventName string) (Task, Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, Trigger{}, err
	}
	defer tx.Rollback()

	now := time.Now()
	if t.ID == "" {
		day := now.Format("02012006")
		seq, err := s.nextSeqTx(tx, "day:"+day)
		if err != nil {
			return Task{}, Trigger{}, err
		}
		t.ID = fmt.Sprintf("%s-%04d", day, seq)
	}
	if t.Proposer == "" {
		t.Proposer = "owner"
	}
	if t.Status == "" {
		t.Status = StatusDitugaskan
	}
	t.Dibuat = now
	t.Diperbarui = now

	if err := insertOrReplaceTaskTx(tx, &t); err != nil {
		return Task{}, Trigger{}, err
	}

	var trig Trigger
	if trigAgent != "" && trigType != "" {
		trig, err = s.addTriggerTx(tx, trigAgent, trigType, t.ID, "")
		if err != nil {
			return Task{}, Trigger{}, err
		}
	}
	if eventName != "" {
		if err := addEventTx(tx, t.ID, t.Agent, eventName, t.Deskripsi); err != nil {
			return Task{}, Trigger{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Task{}, Trigger{}, err
	}
	return t, trig, nil
}

// AddTrigger queues a wakeup trigger for an agent.
func (s *Store) AddTrigger(agent, tipe, taskID, detail string) (Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return Trigger{}, err
	}
	defer tx.Rollback()

	tr, err := s.addTriggerTx(tx, agent, tipe, taskID, detail)
	if err != nil {
		return Trigger{}, err
	}
	if err := tx.Commit(); err != nil {
		return Trigger{}, err
	}
	return tr, nil
}

func (s *Store) addTriggerTx(tx *sql.Tx, agent, tipe, taskID, detail string) (Trigger, error) {
	seq, err := s.nextSeqTx(tx, "trig_seq")
	if err != nil {
		return Trigger{}, err
	}
	tr := Trigger{
		ID:     fmt.Sprintf("TRG-%04d", seq),
		Agent:  agent,
		Tipe:   tipe,
		TaskID: taskID,
		Detail: detail,
		Dibuat: time.Now(),
	}
	_, err = tx.Exec(`INSERT INTO triggers(id, agent, tipe, task_id, detail, dibuat, sudah_ack)
		VALUES (?, ?, ?, ?, ?, ?, 0)`,
		tr.ID, agent, tipe, taskID, detail, fmtTime(tr.Dibuat))
	return tr, err
}

func addEventTx(tx *sql.Tx, taskID, agent, peristiwa, detail string) error {
	_, err := tx.Exec(`INSERT INTO task_events(waktu, task_id, agent, peristiwa, detail)
		VALUES (?, ?, ?, ?, ?)`,
		time.Now().Format(time.RFC3339), taskID, agent, peristiwa, detail)
	return err
}

// MutationEffect describes side effects emitted during Transition.
type MutationEffect struct {
	Triggers []struct {
		Agent  string
		Tipe   string
		TaskID string
		Detail string
	}
	EventName   string
	EventAgent  string
	EventDetail string
}

// Transition atomically loads a task by ID, checks guard(t), mutates it via mutate(t),
// optionally emits triggers/events returned by mutate, and persists everything in one SQLite transaction.
func (s *Store) Transition(taskID string, guard func(t *Task) bool, mutate func(t *Task) MutationEffect) (Task, bool, error) {
	id := strings.ToUpper(strings.TrimSpace(taskID))
	if id == "" {
		return Task{}, false, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return Task{}, false, err
	}
	defer tx.Rollback()

	t, err := getTaskTx(tx, id)
	if err != nil || t == nil {
		return Task{}, false, err
	}
	if !guard(t) {
		return Task{}, false, nil
	}

	t.Diperbarui = time.Now()
	eff := mutate(t)

	if err := insertOrReplaceTaskTx(tx, t); err != nil {
		return Task{}, false, err
	}
	for _, tr := range eff.Triggers {
		tID := tr.TaskID
		if tID == "" {
			tID = t.ID
		}
		if _, err := s.addTriggerTx(tx, tr.Agent, tr.Tipe, tID, tr.Detail); err != nil {
			return Task{}, false, err
		}
	}
	if eff.EventName != "" {
		evAgent := eff.EventAgent
		if evAgent == "" {
			evAgent = t.Agent
		}
		if err := addEventTx(tx, t.ID, evAgent, eff.EventName, eff.EventDetail); err != nil {
			return Task{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Task{}, false, err
	}
	return *t, true, nil
}

// SaveResult stores draft/output text directly on a task (and optionally transitions to menunggu_review).
func (s *Store) SaveResult(agent, taskID, resultText string, markDone bool, reviewer string) (Task, bool, error) {
	return s.Transition(taskID,
		func(t *Task) bool {
			return t.Agent == agent && t.Status != StatusSelesai && t.Status != StatusDibatalkan
		},
		func(t *Task) MutationEffect {
			t.HasilKerja = strings.TrimSpace(resultText)
			if !markDone {
				return MutationEffect{
					EventName:  "simpan_hasil",
					EventAgent: agent,
				}
			}
			t.Status = StatusMenungguReview
			t.JumlahPengingat = 0
			t.Kendala = ""
			return MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: reviewer, Tipe: TrigReview, TaskID: t.ID},
				},
				EventName:  "selesai_submit_api",
				EventAgent: agent,
			}
		})
}

// DequeueAvailableTasks promotes queued tasks (StatusAntrean) in FIFO order whenever target workers have free capacity.
func (s *Store) DequeueAvailableTasks(workers []string, allAgents []string, reviewer string, maxLoad int) ([]Task, error) {
	wls, err := s.GetWorkloads(allAgents, reviewer, maxLoad)
	if err != nil {
		return nil, err
	}
	activeCount := map[string]int{}
	offlineMap := map[string]bool{}
	for _, w := range wls {
		activeCount[w.Agent] = w.ActiveTasks
		offlineMap[w.Agent] = w.IsOffline
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT `+taskColumns+` FROM tasks WHERE archived = 0 AND status = ? ORDER BY dibuat ASC, id ASC`, StatusAntrean)
	if err != nil {
		return nil, err
	}
	var queued []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		queued = append(queued, t)
	}
	rows.Close()

	var dispatched []Task
	now := time.Now()
	for _, t := range queued {
		chosen := t.Agent
		// If current assigned agent is full or offline, see if another online worker has a free slot (unless proposer was explicitly bound).
		if activeCount[chosen] >= maxLoad || offlineMap[chosen] {
			alt := ""
			bestLoad := maxLoad
			for _, wName := range workers {
				if offlineMap[wName] {
					continue
				}
				if activeCount[wName] < bestLoad {
					bestLoad = activeCount[wName]
					alt = wName
				}
			}
			if alt != "" {
				chosen = alt
			}
		}
		if activeCount[chosen] >= maxLoad {
			continue
		}

		t.Agent = chosen
		t.Status = StatusDitugaskan
		t.Diperbarui = now
		activeCount[chosen]++

		if err := insertOrReplaceTaskTx(tx, t); err != nil {
			return nil, err
		}
		if _, err := s.addTriggerTx(tx, chosen, TrigTugas, t.ID, "dari_antrean"); err != nil {
			return nil, err
		}
		_ = addEventTx(tx, t.ID, chosen, "keluar_antrean", "")
		dispatched = append(dispatched, *t)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return dispatched, nil
}

// CancelAllActive cancels all currently active/queued/pending/blocked tasks and marks pending triggers as acked.
func (s *Store) CancelAllActive(reason string) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT `+taskColumns+` FROM tasks
		WHERE archived = 0 AND status IN (?, ?, ?, ?, ?, ?, ?)`,
		StatusAntrean, StatusMenungguIzin, StatusDitugaskan, StatusMenungguReview, StatusRevisi, StatusTerkendala, StatusEskalasi)
	if err != nil {
		return nil, err
	}
	var active []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		active = append(active, t)
	}
	rows.Close()

	now := time.Now()
	var cancelled []Task
	for _, t := range active {
		t.Status = StatusDibatalkan
		t.Diperbarui = now
		if reason != "" {
			t.Catatan = append(t.Catatan, "Dibatalkan: "+reason)
		}
		if err := insertOrReplaceTaskTx(tx, t); err != nil {
			return nil, err
		}
		_ = addEventTx(tx, t.ID, t.Agent, "dibatalkan", reason)
		cancelled = append(cancelled, *t)
	}
	_, _ = tx.Exec(`UPDATE triggers SET sudah_ack = 1, ack_pada = ? WHERE sudah_ack = 0`, fmtTime(now))

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cancelled, nil
}

// ArchiveCompleted marks finished/cancelled/rejected tasks older than olderThan as archived.
func (s *Store) ArchiveCompleted(olderThan time.Duration) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().Add(-olderThan)
	rows, err := s.db.Query(`SELECT id, diperbarui FROM tasks WHERE archived = 0 AND status IN (?, ?, ?)`,
		StatusSelesai, StatusDibatalkan, StatusDitolak)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id, upd string
		if err := rows.Scan(&id, &upd); err == nil {
			tm := parseTime(upd)
			if olderThan <= 0 || tm.Before(cutoff) {
				ids = append(ids, id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE tasks SET archived = 1 WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// GetTask fetches a single task by ID (case-insensitive).
func (s *Store) GetTask(id string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return getTaskQuery(s.db, strings.ToUpper(strings.TrimSpace(id)))
}

// ListTasks returns tasks filtered by includeArchived, ordered by creation ascending.
func (s *Store) ListTasks(includeArchived bool) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	q := `SELECT ` + taskColumns + ` FROM tasks`
	if !includeArchived {
		q += ` WHERE archived = 0`
	}
	q += ` ORDER BY dibuat ASC, id ASC`

	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// RecordHeartbeat updates the last poll timestamp when an agent's hook fetches trigger.json.
func (s *Store) RecordHeartbeat(agent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`INSERT INTO agent_heartbeats(agent, last_poll) VALUES (?, ?)
		ON CONFLICT(agent) DO UPDATE SET last_poll = excluded.last_poll`,
		agent, fmtTime(time.Now()))
	return err
}

// GetHeartbeats returns the last poll timestamp recorded per agent.
func (s *Store) GetHeartbeats() (map[string]time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT agent, last_poll FROM agent_heartbeats`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]time.Time{}
	for rows.Next() {
		var ag, ts string
		if err := rows.Scan(&ag, &ts); err == nil {
			if tm := parseTime(ts); !tm.IsZero() {
				out[ag] = tm
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// PendingTriggers returns unacknowledged triggers for an agent.
func (s *Store) PendingTriggers(agent string) ([]Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT id, agent, tipe, task_id, detail, dibuat, sudah_ack
		FROM triggers WHERE agent = ? AND sudah_ack = 0 ORDER BY id ASC`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Trigger
	for rows.Next() {
		var tr Trigger
		var dibuat string
		var ack int
		if err := rows.Scan(&tr.ID, &tr.Agent, &tr.Tipe, &tr.TaskID, &tr.Detail, &dibuat, &ack); err != nil {
			return nil, err
		}
		tr.Dibuat = parseTime(dibuat)
		tr.SudahAck = ack != 0
		list = append(list, tr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return list, nil
}

// AckResult describes the outcome of acknowledging a trigger.
type AckResult struct {
	Found       bool
	FirstAck    bool
	Tipe        string
	TaskID      string
	TaskTitle   string
	TaskChannel string
}

// AckTrigger marks a trigger as acknowledged and sets MulaiDikerjakan on the task if it's a work trigger.
func (s *Store) AckTrigger(agent, triggerID string) (bool, error) {
	res, err := s.AckTriggerDetail(agent, triggerID)
	return res.Found, err
}

// AckTriggerDetail marks a trigger as acknowledged and returns task metadata for status announcements.
func (s *Store) AckTriggerDetail(agent, triggerID string) (AckResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return AckResult{}, err
	}
	defer tx.Rollback()

	var tipe, taskID string
	var sudahAck int
	err = tx.QueryRow(`SELECT tipe, task_id, sudah_ack FROM triggers WHERE id = ? AND agent = ?`,
		strings.ToUpper(strings.TrimSpace(triggerID)), agent).Scan(&tipe, &taskID, &sudahAck)
	if err == sql.ErrNoRows {
		return AckResult{}, nil
	}
	if err != nil {
		return AckResult{}, err
	}

	now := time.Now()
	if _, err := tx.Exec(`UPDATE triggers SET sudah_ack = 1, ack_pada = ? WHERE id = ? AND agent = ?`,
		fmtTime(now), strings.ToUpper(strings.TrimSpace(triggerID)), agent); err != nil {
		return AckResult{}, err
	}
	_, _ = tx.Exec(`INSERT INTO agent_heartbeats(agent, last_poll) VALUES (?, ?)
		ON CONFLICT(agent) DO UPDATE SET last_poll = excluded.last_poll`, agent, fmtTime(now))

	res := AckResult{
		Found:    true,
		FirstAck: sudahAck == 0,
		Tipe:     tipe,
		TaskID:   taskID,
	}

	if t, err := getTaskTx(tx, taskID); err == nil && t != nil {
		firstLine := strings.TrimSpace(strings.SplitN(t.Deskripsi, "\n", 2)[0])
		res.TaskTitle = TruncateRunes(firstLine, 60)
		res.TaskChannel = t.ChannelID
		if sudahAck == 0 && (tipe == TrigTugas || tipe == TrigRevisi) && t.MulaiDikerjakan.IsZero() {
			t.MulaiDikerjakan = now
			if err := insertOrReplaceTaskTx(tx, t); err != nil {
				return AckResult{}, err
			}
			_ = addEventTx(tx, t.ID, agent, "mulai", triggerID)
		}
	}

	if err := tx.Commit(); err != nil {
		return AckResult{}, err
	}
	return res, nil
}

// PruneAckedTriggers deletes acknowledged triggers older than retention.
func (s *Store) PruneAckedTriggers(retention time.Duration) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := fmtTime(time.Now().Add(-retention))
	res, err := s.db.Exec(`DELETE FROM triggers WHERE sudah_ack = 1 AND dibuat < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RecordActivity records the latest message from an agent safely (UTF-8 rune-truncated).
func (s *Store) RecordActivity(agent, channelID, content string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	msg := TruncateRunes(strings.TrimSpace(content), 120)
	_, err := s.db.Exec(`INSERT INTO agent_activities(agent, waktu, kanal, pesan)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(agent) DO UPDATE SET waktu = excluded.waktu, kanal = excluded.kanal, pesan = excluded.pesan`,
		agent, fmtTime(time.Now()), channelID, msg)
	return err
}

// GetActivities returns latest recorded activity per agent.
func (s *Store) GetActivities() (map[string]Aktivitas, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT agent, waktu, kanal, pesan FROM agent_activities`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]Aktivitas{}
	for rows.Next() {
		var ak Aktivitas
		var w string
		if err := rows.Scan(&ak.Agent, &w, &ak.Kanal, &ak.Pesan); err != nil {
			return nil, err
		}
		ak.Waktu = parseTime(w)
		out[ak.Agent] = ak
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CountPendingProposalsBy returns how many unapproved proposals an agent currently has waiting.
func (s *Store) CountPendingProposalsBy(proposer string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE archived = 0 AND proposer = ? AND status = ?`,
		proposer, StatusMenungguIzin).Scan(&n)
	return n, err
}

// GetWorkloads returns live workload and heartbeat status for all registered agents.
func (s *Store) GetWorkloads(allAgents []string, reviewer string, maxLoad int) ([]AgentWorkload, error) {
	tasks, err := s.ListTasks(false)
	if err != nil {
		return nil, err
	}
	acts, err := s.GetActivities()
	if err != nil {
		return nil, err
	}
	hbs, err := s.GetHeartbeats()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	anyAgentOnline := false
	for _, name := range allAgents {
		if ts, ok := hbs[name]; ok && now.Sub(ts) <= s.heartbeatTimeout {
			anyAgentOnline = true
			break
		}
	}

	byAgent := map[string]*AgentWorkload{}
	for _, name := range allAgents {
		w := &AgentWorkload{
			Agent:        name,
			IsReviewer:   name == reviewer,
			MaxLoad:      maxLoad,
			OnlineStatus: "standby",
		}
		if ak, ok := acts[name]; ok {
			akCopy := ak
			w.LastActivity = &akCopy
		}
		if ts, ok := hbs[name]; ok {
			tsCopy := ts
			w.LastHeartbeat = &tsCopy
			if now.Sub(ts) <= s.heartbeatTimeout {
				w.OnlineStatus = "online"
			} else {
				w.OnlineStatus = "offline"
				w.IsOffline = true
			}
		} else if anyAgentOnline {
			// At least one agent hook is actively polling while this agent hasn't polled -> treat as offline.
			w.OnlineStatus = "offline"
			w.IsOffline = true
		}
		byAgent[name] = w
	}

	var reviewQueue int
	var approvalQueue int
	for _, t := range tasks {
		if t.Status == StatusMenungguReview {
			reviewQueue++
		}
		if t.Status == StatusMenungguIzin {
			approvalQueue++
			if prop, ok := byAgent[t.Proposer]; ok {
				prop.PendingProposals++
			}
		}
		w, ok := byAgent[t.Agent]
		if !ok {
			continue
		}
		switch t.Status {
		case StatusDitugaskan, StatusRevisi:
			w.ActiveTasks++
			w.ActiveTaskIDs = append(w.ActiveTaskIDs, t.ID)
		case StatusAntrean:
			w.QueuedTasks++
		case StatusMenungguReview:
			w.WaitingReview++
		case StatusTerkendala:
			w.BlockedTasks++
		case StatusSelesai:
			w.CompletedTasks++
		}
	}

	if rev, ok := byAgent[reviewer]; ok {
		rev.WaitingReview = reviewQueue
		rev.PendingProposals = approvalQueue
	}

	sortedNames := make([]string, len(allAgents))
	copy(sortedNames, allAgents)
	sort.Strings(sortedNames)

	out := make([]AgentWorkload, 0, len(sortedNames))
	for _, name := range sortedNames {
		w := byAgent[name]
		load := w.ActiveTasks
		if w.IsReviewer {
			load = w.ActiveTasks + w.WaitingReview + w.PendingProposals
		}
		switch {
		case w.IsOffline:
			w.StatusLabel = "offline"
			w.Indicator = "⚫"
		case load == 0:
			w.StatusLabel = "kosong"
			w.Indicator = "🟢"
		case load < maxLoad:
			w.StatusLabel = "aktif"
			w.Indicator = "🟡"
		default:
			w.StatusLabel = "penuh"
			w.Indicator = "🔴"
		}
		out = append(out, *w)
	}
	return out, nil
}

// PickLeastBusyWorker selects the online worker agent with the lowest active workload.
func (s *Store) PickLeastBusyWorker(workers []string, allAgents []string, reviewer string, maxLoad int) (string, AgentWorkload, error) {
	wls, err := s.GetWorkloads(allAgents, reviewer, maxLoad)
	if err != nil {
		return "", AgentWorkload{}, err
	}
	wlMap := map[string]AgentWorkload{}
	for _, w := range wls {
		wlMap[w.Agent] = w
	}

	candidates := workers
	if len(candidates) == 0 {
		candidates = allAgents
	}

	// Prefer non-offline workers whenever at least one candidate is online/standby.
	var available []string
	for _, name := range candidates {
		if !wlMap[name].IsOffline {
			available = append(available, name)
		}
	}
	if len(available) > 0 {
		candidates = available
	}

	best := candidates[0]
	bestW := wlMap[best]
	for _, name := range candidates[1:] {
		w := wlMap[name]
		if w.ActiveTasks < bestW.ActiveTasks ||
			(w.ActiveTasks == bestW.ActiveTasks && (w.WaitingReview+w.BlockedTasks) < (bestW.WaitingReview+bestW.BlockedTasks)) {
			best = name
			bestW = w
		}
	}
	return best, bestW, nil
}

// ---------- Recurring Daily Schedules (!jadwal) ----------

func (s *Store) AddSchedule(jamMenit, targetAgent, deskripsi, channelID string) (Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.Exec(`INSERT INTO schedules(jam_menit, target_agent, deskripsi, channel_id, aktif)
		VALUES (?, ?, ?, ?, 1)`, jamMenit, targetAgent, deskripsi, channelID)
	if err != nil {
		return Schedule{}, err
	}
	id, _ := res.LastInsertId()
	return Schedule{
		ID:          int(id),
		JamMenit:    jamMenit,
		TargetAgent: targetAgent,
		Deskripsi:   deskripsi,
		ChannelID:   channelID,
		Aktif:       true,
	}, nil
}

func (s *Store) ListSchedules() ([]Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT id, jam_menit, target_agent, deskripsi, channel_id, aktif, terakhir_jalan
		FROM schedules WHERE aktif = 1 ORDER BY jam_menit ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Schedule
	for rows.Next() {
		var sc Schedule
		var aktif int
		if err := rows.Scan(&sc.ID, &sc.JamMenit, &sc.TargetAgent, &sc.Deskripsi, &sc.ChannelID, &aktif, &sc.TerakhirJalan); err != nil {
			return nil, err
		}
		sc.Aktif = aktif != 0
		out = append(out, sc)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) DeleteSchedule(id int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	res, err := s.db.Exec(`DELETE FROM schedules WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PopDueSchedules returns active schedules matching now's HH:MM that haven't fired today yet, marking them fired for today.
func (s *Store) PopDueSchedules(now time.Time) ([]Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	hhmm := now.Format("15:04")
	today := now.Format("2006-01-02")

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT id, jam_menit, target_agent, deskripsi, channel_id, aktif, terakhir_jalan
		FROM schedules WHERE aktif = 1 AND jam_menit = ? AND terakhir_jalan != ?`, hhmm, today)
	if err != nil {
		return nil, err
	}
	var due []Schedule
	for rows.Next() {
		var sc Schedule
		var aktif int
		if err := rows.Scan(&sc.ID, &sc.JamMenit, &sc.TargetAgent, &sc.Deskripsi, &sc.ChannelID, &aktif, &sc.TerakhirJalan); err != nil {
			rows.Close()
			return nil, err
		}
		sc.Aktif = aktif != 0
		sc.TerakhirJalan = today
		due = append(due, sc)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, sc := range due {
		if _, err := tx.Exec(`UPDATE schedules SET terakhir_jalan = ? WHERE id = ?`, today, sc.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return due, nil
}

// ---------- Reminders ----------

type ReminderAction struct {
	Task           Task
	TargetAgent    string
	TriggerType    string
	AutoTerkendala bool
}

func (s *Store) ProcessReminders(remindEvery time.Duration, maxReminders int, reviewer string) ([]ReminderAction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT `+taskColumns+` FROM tasks
		WHERE archived = 0 AND status IN (?, ?, ?, ?)`,
		StatusDitugaskan, StatusRevisi, StatusMenungguReview, StatusMenungguIzin)
	if err != nil {
		return nil, err
	}
	var candidates []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	now := time.Now()
	var actions []ReminderAction
	for _, t := range candidates {
		if now.Sub(t.Diperbarui) < remindEvery {
			continue
		}
		if !t.TerakhirDiingatkan.IsZero() && now.Sub(t.TerakhirDiingatkan) < remindEvery {
			continue
		}

		target := t.Agent
		trigType := TrigTugas
		switch t.Status {
		case StatusRevisi:
			trigType = TrigRevisi
		case StatusMenungguReview:
			target = reviewer
			trigType = TrigReview
		case StatusMenungguIzin:
			target = reviewer
			trigType = TrigIzinTugas
		}

		if t.JumlahPengingat >= maxReminders {
			t.Status = StatusTerkendala
			t.Diperbarui = now
			t.TerakhirDiingatkan = now
			if t.Kendala == "" {
				t.Kendala = fmt.Sprintf("Tidak merespons setelah %dx pengingat otomatis", maxReminders)
			}
			if err := insertOrReplaceTaskTx(tx, t); err != nil {
				return nil, err
			}
			_ = addEventTx(tx, t.ID, target, "auto_terkendala", t.Kendala)
			actions = append(actions, ReminderAction{
				Task:           *t,
				TargetAgent:    target,
				AutoTerkendala: true,
			})
			continue
		}

		t.JumlahPengingat++
		t.TerakhirDiingatkan = now
		if err := insertOrReplaceTaskTx(tx, t); err != nil {
			return nil, err
		}
		if _, err := s.addTriggerTx(tx, target, trigType, t.ID, "pengingat"); err != nil {
			return nil, err
		}
		_ = addEventTx(tx, t.ID, target, "diingatkan", fmt.Sprintf("ke-%d", t.JumlahPengingat))
		actions = append(actions, ReminderAction{
			Task:        *t,
			TargetAgent: target,
			TriggerType: trigType,
		})
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return actions, nil
}

// RecordMilestone appends a milestone event to task_events and refreshes the task's updated timestamp.
func (s *Store) RecordMilestone(agent, taskID, note string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	t, err := getTaskTx(tx, taskID)
	if err != nil {
		return false, err
	}
	if t == nil {
		return false, nil
	}
	if t.Status == StatusDitugaskan || t.Status == StatusRevisi {
		t.Diperbarui = time.Now()
		if err := insertOrReplaceTaskTx(tx, t); err != nil {
			return false, err
		}
	}
	if err := addEventTx(tx, t.ID, agent, "milestone", strings.TrimSpace(note)); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// ProcessAckWarnings finds active work tasks that have not been acked within ackWarnAfter
// and records an "ack_warned" event so each un-acked task is warned at most once.
func (s *Store) ProcessAckWarnings(ackWarnAfter time.Duration) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.Query(`SELECT `+taskColumns+` FROM tasks
		WHERE archived = 0 AND status IN (?, ?) AND mulai_dikerjakan = ''`,
		StatusDitugaskan, StatusRevisi)
	if err != nil {
		return nil, err
	}
	var candidates []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	now := time.Now()
	var warned []Task
	for _, t := range candidates {
		ref := t.Diperbarui
		if ref.IsZero() {
			ref = t.Dibuat
		}
		if now.Sub(ref) < ackWarnAfter {
			continue
		}
		var count int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM task_events WHERE task_id = ? AND peristiwa = 'ack_warned'`, t.ID).Scan(&count); err != nil {
			return nil, err
		}
		if count > 0 {
			continue
		}
		if err := addEventTx(tx, t.ID, t.Agent, "ack_warned", ""); err != nil {
			return nil, err
		}
		warned = append(warned, *t)
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return warned, nil
}

// ActiveTaskStatus holds live status details for an in-progress task.
type ActiveTaskStatus struct {
	Task            Task
	LastHeartbeat   time.Time
	LatestMilestone string
}

// ActiveStatusSnapshot returns all currently active work tasks along with agent heartbeats and latest milestone.
func (s *Store) ActiveStatusSnapshot() ([]ActiveTaskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.Query(`SELECT `+taskColumns+` FROM tasks
		WHERE archived = 0 AND status IN (?, ?) ORDER BY id ASC`,
		StatusDitugaskan, StatusRevisi)
	if err != nil {
		return nil, err
	}
	var tasks []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(tasks) == 0 {
		return nil, nil
	}

	hbMap := map[string]time.Time{}
	hbRows, err := s.db.Query(`SELECT agent, last_poll FROM agent_heartbeats`)
	if err == nil {
		for hbRows.Next() {
			var ag, raw string
			if err := hbRows.Scan(&ag, &raw); err == nil {
				if ts := parseTime(raw); !ts.IsZero() {
					hbMap[ag] = ts
				}
			}
		}
		_ = hbRows.Err()
		hbRows.Close()
	}

	out := make([]ActiveTaskStatus, 0, len(tasks))
	for _, t := range tasks {
		var milestone string
		_ = s.db.QueryRow(`SELECT detail FROM task_events WHERE task_id = ? AND peristiwa = 'milestone' ORDER BY id DESC LIMIT 1`, t.ID).Scan(&milestone)
		out = append(out, ActiveTaskStatus{
			Task:            *t,
			LastHeartbeat:   hbMap[t.Agent],
			LatestMilestone: milestone,
		})
	}
	return out, nil
}

// ---------- SQL helpers ----------

const taskColumns = `id, agent, proposer, parent_id, depth, deskripsi, hasil_kerja, status,
	putaran_revisi, jumlah_pengingat, archived, channel_id, source_msg_url, result_msg_url,
	kendala, catatan_json, dibuat, diperbarui, mulai_dikerjakan, selesai_pada, terakhir_diingatkan`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTask(sc rowScanner) (*Task, error) {
	var t Task
	var archivedInt int
	var catatanRaw, dibuat, diperbarui, mulai, selesai, diingatkan string
	err := sc.Scan(
		&t.ID, &t.Agent, &t.Proposer, &t.ParentID, &t.Depth, &t.Deskripsi, &t.HasilKerja, &t.Status,
		&t.Putaran, &t.JumlahPengingat, &archivedInt, &t.ChannelID, &t.SourceMessageURL, &t.ResultMessageURL,
		&t.Kendala, &catatanRaw, &dibuat, &diperbarui, &mulai, &selesai, &diingatkan,
	)
	if err != nil {
		return nil, err
	}
	t.Archived = archivedInt != 0
	if catatanRaw != "" {
		_ = json.Unmarshal([]byte(catatanRaw), &t.Catatan)
	}
	t.Dibuat = parseTime(dibuat)
	t.Diperbarui = parseTime(diperbarui)
	t.MulaiDikerjakan = parseTime(mulai)
	t.SelesaiPada = parseTime(selesai)
	t.TerakhirDiingatkan = parseTime(diingatkan)
	return &t, nil
}

func getTaskTx(tx *sql.Tx, id string) (*Task, error) {
	row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func getTaskQuery(db *sql.DB, id string) (*Task, error) {
	row := db.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}

func insertOrReplaceTaskTx(tx *sql.Tx, t *Task) error {
	catJSON := "[]"
	if len(t.Catatan) > 0 {
		if b, err := json.Marshal(t.Catatan); err == nil {
			catJSON = string(b)
		}
	}
	archInt := 0
	if t.Archived {
		archInt = 1
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO tasks(
		id, agent, proposer, parent_id, depth, deskripsi, hasil_kerja, status,
		putaran_revisi, jumlah_pengingat, archived, channel_id, source_msg_url, result_msg_url,
		kendala, catatan_json, dibuat, diperbarui, mulai_dikerjakan, selesai_pada, terakhir_diingatkan
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.Agent, t.Proposer, t.ParentID, t.Depth, t.Deskripsi, t.HasilKerja, t.Status,
		t.Putaran, t.JumlahPengingat, archInt, t.ChannelID, t.SourceMessageURL, t.ResultMessageURL,
		t.Kendala, catJSON, fmtTime(t.Dibuat), fmtTime(t.Diperbarui),
		fmtTime(t.MulaiDikerjakan), fmtTime(t.SelesaiPada), fmtTime(t.TerakhirDiingatkan),
	)
	return err
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

// TruncateRunes safely truncates a UTF-8 string by rune count without splitting multi-byte characters/emojis.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "…"
}
