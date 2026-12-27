package praector

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var ProfileNames = []string{"coordinator", "explore", "critic", "plan_review", "research", "implement", "review", "advise", "challenge", "verify"}
var ReadOnlyProfiles = map[string]bool{"coordinator": true, "explore": true, "critic": true, "plan_review": true, "research": true, "review": true, "advise": true, "challenge": true, "verify": true}
var WriteProfiles = map[string]bool{"implement": true}

// BrowserProfiles is the single named set of profiles that may receive real-browser
// (CDP) access when a project's [capabilities] browser is enabled. It is the ONLY
// grant predicate and is consulted at every browser-decision site: the scheduler
// environment injection, the HARNESS header browser_cdp field, and the inline
// chrome-devtools MCP entry. coordinator, explore, critic, plan_review, review, and
// advise are deliberately absent so their attempts stay byte-identical to a
// capability-off run.
var BrowserProfiles = map[string]bool{"research": true, "implement": true}

// DefaultCDPURL is the blessed Chrome DevTools endpoint used identically when the
// browser capability is off and when it is on but no [browser] cdp_url is configured.
// It is loopback-pinned by construction; Praector never probes or validates it.
const DefaultCDPURL = "http://127.0.0.1:9222"

var ProfileTitles = map[string]string{
	"coordinator": "Coordinator / Planner",
	"explore":     "Repository Explorer",
	"critic":      "Pre-planning Critic",
	"plan_review": "Plan Reviewer",
	"research":    "Researcher",
	"implement":   "Implementation Worker",
	"review":      "Implementation Reviewer",
	"advise":      "Strategic Advisor",
	"challenge":   "Independent Challenger",
	"verify":      "Collection Verifier",
}

type Limits struct {
	MaxTaskDepth          int `json:"max_task_depth"`
	MaxTasksPerCollection int `json:"max_tasks_per_collection"`
	MaxChildrenPerTask    int `json:"max_children_per_task"`
	MaxParallelTasks      int `json:"max_parallel_tasks"`
	MaxAttemptsPerTask    int `json:"max_attempts_per_task"`
	TaskTimeoutSeconds    int `json:"task_timeout_seconds"`
}

func DefaultLimits() Limits { return Limits{8, 100, 10, 4, 3, 3600} }

type ProjectCapabilities struct {
	CurrentExternalResearch bool `json:"current_external_research"`
	Browser                 bool `json:"browser"`
	// BaseFetch gates the single bounded origin fetch of the base ref that runs
	// when a Collection's integration branch is first created. It defaults ON
	// (a project with a configured remote integrates against a current base) and
	// is the one knob for the whole feature: a PRAECTOR_BASE_FETCH environment
	// override wins over the file in the PRAECTOR_MCP_ALLOW_EXTERNAL posture.
	BaseFetch bool `json:"base_fetch"`
	explicit  bool
}

func DefaultProjectCapabilities() ProjectCapabilities {
	return ProjectCapabilities{CurrentExternalResearch: true, Browser: false, BaseFetch: true, explicit: true}
}

type ProjectConfig struct {
	VerificationLevel string
	ProjectID         string
	Name              string
	Root              string
	BaseBranch        string
	Harness           string
	OpenCodeCommand   string
	Models            map[string]string
	Limits            Limits
	Capabilities      ProjectCapabilities
	CDPURL            string
}

func (p ProjectConfig) ModelFor(profile string) string    { return strings.TrimSpace(p.Models[profile]) }
func (p ProjectConfig) ResolvedOpenCode() (string, error) { return RequireBinary(p.OpenCodeCommand) }

// BrowserGranted reports whether a profile receives real-browser (CDP) access under
// the project's capabilities and the single BrowserProfiles grant set. It is the ONLY
// grant predicate; every browser-decision site must call it rather than an inline
// profile comparison.
func (p ProjectConfig) BrowserGranted(profile string) bool {
	return p.Capabilities.Browser && BrowserProfiles[profile]
}

// BrowserCDPURL resolves the CDP endpoint for a browser grant, falling back to the
// blessed DefaultCDPURL when no [browser] cdp_url was configured.
func (p ProjectConfig) BrowserCDPURL() string {
	if u := strings.TrimSpace(p.CDPURL); u != "" {
		return u
	}
	return DefaultCDPURL
}

// BaseFetchEnabled reports whether the origin base-ref fetch is enabled for this
// project after applying the single PRAECTOR_BASE_FETCH environment override. The
// file-derived capability defaults ON, and the env override wins over the file
// using the exact PRAECTOR_MCP_ALLOW_EXTERNAL posture: a truthy value forces it
// on, a falsey value forces it off, and an empty/whitespace/unrecognized value
// leaves the file setting untouched. This is the ONLY predicate for the knob.
func (p ProjectConfig) BaseFetchEnabled() bool {
	enabled := p.Capabilities.BaseFetch
	if v := strings.TrimSpace(os.Getenv("PRAECTOR_BASE_FETCH")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "on", "yes":
			enabled = true
		case "0", "false", "off", "no":
			enabled = false
		}
	}
	return enabled
}

type GlobalConfig struct{ Home string }

func (g GlobalConfig) StateDir() string      { return filepath.Join(g.Home, "state") }
func (g GlobalConfig) LockFile() string      { return filepath.Join(g.Home, "state.lock") }
func (g GlobalConfig) SchedulerLock() string { return filepath.Join(g.Home, "scheduler.lock") }
func (g GlobalConfig) WorktreesDir() string  { return filepath.Join(g.Home, "worktrees") }
func (g GlobalConfig) LogsDir() string       { return filepath.Join(g.Home, "logs") }

// ArtifactsDir returns the durable per-attempt evidence directory
// (~/.praector/artifacts/<task-id>/attempt-<n>). It lives strictly OUTSIDE any
// worktree so evidence written by a browser-granted attempt (screenshots, probe
// dumps) can never trip the worktree-scoped read-only Git-mutation check.
func (g GlobalConfig) ArtifactsDir(taskID string, attemptNo int) string {
	return filepath.Join(g.Home, "artifacts", taskID, fmt.Sprintf("attempt-%d", attemptNo))
}

func Global() (GlobalConfig, error) {
	home := os.Getenv("PRAECTOR_HOME")
	if home == "" {
		home = expandHome("~/.praector")
	}
	home = expandHome(home)
	abs, err := filepath.Abs(home)
	if err != nil {
		return GlobalConfig{}, err
	}
	for _, p := range []string{abs, filepath.Join(abs, "worktrees"), filepath.Join(abs, "logs")} {
		if err := os.MkdirAll(p, 0755); err != nil {
			return GlobalConfig{}, err
		}
	}
	return GlobalConfig{Home: abs}, nil
}

func FindProjectMarker(start string) (string, bool) {
	if start == "" {
		start, _ = os.Getwd()
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return "", false
	}
	if st, e := os.Stat(abs); e == nil && !st.IsDir() {
		abs = filepath.Dir(abs)
	}
	for {
		c := filepath.Join(abs, ".praector", "project.toml")
		if st, e := os.Stat(c); e == nil && !st.IsDir() {
			return c, true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			break
		}
		abs = parent
	}
	return "", false
}

func trimTOMLString(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		if u, err := strconv.Unquote(v); err == nil {
			return u
		}
		return strings.Trim(v, "\"")
	}
	return v
}

// parseMarkerTOML parses only the stable, deliberately small project.toml
// contract written by Praector. Avoiding a general TOML dependency keeps the core
// binary statically buildable and dependency-light.
func parseMarkerTOML(path string) (map[string]map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]map[string]string{"": {}}
	section := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			if out[section] == nil {
				out[section] = map[string]string{}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[section][strings.TrimSpace(k)] = trimTOMLString(v)
	}
	return out, sc.Err()
}

func intOr(s string, d int) int {
	if i, e := strconv.Atoi(strings.TrimSpace(s)); e == nil {
		return i
	}
	return d
}

// DefaultMCPAddr is the loopback address the MCP listener binds when enabled but
// no explicit address is configured. It is loopback-only by construction.
const DefaultMCPAddr = "127.0.0.1:8765"

// MCPServerConfig is the resolved, effective configuration for the daemon-hosted
// MCP listener. It is DISABLED by default; enabling it is an explicit operator
// opt-in via ~/.praector/config.toml [mcp] or the PRAECTOR_MCP environment
// override. Binding is always restricted to loopback (auth/identity deferred per
// DEC-aacb7bfc23).
//
// Privileged is a SECOND, independent opt-in that gates the tools performing
// privileged writes (project init/registration, acceptance, PR delivery, cleanup)
// on top of an already-enabled listener. It is DEFAULT-OFF and never starts the
// listener: a running MCP listener exposes read-only parity and pass-through queue
// writes but not these tools until the operator explicitly opts in, because they
// are the boundary the acceptance/PR/init rules treat as operator-only
// (DEC-aacb7bfc23).
//
// AllowExternal is a THIRD, independent, default-OFF opt-in. By default the
// listener binds loopback only and every request must resolve to the loopback
// authority. When allow_external is true AND the effective bind address is
// non-loopback, the listener serves foreign clients under a reduced
// DNS-rebinding/CSRF-shaped Origin check (never authentication). It never
// auto-enables from a non-loopback address: the opt-in stays explicit and
// fail-closed.
type MCPServerConfig struct {
	Enabled       bool
	Addr          string
	Privileged    bool
	AllowExternal bool
	Token         string
}

// LoadMCPServerConfig resolves the MCP listener settings from the global
// config.toml [mcp] section (parsed by the same dependency-light parseMarkerTOML
// used for project markers) with a PRAECTOR_MCP environment override. A missing
// or unreadable config file yields the safe default: disabled on loopback.
//
// The privileged-write surface has a separate, default-off opt-in (`privileged`
// in the [mcp] section, or the PRAECTOR_MCP_PRIVILEGED environment override) that
// only controls whether collection-finalizing tools are EXPOSED on an
// already-enabled listener. It never starts the listener: enabling MCP remains
// governed exclusively by `enabled` / PRAECTOR_MCP.
func LoadMCPServerConfig(g GlobalConfig) MCPServerConfig {
	cfg := MCPServerConfig{Enabled: false, Addr: DefaultMCPAddr, Privileged: false, AllowExternal: false}
	if d, err := parseMarkerTOML(filepath.Join(g.Home, "config.toml")); err == nil {
		if m := d["mcp"]; m != nil {
			cfg.Enabled = boolOr(m["enabled"], false)
			cfg.Privileged = boolOr(m["privileged"], false)
			cfg.AllowExternal = boolOr(m["allow_external"], false)
			cfg.Token = strings.TrimSpace(m["token"])
			if a := strings.TrimSpace(m["addr"]); a != "" {
				cfg.Addr = a
			}
		}
	}
	// PRAECTOR_MCP overrides the file: a truthy/falsey token toggles enablement;
	// any other value is treated as an explicit loopback address and enables.
	if v := strings.TrimSpace(os.Getenv("PRAECTOR_MCP")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "on", "yes":
			cfg.Enabled = true
		case "0", "false", "off", "no", "":
			cfg.Enabled = false
		default:
			cfg.Addr = v
			cfg.Enabled = true
		}
	}
	// PRAECTOR_MCP_PRIVILEGED is a SECOND, fully independent opt-in that controls
	// whether the privileged-write tools are EXPOSED on an ALREADY-enabled
	// listener. It never starts the listener: PRAECTOR_MCP / [mcp] enabled remains
	// the sole gate on starting MCP. A truthy value exposes the privileged surface
	// (but does not enable the listener); a falsey value forces it off; any other
	// value leaves the file-derived setting untouched, matching the safe-default
	// posture.
	if v := strings.TrimSpace(os.Getenv("PRAECTOR_MCP_PRIVILEGED")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "on", "yes":
			cfg.Privileged = true
		case "0", "false", "off", "no":
			cfg.Privileged = false
		}
	}
	// PRAECTOR_MCP_ALLOW_EXTERNAL is a THIRD, fully independent, default-OFF
	// opt-in that lets the listener serve a non-loopback bind address under the
	// reduced DNS-rebinding/CSRF-shaped Origin check. It NEVER auto-enables from a
	// non-loopback PRAECTOR_MCP address: enabling MCP stays governed solely by
	// `enabled` / PRAECTOR_MCP, and the relaxation only takes effect when this
	// flag is true AND the effective addr is non-loopback. A truthy value forces it
	// on; a falsey value forces it off; any other value leaves the file-derived
	// setting untouched, mirroring the PRAECTOR_MCP_PRIVILEGED posture above.
	if v := strings.TrimSpace(os.Getenv("PRAECTOR_MCP_ALLOW_EXTERNAL")); v != "" {
		switch strings.ToLower(v) {
		case "1", "true", "on", "yes":
			cfg.AllowExternal = true
		case "0", "false", "off", "no":
			cfg.AllowExternal = false
		}
	}
	// PRAECTOR_MCP_TOKEN is a FOURTH, fully independent override that sets the
	// shared static bearer token gating every MCP request when non-empty. Unlike
	// the boolean knobs it is a plain string and takes the SAME precedence as the
	// PRAECTOR_MCP addr override: when the env var is set to a non-empty (non-
	// whitespace) value it WINS over the [mcp] token from the file; an empty or
	// whitespace value is treated as "unset" and leaves the file-derived token
	// untouched, so it never silently clears a configured token. It never starts
	// the listener (enablement stays governed solely by `enabled` / PRAECTOR_MCP)
	// and grants no bypass of the review/acceptance/privileged gates — it is
	// transport authentication only. The value is never logged.
	if v := strings.TrimSpace(os.Getenv("PRAECTOR_MCP_TOKEN")); v != "" {
		cfg.Token = v
	}
	return cfg
}

func boolOr(s string, d bool) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		return d
	}
}

func ReadProjectMarker(path string) (ProjectConfig, error) {
	d, err := parseMarkerTOML(path)
	if err != nil {
		return ProjectConfig{}, err
	}
	pr := d["project"]
	ws := d["workspace"]
	h := d["harness"]
	md := d["models"]
	lr := d["limits"]
	cr := d["capabilities"]
	br := d["browser"]
	if pr["id"] == "" || pr["name"] == "" {
		return ProjectConfig{}, fmt.Errorf("invalid project marker: missing project id/name")
	}
	rootv := ws["repository"]
	if rootv == "" {
		rootv = "../.."
	}
	if !filepath.IsAbs(rootv) {
		rootv = filepath.Join(filepath.Dir(path), rootv)
	}
	root, _ := filepath.Abs(rootv)
	lim := DefaultLimits()
	lim.MaxTaskDepth = intOr(lr["max_task_depth"], lim.MaxTaskDepth)
	lim.MaxTasksPerCollection = intOr(lr["max_tasks_per_collection"], lim.MaxTasksPerCollection)
	lim.MaxChildrenPerTask = intOr(lr["max_children_per_task"], lim.MaxChildrenPerTask)
	lim.MaxParallelTasks = intOr(lr["max_parallel_tasks"], lim.MaxParallelTasks)
	lim.MaxAttemptsPerTask = intOr(lr["max_attempts_per_task"], lim.MaxAttemptsPerTask)
	lim.TaskTimeoutSeconds = intOr(lr["task_timeout_seconds"], lim.TaskTimeoutSeconds)
	caps := DefaultProjectCapabilities()
	if v, ok := cr["current_external_research"]; ok {
		if b, e := strconv.ParseBool(strings.TrimSpace(v)); e == nil {
			caps.CurrentExternalResearch = b
		}
	}
	if v, ok := cr["browser"]; ok {
		if b, e := strconv.ParseBool(strings.TrimSpace(v)); e == nil {
			caps.Browser = b
		}
	}
	if v, ok := cr["base_fetch"]; ok {
		if b, e := strconv.ParseBool(strings.TrimSpace(v)); e == nil {
			caps.BaseFetch = b
		}
	}
	cdpURL := DefaultCDPURL
	if v := strings.TrimSpace(br["cdp_url"]); v != "" {
		cdpURL = v
	}
	models := map[string]string{}
	for _, n := range ProfileNames {
		models[n] = md[n]
	}
	harness := h["default"]
	if harness == "" {
		harness = "opencode"
	}
	cmd := h["command"]
	if cmd == "" {
		cmd = "opencode"
	}
	base := ws["base_branch"]
	if base == "" {
		base = "main"
	}
	level, err := verificationLevel(d["verification"]["level"])
	if err != nil {
		return ProjectConfig{}, err
	}
	return ProjectConfig{VerificationLevel: level, ProjectID: pr["id"], Name: pr["name"], Root: filepath.Clean(root), BaseBranch: base, Harness: harness, OpenCodeCommand: cmd, Models: models, Limits: lim, Capabilities: caps, CDPURL: cdpURL}, nil
}

func tomlString(v string) string { return strconv.Quote(v) }
func WriteProjectMarker(c ProjectConfig) (string, error) {
	dir := filepath.Join(c.Root, ".praector")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "project.toml")
	var b strings.Builder
	fmt.Fprintln(&b, "version = 1\n\n[project]")
	fmt.Fprintf(&b, "id = %s\nname = %s\n\n", tomlString(c.ProjectID), tomlString(c.Name))
	fmt.Fprintln(&b, "[workspace]")
	fmt.Fprintln(&b, "type = \"git\"")
	fmt.Fprintln(&b, "repository = \"..\"")
	fmt.Fprintf(&b, "base_branch = %s\n\n", tomlString(c.BaseBranch))
	fmt.Fprintln(&b, "[harness]\ndefault = \"opencode\"")
	fmt.Fprintf(&b, "command = %s\n\n[models]\n", tomlString(c.OpenCodeCommand))
	for _, n := range ProfileNames {
		fmt.Fprintf(&b, "%s = %s\n", n, tomlString(c.Models[n]))
	}
	caps := c.Capabilities
	if !caps.explicit {
		caps = DefaultProjectCapabilities()
	}
	fmt.Fprintf(&b, "\n[capabilities]\ncurrent_external_research = %t\nbrowser = %t\nbase_fetch = %t\n", caps.CurrentExternalResearch, caps.Browser, caps.BaseFetch)
	fmt.Fprintf(&b, "\n[browser]\ncdp_url = %s\n", tomlString(c.BrowserCDPURL()))
	level, err := verificationLevel(c.VerificationLevel)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "\n[verification]\nlevel = %s\n", tomlString(level))
	l := c.Limits
	fmt.Fprintf(&b, "\n[limits]\nmax_task_depth = %d\nmax_tasks_per_collection = %d\nmax_children_per_task = %d\nmax_parallel_tasks = %d\nmax_attempts_per_task = %d\ntask_timeout_seconds = %d\n", l.MaxTaskDepth, l.MaxTasksPerCollection, l.MaxChildrenPerTask, l.MaxParallelTasks, l.MaxAttemptsPerTask, l.TaskTimeoutSeconds)
	return p, os.WriteFile(p, []byte(b.String()), 0644)
}

func ProjectConfigJSON(c ProjectConfig) Row {
	caps := c.Capabilities
	if !caps.explicit {
		caps = DefaultProjectCapabilities()
	}
	return Row{"verification_level": c.VerificationLevel, "harness": c.Harness, "opencode_command": c.OpenCodeCommand, "models": c.Models, "capabilities": Row{"current_external_research": caps.CurrentExternalResearch, "browser": caps.Browser, "base_fetch": caps.BaseFetch}, "browser": Row{"cdp_url": c.BrowserCDPURL()}, "limits": Row{"max_task_depth": c.Limits.MaxTaskDepth, "max_tasks_per_collection": c.Limits.MaxTasksPerCollection, "max_children_per_task": c.Limits.MaxChildrenPerTask, "max_parallel_tasks": c.Limits.MaxParallelTasks, "max_attempts_per_task": c.Limits.MaxAttemptsPerTask, "task_timeout_seconds": c.Limits.TaskTimeoutSeconds}}
}

func ProjectConfigFromRow(r Row) ProjectConfig {
	raw := M(r, "config")
	if raw == nil {
		raw = JSONMap(S(r, "config_json"))
	}
	lm := M(raw, "limits")
	lim := DefaultLimits()
	if lm != nil {
		if I(lm, "max_task_depth") > 0 {
			lim.MaxTaskDepth = I(lm, "max_task_depth")
		}
		if I(lm, "max_tasks_per_collection") > 0 {
			lim.MaxTasksPerCollection = I(lm, "max_tasks_per_collection")
		}
		if I(lm, "max_children_per_task") > 0 {
			lim.MaxChildrenPerTask = I(lm, "max_children_per_task")
		}
		if I(lm, "max_parallel_tasks") > 0 {
			lim.MaxParallelTasks = I(lm, "max_parallel_tasks")
		}
		if I(lm, "max_attempts_per_task") > 0 {
			lim.MaxAttemptsPerTask = I(lm, "max_attempts_per_task")
		}
		if I(lm, "task_timeout_seconds") > 0 {
			lim.TaskTimeoutSeconds = I(lm, "task_timeout_seconds")
		}
	}
	models := map[string]string{}
	mm := M(raw, "models")
	for _, n := range ProfileNames {
		if mm != nil {
			models[n] = S(mm, n)
		}
	}
	h := S(raw, "harness")
	if h == "" {
		h = "opencode"
	}
	cmd := S(raw, "opencode_command")
	if cmd == "" {
		cmd = "opencode"
	}
	caps := DefaultProjectCapabilities()
	cm := M(raw, "capabilities")
	if cm != nil && cm["current_external_research"] != nil {
		caps.CurrentExternalResearch = B(cm, "current_external_research")
	}
	if cm != nil && cm["browser"] != nil {
		caps.Browser = B(cm, "browser")
	}
	// Only override the default-on posture when the persisted config explicitly
	// records a base_fetch key; an absent key (any project registered before this
	// knob existed) must keep the enabled default, never a false zero value.
	if cm != nil && cm["base_fetch"] != nil {
		caps.BaseFetch = B(cm, "base_fetch")
	}
	cdpURL := DefaultCDPURL
	if bm := M(raw, "browser"); bm != nil {
		if u := strings.TrimSpace(S(bm, "cdp_url")); u != "" {
			cdpURL = u
		}
	}
	root, _ := filepath.Abs(S(r, "root_path"))
	return ProjectConfig{VerificationLevel: S(raw, "verification_level"), ProjectID: S(r, "id"), Name: S(r, "name"), Root: root, BaseBranch: S(r, "base_branch"), Harness: h, OpenCodeCommand: cmd, Models: models, Limits: lim, Capabilities: caps, CDPURL: cdpURL}
}

func MarshalPretty(v any) string { b, _ := json.MarshalIndent(v, "", "  "); return string(b) }
