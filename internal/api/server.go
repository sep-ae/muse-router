package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"muse-router/internal/config"
	"muse-router/internal/discord"
	"muse-router/internal/store"
)

// OutboxItem records a message emitted during dry-run / simulation.
type OutboxItem struct {
	ChannelID string `json:"channel_id"`
	Content   string `json:"content"`
}

// DryRunMessenger captures outbound messages in memory when running locally with --dry-run.
type DryRunMessenger struct {
	mu          sync.Mutex
	BotID       string
	Outbox      []OutboxItem
	Suppressed  []string
}

func (d *DryRunMessenger) Send(channelID, content string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	clean := discord.ClampRaw(discord.SanitizeExternalLinks(content), discord.MaxDiscordChars)
	d.Outbox = append(d.Outbox, OutboxItem{ChannelID: channelID, Content: clean})
}

func (d *DryRunMessenger) SuppressEmbeds(channelID, messageID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Suppressed = append(d.Suppressed, channelID+":"+messageID)
}

func (d *DryRunMessenger) BotUserID() string {
	if d.BotID == "" {
		return "0000000000"
	}
	return d.BotID
}

// Drain returns and clears captured messages since last drain.
func (d *DryRunMessenger) Drain() []OutboxItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	items := make([]OutboxItem, len(d.Outbox))
	copy(items, d.Outbox)
	d.Outbox = nil
	return items
}

// Server exposes the HTTP trigger, task, workload, publish, and simulation endpoints.
type Server struct {
	cfg   config.Config
	st    *store.Store
	coord *discord.Coordinator
	msg   discord.Messenger
	dry   *DryRunMessenger
}

// NewServer constructs the HTTP API server.
func NewServer(cfg config.Config, st *store.Store, coord *discord.Coordinator, msg discord.Messenger, dry *DryRunMessenger) *Server {
	return &Server{
		cfg:   cfg,
		st:    st,
		coord: coord,
		msg:   msg,
		dry:   dry,
	}
}

// NewHTTPServer builds a configured *http.Server with safe timeouts.
func (s *Server) NewHTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.cfg.HTTPAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Handler returns the HTTP mux for all routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /agents/workload", s.authAny(s.handleWorkload))
	mux.HandleFunc("GET /agents/{nama}/trigger.json", s.handleTrigger)
	mux.HandleFunc("GET /agents/{nama}/task/{id}", s.authAgent(s.handleTaskDetail))
	mux.HandleFunc("POST /agents/{nama}/ack", s.authAgent(s.handleAck))
	mux.HandleFunc("POST /agents/{nama}/submit", s.authAgent(s.handleSubmit))
	mux.HandleFunc("POST /agents/{nama}/publish", s.authAgent(s.handlePublish))
	mux.HandleFunc("POST /simulate", s.authMaster(s.handleSimulate))
	return mux
}

func (s *Server) authAgent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawName := strings.ToLower(strings.TrimSpace(r.PathValue("nama")))
		agent, ok := s.cfg.ResolveAgent(rawName)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "agent tidak dikenal")
			return
		}
		if !s.cfg.ValidateAgentBearer(agent, r.Header.Get("Authorization")) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		r.SetPathValue("nama", agent)
		next(w, r)
	}
}

func (s *Server) authAny(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.ValidateAnyBearer(r.Header.Get("Authorization")) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (s *Server) authMaster(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.ValidateAgentBearer("__master__", r.Header.Get("Authorization")) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"version": "5.0.0",
		"server":  s.cfg.ServerName,
		"dry_run": s.cfg.DryRun,
	})
}

func (s *Server) handleWorkload(w http.ResponseWriter, r *http.Request) {
	wls, err := s.st.GetWorkloads(s.cfg.SortedAgents(), s.cfg.Reviewer, s.cfg.MaxLoadPerAgent)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gagal baca workload")
		return
	}
	idle, _, _ := s.st.PickLeastBusyWorker(s.cfg.WorkerAgents(), s.cfg.SortedAgents(), s.cfg.Reviewer, s.cfg.MaxLoadPerAgent)
	writeJSON(w, http.StatusOK, map[string]any{
		"server":                  s.cfg.ServerName,
		"recommended_idle_worker": idle,
		"workloads":               wls,
	})
}

// handleTrigger is public and intentionally minimal: only id, tipe, task_id, dibuat.
// Polling trigger.json also updates the agent's hook heartbeat so offline agents are detected automatically.
func (s *Server) handleTrigger(w http.ResponseWriter, r *http.Request) {
	rawName := strings.ToLower(strings.TrimSpace(r.PathValue("nama")))
	agent, ok := s.cfg.ResolveAgent(rawName)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "agent tidak dikenal")
		return
	}
	_ = s.st.RecordHeartbeat(agent)
	trigs, err := s.st.PendingTriggers(agent)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gagal baca trigger")
		return
	}
	pending := make([]map[string]any, 0, len(trigs))
	for _, tr := range trigs {
		pending = append(pending, map[string]any{
			"id":      tr.ID,
			"tipe":    tr.Tipe,
			"task_id": tr.TaskID,
			"dibuat":  tr.Dibuat.Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":   agent,
		"pending": pending,
	})
}

func (s *Server) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("nama")
	id := strings.ToUpper(strings.TrimSpace(r.PathValue("id")))
	t, err := s.st.GetTask(id)
	if err != nil || t == nil {
		writeJSONError(w, http.StatusNotFound, "tugas tidak ditemukan")
		return
	}

	// Only task owner, proposing agent, or reviewer can read task details.
	if agent != t.Agent && agent != t.Proposer && agent != s.cfg.Reviewer {
		writeJSONError(w, http.StatusForbidden, "tugas ini bukan milikmu")
		return
	}

	resp := map[string]any{
		"task":                 t,
		"verified_by_satpam":   true,
		"verified_owner_task":  t.Proposer == "owner" || t.Proposer == s.cfg.Reviewer,
		"authorized_by":        t.Proposer,
		"review_output_rules":  "Ringkas, to-the-point tanpa basa-basi teknis. Semua link eksternal WAJIB memakai format list - [Sumber](<https://...>) dan Discord flags:4 (SUPPRESS_EMBEDS).",
	}

	// Attach live workload context automatically for reviewer/mandor so Freiren can balance delegations!
	if agent == s.cfg.Reviewer {
		if wls, err := s.st.GetWorkloads(s.cfg.SortedAgents(), s.cfg.Reviewer, s.cfg.MaxLoadPerAgent); err == nil {
			idle, _, _ := s.st.PickLeastBusyWorker(s.cfg.WorkerAgents(), s.cfg.SortedAgents(), s.cfg.Reviewer, s.cfg.MaxLoadPerAgent)
			resp["workloads"] = wls
			resp["recommended_idle_worker"] = idle
			resp["mandor_hint"] = "Kamu adalah mandor & reviewer. Cek workloads di atas: seimbangkan beban kerja antar pekerja. Bila pekerja yang disebut owner lebih sibuk dari temannya, alihkan/sarankan ke pekerja yang paling luang. Delegasikan di #room-agent dengan [parent:<ID>] @pekerja <tugas>."
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAck(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("nama")
	var body struct {
		TriggerID string `json:"trigger_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.TriggerID) == "" {
		writeJSONError(w, http.StatusBadRequest, "body tidak valid (butuh trigger_id)")
		return
	}
	res, err := s.st.AckTriggerDetail(agent, body.TriggerID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gagal ack trigger")
		return
	}
	if res.Found && res.FirstAck && (res.Tipe == store.TrigTugas || res.Tipe == store.TrigRevisi) && s.msg != nil {
		ch := s.cfg.RoomChan
		if ch == "" {
			ch = res.TaskChannel
		}
		if ch == "" {
			ch = s.cfg.ReviewChan
		}
		if ch != "" {
			if res.TaskTitle != "" {
				s.msg.Send(ch, "▶️ "+agent+" mulai mengerjakan `"+res.TaskID+"` ("+res.TaskTitle+")")
			} else {
				s.msg.Send(ch, "▶️ "+agent+" mulai mengerjakan `"+res.TaskID+"`")
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "acknowledged": res.Found})
}

// handleSubmit stores full draft/result text directly into SQLite (and optionally marks the task ready for review).
func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("nama")
	var body struct {
		TaskID   string `json:"task_id"`
		Result   string `json:"result"`
		MarkDone bool   `json:"mark_done"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.TaskID) == "" || strings.TrimSpace(body.Result) == "" {
		writeJSONError(w, http.StatusBadRequest, "body tidak valid (butuh task_id dan result)")
		return
	}
	t, ok, err := s.st.SaveResult(agent, body.TaskID, body.Result, body.MarkDone, s.cfg.Reviewer)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "gagal simpan hasil")
		return
	}
	if !ok {
		writeJSONError(w, http.StatusForbidden, "tugas tidak ditemukan atau bukan milikmu")
		return
	}
	if body.MarkDone && s.coord != nil {
		s.coord.DispatchQueue()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})
}

// handlePublish lets Reviewer (or workers) publish clean, zero-embed formatted messages via Satpam.
func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("nama")
	var body struct {
		TaskID  string   `json:"task_id"`
		Title   string   `json:"title"`
		Body    string   `json:"body"`
		Sources []string `json:"sources"`
		Channel string   `json:"channel"` // "review" or "room"
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Body) == "" {
		writeJSONError(w, http.StatusBadRequest, "body tidak valid")
		return
	}

	// Only Reviewer is allowed to publish final deliverables directly to #review.
	targetChan := s.cfg.RoomChan
	if strings.EqualFold(body.Channel, "review") {
		if agent != s.cfg.Reviewer {
			writeJSONError(w, http.StatusForbidden, "hanya reviewer yang boleh mempublikasikan hasil akhir ke #review")
			return
		}
		if s.cfg.ReviewChan != "" {
			targetChan = s.cfg.ReviewChan
		}
	}
	if targetChan == "" {
		targetChan = "dry-run-channel"
	}

	formatted := discord.FormatCleanDeliverable(strings.ToUpper(strings.TrimSpace(body.TaskID)), body.Title, body.Body, body.Sources)
	s.msg.Send(targetChan, formatted)

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"channel":   targetChan,
		"formatted": formatted,
	})
}

// handleSimulate allows local testing of owner/agent chat flows (especially with --dry-run).
func (s *Server) handleSimulate(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.DryRun {
		writeJSONError(w, http.StatusForbidden, "endpoint /simulate hanya aktif pada mode --dry-run")
		return
	}
	var body struct {
		Sender    string `json:"sender"` // "owner" or registered agent name
		ChannelID string `json:"channel_id"`
		Content   string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
		writeJSONError(w, http.StatusBadRequest, "body tidak valid (butuh content)")
		return
	}

	authorID := s.cfg.OwnerID
	if authorID == "" {
		authorID = "999999999"
	}
	isBot := false
	sender := strings.ToLower(strings.TrimSpace(body.Sender))
	if sender != "" && sender != "owner" {
		if resolved, ok := s.cfg.ResolveAgent(sender); ok {
			authorID = s.cfg.AgentIDs[resolved]
			isBot = true
		}
	}
	ch := body.ChannelID
	if ch == "" {
		ch = "sim-channel"
	}

	if s.dry != nil {
		_ = s.dry.Drain()
	}
	s.coord.HandleIncoming(r.Context(), discord.IncomingMessage{
		ID:          "sim-msg-1",
		GuildID:     "sim-guild",
		ChannelID:   ch,
		AuthorID:    authorID,
		AuthorIsBot: isBot,
		Content:     body.Content,
	})

	var replies []OutboxItem
	if s.dry != nil {
		replies = s.dry.Drain()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"replies": replies,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
