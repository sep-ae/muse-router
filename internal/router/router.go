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
	Original    string `json:"original,omitempty"`
	Via         string `json:"via"` // mandor_gemini | mandor_fallback | deterministic
}

// Decision is the output of Router.RouteOwnerMessage.
type Decision struct {
	Intent IntentType       `json:"intent"`
	Tasks  []TaskAssignment `json:"tasks,omitempty"`
	Reason string           `json:"reason,omitempty"`
}

// Router combines fast deterministic control/intent checks, Gemini Flash brief correction
// for the mandor (Freiren), and a zero-downtime deterministic fallback.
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

// RouteOwnerMessage analyzes an owner message and routes work tasks to the mandor/reviewer (Freiren)
// after normalizing typos/abbreviations via Gemini (with deterministic fallback).
func (r *Router) RouteOwnerMessage(ctx context.Context, rawText string, satpamBotID string, workloads []store.AgentWorkload, explicitCommand bool) Decision {
	text := strings.TrimSpace(rawText)
	if text == "" {
		return Decision{Intent: IntentIgnore}
	}

	if strings.HasPrefix(strings.ToLower(text), "!tugas") {
		text = strings.TrimSpace(text[len("!tugas"):])
		explicitCommand = true
		if text == "" {
			return Decision{Intent: IntentIgnore, Reason: "deskripsi tugas kosong"}
		}
	}

	if satpamBotID != "" {
		satpamTags := []string{"<@" + satpamBotID + ">", "<@!" + satpamBotID + ">"}
		for _, tag := range satpamTags {
			if strings.Contains(text, tag) {
				text = strings.TrimSpace(strings.ReplaceAll(text, tag, ""))
				explicitCommand = true
			}
		}
	}

	// 1. Instant deterministic stop-all check (never wakes up Freiren).
	cleanedForControl := strings.TrimSpace(reMentionTag.ReplaceAllString(text, ""))
	if reStopAll.MatchString(cleanedForControl) {
		return Decision{
			Intent: IntentStopAll,
			Reason: "deteksi perintah hentikan semua tugas",
		}
	}

	// Replace Discord <@ID> tags with readable @name before sending to Gemini / Mandor.
	normalizedText := r.replaceMentionsWithNames(text)

	// 2. Ask Gemini to classify intent (ignore / status / workload / stop_all / assign_tasks)
	// and lightly correct typos/abbreviations into a clean brief for Freiren.
	if r.cfg.GeminiAPIKey != "" {
		dec, err := r.callGeminiMandor(ctx, normalizedText, workloads, explicitCommand)
		if err == nil && dec.Intent != "" {
			if dec.Intent == IntentAssign && len(dec.Tasks) > 0 {
				dec.Tasks[0].Original = normalizedText
				return dec
			}
			if dec.Intent != IntentAssign {
				return dec
			}
		}
	}

	// 3. Deterministic Fallback (if Gemini is disabled or rate-limited):
	if explicitCommand || r.mentionsAnyKnownAgent(text) {
		return Decision{
			Intent: IntentAssign,
			Tasks: []TaskAssignment{
				{
					Agent:       r.cfg.Reviewer,
					Description: r.normalizeNamesLocally(normalizedText),
					Original:    normalizedText,
					Via:         "mandor_fallback",
				},
			},
			Reason: "diteruskan ke mandor " + r.cfg.Reviewer + " (fallback)",
		}
	}

	return Decision{Intent: IntentIgnore, Reason: "tanpa nama agent dan tanpa !tugas"}
}

// ParseMandorDelegations parses messages sent BY the mandor/reviewer (e.g. Freiren)
// to dispatch 1 or more sub-tasks directly to worker agents:
// Example: "@budi cek cuaca @claude coding aplikasi kasir" -> 2 tasks.
func (r *Router) ParseMandorDelegations(text string) []TaskAssignment {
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
		if agent, ok := r.cfg.ResolveAgent(tok); ok && agent != r.cfg.Reviewer {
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
			Via:         "delegasi_mandor",
		})
	}
	return out
}

func (r *Router) mentionsAnyKnownAgent(text string) bool {
	fields := strings.Fields(text)
	for i, tok := range fields {
		isExplicitTag := strings.HasPrefix(tok, "<@") || strings.HasPrefix(tok, "@")
		if isExplicitTag || i == 0 {
			if _, ok := r.cfg.ResolveAgent(tok); ok {
				return true
			}
		}
	}
	return false
}

func (r *Router) replaceMentionsWithNames(text string) string {
	return reMentionTag.ReplaceAllStringFunc(text, func(tag string) string {
		if ag, ok := r.cfg.ResolveAgent(tag); ok {
			return "@" + ag
		}
		return tag
	})
}

func (r *Router) normalizeNamesLocally(text string) string {
	fields := strings.Fields(text)
	for i, tok := range fields {
		if ag, ok := r.cfg.ResolveAgent(tok); ok {
			if strings.HasPrefix(tok, "@") || strings.HasPrefix(tok, "<@") {
				fields[i] = "@" + ag
			} else {
				fields[i] = ag
			}
		}
	}
	return strings.Join(fields, " ")
}

// ---------- Gemini REST Client (Brief Corrector & Intent Classifier) ----------

type geminiMandorSchema struct {
	Intent string `json:"intent"`
	Reason string `json:"reason"`
	Brief  string `json:"brief"`
}

func (r *Router) callGeminiMandor(ctx context.Context, userMessage string, workloads []store.AgentWorkload, explicitCommand bool) (Decision, error) {
	var models []string
	for _, m := range strings.Split(r.cfg.GeminiModel, ",") {
		m = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m), "models/"))
		if m != "" {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		models = []string{"gemini-3.5-flash-lite"}
	}

	var lastErr error
	for _, modelName := range models {
		dec, err := r.callSingleMandorModel(ctx, modelName, userMessage, workloads, explicitCommand)
		if err == nil {
			return dec, nil
		}
		lastErr = err
	}
	return Decision{}, lastErr
}

func (r *Router) callSingleMandorModel(ctx context.Context, modelName, userMessage string, workloads []store.AgentWorkload, explicitCommand bool) (Decision, error) {
	var teamInfo strings.Builder
	for _, w := range workloads {
		role := "pekerja"
		if w.IsReviewer {
			role = "mandor & reviewer"
		}
		skill := r.cfg.AgentSkills[w.Agent]
		if skill == "" {
			skill = "umum"
		}
		fmt.Fprintf(&teamInfo, "- %s (%s): koneksi=%s, beban=%d/%d, keahlian=%s\n",
			w.Agent, role, w.OnlineStatus, w.ActiveTasks, w.MaxLoad, skill)
	}

	sysPrompt := fmt.Sprintf(`Kamu adalah korektor kalimat & klasifikasi intent untuk bot Discord "%s".
Mandor & reviewer tim adalah "%s". Pekerja adalah agent lain di tim.
Daftar tim saat ini:
%s
Tugasmu HANYA dua hal:
1. Tentukan intent pesan owner:
   - "stop_all": meminta hentikan/batalkan semua tugas aktif.
   - "status": menanyakan daftar status tugas atau mengecek kondisi agent (misal "cek freiren", "status tugas").
   - "workload": menanyakan siapa yang kosong/sibuk atau beban kerja agent.
   - "ignore": sapaan santai/obrolan biasa (misal "hai", "pagi", "oke") dan explicit_command=false.
   - "assign_tasks": semua pesan yang berisi instruksi kerja, riset, coding, atau suruhan ke agent.
2. Jika intent = "assign_tasks", perbaiki HANYA ejaan, singkatan, dan nama agent agar menjadi "brief" yang jelas dan rapi untuk mandor "%s":
   - Perbaiki singkatan/typo nama agent (misal: "fre"/"frieren" -> "freiren", "clod"/"cloude" -> "claude", "bud" -> "budi").
   - JANGAN mengubah maksud, JANGAN menghilangkan nama pekerja yang disebut bos (karena mandor yang akan memutuskan membagi atau mengalihkannya sesuai beban).
   - JANGAN menambah instruksi baru yang tidak diminta bos.

Balas HANYA dalam JSON valid:
{"intent":"assign_tasks|stop_all|status|workload|ignore","reason":"alasan singkat","brief":"kalimat brief yang sudah rapi untuk mandor"}`,
		r.cfg.ServerName, r.cfg.Reviewer, teamInfo.String(), r.cfg.Reviewer)

	userPayload := fmt.Sprintf("explicit_command=%v\npesan_owner: %s", explicitCommand, userMessage)

	var reqBody map[string]any
	if strings.HasPrefix(strings.ToLower(modelName), "gemma-") {
		reqBody = map[string]any{
			"contents": []map[string]any{
				{
					"role":  "user",
					"parts": []map[string]string{{"text": sysPrompt + "\n\n" + userPayload}},
				},
			},
			"generationConfig": map[string]any{
				"temperature": 0.1,
			},
		}
	} else {
		reqBody = map[string]any{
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
	}

	rawJSON, err := json.Marshal(reqBody)
	if err != nil {
		return Decision{}, err
	}

	endpoint := fmt.Sprintf("%s/models/%s:generateContent", r.cfg.GeminiBaseURL, modelName)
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
	if start := strings.Index(textOut, "{"); start >= 0 {
		if end := strings.LastIndex(textOut, "}"); end > start {
			textOut = textOut[start : end+1]
		}
	}

	var parsed geminiMandorSchema
	if err := json.Unmarshal([]byte(textOut), &parsed); err != nil {
		return Decision{}, fmt.Errorf("parse JSON gemini: %w", err)
	}

	dec := Decision{
		Intent: IntentType(parsed.Intent),
		Reason: parsed.Reason,
	}
	if dec.Intent == IntentAssign {
		brief := strings.TrimSpace(parsed.Brief)
		if brief == "" {
			brief = userMessage
		}
		dec.Tasks = []TaskAssignment{
			{
				Agent:       r.cfg.Reviewer,
				Description: brief,
				Original:    userMessage,
				Via:         "mandor_gemini",
			},
		}
	}
	return dec, nil
}
