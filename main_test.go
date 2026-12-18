package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"muse-router/internal/api"
	"muse-router/internal/config"
	"muse-router/internal/discord"
	"muse-router/internal/router"
	"muse-router/internal/store"
)

func setupTestEnv(t *testing.T, geminiURL string) (config.Config, *store.Store, *discord.Coordinator, *api.Server, *api.DryRunMessenger) {
	t.Helper()
	dir := t.TempDir()

	cfg := config.Config{
		ServerName:          "Muse Server",
		AgentIDs:            map[string]string{"freiren": "111", "budi": "222", "claude": "333"},
		IDToName:            map[string]string{"111": "freiren", "222": "budi", "333": "claude"},
		Aliases:             map[string]string{"freiren": "freiren", "frieren": "freiren", "budi": "budi", "999888": "budi", "claude": "claude", "cloude": "claude", "claouder": "claude", "111": "freiren", "222": "budi", "333": "claude"},
		AgentSkills:         map[string]string{"budi": "riset berita pasar cepat", "claude": "analisis koding arsitektur mendalam"},
		AgentTokens:         map[string]string{"freiren": "tok-freiren", "budi": "tok-budi", "claude": "tok-claude"},
		Reviewer:            "freiren",
		OwnerID:             "777",
		ReviewChan:          "5001",
		RoomChan:            "5002",
		APIToken:            "master-secret",
		HTTPAddr:            "127.0.0.1:0",
		DataDir:             dir,
		RemindEvery:         10 * time.Millisecond,
		MaxReminders:        2,
		MaxLoadPerAgent:     2,
		MaxRevisionRounds:   3,
		MaxSubtaskDepth:     2,
		MaxPendingProposals: 3,
		TriggerRetention:    time.Hour,
		GeminiModel:         "gemini-2.5-flash",
		GeminiBaseURL:       geminiURL,
		DryRun:              true,
	}
	if geminiURL != "" {
		cfg.GeminiAPIKey = "test-gemini-key"
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open sqlite store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dry := &api.DryRunMessenger{BotID: "9000"}
	rt := router.New(cfg)
	coord := discord.NewCoordinator(cfg, st, rt, dry)
	srv := api.NewServer(cfg, st, coord, dry, dry)
	return cfg, st, coord, srv, dry
}

func TestConfigAliasesAndTokenIsolation(t *testing.T) {
	if _, _, err := config.ParseAgentIDs("freiren:111,budi:222,claude:333"); err != nil {
		t.Fatalf("valid AGENT_IDS rejected: %v", err)
	}
	for _, bad := range []string{"freiren:abc", "budi", "budi:1,budi:2", "budi:1,claude:1", ""} {
		if _, _, err := config.ParseAgentIDs(bad); err == nil {
			t.Errorf("invalid AGENT_IDS %q accepted", bad)
		}
	}

	cfg, _, _, _, _ := setupTestEnv(t, "")
	for input, want := range map[string]string{
		"frieren":    "freiren",
		"Freiren":    "freiren",
		"cloude":     "claude",
		"@Claouder":  "claude",
		"<@!222>":    "budi",
		"<@&999888>": "budi", // Discord role mention mapped via alias
	} {
		got, ok := cfg.ResolveAgent(input)
		if !ok || got != want {
			t.Errorf("ResolveAgent(%q) = (%q, %v), want (%q, true)", input, got, ok, want)
		}
	}

	// Token isolation: budi cannot authenticate for claude's endpoints, master token works everywhere.
	if !cfg.ValidateAgentBearer("budi", "Bearer tok-budi") {
		t.Error("budi's own token should be valid for budi")
	}
	if cfg.ValidateAgentBearer("claude", "Bearer tok-budi") {
		t.Error("budi's token must NOT authenticate for claude")
	}
	if !cfg.ValidateAgentBearer("claude", "Bearer master-secret") {
		t.Error("master API_TOKEN should authenticate as admin fallback")
	}
}

func TestSQLiteLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	legacyJSON := `{
		"tasks": {
			"T-001": {
				"id": "T-001",
				"agent": "budi",
				"deskripsi": "tugas warisan v4",
				"status": "ditugaskan",
				"channel_id": "5002",
				"dibuat": "2026-12-15T10:00:00Z",
				"diperbarui": "2026-12-15T10:00:00Z"
			}
		},
		"triggers": {
			"budi": [{"id": "TRG-0001", "tipe": "tugas", "task_id": "T-001", "dibuat": "2026-12-15T10:00:00Z", "sudah_ack": false}]
		},
		"seq_hari": {"16122026": 3},
		"next_trig": 2
	}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacyJSON), 0600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open with legacy state.json: %v", err)
	}
	defer st.Close()

	task, err := st.GetTask("T-001")
	if err != nil || task == nil || task.Deskripsi != "tugas warisan v4" {
		t.Fatalf("legacy task not migrated properly: %+v (err=%v)", task, err)
	}
	pending, err := st.PendingTriggers("budi")
	if err != nil || len(pending) != 1 || pending[0].ID != "TRG-0001" {
		t.Fatalf("legacy trigger not migrated: %+v", pending)
	}
	newTr, err := st.AddTrigger("budi", store.TrigTugas, "T-001", "")
	if err != nil || newTr.ID != "TRG-0002" {
		t.Fatalf("expected next trigger TRG-0002 after migration, got %+v", newTr)
	}
}

func TestMandorFlowDelegationAndStopAll(t *testing.T) {
	_, st, coord, _, dry := setupTestEnv(t, "")

	// 1. Owner chat goes to Mandor (freiren) first, even when naming workers.
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID:        "m1",
		GuildID:   "g1",
		ChannelID: "1001",
		AuthorID:  "777", // owner
		Content:   "<@333> jam berapa di tokyo <@222> jam berapa di burundi",
	})

	tasks, err := st.ListTasks(false)
	if err != nil || len(tasks) != 1 || tasks[0].Agent != "freiren" {
		t.Fatalf("expected 1 mandor task for freiren, got %+v", tasks)
	}
	mandorID := tasks[0].ID

	// 2. Mandor Freiren delegates to claude and budi in #room-agent -> splits into 2 worker subtasks
	// AND auto-closes mandor task mandorID!
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID:          "m2",
		GuildID:     "g1",
		ChannelID:   "5002",
		AuthorID:    "111",
		AuthorIsBot: true,
		Content:     "[parent:" + mandorID + "] <@333> jam berapa di tokyo <@222> jam berapa di burundi",
	})

	tasks, _ = st.ListTasks(false)
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks (1 mandor + 2 workers), got %d (%+v)", len(tasks), tasks)
	}
	if tasks[0].Status != store.StatusSelesai {
		t.Errorf("mandor task should auto-close selesai upon [parent:%s] delegation, got %s", mandorID, tasks[0].Status)
	}
	if tasks[1].Agent != "claude" || tasks[1].ParentID != mandorID {
		t.Errorf("subtask[1] wrong: %+v", tasks[1])
	}
	if tasks[2].Agent != "budi" || tasks[2].ParentID != mandorID {
		t.Errorf("subtask[2] wrong: %+v", tasks[2])
	}

	_ = dry.Drain()
	// 3. "@Freiren stop semua tugas agent sekarang" -> cancels active tasks, does NOT create new task.
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID:        "m3",
		GuildID:   "g1",
		ChannelID: "1001",
		AuthorID:  "777",
		Content:   "<@111> stop semua tugas agent sekarang",
	})

	tasksAfter, _ := st.ListTasks(false)
	if len(tasksAfter) != 3 {
		t.Fatalf("stop-all must NOT create a new task, got %d tasks", len(tasksAfter))
	}
	for _, tk := range tasksAfter[1:] {
		if tk.Status != store.StatusDibatalkan {
			t.Errorf("expected worker task %s cancelled, got %s", tk.ID, tk.Status)
		}
	}
}

func TestGeminiBriefCorrectorAndMandorOfflineNotice(t *testing.T) {
	failGemini := false
	mockGemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-gemini-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		if failGemini {
			http.Error(w, `{"error":"quota exceeded"}`, http.StatusTooManyRequests)
			return
		}
		resp := map[string]any{
			"candidates": []map[string]any{
				{
					"content": map[string]any{
						"parts": []map[string]string{
							{"text": `{"intent":"assign_tasks","reason":"koreksi brief untuk mandor","brief":"freiren, suruh budi cek cuaca dan claude coding aplikasi kasir"}`},
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer mockGemini.Close()

	_, st, coord, srv, dry := setupTestEnv(t, mockGemini.URL)
	h := srv.Handler()

	// 1. Free-form typo message gets corrected by Gemini and sent to mandor freiren + displayed in #room-agent.
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "g-1", ChannelID: "1001", AuthorID: "777",
		Content: "fre suruh bud cek cuaca sm clod coding kasir",
	})
	tasks, _ := st.ListTasks(false)
	if len(tasks) != 1 || tasks[0].Agent != "freiren" || !strings.Contains(tasks[0].Deskripsi, "freiren, suruh budi cek cuaca") {
		t.Fatalf("expected Gemini brief routed to freiren, got %+v", tasks)
	}
	msgs := dry.Drain()
	foundRoomBrief := false
	for _, m := range msgs {
		if m.ChannelID == "5002" && strings.Contains(m.Content, "BRIEF MANDOR") {
			foundRoomBrief = true
		}
	}
	if !foundRoomBrief {
		t.Fatalf("expected corrected brief displayed in #room-agent (5002), got: %+v", msgs)
	}

	// 2. If only budi polls trigger.json while freiren has NOT polled -> freiren is offline (Option 2c):
	// Satpam must notify owner & NOT create a task!
	reqHB := httptest.NewRequest(http.MethodGet, "/agents/budi/trigger.json", nil)
	recHB := httptest.NewRecorder()
	h.ServeHTTP(recHB, reqHB)

	failGemini = true
	_ = dry.Drain()
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "g-2", ChannelID: "1001", AuthorID: "777",
		Content: "!tugas rangkum berita sore ini",
	})
	tasks2, _ := st.ListTasks(false)
	if len(tasks2) != 1 {
		t.Fatalf("expected task withheld when mandor freiren is offline, got %d tasks", len(tasks2))
	}
	offlineMsgs := dry.Drain()
	if len(offlineMsgs) == 0 || !strings.Contains(offlineMsgs[0].Content, "offline") {
		t.Fatalf("expected offline warning for owner (option 2c), got: %+v", offlineMsgs)
	}
}

func TestProposalApprovalWorkloadRerouteAndCallback(t *testing.T) {
	_, st, coord, srv, _ := setupTestEnv(t, "")
	httpHandler := srv.Handler()

	// Make claude busy first via mandor delegation.
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "p1", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "<@333> kerjakan modul utama",
	})

	// Budi proposes a task: "USUL @claude tarik data Q3"
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "p2", ChannelID: "5002", AuthorID: "222", AuthorIsBot: true,
		Content: "USUL @claude tarik data laporan Q3",
	})

	tasks, _ := st.ListTasks(false)
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	proposal := tasks[1]
	if proposal.Status != store.StatusMenungguIzin || proposal.Proposer != "budi" {
		t.Fatalf("proposal should wait for reviewer approval: %+v", proposal)
	}
	// Claude must NOT have received a trigger for the unapproved proposal yet!
	claudeTrigs, _ := st.PendingTriggers("claude")
	if len(claudeTrigs) != 1 { // only the first owner task
		t.Fatalf("claude should not be woken before ACC, triggers=%+v", claudeTrigs)
	}

	// Reviewer Freiren fetches /agents/freiren/task/{id} -> must include live workloads & verified_by_satpam!
	req := httptest.NewRequest(http.MethodGet, "/agents/freiren/task/"+proposal.ID, nil)
	req.Header.Set("Authorization", "Bearer tok-freiren")
	rec := httptest.NewRecorder()
	httpHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"workloads"`) || !strings.Contains(rec.Body.String(), `"verified_by_satpam":true`) {
		t.Fatalf("expected workload & verification metadata for reviewer: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Reviewer approves: "ACC <ID>"
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "p3", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "ACC " + proposal.ID,
	})
	claudeTrigs, _ = st.PendingTriggers("claude")
	if len(claudeTrigs) != 2 {
		t.Fatalf("claude should now receive trigger after ACC, got %+v", claudeTrigs)
	}

	// Claude finishes -> SELESAI <ID>, Reviewer approves -> LOLOS <ID> -> Budi must get subtugas_selesai callback!
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "p4", ChannelID: "5002", AuthorID: "333", AuthorIsBot: true,
		Content: "SELESAI " + proposal.ID,
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "p5", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "LOLOS " + proposal.ID,
	})

	budiTrigs, _ := st.PendingTriggers("budi")
	foundCallback := false
	for _, tr := range budiTrigs {
		if tr.Tipe == store.TrigSubtugasBeres && tr.TaskID == proposal.ID {
			foundCallback = true
		}
	}
	if !foundCallback {
		t.Fatalf("proposer budi did not receive subtugas_selesai callback trigger: %+v", budiTrigs)
	}
}

func TestKendalaStopsInfiniteReminderSpam(t *testing.T) {
	_, st, coord, _, dry := setupTestEnv(t, "")

	t1, _, err := st.CreateTask(store.Task{
		ID:        "T-004",
		Agent:     "freiren",
		Deskripsi: "uji kasus nyangkut 10 jam",
		Status:    store.StatusDitugaskan,
		ChannelID: "5002",
	}, "freiren", store.TrigTugas, "dibuat")
	if err != nil {
		t.Fatal(err)
	}

	// Reproduce exact phrasing from screenshot: "T-004 — kendala ditahan: tugas ini tetap tidak saya eksekusi..."
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "k1", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: t1.ID + " — kendala ditahan: menunggu konfirmasi bos",
	})

	updated, _ := st.GetTask("T-004")
	if updated.Status != store.StatusTerkendala {
		t.Fatalf("expected status terkendala, got %s", updated.Status)
	}

	_ = dry.Drain()
	time.Sleep(25 * time.Millisecond)
	coord.RunReminderTick()
	if msgs := dry.Drain(); len(msgs) != 0 {
		t.Fatalf("terkendala task must NOT emit reminder spam, got: %+v", msgs)
	}
}

func TestAntiEmbedSanitizerAndCleanPublish(t *testing.T) {
	raw := "Cek [OREUM](https://oreum.io/btc) dan https://btctiming.com/daily serta <https://already.wrapped/ok>."
	clean := discord.SanitizeExternalLinks(raw)
	want := "Cek [OREUM](<https://oreum.io/btc>) dan <https://btctiming.com/daily> serta <https://already.wrapped/ok>."
	if clean != want {
		t.Fatalf("SanitizeExternalLinks mismatch:\n got: %s\nwant: %s", clean, want)
	}

	_, _, _, srv, dry := setupTestEnv(t, "")
	h := srv.Handler()

	// Worker budi trying to publish directly to #review -> 403 Forbidden.
	reqWorker := httptest.NewRequest(http.MethodPost, "/agents/budi/publish",
		strings.NewReader(`{"task_id":"T-001","title":"Ringkasan","body":"isi","channel":"review"}`))
	reqWorker.Header.Set("Authorization", "Bearer tok-budi")
	recWorker := httptest.NewRecorder()
	h.ServeHTTP(recWorker, reqWorker)
	if recWorker.Code != http.StatusForbidden {
		t.Fatalf("worker publishing to #review expected 403, got %d", recWorker.Code)
	}

	// Reviewer freiren publishing to #review -> 200 OK with clean bulleted suppressed links!
	reqRev := httptest.NewRequest(http.MethodPost, "/agents/freiren/publish",
		strings.NewReader(`{"task_id":"16122026-0001","title":"BTC Turun 1.8%","body":"- Harga 44,673 USD\n- Support kunci 43,200","sources":["[OREUM](https://oreum.io/btc)","https://btctiming.com/daily"],"channel":"review"}`))
	reqRev.Header.Set("Authorization", "Bearer tok-freiren")
	recRev := httptest.NewRecorder()
	h.ServeHTTP(recRev, reqRev)
	if recRev.Code != http.StatusOK {
		t.Fatalf("reviewer publish failed: %d %s", recRev.Code, recRev.Body.String())
	}

	out := dry.Drain()
	if len(out) != 1 || out[0].ChannelID != "5001" {
		t.Fatalf("expected 1 message in #review (5001), got %+v", out)
	}
	if strings.Contains(out[0].Content, "](https://") || !strings.Contains(out[0].Content, "<https://btctiming.com/daily>") {
		t.Fatalf("published message still contains unsuppressed external links:\n%s", out[0].Content)
	}
}

func TestDraftCaptureSubmitAndAutoForwardLolosToReview(t *testing.T) {
	_, st, coord, _, dry := setupTestEnv(t, "")

	// Mandor assigns task to budi with reply context & attachment URL.
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID:             "d1",
		ChannelID:      "5002",
		AuthorID:       "111",
		AuthorIsBot:    true,
		Content:        "budi analisis grafik ini",
		ReplyContent:   "BTC menyentuh 44,673 USD pagi ini",
		AttachmentURLs: []string{"https://cdn.discordapp.com/attachments/1/2/chart.png"},
	})
	tasks, _ := st.ListTasks(false)
	if len(tasks) != 1 || !strings.Contains(tasks[0].Deskripsi, "BTC menyentuh 44,673") || !strings.Contains(tasks[0].Deskripsi, "chart.png") {
		t.Fatalf("reply & attachment context not enriched: %+v", tasks)
	}
	taskID := tasks[0].ID

	// Budi posts draft in #room-agent, then posts "SELESAI <ID>".
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "d2", ChannelID: "5002", AuthorID: "222", AuthorIsBot: true,
		Content: "Draf Budi: Support BTC kuat di 43,200 dengan sumber https://oreum.io/btc",
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "d3", ChannelID: "5002", AuthorID: "222", AuthorIsBot: true,
		Content: "SELESAI " + taskID,
	})

	saved, _ := st.GetTask(taskID)
	if !strings.Contains(saved.HasilKerja, "Draf Budi: Support BTC kuat") {
		t.Fatalf("expected HasilKerja captured automatically from agent draft, got: %q", saved.HasilKerja)
	}

	_ = dry.Drain()
	// Reviewer Freiren replies "LOLOS <ID>\n<clean summary with bare link>" -> Satpam must auto-forward clean zero-embed card to #review (5001)!
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "d4", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "LOLOS " + taskID + "\n- BTC stabil di atas support $43.200\n- Sumber: [OREUM](https://oreum.io/btc)",
	})

	msgs := dry.Drain()
	foundReview := false
	for _, m := range msgs {
		if m.ChannelID == "5001" {
			foundReview = true
			if !strings.Contains(m.Content, "(<https://oreum.io/btc>)") {
				t.Fatalf("auto-forwarded #review message did not suppress link embed:\n%s", m.Content)
			}
		}
	}
	if !foundReview {
		t.Fatalf("expected Satpam to auto-forward summary to #review (5001), got: %+v", msgs)
	}
}

func TestOverloadQueueHeartbeatAndSchedule(t *testing.T) {
	_, st, coord, srv, dry := setupTestEnv(t, "")
	h := srv.Handler()

	// 1. Heartbeat test: both freiren & budi poll trigger.json -> claude (never polled) is treated as offline!
	for _, ag := range []string{"freiren", "budi"} {
		reqHB := httptest.NewRequest(http.MethodGet, "/agents/"+ag+"/trigger.json", nil)
		recHB := httptest.NewRecorder()
		h.ServeHTTP(recHB, reqHB)
		if recHB.Code != http.StatusOK {
			t.Fatalf("trigger.json failed for %s: %d", ag, recHB.Code)
		}
	}

	// Mandor delegates 2 tasks to online budi, then 3rd task beyond MaxLoadPerAgent=2 must enter StatusAntrean!
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "q1", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "budi tugas pertama",
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "q2", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "budi tugas kedua",
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "q3", ChannelID: "5002", AuthorID: "111", AuthorIsBot: true,
		Content: "budi tugas ketiga masuk antrean",
	})

	tasks, _ := st.ListTasks(false)
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(tasks))
	}
	if tasks[0].Agent != "budi" || tasks[1].Agent != "budi" {
		t.Fatalf("expected tasks routed to online budi, got %s and %s", tasks[0].Agent, tasks[1].Agent)
	}
	if tasks[2].Status != store.StatusAntrean {
		t.Fatalf("expected 3rd task beyond MaxLoadPerAgent=2 to enter StatusAntrean, got %s", tasks[2].Status)
	}

	// Budi completes task[0] via HTTP /submit with mark_done=true -> task[2] must auto-dequeue to StatusDitugaskan!
	reqSub := httptest.NewRequest(http.MethodPost, "/agents/budi/submit",
		strings.NewReader(`{"task_id":"`+tasks[0].ID+`","result":"hasil tugas 1","mark_done":true}`))
	reqSub.Header.Set("Authorization", "Bearer tok-budi")
	recSub := httptest.NewRecorder()
	h.ServeHTTP(recSub, reqSub)
	if recSub.Code != http.StatusOK {
		t.Fatalf("/submit failed: %d %s", recSub.Code, recSub.Body.String())
	}

	dequeued, _ := st.GetTask(tasks[2].ID)
	if dequeued.Status != store.StatusDitugaskan {
		t.Fatalf("expected queued task %s to auto-dispatch to ditugaskan, got %s", dequeued.ID, dequeued.Status)
	}

	// 2. Daily Schedule (!jadwal) test:
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "s1", ChannelID: "5002", AuthorID: "777",
		Content: "!jadwal tambah 07:30 budi ringkas BTC pagi",
	})
	schedTime, _ := time.Parse("2006-01-02 15:04", "2026-12-17 07:30")
	coord.RunScheduleTick(context.Background(), schedTime)

	allTasks, _ := st.ListTasks(false)
	if len(allTasks) != 4 || !strings.Contains(allTasks[3].Deskripsi, "ringkas BTC pagi") {
		t.Fatalf("expected scheduled task fired at 07:30, got tasks: %+v", allTasks)
	}
	// Second tick on same day must NOT duplicate!
	coord.RunScheduleTick(context.Background(), schedTime)
	allTasks2, _ := st.ListTasks(false)
	if len(allTasks2) != 4 {
		t.Fatalf("schedule fired twice on same day: %d tasks", len(allTasks2))
	}

	// 3. !summary, !detail, and !help commands:
	_ = dry.Drain()
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "cmd-1", ChannelID: "1001", AuthorID: "777", Content: "!summary",
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "cmd-2", ChannelID: "1001", AuthorID: "777", Content: "!detail " + tasks[0].ID,
	})
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "cmd-3", ChannelID: "1001", AuthorID: "777", Content: "!help",
	})
	cmdMsgs := dry.Drain()
	if len(cmdMsgs) != 3 ||
		!strings.Contains(cmdMsgs[0].Content, "Yang Sedang Dikerjakan") ||
		!strings.Contains(cmdMsgs[1].Content, "Detail `"+tasks[0].ID+"`") ||
		!strings.Contains(cmdMsgs[2].Content, "Daftar Perintah") {
		t.Fatalf("!summary / !detail / !help output unexpected: %+v", cmdMsgs)
	}
}

func TestAckAnnouncementMilestoneAndStatusTicks(t *testing.T) {
	cfg, st, coord, srv, dry := setupTestEnv(t, "")
	cfg.AckWarnAfter = 10 * time.Millisecond
	coord = discord.NewCoordinator(cfg, st, router.New(cfg), dry)
	srv = api.NewServer(cfg, st, coord, dry, dry)
	h := srv.Handler()

	// 1. Create a task for freiren (Mandor) via owner message
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "m-ack-1", ChannelID: "1001", AuthorID: "777",
		Content: "@freiren rangkum berita pasar pagi",
	})
	_ = dry.Drain()

	tasks, _ := st.ListTasks(false)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	taskID := tasks[0].ID

	// 2. Un-acked warning fires once after AckWarnAfter
	time.Sleep(15 * time.Millisecond)
	coord.RunAckWarnTick()
	warnMsgs := dry.Drain()
	if len(warnMsgs) != 1 || !strings.Contains(warnMsgs[0].Content, "⏳ `"+taskID+"` belum di-ack <@111>") {
		t.Fatalf("expected ack warning message, got %+v", warnMsgs)
	}
	// Second tick must NOT repeat the same ack warning
	coord.RunAckWarnTick()
	if again := dry.Drain(); len(again) != 0 {
		t.Fatalf("ack warning should fire at most once, got %+v", again)
	}

	// 3. Agent acks trigger via HTTP -> Satpam posts "mulai mengerjakan" to #room-agent
	trigs, err := st.PendingTriggers("freiren")
	if err != nil || len(trigs) != 1 {
		t.Fatalf("expected 1 pending trigger for freiren, got %d (err=%v)", len(trigs), err)
	}
	ackReq := httptest.NewRequest(http.MethodPost, "/agents/freiren/ack", strings.NewReader(`{"trigger_id":"`+trigs[0].ID+`"}`))
	ackReq.Header.Set("Authorization", "Bearer tok-freiren")
	ackRec := httptest.NewRecorder()
	h.ServeHTTP(ackRec, ackReq)
	if ackRec.Code != http.StatusOK {
		t.Fatalf("ack HTTP failed: %d %s", ackRec.Code, ackRec.Body.String())
	}
	ackMsgs := dry.Drain()
	if len(ackMsgs) != 1 || ackMsgs[0].ChannelID != "5002" || !strings.Contains(ackMsgs[0].Content, "▶️ freiren mulai mengerjakan `"+taskID+"`") {
		t.Fatalf("expected start announcement in #room-agent, got %+v", ackMsgs)
	}

	// 4. Agent posts MILESTONE -> recorded and included in 5-minute status summary
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "m-ms-1", ChannelID: "5002", AuthorID: "111",
		Content: "MILESTONE " + taskID + ": naskah selesai, render jalan",
	})
	coord.RunStatusTick(time.Now())
	statusMsgs := dry.Drain()
	if len(statusMsgs) != 1 || !strings.Contains(statusMsgs[0].Content, "📊 ") ||
		!strings.Contains(statusMsgs[0].Content, taskID+" freiren: dikerjakan") ||
		!strings.Contains(statusMsgs[0].Content, "milestone: naskah selesai, render jalan") {
		t.Fatalf("unexpected 5-minute status summary: %+v", statusMsgs)
	}

	// 5. Complete the task -> status summary stops automatically
	coord.HandleIncoming(context.Background(), discord.IncomingMessage{
		ID: "m-done-1", ChannelID: "5002", AuthorID: "111",
		Content: "SELESAI " + taskID,
	})
	_ = dry.Drain()
	coord.RunStatusTick(time.Now())
	if afterDone := dry.Drain(); len(afterDone) != 0 {
		t.Fatalf("expected no status summary when no active tasks remain, got %+v", afterDone)
	}
}

