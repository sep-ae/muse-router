package discord

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"

	"muse-router/internal/config"
	"muse-router/internal/router"
	"muse-router/internal/store"
)

// IncomingMessage abstracts a Discord message event so both live Discord sessions
// and local dry-run / interactive --chat / unit tests execute the exact same coordinator logic.
type IncomingMessage struct {
	ID             string
	GuildID        string
	ChannelID      string
	AuthorID       string
	AuthorIsBot    bool
	Content        string
	HasEmbeds      bool
	ReplyContent   string
	AttachmentURLs []string
}

// Messenger abstracts outbound Discord actions.
type Messenger interface {
	Send(channelID, content string)
	SuppressEmbeds(channelID, messageID string)
	BotUserID() string
}

// SessionMessenger implements Messenger over a live *discordgo.Session.
type SessionMessenger struct {
	Session *discordgo.Session
}

func (m *SessionMessenger) Send(channelID, content string) {
	if m == nil || m.Session == nil || channelID == "" {
		return
	}
	clean := ClampRaw(SanitizeExternalLinks(content), MaxDiscordChars)
	_, err := m.Session.ChannelMessageSendComplex(channelID, &discordgo.MessageSend{
		Content: clean,
		Flags:   discordgo.MessageFlagsSuppressEmbeds,
	})
	if err != nil {
		log.Printf("gagal kirim pesan ke kanal %s: %v", channelID, err)
	}
}

func (m *SessionMessenger) SuppressEmbeds(channelID, messageID string) {
	if m == nil || m.Session == nil || channelID == "" || messageID == "" {
		return
	}
	flags := discordgo.MessageFlagsSuppressEmbeds
	_, _ = m.Session.ChannelMessageEditComplex(&discordgo.MessageEdit{
		ID:      messageID,
		Channel: channelID,
		Flags:   flags,
	})
}

func (m *SessionMessenger) BotUserID() string {
	if m == nil || m.Session == nil || m.Session.State == nil || m.Session.State.User == nil {
		return ""
	}
	return m.Session.State.User.ID
}

// Coordinator orchestrates Discord commands, agent protocol messages, workload checks, queues, schedules, and reminders.
type Coordinator struct {
	cfg     config.Config
	st      *store.Store
	rt      *router.Router
	msg     Messenger
	draftMu sync.Mutex
	drafts  map[string]string // latest non-protocol draft message posted by each agent
}

// NewCoordinator constructs a new Coordinator.
func NewCoordinator(cfg config.Config, st *store.Store, rt *router.Router, msg Messenger) *Coordinator {
	return &Coordinator{
		cfg:    cfg,
		st:     st,
		rt:     rt,
		msg:    msg,
		drafts: map[string]string{},
	}
}

var (
	reTaskID         = regexp.MustCompile(`(?i)\b(T-\d+|\d{8}-\d{4})\b`)
	reParentTag      = regexp.MustCompile(`(?i)\[?parent:(T-\d+|\d{8}-\d{4})\]?`)
	reNaturalKendala = regexp.MustCompile(`(?i)^(kendala\s+(T-\d+|\d{8}-\d{4})|(T-\d+|\d{8}-\d{4})\s*[-—:]\s*kendala\b|catatan\s+(T-\d+|\d{8}-\d{4})\s*:.*kendala)`)
	reJamMenit       = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)
)

// OnDiscordMessage adapts a live discordgo.MessageCreate event to HandleIncoming.
func (c *Coordinator) OnDiscordMessage(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m == nil || m.Author == nil {
		return
	}
	replyText := ""
	if m.ReferencedMessage != nil {
		replyText = strings.TrimSpace(m.ReferencedMessage.Content)
	}
	var attURLs []string
	for _, att := range m.Attachments {
		if att != nil && att.URL != "" {
			attURLs = append(attURLs, att.URL)
		}
	}
	c.HandleIncoming(context.Background(), IncomingMessage{
		ID:             m.ID,
		GuildID:        m.GuildID,
		ChannelID:      m.ChannelID,
		AuthorID:       m.Author.ID,
		AuthorIsBot:    m.Author.Bot,
		Content:        m.Content,
		HasEmbeds:      len(m.Embeds) > 0,
		ReplyContent:   replyText,
		AttachmentURLs: attURLs,
	})
}

// HandleIncoming processes one message according to anti-loop and routing rules.
func (c *Coordinator) HandleIncoming(ctx context.Context, m IncomingMessage) {
	if botID := c.msg.BotUserID(); botID != "" && m.AuthorID == botID {
		return
	}

	text := strings.TrimSpace(m.Content)
	// Auto-suppress link preview embeds in #review (and #room-agent) whenever external links appear.
	if (m.ChannelID == c.cfg.ReviewChan || m.ChannelID == c.cfg.RoomChan) &&
		(m.HasEmbeds || strings.Contains(text, "http://") || strings.Contains(text, "https://")) {
		c.msg.SuppressEmbeds(m.ChannelID, m.ID)
	}

	if text == "" && len(m.AttachmentURLs) == 0 {
		return
	}
	lower := strings.ToLower(text)
	agentSender, fromAgent := c.cfg.IDToName[m.AuthorID]

	if fromAgent {
		_ = c.st.RecordActivity(agentSender, m.ChannelID, text)
		c.handleAgentMessage(m, agentSender, text, lower)
		return
	}

	if m.AuthorIsBot {
		return
	}

	c.handleHumanMessage(ctx, m, text, lower)
}

// ---------- Agent Protocol Handling ----------

func (c *Coordinator) handleAgentMessage(m IncomingMessage, agent, text, lower string) {
	isReviewer := agent == c.cfg.Reviewer

	switch {
	case strings.HasPrefix(lower, "selesai "):
		c.cmdSelesai(m, agent, text)

	case strings.HasPrefix(lower, "kendala ") || reNaturalKendala.MatchString(text):
		c.cmdKendala(m, agent, text)

	case strings.HasPrefix(lower, "milestone "):
		c.cmdMilestone(m, agent, text)

	case strings.HasPrefix(lower, "usul "):
		c.cmdUsul(m, agent, text)

	case isReviewer && (strings.HasPrefix(lower, "acc ") || strings.HasPrefix(lower, "setuju ")):
		c.cmdAccUsul(m, text)

	case isReviewer && strings.HasPrefix(lower, "tolak "):
		c.cmdTolakUsul(m, text)

	case isReviewer && strings.HasPrefix(lower, "lolos "):
		c.cmdLolos(m, text)

	case isReviewer && strings.HasPrefix(lower, "revisi "):
		c.cmdRevisi(m, text)

	case isReviewer && strings.HasPrefix(lower, "!alih "):
		c.cmdAlih(m, text)

	case isReviewer && (strings.HasPrefix(text, "<@") || strings.HasPrefix(lower, "[parent:") || strings.HasPrefix(lower, "parent:") || c.startsWithWorkerName(text)):
		// Delegasi langsung oleh mandor/reviewer (Freiren) ke budi/claude.
		c.cmdReviewerDelegation(m, text)

	default:
		// Capture latest non-protocol draft posted by the agent so when they send "SELESAI <id>",
		// Satpam automatically attaches HasilKerja into SQLite for Reviewer / Proposer via /task/{id}!
		if text != "" {
			c.draftMu.Lock()
			c.drafts[agent] = text
			c.draftMu.Unlock()
		}
	}
}

// ---------- Human Command & Smart Routing Handling ----------

func (c *Coordinator) handleHumanMessage(ctx context.Context, m IncomingMessage, text, lower string) {
	switch {
	case lower == "!help" || lower == "!bantuan":
		c.cmdHelp(m.ChannelID)
		return

	case lower == "!summary" || lower == "!ringkas" || lower == "!kerjaan":
		c.cmdSummary(m.ChannelID)
		return

	case strings.HasPrefix(lower, "!detail "):
		c.cmdDetail(m.ChannelID, text)
		return

	case lower == "!ping":
		llmMode := "fallback rule-based"
		if c.cfg.GeminiAPIKey != "" {
			llmMode = "Gemini (" + c.cfg.GeminiModel + ")"
		}
		c.msg.Send(m.ChannelID, fmt.Sprintf("Pong. **Muse Router (%s)** berjaga — SQLite WAL + %s. 🫡", c.cfg.ServerName, llmMode))
		return

	case lower == "!status":
		c.cmdStatus(m.ChannelID)
		return

	case lower == "!workload" || lower == "!beban":
		c.cmdWorkload(m.ChannelID)
		return

	case strings.HasPrefix(lower, "!rekap"):
		c.cmdRekap(m.ChannelID, text)
		return

	case strings.HasPrefix(lower, "!evaluasi"):
		c.cmdEvaluasi(m.ChannelID, text)
		return
	}

	isOwner := c.cfg.OwnerID == "" || m.AuthorID == c.cfg.OwnerID
	if !isOwner {
		if strings.HasPrefix(lower, "!") {
			c.msg.Send(m.ChannelID, fmt.Sprintf("Maaf, perintah manajemen hanya untuk owner %s. 🫡", c.cfg.ServerName))
		}
		return
	}

	switch {
	case lower == "!stop" || lower == "!stop-semua" || lower == "!batal semua" || strings.HasPrefix(lower, "!batal semua "):
		reason := "dihentikan oleh owner"
		if strings.HasPrefix(lower, "!batal semua ") {
			if r := strings.TrimSpace(text[len("!batal semua "):]); r != "" {
				reason = r
			}
		}
		c.execStopAll(m.ChannelID, reason)
		return

	case strings.HasPrefix(lower, "!batal "):
		c.cmdBatal(m.ChannelID, text)
		return

	case strings.HasPrefix(lower, "!selesaikan ") || strings.HasPrefix(lower, "!putus "):
		c.cmdSelesaikan(m.ChannelID, text)
		return

	case strings.HasPrefix(lower, "!alih "):
		c.cmdAlih(m, text)
		return

	case lower == "!arsip" || strings.HasPrefix(lower, "!arsip "):
		c.cmdArsip(m.ChannelID, text)
		return

	case lower == "!jadwal" || strings.HasPrefix(lower, "!jadwal "):
		c.cmdJadwal(m.ChannelID, text)
		return
	}

	if strings.HasPrefix(lower, "!") && !strings.HasPrefix(lower, "!tugas") {
		c.msg.Send(m.ChannelID, "Perintah tidak dikenal. Ketik `!help` untuk melihat daftar perintah.")
		return
	}

	workloads, _ := c.st.GetWorkloads(c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	explicit := strings.HasPrefix(lower, "!tugas")
	dec := c.rt.RouteOwnerMessage(ctx, text, c.msg.BotUserID(), workloads, explicit)

	switch dec.Intent {
	case router.IntentStopAll:
		c.execStopAll(m.ChannelID, "perintah natural owner")

	case router.IntentStatus:
		// "cek freiren" -> show only that agent's recap instead of the full task list.
		if ag := c.extractTargetAgent(text); ag != "" {
			c.cmdRekap(m.ChannelID, "!rekap "+ag)
		} else {
			c.cmdStatus(m.ChannelID)
		}

	case router.IntentWorkload:
		c.cmdWorkload(m.ChannelID)

	case router.IntentAssign:
		// Opsi 2c: Jika mandor (Freiren) terdeteksi offline, tahan & kabari Bos untuk keputusan.
		for _, w := range workloads {
			if w.Agent == c.cfg.Reviewer && w.IsOffline {
				c.msg.Send(m.ChannelID, fmt.Sprintf(
					"⚠️ Mandor <@%s> sedang **offline** (hook tidak merespons). Tugas belum diteruskan:\n> %s\nNyalakan hook `%s` lalu kirim ulang, atau delegasikan manual.",
					c.cfg.AgentIDs[c.cfg.Reviewer], dec.Tasks[0].Description, c.cfg.Reviewer))
				return
			}
		}
		srcURL := MessageURL(m.GuildID, m.ChannelID, m.ID)
		for _, item := range dec.Tasks {
			desc := item.Description
			if item.Original != "" && !strings.EqualFold(strings.TrimSpace(item.Original), strings.TrimSpace(item.Description)) {
				desc = fmt.Sprintf("%s\n[Pesan asli Bos]: %s", item.Description, item.Original)
			}
			fullDesc := enrichDescription(desc, m)
			c.createMandorTask(m.ChannelID, item.Agent, fullDesc, item.Description, srcURL, item.Via)
		}

	default:
		if explicit {
			c.msg.Send(m.ChannelID, "Format: `!tugas [@agent] <deskripsi>` — tulis deskripsi tugasnya.")
		}
	}
}

func enrichDescription(desc string, m IncomingMessage) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(desc))
	if m.ReplyContent != "" {
		b.WriteString("\n[Konteks pesan yang di-reply]: ")
		b.WriteString(store.TruncateRunes(m.ReplyContent, 300))
	}
	if len(m.AttachmentURLs) > 0 {
		b.WriteString("\n[Lampiran]: ")
		b.WriteString(strings.Join(m.AttachmentURLs, " , "))
	}
	return b.String()
}

// ---------- Task Lifecycle Actions ----------

func (c *Coordinator) isAgentAtMaxLoad(agent string) bool {
	if agent == c.cfg.Reviewer {
		return false
	}
	wls, err := c.st.GetWorkloads(c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	if err != nil {
		return false
	}
	for _, w := range wls {
		if w.Agent == agent {
			return w.ActiveTasks >= c.cfg.MaxLoadPerAgent
		}
	}
	return false
}

func (c *Coordinator) createApprovedTask(originChan, agent, proposer, parentID string, depth int, desc, srcURL, via string) {
	queued := c.isAgentAtMaxLoad(agent)
	initStatus := store.StatusDitugaskan
	trigAgent := agent
	trigType := store.TrigTugas
	evName := "dibuat"
	if queued {
		initStatus = store.StatusAntrean
		trigAgent = ""
		trigType = ""
		evName = "masuk_antrean"
	}

	t, _, err := c.st.CreateTask(store.Task{
		Agent:            agent,
		Proposer:         proposer,
		ParentID:         parentID,
		Depth:            depth,
		Deskripsi:        desc,
		Status:           initStatus,
		ChannelID:        originChan,
		SourceMessageURL: srcURL,
	}, trigAgent, trigType, evName)
	if err != nil {
		log.Printf("gagal buat tugas: %v", err)
		return
	}

	viaInfo := ""
	if via != "" && via != "deterministic" {
		viaInfo = fmt.Sprintf(" *(via: %s)*", via)
	}
	if queued {
		c.msg.Send(originChan, fmt.Sprintf(
			"⏳ **TUGAS `%s`** masuk **ANTREAN** untuk <@%s>%s *(kapasitas sedang penuh %d/%d — otomatis dikirim begitu slot kosong)*:\n%s",
			t.ID, c.cfg.AgentIDs[agent], viaInfo, c.cfg.MaxLoadPerAgent, c.cfg.MaxLoadPerAgent, desc))
		return
	}

	kerjaLabel := "#room-agent"
	if c.cfg.RoomChan != "" {
		kerjaLabel = "<#" + c.cfg.RoomChan + ">"
	}
	c.msg.Send(originChan, fmt.Sprintf(
		"📋 **TUGAS `%s`** untuk <@%s>%s\n%s\nSetor draf di %s, lalu lapor: `SELESAI %s`",
		t.ID, c.cfg.AgentIDs[agent], viaInfo, desc, kerjaLabel, t.ID))
}

// DispatchQueue checks if any queued tasks can now be dispatched to free workers and announces them.
func (c *Coordinator) DispatchQueue() {
	dispatched, err := c.st.DequeueAvailableTasks(c.cfg.WorkerAgents(), c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	if err != nil || len(dispatched) == 0 {
		return
	}
	kerjaLabel := "#room-agent"
	if c.cfg.RoomChan != "" {
		kerjaLabel = "<#" + c.cfg.RoomChan + ">"
	}
	for _, t := range dispatched {
		c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
			"🚀 **TUGAS `%s`** keluar dari antrean → sekarang dikerjakan <@%s>:\n%s\nSetor draf di %s, lalu lapor `SELESAI %s`.",
			t.ID, c.cfg.AgentIDs[t.Agent], t.Deskripsi, kerjaLabel, t.ID))
	}
}

func (c *Coordinator) createMandorTask(originChan, mandor, fullDesc, briefShown, srcURL, via string) {
	t, _, err := c.st.CreateTask(store.Task{
		Agent:            mandor,
		Proposer:         "owner",
		ParentID:         "",
		Depth:            0,
		Deskripsi:        fullDesc,
		Status:           store.StatusDitugaskan,
		ChannelID:        originChan,
		SourceMessageURL: srcURL,
	}, mandor, store.TrigTugas, "dibuat")
	if err != nil {
		log.Printf("gagal buat tugas mandor: %v", err)
		return
	}

	roomChan := c.workChannel(originChan)
	wlSummary := c.inlineWorkloadSummary(mandor)
	viaNote := ""
	if via == "mandor_gemini" {
		viaNote = " *(dirapikan Gemini)*"
	}

	// Tampilkan brief hasil koreksi Gemini di #room-agent.
	c.msg.Send(roomChan, fmt.Sprintf(
		"📋 **BRIEF MANDOR `%s`** untuk <@%s>%s:\n%s\n📊 *Workload pekerja:* %s\nBagi ke pekerja dengan `@nama_pekerja <tugas>` (atau `[parent:%s] @pekerja1 ... @pekerja2 ...`).",
		t.ID, c.cfg.AgentIDs[mandor], viaNote, briefShown, wlSummary, t.ID))

	// Respons cepat ke Bos bila chat berasal dari kanal selain #room-agent (misal #general).
	if originChan != "" && originChan != roomChan {
		c.msg.Send(originChan, fmt.Sprintf(
			"🫡 Siap bos, diteruskan ke mandor <@%s> (`%s`):\n> %s",
			c.cfg.AgentIDs[mandor], t.ID, briefShown))
	}
}

func (c *Coordinator) cmdReviewerDelegation(m IncomingMessage, text string) {
	parentID := ""
	depth := 1
	cleanText := text
	if match := reParentTag.FindStringSubmatch(cleanText); len(match) >= 2 {
		parentID = strings.ToUpper(match[1])
		cleanText = strings.TrimSpace(reParentTag.ReplaceAllString(cleanText, ""))
		if pt, err := c.st.GetTask(parentID); err == nil && pt != nil {
			depth = pt.Depth + 1
		}
	}

	assignments := c.rt.ParseMandorDelegations(cleanText)
	if len(assignments) == 0 {
		return
	}
	srcURL := MessageURL(m.GuildID, m.ChannelID, m.ID)
	for _, item := range assignments {
		if item.Agent == c.cfg.Reviewer {
			continue
		}
		c.createApprovedTask(c.workChannel(m.ChannelID), item.Agent, c.cfg.Reviewer, parentID, depth, enrichDescription(item.Description, m), srcURL, "delegasi_mandor")
	}

	// Fitur #3: Auto-tutup tugas mandor induk begitu Freiren mendelegasikan dengan [parent:<ID>],
	// agar tidak perlu mengetik SELESAI <ID> terpisah dan tidak terkena reminder.
	if parentID != "" {
		_, _, _ = c.st.Transition(parentID,
			func(t *store.Task) bool {
				return t.Agent == c.cfg.Reviewer &&
					(t.Status == store.StatusDitugaskan || t.Status == store.StatusRevisi || t.Status == store.StatusTerkendala)
			},
			func(t *store.Task) store.MutationEffect {
				t.Status = store.StatusSelesai
				t.SelesaiPada = time.Now()
				t.JumlahPengingat = 0
				t.Kendala = ""
				return store.MutationEffect{
					EventName:  "mandor_auto_tutup",
					EventAgent: c.cfg.Reviewer,
				}
			})
	}
}

func (c *Coordinator) startsWithWorkerName(text string) bool {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	ag, ok := c.cfg.ResolveAgent(fields[0])
	return ok && ag != c.cfg.Reviewer
}

func (c *Coordinator) cmdUsul(m IncomingMessage, proposer, text string) {
	body := strings.TrimSpace(text[len("usul "):])
	parentID := ""
	depth := 1

	if match := reParentTag.FindStringSubmatch(body); len(match) >= 2 {
		parentID = strings.ToUpper(match[1])
		body = strings.TrimSpace(reParentTag.ReplaceAllString(body, ""))
		if pt, err := c.st.GetTask(parentID); err == nil && pt != nil {
			depth = pt.Depth + 1
		}
	}

	if depth > c.cfg.MaxSubtaskDepth {
		c.msg.Send(c.workChannel(m.ChannelID), fmt.Sprintf(
			"⛔ Usulan dari <@%s> ditolak otomatis: kedalaman sub-tugas melebihi batas (%d).",
			c.cfg.AgentIDs[proposer], c.cfg.MaxSubtaskDepth))
		return
	}

	pendingCount, _ := c.st.CountPendingProposalsBy(proposer)
	if pendingCount >= c.cfg.MaxPendingProposals {
		c.msg.Send(c.workChannel(m.ChannelID), fmt.Sprintf(
			"⛔ Usulan dari <@%s> ditahan: sudah ada %d usulan yang masih menunggu ACC reviewer.",
			c.cfg.AgentIDs[proposer], pendingCount))
		return
	}

	fields := strings.Fields(body)
	if len(fields) < 2 {
		return
	}

	var target, desc string
	first := fields[0]
	if strings.EqualFold(first, "auto") {
		desc = strings.TrimSpace(strings.Join(fields[1:], " "))
		target = c.pickIdleWorkerExcluding(proposer)
	} else if resolved, ok := c.cfg.ResolveAgent(first); ok {
		target = resolved
		desc = strings.TrimSpace(strings.Join(fields[1:], " "))
	} else {
		target = c.pickIdleWorkerExcluding(proposer)
		desc = body
	}

	if target == "" || target == proposer {
		target = c.pickIdleWorkerExcluding(proposer)
	}
	if target == "" || target == proposer || desc == "" {
		return
	}

	t, _, err := c.st.CreateTask(store.Task{
		Agent:            target,
		Proposer:         proposer,
		ParentID:         parentID,
		Depth:            depth,
		Deskripsi:        desc,
		Status:           store.StatusMenungguIzin,
		ChannelID:        c.workChannel(m.ChannelID),
		SourceMessageURL: MessageURL(m.GuildID, m.ChannelID, m.ID),
	}, c.cfg.Reviewer, store.TrigIzinTugas, "diusulkan")
	if err != nil {
		log.Printf("gagal simpan usulan: %v", err)
		return
	}

	wlSummary := c.inlineWorkloadSummary(proposer)
	c.msg.Send(c.workChannel(m.ChannelID), fmt.Sprintf(
		"📝 **USULAN TUGAS `%s`** dari <@%s> → target awal <@%s>\n%s\n📊 *Workload pekerja:* %s\n<@%s> balas `ACC %s`, `ACC %s @agent_kosong` (alihkan), atau `TOLAK %s <alasan>`.",
		t.ID, c.cfg.AgentIDs[proposer], c.cfg.AgentIDs[target], desc,
		wlSummary, c.cfg.AgentIDs[c.cfg.Reviewer], t.ID, t.ID, t.ID))
}

func (c *Coordinator) cmdAccUsul(m IncomingMessage, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	after := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	overrideAgent := ""
	if after != "" {
		firstTok := strings.Fields(after)[0]
		if resolved, ok := c.cfg.ResolveAgent(firstTok); ok && resolved != c.cfg.Reviewer {
			overrideAgent = resolved
		}
	}

	wls, _ := c.st.GetWorkloads(c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	atMaxLoad := map[string]bool{}
	for _, w := range wls {
		if !w.IsReviewer && w.ActiveTasks >= c.cfg.MaxLoadPerAgent {
			atMaxLoad[w.Agent] = true
		}
	}

	queued := false
	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool { return t.Status == store.StatusMenungguIzin },
		func(t *store.Task) store.MutationEffect {
			if overrideAgent != "" && overrideAgent != t.Proposer {
				t.Agent = overrideAgent
			}
			t.JumlahPengingat = 0
			if atMaxLoad[t.Agent] {
				queued = true
				t.Status = store.StatusAntrean
				return store.MutationEffect{
					EventName:   "usul_acc_antrean",
					EventAgent:  c.cfg.Reviewer,
					EventDetail: "target=" + t.Agent,
				}
			}
			t.Status = store.StatusDitugaskan
			return store.MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: t.Agent, Tipe: store.TrigTugas, TaskID: t.ID},
				},
				EventName:   "usul_disetujui",
				EventAgent:  c.cfg.Reviewer,
				EventDetail: "target=" + t.Agent,
			}
		})
	if !ok {
		return
	}

	if queued {
		c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
			"⏳ **USUL `%s` DI-ACC** oleh <@%s> → masuk **ANTREAN** <@%s> *(sedang penuh, akan jalan otomatis saat slot kosong)*.",
			t.ID, c.cfg.AgentIDs[c.cfg.Reviewer], c.cfg.AgentIDs[t.Agent]))
		return
	}

	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"✅ **USUL `%s` DI-ACC** oleh <@%s> → dikerjakan <@%s> *(usulan <@%s>)*:\n%s\nLapor `SELESAI %s` bila beres.",
		t.ID, c.cfg.AgentIDs[c.cfg.Reviewer], c.cfg.AgentIDs[t.Agent], c.cfg.AgentIDs[t.Proposer], t.Deskripsi, t.ID))
}

func (c *Coordinator) cmdTolakUsul(m IncomingMessage, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	reason := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	if reason == "" {
		reason = "tidak disetujui reviewer"
	}

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool { return t.Status == store.StatusMenungguIzin },
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusDitolak
			t.Catatan = append(t.Catatan, "Ditolak reviewer: "+reason)
			var trigs []struct{ Agent, Tipe, TaskID, Detail string }
			if _, isAgent := c.cfg.AgentIDs[t.Proposer]; isAgent {
				trigs = append(trigs, struct{ Agent, Tipe, TaskID, Detail string }{
					Agent: t.Proposer, Tipe: store.TrigUsulDitolak, TaskID: t.ID, Detail: reason,
				})
			}
			return store.MutationEffect{
				Triggers:    trigs,
				EventName:   "usul_ditolak",
				EventAgent:  c.cfg.Reviewer,
				EventDetail: reason,
			}
		})
	if !ok {
		return
	}

	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"❌ **USUL `%s` DITOLAK** (<@%s>): %s",
		t.ID, c.cfg.AgentIDs[t.Proposer], reason))
}

func (c *Coordinator) cmdSelesai(m IncomingMessage, agent, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	resURL := MessageURL(m.GuildID, m.ChannelID, m.ID)

	// Extract inline draft if agent wrote "SELESAI <ID>\n<isi hasil>" or use buffered draft from #room-agent.
	inlineResult := strings.TrimSpace(strings.TrimLeft(text[strings.Index(strings.ToUpper(text), id)+len(id):], ":-— \n\r"))
	c.draftMu.Lock()
	cachedDraft := c.drafts[agent]
	delete(c.drafts, agent)
	c.draftMu.Unlock()

	// Jika mandor/reviewer sendiri yang melapor SELESAI untuk tugas mandornya, langsung tutup selesai
	// agar tidak terjadi loop review diri sendiri.
	if agent == c.cfg.Reviewer {
		t, ok, _ := c.st.Transition(id,
			func(t *store.Task) bool {
				return t.Agent == agent &&
					(t.Status == store.StatusDitugaskan || t.Status == store.StatusRevisi || t.Status == store.StatusTerkendala)
			},
			func(t *store.Task) store.MutationEffect {
				t.Status = store.StatusSelesai
				t.SelesaiPada = time.Now()
				t.JumlahPengingat = 0
				t.Kendala = ""
				if resURL != "" {
					t.ResultMessageURL = resURL
				}
				if inlineResult != "" {
					t.HasilKerja = inlineResult
				} else if t.HasilKerja == "" && cachedDraft != "" {
					t.HasilKerja = cachedDraft
				}
				return store.MutationEffect{
					EventName:  "mandor_selesai",
					EventAgent: agent,
				}
			})
		if !ok {
			return
		}
		c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
			"✅ Tugas mandor **`%s`** ditutup oleh <@%s>.",
			t.ID, c.cfg.AgentIDs[agent]))
		return
	}

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool {
			return t.Agent == agent &&
				(t.Status == store.StatusDitugaskan || t.Status == store.StatusRevisi || t.Status == store.StatusTerkendala)
		},
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusMenungguReview
			t.JumlahPengingat = 0
			t.Kendala = ""
			if resURL != "" {
				t.ResultMessageURL = resURL
			}
			if inlineResult != "" {
				t.HasilKerja = inlineResult
			} else if t.HasilKerja == "" && cachedDraft != "" {
				t.HasilKerja = cachedDraft
			}
			return store.MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: c.cfg.Reviewer, Tipe: store.TrigReview, TaskID: t.ID},
				},
				EventName:  "selesai_lapor",
				EventAgent: agent,
			}
		})
	if !ok {
		return
	}

	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"🔎 **`%s`** selesai dikerjakan <@%s>. <@%s> silakan review → balas `LOLOS %s` (boleh sertakan baris ringkasan di bawahnya untuk otomatis diteruskan bersih ke #review) atau `REVISI %s <catatan>`.",
		t.ID, c.cfg.AgentIDs[agent], c.cfg.AgentIDs[c.cfg.Reviewer], t.ID, t.ID))

	// Worker freed an active execution slot -> dispatch queued work if waiting!
	c.DispatchQueue()
}

func (c *Coordinator) cmdLolos(m IncomingMessage, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	summaryForReview := strings.TrimSpace(strings.TrimLeft(text[strings.Index(strings.ToUpper(text), id)+len(id):], ":|-— \n\r"))

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool { return t.Status == store.StatusMenungguReview },
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusSelesai
			t.SelesaiPada = time.Now()
			t.JumlahPengingat = 0
			if summaryForReview != "" {
				t.HasilKerja = summaryForReview
			}
			trigs := []struct{ Agent, Tipe, TaskID, Detail string }{
				{Agent: t.Agent, Tipe: store.TrigLolos, TaskID: t.ID},
			}
			if _, isAgent := c.cfg.AgentIDs[t.Proposer]; isAgent && t.Proposer != t.Agent && t.Proposer != c.cfg.Reviewer {
				trigs = append(trigs, struct{ Agent, Tipe, TaskID, Detail string }{
					Agent: t.Proposer, Tipe: store.TrigSubtugasBeres, TaskID: t.ID, Detail: t.ParentID,
				})
			}
			return store.MutationEffect{
				Triggers:    trigs,
				EventName:   "lolos",
				EventAgent:  c.cfg.Reviewer,
				EventDetail: fmt.Sprintf("putaran_revisi=%d", t.Putaran),
			}
		})
	if !ok {
		return
	}

	// Auto-forward clean deliverable to #review if Reviewer attached summary text!
	forwardedNote := ""
	if summaryForReview != "" && c.cfg.ReviewChan != "" {
		cleanCard := FormatCleanDeliverable(t.ID, "", summaryForReview, nil)
		c.msg.Send(c.cfg.ReviewChan, cleanCard)
		forwardedNote = " Ringkasan bersih telah diteruskan ke <#" + c.cfg.ReviewChan + ">."
	}

	extra := ""
	if _, isAgent := c.cfg.AgentIDs[t.Proposer]; isAgent && t.Proposer != t.Agent && t.Proposer != c.cfg.Reviewer {
		extra = fmt.Sprintf(" (<@%s> diberitahu hasilnya sudah siap.)", c.cfg.AgentIDs[t.Proposer])
	}
	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"✅ **`%s` LOLOS.** Kerja bagus <@%s>. Tugas ditutup.%s%s",
		t.ID, c.cfg.AgentIDs[t.Agent], forwardedNote, extra))

	c.DispatchQueue()
}

func (c *Coordinator) cmdRevisi(m IncomingMessage, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	catatan := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	if catatan == "" {
		catatan = "perbaiki sesuai standar kualitas"
	}

	eskalasi := false
	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool { return t.Status == store.StatusMenungguReview },
		func(t *store.Task) store.MutationEffect {
			t.Putaran++
			t.JumlahPengingat = 0
			t.Catatan = append(t.Catatan, catatan)
			if t.Putaran > c.cfg.MaxRevisionRounds {
				t.Status = store.StatusEskalasi
				eskalasi = true
				return store.MutationEffect{
					Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
						{Agent: t.Agent, Tipe: store.TrigEskalasi, TaskID: t.ID, Detail: catatan},
					},
					EventName:   "eskalasi",
					EventAgent:  c.cfg.Reviewer,
					EventDetail: catatan,
				}
			}
			t.Status = store.StatusRevisi
			return store.MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: t.Agent, Tipe: store.TrigRevisi, TaskID: t.ID, Detail: catatan},
				},
				EventName:   "revisi",
				EventAgent:  c.cfg.Reviewer,
				EventDetail: catatan,
			}
		})
	if !ok {
		return
	}

	if eskalasi {
		ownerTag := ""
		if c.cfg.OwnerID != "" {
			ownerTag = " <@" + c.cfg.OwnerID + ">"
		}
		c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
			"⚠️ **`%s`** sudah melewati %d putaran revisi. Eskalasi ke owner.%s Gunakan `!selesaikan %s`, `!alih %s @agent`, atau `!batal %s`.",
			t.ID, c.cfg.MaxRevisionRounds, ownerTag, t.ID, t.ID, t.ID))
		return
	}

	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"🔁 **`%s` REVISI** (putaran %d/%d) untuk <@%s>:\n%s\nLapor kembali dengan `SELESAI %s`.",
		t.ID, t.Putaran, c.cfg.MaxRevisionRounds, c.cfg.AgentIDs[t.Agent], catatan, t.ID))
}

func (c *Coordinator) cmdMilestone(m IncomingMessage, agent, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	note := ""
	if idx := strings.Index(strings.ToUpper(text), id); idx >= 0 {
		note = strings.TrimSpace(strings.TrimLeft(text[idx+len(id):], ":-— "))
	}
	if note == "" {
		return
	}
	_, _ = c.st.RecordMilestone(agent, id, store.TruncateRunes(note, 200))
}

func (c *Coordinator) cmdKendala(m IncomingMessage, agent, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		return
	}
	reason := strings.TrimSpace(text)
	if idx := strings.Index(strings.ToUpper(text), id); idx >= 0 {
		if after := strings.TrimSpace(strings.TrimLeft(text[idx+len(id):], ":-— ")); after != "" {
			reason = after
		}
	}
	reason = store.TruncateRunes(reason, 220)

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool {
			if t.Status == store.StatusTerkendala || t.Status == store.StatusSelesai ||
				t.Status == store.StatusDibatalkan || t.Status == store.StatusDitolak {
				return false
			}
			return t.Agent == agent || agent == c.cfg.Reviewer
		},
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusTerkendala
			t.Kendala = reason
			t.Catatan = append(t.Catatan, "Kendala ("+agent+"): "+reason)
			return store.MutationEffect{
				EventName:   "terkendala",
				EventAgent:  agent,
				EventDetail: reason,
			}
		})
	if !ok {
		return
	}

	ownerTag := ""
	if c.cfg.OwnerID != "" {
		ownerTag = " <@" + c.cfg.OwnerID + ">"
	}
	c.msg.Send(c.workChannel(t.ChannelID), fmt.Sprintf(
		"🛑 **`%s` TERKENDALA** (laporan <@%s>, pengingat otomatis dihentikan):%s\n%s\nGunakan `!alih %s @agent`, `!batal %s`, atau `!selesaikan %s`.",
		t.ID, c.cfg.AgentIDs[agent], ownerTag, reason, t.ID, t.ID, t.ID))

	c.DispatchQueue()
}

// ---------- Admin, Schedules & Reporting Commands ----------

func (c *Coordinator) cmdJadwal(channelID, text string) {
	rest := strings.TrimSpace(text[len("!jadwal"):])
	lowerRest := strings.ToLower(rest)

	if rest == "" || lowerRest == "list" {
		list, err := c.st.ListSchedules()
		if err != nil || len(list) == 0 {
			c.msg.Send(channelID, "Belum ada jadwal rutin harian. Tambah dengan: `!jadwal tambah 07:00 [agent] <deskripsi tugas>`")
			return
		}
		var lines []string
		for _, sc := range list {
			ag := "auto (Gemini/workload)"
			if sc.TargetAgent != "" {
				ag = "<@" + c.cfg.AgentIDs[sc.TargetAgent] + ">"
			}
			lines = append(lines, fmt.Sprintf("- **#%d** pukul **`%s`** → %s: %s", sc.ID, sc.JamMenit, ag, sc.Deskripsi))
		}
		c.msg.Send(channelID, ClampLines("🗓️ **Jadwal Tugas Rutin Harian**", lines, ""))
		return
	}

	if strings.HasPrefix(lowerRest, "hapus ") {
		idStr := strings.TrimSpace(rest[len("hapus "):])
		n, err := strconv.Atoi(idStr)
		if err != nil {
			c.msg.Send(channelID, "Format: `!jadwal hapus <angka_id>`")
			return
		}
		deleted, _ := c.st.DeleteSchedule(n)
		if !deleted {
			c.msg.Send(channelID, fmt.Sprintf("Jadwal #%d tidak ditemukan.", n))
			return
		}
		c.msg.Send(channelID, fmt.Sprintf("🗑️ Jadwal rutin **#%d** dihapus.", n))
		return
	}

	if strings.HasPrefix(lowerRest, "tambah ") {
		rest = strings.TrimSpace(rest[len("tambah "):])
	}
	fields := strings.Fields(rest)
	if len(fields) < 2 || !reJamMenit.MatchString(fields[0]) {
		c.msg.Send(channelID, "Format: `!jadwal tambah HH:MM [nama_agent] <deskripsi>` — contoh: `!jadwal tambah 07:00 budi ringkas BTC & IHSG pagi ini`")
		return
	}
	hhmm := fields[0]
	targetAgent := ""
	descStart := 1
	if len(fields) >= 3 {
		if resolved, ok := c.cfg.ResolveAgent(fields[1]); ok {
			targetAgent = resolved
			descStart = 2
		}
	}
	desc := strings.TrimSpace(strings.Join(fields[descStart:], " "))
	if desc == "" {
		c.msg.Send(channelID, "Deskripsi tugas terjadwal tidak boleh kosong.")
		return
	}

	sc, err := c.st.AddSchedule(hhmm, targetAgent, desc, channelID)
	if err != nil {
		c.msg.Send(channelID, "Gagal menyimpan jadwal.")
		return
	}
	agLabel := "auto-route (Gemini/workload)"
	if targetAgent != "" {
		agLabel = "<@" + c.cfg.AgentIDs[targetAgent] + ">"
	}
	c.msg.Send(channelID, fmt.Sprintf("🗓️ **Jadwal #%d tersimpan**: setiap hari pukul **`%s`** untuk %s → %s", sc.ID, sc.JamMenit, agLabel, sc.Deskripsi))
}

func (c *Coordinator) execStopAll(channelID, reason string) {
	cancelled, err := c.st.CancelAllActive(reason)
	if err != nil {
		log.Printf("gagal stop semua tugas: %v", err)
		c.msg.Send(channelID, "Gagal membatalkan tugas karena error database.")
		return
	}
	if len(cancelled) == 0 {
		c.msg.Send(channelID, "Tidak ada tugas aktif yang perlu dihentikan. Semua antrean bersih. 🫡")
		return
	}
	ids := make([]string, 0, len(cancelled))
	for _, t := range cancelled {
		ids = append(ids, "`"+t.ID+"`")
	}
	c.msg.Send(channelID, fmt.Sprintf(
		"🛑 **%d tugas aktif/antrean dihentikan** & semua pengingat dimatikan (%s):\n%s",
		len(cancelled), reason, strings.Join(ids, ", ")))
}

func (c *Coordinator) cmdBatal(channelID, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		c.msg.Send(channelID, "Format: `!batal <ID_TUGAS> [alasan]` atau `!batal semua`.")
		return
	}
	reason := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	if reason == "" {
		reason = "dibatalkan owner"
	}

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool {
			return t.Status != store.StatusSelesai && t.Status != store.StatusDibatalkan
		},
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusDibatalkan
			t.Catatan = append(t.Catatan, "Dibatalkan: "+reason)
			return store.MutationEffect{
				EventName:   "dibatalkan",
				EventAgent:  "owner",
				EventDetail: reason,
			}
		})
	if !ok {
		c.msg.Send(channelID, fmt.Sprintf("Tugas `%s` tidak ditemukan atau sudah selesai/dibatalkan.", id))
		return
	}
	c.msg.Send(channelID, fmt.Sprintf("🗑️ **`%s`** (<@%s>) telah dibatalkan: %s", t.ID, c.cfg.AgentIDs[t.Agent], reason))
	c.DispatchQueue()
}

func (c *Coordinator) cmdSelesaikan(channelID, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		c.msg.Send(channelID, "Format: `!selesaikan <ID_TUGAS> [catatan]`")
		return
	}
	note := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	if note == "" {
		note = "ditutup langsung oleh owner"
	}

	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool {
			return t.Status != store.StatusSelesai && t.Status != store.StatusDibatalkan
		},
		func(t *store.Task) store.MutationEffect {
			t.Status = store.StatusSelesai
			t.SelesaiPada = time.Now()
			t.Catatan = append(t.Catatan, "Keputusan owner: "+note)
			return store.MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: t.Agent, Tipe: store.TrigLolos, TaskID: t.ID, Detail: note},
				},
				EventName:   "selesai_owner",
				EventAgent:  "owner",
				EventDetail: note,
			}
		})
	if !ok {
		c.msg.Send(channelID, fmt.Sprintf("Tugas `%s` tidak ditemukan atau sudah ditutup.", id))
		return
	}
	c.msg.Send(channelID, fmt.Sprintf("✅ **`%s`** ditutup selesai oleh keputusan owner (%s).", t.ID, note))
	c.DispatchQueue()
}

func (c *Coordinator) cmdAlih(m IncomingMessage, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		c.msg.Send(m.ChannelID, "Format: `!alih <ID_TUGAS> @agent_baru`")
		return
	}
	after := strings.TrimSpace(text[strings.Index(strings.ToUpper(text), id)+len(id):])
	var newAgent string
	for _, tok := range strings.Fields(after) {
		if resolved, ok := c.cfg.ResolveAgent(tok); ok {
			newAgent = resolved
			break
		}
	}
	if newAgent == "" {
		c.msg.Send(m.ChannelID, "Sebutkan agent tujuan yang valid, contoh: `!alih "+id+" @agent_baru`")
		return
	}

	var oldAgent string
	t, ok, _ := c.st.Transition(id,
		func(t *store.Task) bool {
			return t.Status != store.StatusSelesai && t.Status != store.StatusDibatalkan && t.Status != store.StatusDitolak
		},
		func(t *store.Task) store.MutationEffect {
			oldAgent = t.Agent
			t.Agent = newAgent
			t.Status = store.StatusDitugaskan
			t.JumlahPengingat = 0
			t.Kendala = ""
			t.MulaiDikerjakan = time.Time{}
			return store.MutationEffect{
				Triggers: []struct{ Agent, Tipe, TaskID, Detail string }{
					{Agent: newAgent, Tipe: store.TrigTugas, TaskID: t.ID, Detail: "dialihkan dari " + oldAgent},
				},
				EventName:   "dialihkan",
				EventAgent:  newAgent,
				EventDetail: "dari " + oldAgent,
			}
		})
	if !ok {
		c.msg.Send(m.ChannelID, fmt.Sprintf("Tugas `%s` tidak ditemukan atau sudah selesai.", id))
		return
	}
	c.msg.Send(m.ChannelID, fmt.Sprintf(
		"🔀 **`%s`** dialihkan dari <@%s> ke <@%s>.\n%s\nLapor `SELESAI %s` bila beres.",
		t.ID, c.cfg.AgentIDs[oldAgent], c.cfg.AgentIDs[newAgent], t.Deskripsi, t.ID))
	c.DispatchQueue()
}

func (c *Coordinator) cmdArsip(channelID, text string) {
	days := 0
	fields := strings.Fields(text)
	if len(fields) >= 2 {
		if n, err := strconv.Atoi(fields[1]); err == nil && n >= 0 {
			days = n
		}
	}
	count, err := c.st.ArchiveCompleted(time.Duration(days) * 24 * time.Hour)
	if err != nil {
		c.msg.Send(channelID, "Gagal mengarsipkan tugas.")
		return
	}
	c.msg.Send(channelID, fmt.Sprintf("📦 **%d tugas** selesai/batal berhasil diarsipkan dari tampilan aktif.", count))
}

func (c *Coordinator) cmdWorkload(channelID string) {
	wls, err := c.st.GetWorkloads(c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	if err != nil {
		c.msg.Send(channelID, "Gagal membaca workload.")
		return
	}
	var lines []string
	for _, w := range wls {
		role := "pekerja"
		extra := fmt.Sprintf(" · hook `%s`", w.OnlineStatus)
		if w.QueuedTasks > 0 {
			extra += fmt.Sprintf(" · antrean %d", w.QueuedTasks)
		}
		if w.IsReviewer {
			role = "reviewer"
			extra += fmt.Sprintf(" · antrean review %d · antrean ACC %d", w.WaitingReview, w.PendingProposals)
		} else if w.WaitingReview > 0 {
			extra += fmt.Sprintf(" · menunggu review %d", w.WaitingReview)
		}
		if w.BlockedTasks > 0 {
			extra += fmt.Sprintf(" · terkendala %d", w.BlockedTasks)
		}
		lines = append(lines, fmt.Sprintf("%s <@%s> *(%s)* — aktif **%d/%d** (%s)%s",
			w.Indicator, c.cfg.AgentIDs[w.Agent], role, w.ActiveTasks, w.MaxLoad, w.StatusLabel, extra))
	}
	c.msg.Send(channelID, ClampLines(fmt.Sprintf("⚖️ **Workload & Status Hook Agent %s**", c.cfg.ServerName), lines, ""))
}

func (c *Coordinator) cmdHelp(channelID string) {
	msg := fmt.Sprintf(`📖 **Daftar Perintah Muse Router (%s)**
**Penugasan & Ringkasan:**
- Chat bebas / sebut nama agent (mis. `+"`!tugas ...`"+` atau kalimat langsung) → dirapikan ke mandor <@%s>
- `+"`!summary`"+` / `+"`!kerjaan`"+` — list ringkas semua yang **sedang dikerjakan** saat ini
- `+"`!status`"+` — daftar semua tugas aktif/selesai yang belum diarsipkan
- `+"`!detail <ID>`"+` — lihat deskripsi lengkap, catatan revisi, kendala, & hasil kerja
- `+"`!workload`"+` — cek status `+"`online/offline`"+` hook & beban tiap agent
- `+"`!rekap [@agent]`"+` & `+"`!evaluasi [@agent]`"+` — metrik & aktivitas terakhir

**Kontrol Owner & Jadwal:**
- `+"`!stop`"+` / `+"`!batal semua`"+` — hentikan seluruh tugas aktif & matikan reminder
- `+"`!batal <ID> [alasan]`"+` | `+"`!selesaikan <ID>`"+` | `+"`!alih <ID> @agent`"+` | `+"`!arsip [hari]`"+`
- `+"`!jadwal tambah HH:MM [agent] <tugas>`"+` | `+"`!jadwal list`"+` | `+"`!jadwal hapus <no>`"+`
- `+"`!ping`"+` — cek koneksi bot & mode Gemini`, c.cfg.ServerName, c.cfg.AgentIDs[c.cfg.Reviewer])
	c.msg.Send(channelID, msg)
}

func (c *Coordinator) cmdSummary(channelID string) {
	tasks, err := c.st.ListTasks(false)
	if err != nil {
		c.msg.Send(channelID, "Gagal membaca daftar tugas.")
		return
	}
	var lines []string
	for _, t := range tasks {
		switch t.Status {
		case store.StatusDitugaskan, store.StatusRevisi, store.StatusAntrean,
			store.StatusMenungguReview, store.StatusMenungguIzin, store.StatusTerkendala:
			firstLine := strings.Split(strings.TrimSpace(t.Deskripsi), "\n")[0]
			lines = append(lines, fmt.Sprintf("- **`%s`** <@%s> [`%s`] — %s",
				t.ID, c.cfg.AgentIDs[t.Agent], t.Status, store.TruncateRunes(firstLine, 70)))
		}
	}
	if len(lines) == 0 {
		c.msg.Send(channelID, fmt.Sprintf("Tidak ada pekerjaan yang sedang berjalan saat ini. %s tenang. 🫡", c.cfg.ServerName))
		return
	}
	c.msg.Send(channelID, ClampLines(fmt.Sprintf("📝 **Yang Sedang Dikerjakan (%d tugas)**", len(lines)), lines, ""))
}

func (c *Coordinator) cmdDetail(channelID, text string) {
	id := strings.ToUpper(reTaskID.FindString(text))
	if id == "" {
		c.msg.Send(channelID, "Format: `!detail <ID_TUGAS>`")
		return
	}
	t, err := c.st.GetTask(id)
	if err != nil || t == nil {
		c.msg.Send(channelID, fmt.Sprintf("Tugas `%s` tidak ditemukan.", id))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🔍 **Detail `%s`**\n", t.ID)
	fmt.Fprintf(&b, "- **Agent:** <@%s> *(pengusul: %s)*\n", c.cfg.AgentIDs[t.Agent], t.Proposer)
	fmt.Fprintf(&b, "- **Status:** `%s` (revisi %d/%d, pengingat %d/%d)\n", t.Status, t.Putaran, c.cfg.MaxRevisionRounds, t.JumlahPengingat, c.cfg.MaxReminders)
	if t.ParentID != "" {
		fmt.Fprintf(&b, "- **Induk:** `%s`\n", t.ParentID)
	}
	fmt.Fprintf(&b, "- **Deskripsi:** %s\n", store.TruncateRunes(t.Deskripsi, 450))
	if t.Kendala != "" {
		fmt.Fprintf(&b, "- **Kendala:** %s\n", t.Kendala)
	}
	if len(t.Catatan) > 0 {
		fmt.Fprintf(&b, "- **Catatan:** %s\n", store.TruncateRunes(strings.Join(t.Catatan, " | "), 250))
	}
	if t.HasilKerja != "" {
		fmt.Fprintf(&b, "- **Hasil Tersimpan:** %s\n", store.TruncateRunes(t.HasilKerja, 450))
	}
	c.msg.Send(channelID, ClampRaw(b.String(), MaxDiscordChars))
}

func (c *Coordinator) cmdStatus(channelID string) {
	tasks, err := c.st.ListTasks(false)
	if err != nil || len(tasks) == 0 {
		c.msg.Send(channelID, fmt.Sprintf("Belum ada tugas aktif. %s tenang. 🫡", c.cfg.ServerName))
		return
	}
	var lines []string
	for _, t := range tasks {
		extra := ""
		if t.Putaran > 0 {
			extra = fmt.Sprintf(", revisi %d/%d", t.Putaran, c.cfg.MaxRevisionRounds)
		}
		if t.Kendala != "" && t.Status == store.StatusTerkendala {
			extra += " — " + store.TruncateRunes(t.Kendala, 60)
		}
		lines = append(lines, fmt.Sprintf("- **`%s`** <@%s> — **%s** (%s lalu%s)",
			t.ID, c.cfg.AgentIDs[t.Agent], t.Status, time.Since(t.Diperbarui).Round(time.Minute), extra))
	}
	c.msg.Send(channelID, ClampLines(fmt.Sprintf("📋 **Daftar Tugas %s**", c.cfg.ServerName), lines, ""))
}

func (c *Coordinator) cmdRekap(channelID, text string) {
	tasks, _ := c.st.ListTasks(false)
	acts, _ := c.st.GetActivities()

	target := c.extractTargetAgent(text[len("!rekap"):])
	agents := c.cfg.SortedAgents()
	if target != "" {
		agents = []string{target}
	}

	var lines []string
	for _, name := range agents {
		var berjalan, antrean, review, izin, kendala, selesai, eskalasi int
		var aktif []string
		var semua []string
		for _, t := range tasks {
			if t.Agent != name {
				continue
			}
			semua = append(semua, fmt.Sprintf("  - `%s` [%s] %s", t.ID, t.Status, store.TruncateRunes(t.Deskripsi, 60)))
			switch t.Status {
			case store.StatusDitugaskan, store.StatusRevisi:
				berjalan++
				aktif = append(aktif, fmt.Sprintf("`%s` (%s)", t.ID, store.TruncateRunes(t.Deskripsi, 45)))
			case store.StatusAntrean:
				antrean++
			case store.StatusMenungguReview:
				review++
				aktif = append(aktif, fmt.Sprintf("`%s` menunggu review", t.ID))
			case store.StatusMenungguIzin:
				izin++
			case store.StatusTerkendala:
				kendala++
				aktif = append(aktif, fmt.Sprintf("`%s` terkendala", t.ID))
			case store.StatusSelesai:
				selesai++
			case store.StatusEskalasi:
				eskalasi++
			}
		}
		lines = append(lines, fmt.Sprintf("\n**<@%s>** — aktif %d · antrean %d · review %d · usul %d · kendala %d · selesai %d · eskalasi %d",
			c.cfg.AgentIDs[name], berjalan, antrean, review, izin, kendala, selesai, eskalasi))
		if len(aktif) > 0 {
			lines = append(lines, "Aktif: "+strings.Join(aktif, ", "))
		}
		if ak, ok := acts[name]; ok {
			lines = append(lines, fmt.Sprintf("Aktivitas terakhir %s: %s", ak.Waktu.Local().Format("15:04"), ak.Pesan))
		} else {
			lines = append(lines, "Belum ada aktivitas tercatat.")
		}
		if target != "" && len(semua) > 0 {
			lines = append(lines, "Daftar tugas:")
			lines = append(lines, semua...)
		}
	}
	c.msg.Send(channelID, ClampLines(fmt.Sprintf("📊 **REKAP %s**", strings.ToUpper(c.cfg.ServerName)), lines, ""))
}

func (c *Coordinator) cmdEvaluasi(channelID, text string) {
	tasks, _ := c.st.ListTasks(true)
	target := c.extractTargetAgent(text[len("!evaluasi"):])
	agents := c.cfg.SortedAgents()
	if target != "" {
		agents = []string{target}
	}

	var lines []string
	for _, name := range agents {
		var total, selesai, eskalasi, lolosPertama, totalPutaran, hitungKerja int
		var totalDurasi, totalKerja time.Duration
		var detail []string
		for _, t := range tasks {
			if t.Agent != name {
				continue
			}
			total++
			totalPutaran += t.Putaran
			durStr := "-"
			switch t.Status {
			case store.StatusSelesai:
				selesai++
				if t.Putaran == 0 {
					lolosPertama++
				}
				if !t.SelesaiPada.IsZero() {
					d := t.SelesaiPada.Sub(t.Dibuat)
					totalDurasi += d
					durStr = d.Round(time.Second).String()
					if !t.MulaiDikerjakan.IsZero() && t.SelesaiPada.After(t.MulaiDikerjakan) {
						totalKerja += t.SelesaiPada.Sub(t.MulaiDikerjakan)
						hitungKerja++
					}
				}
			case store.StatusEskalasi:
				eskalasi++
			}
			if target != "" {
				detail = append(detail, fmt.Sprintf("  - `%s` [%s] revisi %d, durasi %s — %s",
					t.ID, t.Status, t.Putaran, durStr, store.TruncateRunes(t.Deskripsi, 55)))
			}
		}

		rataTotal := "-"
		if selesai > 0 {
			rataTotal = (totalDurasi / time.Duration(selesai)).Round(time.Second).String()
		}
		rataKerja := "-"
		if hitungKerja > 0 {
			rataKerja = (totalKerja / time.Duration(hitungKerja)).Round(time.Second).String()
		}
		rataPutaran := 0.0
		if total > 0 {
			rataPutaran = float64(totalPutaran) / float64(total)
		}
		persenPertama := 0.0
		if selesai > 0 {
			persenPertama = float64(lolosPertama) / float64(selesai) * 100
		}

		lines = append(lines, fmt.Sprintf(
			"\n**<@%s>** — tugas %d · selesai %d · eskalasi %d · lolos 1x %.0f%% · rata revisi %.1f · durasi kerja %s (total %s)",
			c.cfg.AgentIDs[name], total, selesai, eskalasi, persenPertama, rataPutaran, rataKerja, rataTotal))
		if target != "" && len(detail) > 0 {
			lines = append(lines, detail...)
		}
	}
	c.msg.Send(channelID, ClampLines(
		fmt.Sprintf("🧮 **EVALUASI %s**", strings.ToUpper(c.cfg.ServerName)),
		lines,
		"\nAudit lengkap tersimpan di tabel `task_events` (`muse-router.db`)."))
}

// RunReminderLoop checks idle tasks, daily schedules, 5-minute status summaries, and prunes old acked triggers.
func (c *Coordinator) RunReminderLoop(ctx context.Context) {
	remTick := time.NewTicker(time.Minute)
	statusEvery := c.cfg.StatusInterval
	if statusEvery <= 0 {
		statusEvery = 5 * time.Minute
	}
	statusTick := time.NewTicker(statusEvery)
	pruneTick := time.NewTicker(6 * time.Hour)
	defer remTick.Stop()
	defer statusTick.Stop()
	defer pruneTick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pruneTick.C:
			if n, err := c.st.PruneAckedTriggers(c.cfg.TriggerRetention); err == nil && n > 0 {
				log.Printf("auto-prune: %d trigger lama dibersihkan", n)
			}
		case <-remTick.C:
			c.RunScheduleTick(ctx, time.Now())
			c.RunAckWarnTick()
			c.RunReminderTick()
		case <-statusTick.C:
			c.RunStatusTick(time.Now())
		}
	}
}

// RunScheduleTick triggers any recurring daily schedules due at `now`.
func (c *Coordinator) RunScheduleTick(ctx context.Context, now time.Time) {
	due, err := c.st.PopDueSchedules(now)
	if err != nil || len(due) == 0 {
		return
	}
	for _, sc := range due {
		ch := sc.ChannelID
		if ch == "" {
			ch = c.workChannel("")
		}
		if sc.TargetAgent == "" || sc.TargetAgent == c.cfg.Reviewer {
			// Fitur #2: Jadwal tanpa target pekerja masuk lewat Mandor Freiren agar beban seimbang.
			c.createMandorTask(ch, c.cfg.Reviewer, sc.Deskripsi, sc.Deskripsi, "", "jadwal_rutin")
			continue
		}
		c.createApprovedTask(ch, sc.TargetAgent, "owner", "", 0, sc.Deskripsi, "", "jadwal_rutin")
	}
}

// RunReminderTick executes one pass of reminders (exposed for deterministic testing).
func (c *Coordinator) RunReminderTick() {
	actions, err := c.st.ProcessReminders(c.cfg.RemindEvery, c.cfg.MaxReminders, c.cfg.Reviewer)
	if err != nil {
		log.Printf("reminder tick error: %v", err)
		return
	}
	for _, act := range actions {
		ch := c.workChannel(act.Task.ChannelID)
		if act.AutoTerkendala {
			ownerTag := ""
			if c.cfg.OwnerID != "" {
				ownerTag = " <@" + c.cfg.OwnerID + ">"
			}
			c.msg.Send(ch, fmt.Sprintf(
				"🛑 **`%s`** tidak direspons <@%s> setelah %dx pengingat → ditandai **terkendala** & pengingat dihentikan.%s",
				act.Task.ID, c.cfg.AgentIDs[act.TargetAgent], c.cfg.MaxReminders, ownerTag))
			continue
		}
		c.msg.Send(ch, fmt.Sprintf(
			"⏰ <@%s> **`%s`** menunggu tindakan (%s, pengingat %d/%d — status: `%s`). Bila ada hambatan, lapor `KENDALA %s <alasan>`.",
			c.cfg.AgentIDs[act.TargetAgent], act.Task.ID,
			time.Since(act.Task.Diperbarui).Round(time.Minute),
			act.Task.JumlahPengingat, c.cfg.MaxReminders, act.Task.Status, act.Task.ID))
	}
}

// RunAckWarnTick warns once when an active task has not been acked within AckWarnAfter.
func (c *Coordinator) RunAckWarnTick() {
	warnAfter := c.cfg.AckWarnAfter
	if warnAfter <= 0 {
		warnAfter = 5 * time.Minute
	}
	tasks, err := c.st.ProcessAckWarnings(warnAfter)
	if err != nil {
		log.Printf("ack-warn tick error: %v", err)
		return
	}
	for _, t := range tasks {
		ch := c.workChannel(t.ChannelID)
		ref := t.Diperbarui
		if ref.IsZero() {
			ref = t.Dibuat
		}
		mention := "@" + t.Agent
		if id := c.cfg.AgentIDs[t.Agent]; id != "" {
			mention = "<@" + id + ">"
		}
		c.msg.Send(ch, fmt.Sprintf("⏳ `%s` belum di-ack %s (%s)", t.ID, mention, formatShortDur(time.Since(ref))))
	}
}

// RunStatusTick posts one compact summary message to #room-agent every StatusInterval while active tasks exist.
func (c *Coordinator) RunStatusTick(now time.Time) {
	items, err := c.st.ActiveStatusSnapshot()
	if err != nil {
		log.Printf("status tick error: %v", err)
		return
	}
	if len(items) == 0 {
		return
	}

	hbTimeout := c.cfg.HeartbeatTimeout
	if hbTimeout <= 0 {
		hbTimeout = 2 * time.Minute
	}

	parts := make([]string, 0, len(items))
	for _, it := range items {
		t := it.Task
		var stateStr string
		if !t.MulaiDikerjakan.IsZero() {
			stateStr = "dikerjakan " + formatShortDur(now.Sub(t.MulaiDikerjakan))
		} else {
			ref := t.Diperbarui
			if ref.IsZero() {
				ref = t.Dibuat
			}
			stateStr = "belum di-ack " + formatShortDur(now.Sub(ref))
		}

		hbStr := "heartbeat belum ada (offline?)"
		if !it.LastHeartbeat.IsZero() {
			hbAgo := now.Sub(it.LastHeartbeat)
			hbStr = "heartbeat " + formatShortDur(hbAgo) + " lalu"
			if hbAgo > hbTimeout {
				hbStr += " (offline?)"
			}
		}

		seg := fmt.Sprintf("%s %s: %s, %s", t.ID, t.Agent, stateStr, hbStr)
		if it.LatestMilestone != "" {
			seg += ", milestone: " + store.TruncateRunes(it.LatestMilestone, 50)
		}
		parts = append(parts, seg)
	}

	ch := c.workChannel("")
	c.msg.Send(ch, fmt.Sprintf("📊 %s — %s", now.Format("15.04"), strings.Join(parts, " · ")))
}

func formatShortDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	mins := int(d.Minutes())
	if mins < 1 {
		return "<1m"
	}
	hours := mins / 60
	remMins := mins % 60
	if hours > 0 {
		if remMins > 0 {
			return fmt.Sprintf("%dj%dm", hours, remMins)
		}
		return fmt.Sprintf("%dj", hours)
	}
	return fmt.Sprintf("%dm", mins)
}

// ---------- Helpers ----------

func (c *Coordinator) workChannel(fallback string) string {
	if c.cfg.RoomChan != "" {
		return c.cfg.RoomChan
	}
	if fallback != "" && fallback != c.cfg.ReviewChan {
		return fallback
	}
	if c.cfg.ReviewChan != "" {
		return c.cfg.ReviewChan
	}
	return fallback
}

func (c *Coordinator) extractTargetAgent(text string) string {
	for _, tok := range strings.Fields(text) {
		if resolved, ok := c.cfg.ResolveAgent(tok); ok {
			return resolved
		}
	}
	return ""
}

func (c *Coordinator) pickIdleWorkerExcluding(exclude string) string {
	var candidates []string
	for _, w := range c.cfg.WorkerAgents() {
		if w != exclude {
			candidates = append(candidates, w)
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Strings(candidates)
	best, _, err := c.st.PickLeastBusyWorker(candidates, c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	if err != nil || best == "" {
		return candidates[0]
	}
	return best
}

func (c *Coordinator) inlineWorkloadSummary(exclude string) string {
	wls, err := c.st.GetWorkloads(c.cfg.SortedAgents(), c.cfg.Reviewer, c.cfg.MaxLoadPerAgent)
	if err != nil {
		return "-"
	}
	var parts []string
	bestName := ""
	bestLoad := 999999
	for _, w := range wls {
		if w.IsReviewer {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s <@%s> (%d/%d, %s)", w.Indicator, c.cfg.AgentIDs[w.Agent], w.ActiveTasks, w.MaxLoad, w.OnlineStatus))
		if w.Agent != exclude && !w.IsOffline && w.ActiveTasks < bestLoad {
			bestLoad = w.ActiveTasks
			bestName = w.Agent
		}
	}
	res := strings.Join(parts, " · ")
	if bestName != "" {
		res += fmt.Sprintf(" *(paling luang: **%s**)*", bestName)
	}
	return res
}
