package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"muse-router/internal/config"
	"muse-router/internal/store"
)

// IntentType describes what the owner's message intends to do.
type IntentType string

const (
	IntentAssign   IntentType = "assign_tasks"
	IntentStopAll  IntentType = "stop_all"
	IntentStatus   IntentType = "status"
	IntentWorkload IntentType = "workload"
	IntentIgnore   IntentType = "ignore"
)

// TaskAssignment is a single routed task ready to be created.
type TaskAssignment struct {
	Agent       string `json:"agent"`
	Description string `json:"description"`
	Via         string `json:"via"` // deterministic | gemini | fallback_workload
}

// Decision is the output of Router.RouteOwnerMessage.
type Decision struct {
	Intent IntentType       `json:"intent"`
	Tasks  []TaskAssignment `json:"tasks,omitempty"`
	Reason string           `json:"reason,omitempty"`
}

// Router combines fast deterministic parsing, Gemini Flash intent/workload routing,
// and a zero-downtime workload-aware fallback.
type Router struct {
	cfg    config.Config
	client *http.Client
}

// New creates a new Hybrid Smart Router.
func New(cfg config.Config) *Router {
	return &Router{
		cfg: cfg,
		client: &http.Client{
			Timeout: 8 * time.Second,
		},
	}
}

var (
	reMentionTag = regexp.MustCompile(`<@[!&]?\d+>`)
	reStopAll    = regexp.MustCompile(`(?i)\b(stop|hentikan|batalkan|cancel|matikan)\s+(semua|seluruh)\s+(tugas|task|kerjaan|pekerjaan|agent|antrean)\b`)
)

// RouteOwnerMessage analyzes a non-protocol owner message (or !tugas body) and returns a routing Decision.
// explicitCommand is true when the user typed "!tugas ..." explicitly.
func (r *Router) RouteOwnerMessage(ctx context.Context, rawText string, satpamBotID string, workloads []store.AgentWorkload, explicitCommand bool) Decision {
	text := strings.TrimSpace(rawText)
	if text == "" {
		return Decision{Intent: IntentIgnore}
	}

	// Strip "!tugas" prefix if present.
	if strings.HasPrefix(strings.ToLower(text), "!tugas") {
		text = strings.TrimSpace(text[len("!tugas"):])
		explicitCommand = true
		if text == "" {
			return Decision{Intent: IntentIgnore, Reason: "deskripsi tugas kosong"}
		}
	}

	// Strip mention of Satpam itself if the owner tagged @Satpam.
	if satpamBotID != "" {
		satpamTags := []string{"<@" + satpamBotID + ">", "<@!" + satpamBotID + ">"}
		for _, tag := range satpamTags {
			if strings.Contains(text, tag) {
				text = strings.TrimSpace(strings.ReplaceAll(text, tag, ""))
				explicitCommand = true
			}
		}
	}

	// 1. Check natural "stop semua tugas" BEFORE creating any task!
	// Fixes bug where "@Freiren stop semua tugas agent sekarang" became a new task.
	cleanedForControl := strings.TrimSpace(reMentionTag.ReplaceAllString(text, ""))
	if reStopAll.MatchString(cleanedForControl) {
		return Decision{
			Intent: IntentStopAll,
			Reason: "deteksi perintah hentikan semua tugas",
		}
	}

	// 2. Deterministic multi-agent / direct-name parser:
	// Handles:
	//   - "@Claude jam berapa di tokyo @Budi jam berapa di burundi" -> 2 tasks!
	//   - "budi cek ihsg hari ini" -> 1 task for budi
	//   - "cloude analisis kode ini" -> 1 task for claude
	segments := r.parseAgentSegments(text)
	if len(segments) > 0 {
		// Double-check none of the segments is actually a stop-all command.
		for _, seg := range segments {
			if reStopAll.MatchString(seg.Description) {
				return Decision{Intent: IntentStopAll, Reason: "deteksi perintah hentikan semua tugas"}
			}
		}
		return Decision{
			Intent: IntentAssign,
			Tasks:  segments,
			Reason: "penugasan langsung ke nama/mention agent",
		}
	}

	// 3. No agent explicitly named in the message.
	// If Gemini API key is configured, let Gemini analyze intent & pick the best available agent by skill + workload.
	if r.cfg.GeminiAPIKey != "" {
		dec, err := r.callGemini(ctx, text, workloads, explicitCommand)
		if err == nil && dec.Intent != "" {
			if dec.Intent == IntentAssign && len(dec.Tasks) == 0 {
				// Gemini wanted to assign but didn't return valid tasks -> fallback.
			} else {
				return dec
			}
		}
	}

	// 4. Deterministic Fallback (when Gemini key is empty or API is rate-limited/offline):
	if !explicitCommand {
		// Do not turn random unmentioned chat into tasks when LLM is disabled.
		return Decision{Intent: IntentIgnore, Reason: "tanpa nama agent dan tanpa !tugas"}
	}

	agent := r.pickFallbackAgent(text, workloads)
	return Decision{
		Intent: IntentAssign,
		Tasks: []TaskAssignment{
			{
				Agent:       agent,
				Description: text,
				Via:         "fallback_workload",
			},
		},
		Reason: "fallback otomatis berdasarkan skill & beban terendah",
	}
}

// parseAgentSegments extracts one or more (agent, description) pairs in the exact order they appear in text.
func (r *Router) parseAgentSegments(text string) []TaskAssignment {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return nil
	}

	type hit struct {
		idx   int
		agent string
	}
	var hits []hit

	for i, tok := range fields {
		isExplicitTag := strings.HasPrefix(tok, "<@") || strings.HasPrefix(tok, "@")
		// Allow plain text agent name (without @) at message start or right after punctuation/conjunction.
		isBoundaryPlain := i == 0
		if !isBoundaryPlain && i > 0 {
			prev := strings.ToLower(fields[i-1])
			if strings.HasSuffix(prev, ",") || strings.HasSuffix(prev, ";") || strings.HasSuffix(prev, ".") ||
				prev == "dan" || prev == "lalu" || prev == "&" {
				isBoundaryPlain = true
			}
		}
		if !isExplicitTag && !isBoundaryPlain {
			continue
		}
		if agent, ok := r.cfg.ResolveAgent(tok); ok {
			// Ensure plain word at start isn't the ONLY word with empty task (handled below).
			hits = append(hits, hit{idx: i, agent: agent})
		}
	}

	if len(hits) == 0 {
		return nil
	}

	var out []TaskAssignment
	for idx, h := range hits {
		start := h.idx + 1
		end := len(fields)
		if idx+1 < len(hits) {
			end = hits[idx+1].idx
		}
		if start >= end {
			continue
		}
		desc := strings.TrimSpace(strings.Join(fields[start:end], " "))
		desc = strings.Trim(desc, ",;")
		desc = strings.TrimSpace(desc)
		if desc == "" {
			continue
		}
		out = append(out, TaskAssignment{
			Agent:       h.agent,
			Description: desc,
			Via:         "deterministic",
		})
	}
	return out
}

func (r *Router) pickFallbackAgent(text string, workloads []store.AgentWorkload) string {
	workers := r.cfg.WorkerAgents()
	if len(workers) == 0 {
		return r.cfg.Reviewer
	}

	wlMap := map[string]store.AgentWorkload{}
	for _, w := range workloads {
		wlMap[w.Agent] = w
	}

	lower := strings.ToLower(text)
	bestAgent := ""
	bestScore := -1_000_000

	for _, name := range workers {
		w := wlMap[name]
		// Base score strongly prefers idle/low-load workers and penalizes overloaded ones.
		score := -w.ActiveTasks * 100
		if w.ActiveTasks >= r.cfg.MaxLoadPerAgent {
			score -= 500
		}
		// Bonus for matching words in AGENT_SKILLS.
		if skill, ok := r.cfg.AgentSkills[name]; ok && skill != "" {
			for _, kw := range strings.FieldsFunc(strings.ToLower(skill), func(r rune) bool {
				return r == ' ' || r == ',' || r == '&' || r == '/' || r == '-'
			}) {
				if len(kw) >= 3 && strings.Contains(lower, kw) {
					score += 40
				}
			}
		}
		if bestAgent == "" || score > bestScore {
			bestAgent = name
			bestScore = score
		}
	}
	return bestAgent
}

// ---------- Gemini REST Client ----------

type geminiResponseSchema struct {
	Intent string `json:"intent"`
	Reason string `json:"reason"`
	Tasks  []struct {
		Agent       string `json:"agent"`
		Description string `json:"description"`
	} `json:"tasks"`
}

func (r *Router) callGemini(ctx context.Context, userMessage string, workloads []store.AgentWorkload, explicitCommand bool) (Decision, error) {
	var agentInfo strings.Builder
	for _, w := range workloads {
		role := "pekerja"
		if w.IsReviewer {
			role = "reviewer/koordinator"
		}
		skill := r.cfg.AgentSkills[w.Agent]
		if skill == "" {
			skill = "tugas umum"
		}
		fmt.Fprintf(&agentInfo, "- %s (%s): beban_aktif=%d/%d (%s), keahlian=%s\n",
			w.Agent, role, w.ActiveTasks, w.MaxLoad, w.StatusLabel, skill)
	}

	sysPrompt := fmt.Sprintf(`Kamu adalah router tugas cerdas untuk server Discord "%s".
Daftar agent terdaftar dan beban kerja saat ini:
%s
Aturan routing:
1. Pilih intent dari: "assign_tasks", "stop_all", "status", "workload", atau "ignore".
2. Jika pesan meminta menghentikan/membatalkan semua tugas, pilih "stop_all".
3. Jika pesan menanyakan status daftar tugas, pilih "status". Jika menanyakan beban/siapa yang kosong, pilih "workload".
4. Jika pesan hanya sapaan/obrolan santai yang bukan perintah kerja (dan explicit_command=false), pilih "ignore".
5. Jika pesan berisi 1 atau lebih tugas kerja, pilih "assign_tasks":
   - Utamakan agent pekerja (bukan reviewer %q) kecuali tugas memang khusus meminta review/koordinasi.
   - WAJIB pertimbangkan beban_aktif: pilih pekerja yang sesuai keahlian DAN paling kosong (hindari agent berstatus "penuh" bila ada pekerja lain yang lebih kosong).
   - Bila pesan berisi beberapa tugas berbeda sekaligus, pecah ke dalam array "tasks".
   - Tulis "description" singkat, jelas, berbahasa Indonesia tanpa menambah instruksi mengada-ada.
Balas HANYA dalam JSON valid dengan struktur:
{"intent":"assign_tasks|stop_all|status|workload|ignore","reason":"alasan singkat","tasks":[{"agent":"nama_agent","description":"isi tugas"}]}`,
		r.cfg.ServerName, agentInfo.String(), r.cfg.Reviewer)

	userPayload := fmt.Sprintf("explicit_command=%v\npesan_owner: %s", explicitCommand, userMessage)

	reqBody := map[string]any{
		"systemInstruction": map[string]any{
			"parts": []map[string]string{{"text": sysPrompt}},
		},
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": userPayload}},
			},
		},
		"generationConfig": map[string]any{
			"responseMimeType": "application/json",
			"temperature":      0.1,
		},
	}

	rawJSON, err := json.Marshal(reqBody)
	if err != nil {
		return Decision{}, err
	}

	endpoint := fmt.Sprintf("%s/models/%s:generateContent", r.cfg.GeminiBaseURL, r.cfg.GeminiModel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawJSON))
	if err != nil {
		return Decision{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", r.cfg.GeminiAPIKey)

	resp, err := r.client.Do(req)
	if err != nil {
		return Decision{}, err
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return Decision{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Decision{}, fmt.Errorf("gemini HTTP %d: %s", resp.StatusCode, store.TruncateRunes(string(bodyBytes), 200))
	}

	var apiResp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(bodyBytes, &apiResp); err != nil {
		return Decision{}, err
	}
	if len(apiResp.Candidates) == 0 || len(apiResp.Candidates[0].Content.Parts) == 0 {
		return Decision{}, fmt.Errorf("respons gemini kosong")
	}

	textOut := strings.TrimSpace(apiResp.Candidates[0].Content.Parts[0].Text)
	textOut = strings.TrimPrefix(textOut, "```json")
	textOut = strings.TrimPrefix(textOut, "```")
	textOut = strings.TrimSuffix(textOut, "```")
	textOut = strings.TrimSpace(textOut)

	var parsed geminiResponseSchema
	if err := json.Unmarshal([]byte(textOut), &parsed); err != nil {
		return Decision{}, fmt.Errorf("parse JSON gemini: %w", err)
	}

	dec := Decision{
		Intent: IntentType(parsed.Intent),
		Reason: parsed.Reason,
	}
	for _, item := range parsed.Tasks {
		desc := strings.TrimSpace(item.Description)
		if desc == "" {
			continue
		}
		agent, ok := r.cfg.ResolveAgent(item.Agent)
		if !ok {
			agent = r.pickFallbackAgent(desc, workloads)
		}
		dec.Tasks = append(dec.Tasks, TaskAssignment{
			Agent:       agent,
			Description: desc,
			Via:         "gemini",
		})
	}
	return dec, nil
}
