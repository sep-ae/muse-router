package config

import (
	"bufio"
	"crypto/subtle"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime settings for Muse Router.
type Config struct {
	ServerName          string
	SatpamToken         string
	AgentIDs            map[string]string // canonical name -> Discord bot user ID
	IDToName            map[string]string // Discord bot user ID -> canonical name
	Aliases             map[string]string // alias / typo / role ID -> canonical name
	AgentSkills         map[string]string // canonical name -> short skill description
	AgentTokens         map[string]string // canonical name -> dedicated API token (optional)
	Reviewer            string
	OwnerID             string
	ReviewChan          string // #review: clean final output only
	RoomChan            string // #room-agent: workspace, drafts, protocol chatter
	APIToken            string // master / fallback Bearer token
	HTTPAddr            string
	DataDir             string
	RemindEvery         time.Duration
	MaxReminders        int
	MaxLoadPerAgent     int
	MaxRevisionRounds   int
	MaxSubtaskDepth     int
	MaxPendingProposals int
	TriggerRetention    time.Duration
	HeartbeatTimeout    time.Duration
	GeminiAPIKey        string
	GeminiModel         string
	GeminiBaseURL       string
	DryRun              bool
}

// LoadDotEnv loads key=value pairs from path if the file exists, without
// overriding environment variables that are already set in the process.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.TrimSpace(kv[0])
		v := strings.TrimSpace(kv[1])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" && os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
	return sc.Err()
}

// Load reads and validates configuration from environment variables.
func Load(dryRun bool) (Config, error) {
	c := Config{
		ServerName:          envOr("SERVER_NAME", "Area 51"),
		SatpamToken:         strings.TrimSpace(os.Getenv("SATPAM_TOKEN")),
		AgentIDs:            map[string]string{},
		IDToName:            map[string]string{},
		Aliases:             map[string]string{},
		AgentSkills:         map[string]string{},
		AgentTokens:         map[string]string{},
		Reviewer:            strings.ToLower(strings.TrimSpace(envOr("REVIEWER", "freiren"))),
		OwnerID:             strings.TrimSpace(os.Getenv("OWNER_ID")),
		ReviewChan:          strings.TrimSpace(os.Getenv("REVIEW_CHANNEL_ID")),
		RoomChan:            strings.TrimSpace(os.Getenv("ROOM_CHANNEL_ID")),
		APIToken:            strings.TrimSpace(os.Getenv("API_TOKEN")),
		HTTPAddr:            envOr("HTTP_ADDR", "127.0.0.1:8091"),
		DataDir:             envOr("DATA_DIR", "/mnt/data/area51"),
		MaxReminders:        envInt("MAX_REMINDERS", 3, 1),
		MaxLoadPerAgent:     envInt("MAX_LOAD_PER_AGENT", 3, 1),
		MaxRevisionRounds:   envInt("MAX_REVISION_ROUNDS", 3, 1),
		MaxSubtaskDepth:     envInt("MAX_SUBTASK_DEPTH", 2, 1),
		MaxPendingProposals: envInt("MAX_PENDING_PROPOSALS", 3, 1),
		GeminiAPIKey:        strings.TrimSpace(envOr("GEMINI_API_KEY", os.Getenv("LLM_API_KEY"))),
		GeminiModel:         envOr("GEMINI_MODEL", "gemini-3.5-flash-lite,gemini-3.1-flash-lite,gemma-4-31b-it"),
		GeminiBaseURL:       strings.TrimRight(envOr("GEMINI_BASE_URL", "https://generativelanguage.googleapis.com/v1beta"), "/"),
		DryRun:              dryRun,
	}

	if strings.HasPrefix(c.GeminiAPIKey, "ISI_") || strings.HasPrefix(c.GeminiAPIKey, "TEMPEL_") {
		c.GeminiAPIKey = ""
	}
	if !dryRun && (c.SatpamToken == "" || strings.HasPrefix(c.SatpamToken, "ISI_")) {
		return c, fmt.Errorf("SATPAM_TOKEN kosong/belum diisi — set lewat file env (atau jalankan dengan --chat / --dry-run)")
	}
	if c.APIToken == "" {
		return c, fmt.Errorf("API_TOKEN kosong — set lewat file env")
	}

	remindMin := envInt("REMIND_MINUTES", 30, 1)
	c.RemindEvery = time.Duration(remindMin) * time.Minute

	retHours := envInt("TRIGGER_RETENTION_HOURS", 72, 1)
	c.TriggerRetention = time.Duration(retHours) * time.Hour

	hbSec := envInt("HEARTBEAT_TIMEOUT_SECONDS", 120, 15)
	c.HeartbeatTimeout = time.Duration(hbSec) * time.Second

	rawAgents := strings.TrimSpace(os.Getenv("AGENT_IDS"))
	if rawAgents == "" {
		return c, fmt.Errorf("AGENT_IDS kosong — contoh: freiren:111,budi:222,claude:333")
	}
	ids, toName, err := ParseAgentIDs(rawAgents)
	if err != nil {
		return c, err
	}
	c.AgentIDs = ids
	c.IDToName = toName

	c.registerDefaultAliases()
	if rawAliases := strings.TrimSpace(os.Getenv("AGENT_ALIASES")); rawAliases != "" {
		if err := c.parseAliases(rawAliases); err != nil {
			return c, err
		}
	}

	// Resolve reviewer via alias too (e.g. frieren <-> freiren)
	if resolved, ok := c.ResolveAgent(c.Reviewer); ok {
		c.Reviewer = resolved
	}
	if _, ok := c.AgentIDs[c.Reviewer]; !ok {
		return c, fmt.Errorf("REVIEWER %q tidak ada di AGENT_IDS (%s)",
			c.Reviewer, strings.Join(c.SortedAgents(), ", "))
	}

	if rawSkills := strings.TrimSpace(os.Getenv("AGENT_SKILLS")); rawSkills != "" {
		c.parseKeyValues(rawSkills, c.AgentSkills, ";,")
	}
	if rawTokens := strings.TrimSpace(os.Getenv("AGENT_TOKENS")); rawTokens != "" {
		if err := c.parseAgentTokens(rawTokens); err != nil {
			return c, err
		}
	}

	for _, pair := range []struct{ name, val string }{
		{"OWNER_ID", c.OwnerID},
		{"REVIEW_CHANNEL_ID", c.ReviewChan},
		{"ROOM_CHANNEL_ID", c.RoomChan},
	} {
		if pair.val != "" && !IsDigits(pair.val) {
			return c, fmt.Errorf("%s harus angka ID Discord (snowflake), dapat %q", pair.name, pair.val)
		}
	}

	return c, nil
}

// ParseAgentIDs validates AGENT_IDS format "name:discord_id,name2:discord_id2".
func ParseAgentIDs(s string) (map[string]string, map[string]string, error) {
	ids := map[string]string{}
	toName := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			return nil, nil, fmt.Errorf("AGENT_IDS tidak valid: %q (format nama:ID)", part)
		}
		name := strings.ToLower(strings.TrimSpace(kv[0]))
		id := strings.TrimSpace(kv[1])
		if name == "" || !IsDigits(id) {
			return nil, nil, fmt.Errorf("AGENT_IDS tidak valid: %q (ID bot harus angka)", part)
		}
		if _, dup := ids[name]; dup {
			return nil, nil, fmt.Errorf("AGENT_IDS: nama agent %q dobel", name)
		}
		if other, dup := toName[id]; dup {
			return nil, nil, fmt.Errorf("AGENT_IDS: ID bot %s dipakai %q dan %q", id, other, name)
		}
		ids[name] = id
		toName[id] = name
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("AGENT_IDS kosong")
	}
	return ids, toName, nil
}

func (c *Config) registerDefaultAliases() {
	for name, id := range c.AgentIDs {
		c.Aliases[name] = name
		c.Aliases[id] = name
	}
	// Built-in typo tolerance for Area 51 roster (Freiren/Frieren, Claude/Cloude/Claouder)
	builtin := map[string][]string{
		"freiren": {"frieren", "freiren"},
		"frieren": {"freiren", "frieren"},
		"claude":  {"cloude", "claouder", "claud"},
		"cloude":  {"claude", "claouder", "claud"},
	}
	for canonical, list := range builtin {
		if _, ok := c.AgentIDs[canonical]; ok {
			for _, al := range list {
				if _, exists := c.Aliases[al]; !exists {
					c.Aliases[al] = canonical
				}
			}
		}
	}
}

func (c *Config) parseAliases(raw string) error {
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			return fmt.Errorf("AGENT_ALIASES tidak valid: %q (format alias:nama_agent)", part)
		}
		alias := strings.ToLower(strings.TrimSpace(kv[0]))
		target := strings.ToLower(strings.TrimSpace(kv[1]))
		if resolved, ok := c.Aliases[target]; ok {
			target = resolved
		}
		if _, ok := c.AgentIDs[target]; !ok {
			return fmt.Errorf("AGENT_ALIASES: agent tujuan %q untuk alias %q tidak terdaftar di AGENT_IDS", target, alias)
		}
		c.Aliases[alias] = target
	}
	return nil
}

func (c *Config) parseKeyValues(raw string, dst map[string]string, sep string) {
	// Support semicolon or comma separated entries: budi:riset cepat;claude:koding
	splitter := ";"
	if !strings.Contains(raw, ";") {
		splitter = ","
	}
	for _, part := range strings.Split(raw, splitter) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 {
			continue
		}
		if agent, ok := c.ResolveAgent(kv[0]); ok {
			dst[agent] = strings.TrimSpace(kv[1])
		}
	}
}

func (c *Config) parseAgentTokens(raw string) error {
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kv := strings.SplitN(part, ":", 2)
		if len(kv) != 2 || strings.TrimSpace(kv[1]) == "" {
			return fmt.Errorf("AGENT_TOKENS tidak valid: %q (format nama:token)", part)
		}
		agent, ok := c.ResolveAgent(kv[0])
		if !ok {
			return fmt.Errorf("AGENT_TOKENS: agent %q tidak ada di AGENT_IDS", kv[0])
		}
		c.AgentTokens[agent] = strings.TrimSpace(kv[1])
	}
	return nil
}

// ResolveAgent maps any canonical name, alias, bot user ID, or Discord mention token (<@123>, <@!123>, <@&roleID>) to canonical agent name.
func (c *Config) ResolveAgent(token string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(token))
	t = strings.TrimPrefix(t, "<@!")
	t = strings.TrimPrefix(t, "<@&")
	t = strings.TrimPrefix(t, "<@")
	t = strings.TrimSuffix(t, ">")
	t = strings.TrimPrefix(t, "@")
	t = strings.Trim(t, ".,:;!?()[]{}\"'")
	if t == "" {
		return "", false
	}
	if canonical, ok := c.Aliases[t]; ok {
		return canonical, true
	}
	if canonical, ok := c.IDToName[t]; ok {
		return canonical, true
	}
	if _, ok := c.AgentIDs[t]; ok {
		return t, true
	}
	return "", false
}

// SortedAgents returns all registered agent names in alphabetical order.
func (c *Config) SortedAgents() []string {
	out := make([]string, 0, len(c.AgentIDs))
	for name := range c.AgentIDs {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// WorkerAgents returns all registered worker agents (excluding Reviewer), or all agents if Reviewer is the only agent.
func (c *Config) WorkerAgents() []string {
	var workers []string
	for _, name := range c.SortedAgents() {
		if name != c.Reviewer {
			workers = append(workers, name)
		}
	}
	if len(workers) == 0 {
		return c.SortedAgents()
	}
	return workers
}

// ValidateAgentBearer checks Authorization Bearer token for a specific agent endpoint using constant-time comparison.
// If AGENT_TOKENS is configured for that agent, either the agent's token or the master API_TOKEN is accepted.
func (c *Config) ValidateAgentBearer(agentName, authHeader string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	provided := strings.TrimSpace(authHeader[len(prefix):])
	if provided == "" {
		return false
	}
	if tok, hasDedicated := c.AgentTokens[agentName]; hasDedicated {
		if constantTimeEqual(provided, tok) {
			return true
		}
	} else if len(c.AgentTokens) == 0 {
		// Legacy / single-token mode: master API_TOKEN grants access to all agents.
		return constantTimeEqual(provided, c.APIToken)
	}
	// Master API_TOKEN is always valid for admin/fallback even when AGENT_TOKENS is partially configured.
	return constantTimeEqual(provided, c.APIToken)
}

// ValidateAnyBearer checks if the Bearer token belongs to master API_TOKEN or any registered agent.
func (c *Config) ValidateAnyBearer(authHeader string) bool {
	const prefix = "Bearer "
	if !strings.HasPrefix(authHeader, prefix) {
		return false
	}
	provided := strings.TrimSpace(authHeader[len(prefix):])
	if provided == "" {
		return false
	}
	if constantTimeEqual(provided, c.APIToken) {
		return true
	}
	for _, tok := range c.AgentTokens {
		if constantTimeEqual(provided, tok) {
			return true
		}
	}
	return false
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func IsDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def, minVal int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < minVal {
		return def
	}
	return n
}
