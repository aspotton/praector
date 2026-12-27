package praector

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type GitWorkspace struct {
	Store *Store
	Cfg   GlobalConfig
	Git   string
}

// WorkspaceSnapshot captures the Git identity that a read-only attempt must
// preserve. HeadReflog makes a checkout-away-and-back visible even when HEAD,
// branch attachment, and status look unchanged again at attempt completion.
type WorkspaceSnapshot struct {
	Head       string
	Branch     string
	Status     string
	HeadReflog string
}

func NewGitWorkspace(store *Store, cfg GlobalConfig) (*GitWorkspace, error) {
	git, err := RequireBinary("git")
	if err != nil {
		return nil, err
	}
	return &GitWorkspace{Store: store, Cfg: cfg, Git: git}, nil
}

func (w *GitWorkspace) git(repo string, check bool, args ...string) (CmdResult, error) {
	cmd := append([]string{w.Git, "-C", repo}, args...)
	return Run(context.Background(), cmd, "", nil, "", check)
}

func (w *GitWorkspace) RepoRoot(project Row) string {
	root := S(project, "root_path")
	if abs, err := filepath.Abs(root); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(root)
}

func dirNonEmpty(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 0
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func strptr(v string) *string { return &v }

func (w *GitWorkspace) WorkspaceSnapshot(worktree string) (WorkspaceSnapshot, error) {
	head, err := w.git(worktree, true, "rev-parse", "HEAD")
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	branch, err := w.git(worktree, false, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	if branch.Code != 0 && branch.Code != 1 {
		return WorkspaceSnapshot{}, fmt.Errorf("cannot resolve worktree branch in %s: %s", worktree, strings.TrimSpace(firstNonEmpty(branch.Stderr, branch.Stdout)))
	}
	status, err := w.git(worktree, true, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	reflog, err := w.git(worktree, false, "reflog", "show", "--format=%H", "HEAD")
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	if reflog.Code != 0 {
		return WorkspaceSnapshot{}, fmt.Errorf("cannot read worktree HEAD reflog in %s: %s", worktree, strings.TrimSpace(firstNonEmpty(reflog.Stderr, reflog.Stdout)))
	}
	return WorkspaceSnapshot{
		Head:       strings.TrimSpace(head.Stdout),
		Branch:     strings.TrimSpace(branch.Stdout),
		Status:     strings.TrimRight(status.Stdout, "\r\n"),
		HeadReflog: strings.TrimRight(reflog.Stdout, "\r\n"),
	}, nil
}

func (w *GitWorkspace) validateAttachedBranch(worktree, expected, label string) (WorkspaceSnapshot, error) {
	state, err := w.WorkspaceSnapshot(worktree)
	if err != nil {
		return WorkspaceSnapshot{}, err
	}
	if state.Branch != expected {
		actual := state.Branch
		if actual == "" {
			actual = "detached HEAD"
		}
		return WorkspaceSnapshot{}, fmt.Errorf("%s must remain on Praector-assigned branch %s; found %s at %s", label, expected, actual, state.Head)
	}
	return state, nil
}

// ValidateReadOnlyWorkspace proves that a read-only attempt did not mutate
// files, move HEAD, attach to a branch, or temporarily check out another commit.
func (w *GitWorkspace) ValidateReadOnlyWorkspace(worktree string, baseline WorkspaceSnapshot) error {
	current, err := w.WorkspaceSnapshot(worktree)
	if err != nil {
		return err
	}
	if current.Branch != baseline.Branch {
		return fmt.Errorf("read-only worktree branch identity changed from %q to %q", baseline.Branch, current.Branch)
	}
	if current.Head != baseline.Head {
		return fmt.Errorf("read-only worktree HEAD changed from %s to %s", baseline.Head, current.Head)
	}
	if current.Status != baseline.Status {
		return fmt.Errorf("read-only worktree file status changed")
	}
	if current.HeadReflog != baseline.HeadReflog {
		return fmt.Errorf("read-only worktree HEAD history changed; checkout, switch, reset, or commit operations are not allowed")
	}
	return nil
}

func (w *GitWorkspace) RestoreReadOnlyWorkspace(worktree string, baseline WorkspaceSnapshot) error {
	if _, err := w.git(worktree, true, "checkout", "--detach", "--force", baseline.Head); err != nil {
		return err
	}
	_, err := w.git(worktree, true, "clean", "-fd")
	return err
}

// NewCommitsFrom reports whether the worktree HEAD introduces any commit that is
// not reachable from base using a commit-reachability probe
// (`git rev-list --count base..HEAD == 0`), never a working-tree diff: an attempt
// can leave dirty or untracked files yet add zero commits, which is exactly the
// phantom case the floor must catch. An undecidable probe — empty base or
// worktree, or a git error — reports "has new commits" so the phantom floor never
// blocks on a missing or failing probe (it fails open rather than rejecting real
// work).
func (w *GitWorkspace) NewCommitsFrom(worktree, base string) (bool, error) {
	if base == "" || worktree == "" || !exists(worktree) {
		return true, nil
	}
	p, err := w.git(worktree, false, "rev-list", "--count", base+"..HEAD")
	if err != nil {
		return true, err
	}
	if p.Code != 0 {
		return true, fmt.Errorf("cannot count commits from base %s in %s: %s", base, worktree, strings.TrimSpace(firstNonEmpty(p.Stderr, p.Stdout)))
	}
	return strings.TrimSpace(p.Stdout) != "0", nil
}

// ResetImplementTaskToBase returns a phantom-flagged implementation task's own
// attached worktree to its durable base commit and removes untracked leftovers,
// scoped to that single worktree path and its own task branch. It adapts the
// read-only restore pattern (force checkout + clean -fd) to the attached-branch
// case: `reset --hard` clears tracked edits but NOT untracked files, so it is
// paired with `clean -fd` to guarantee a phantom attempt's leftovers cannot leak
// into the next attempt. HEAD is per-worktree, so this never moves shared refs or
// any other worktree's HEAD.
func (w *GitWorkspace) ResetImplementTaskToBase(task Row) error {
	path := S(task, "worktree_path")
	if path == "" || !exists(path) {
		return nil
	}
	base := S(task, "base_commit")
	if base == "" {
		return nil
	}
	if _, err := w.git(path, true, "reset", "--hard", base); err != nil {
		return err
	}
	_, err := w.git(path, true, "clean", "-fd")
	return err
}

func (w *GitWorkspace) EnsureCollection(project, collection Row) (string, error) {
	repo := w.RepoRoot(project)
	branch := S(collection, "integration_branch")
	path := filepath.Join(w.Cfg.WorktreesDir(), S(project, "id"), S(collection, "id"), "integration")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	branchExists, err := w.BranchExists(repo, branch)
	if err != nil {
		return "", err
	}
	if !branchExists {
		baseBranch := S(project, "base_branch")
		// Once-per-Collection origin base refresh: the ONLY place a fetch runs. It
		// fires solely on integration-branch creation (this arm) — never in a
		// branchExists==true path reached from PrepareTask/IntegrateTask/
		// ProbeReintegration — so an in-flight Collection's base and per-task
		// base_commit values can never move mid-Collection. Warn-and-continue: it
		// never returns an error and never fails/blocks the Collection. On a fresh
		// fetch the integration branch seeds from the remote-tracking ref (the bug
		// being fixed); otherwise it seeds from the unchanged local base branch.
		seedRef := w.refreshBaseRef(repo, project, collection, baseBranch)
		p, err := w.git(repo, true, "rev-parse", seedRef)
		if err != nil {
			return "", err
		}
		base := strings.TrimSpace(p.Stdout)
		if _, err = w.git(repo, true, "branch", branch, base); err != nil {
			return "", err
		}
	}
	if !exists(filepath.Join(path, ".git")) {
		if exists(path) && dirNonEmpty(path) {
			return "", fmt.Errorf("Collection worktree path is not empty: %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return "", err
		}
		if _, err := w.git(repo, true, "worktree", "add", path, branch); err != nil {
			return "", err
		}
	}
	if _, err := w.validateAttachedBranch(path, branch, "Collection integration worktree"); err != nil {
		return "", err
	}
	if err := w.Store.UpdateCollectionWorkspace(S(collection, "id"), path); err != nil {
		return "", err
	}
	return path, nil
}

// baseFetchTimeout bounds the single origin fetch wall time on the write path. It is
// an internal constant, not a config knob: a hanging fetch on a scheduler path would
// stall dispatch while holding store locks, so the fetch is always bounded and never
// interactive (GIT_TERMINAL_PROMPT=0).
const baseFetchTimeout = 15 * time.Second

// baseFetchEventTypes are the two durable audit labels for the once-per-Collection
// base refresh. The freshness renderer reads the latest of them to distinguish a real
// fetch failure from a mere never-fetched state.
var baseFetchEventTypes = []string{"BASE_FETCHED", "BASE_FETCH_FAILED"}

// gitEnv runs one git command in repo with an explicit context and an env overlay,
// reusing the shared exec seam (Run merges env onto os.Environ). Unlike the plain w.git
// helper it threads ctx (for the bounded fetch deadline) and env (for
// GIT_TERMINAL_PROMPT=0); the fetch never errors out to its caller — check is always
// false here and the caller inspects CmdResult.
func (w *GitWorkspace) gitEnv(ctx context.Context, env map[string]string, repo string, args ...string) CmdResult {
	cmd := append([]string{w.Git, "-C", repo}, args...)
	res, _ := Run(ctx, cmd, "", env, "", false)
	return res
}

// gitQuiet is a value-returning convenience wrapper over w.git (which returns
// (CmdResult, error)) for read-only local queries where only the exit code and stdout
// matter; the error is intentionally discarded so callers can branch on CmdResult.Code.
func (w *GitWorkspace) gitQuiet(repo string, args ...string) CmdResult {
	r, _ := w.git(repo, false, args...)
	return r
}

// remoteChoice is the outcome of the single shared remote-precedence ladder. It lets the
// two call sites (the PR path and the base-fetch path) consume ONE decision while each maps
// failure to its own semantics: the PR call site turns the non-OK choices into its error
// strings, while the base-fetch call site fails soft to "no remote configured" (no error,
// no fetch, no event).
type remoteChoice int

const (
	remoteOK remoteChoice = iota
	remoteNoRemote
	remoteAmbiguous
	remoteExplicitMissing
)

// resolveRemoteFrom is the ONE remote-precedence ladder in the repository, shared by
// resolvePRRemote (cli.go) and resolveBaseRemote (workspace.go) — both are in package
// praector, so neither imports the other and no layering edge is involved. Precedence:
// an explicit override (reachable ONLY from the PR call site, which is the sole caller
// passing a non-empty explicit) must appear among the remotes; otherwise a
// branch.<base>.remote that names a configured remote; then "origin"; then a lone
// configured remote. It returns the chosen remote and why it could not choose. remotes is
// the output of `git remote` and configured the output of
// `git config --get branch.<base>.remote`, both supplied by the caller so the exec seam
// stays with each call site (Run in cli, w.gitQuiet in the workspace).
func resolveRemoteFrom(remotes []string, configured, explicit string) (string, remoteChoice) {
	has := func(x string) bool {
		for _, v := range remotes {
			if v == x {
				return true
			}
		}
		return false
	}
	if explicit != "" {
		if !has(explicit) {
			return "", remoteExplicitMissing
		}
		return explicit, remoteOK
	}
	if configured != "" && configured != "." && has(configured) {
		return configured, remoteOK
	}
	if has("origin") {
		return "origin", remoteOK
	}
	if len(remotes) == 1 {
		return remotes[0], remoteOK
	}
	if len(remotes) == 0 {
		return "", remoteNoRemote
	}
	return "", remoteAmbiguous
}

// resolveBaseRemote fails soft: it returns "" (no remote configured) whenever the shared
// ladder cannot choose, so the base-fetch path short-circuits before any fetch or event.
// resolvePRRemote's error strings never surface here.
func (w *GitWorkspace) resolveBaseRemote(repo, base string) string {
	r := w.gitQuiet(repo, "remote")
	configured := ""
	if c := w.gitQuiet(repo, "config", "--get", "branch."+base+".remote"); c.Code == 0 {
		configured = strings.TrimSpace(c.Stdout)
	}
	remote, _ := resolveRemoteFrom(strings.Fields(r.Stdout), configured, "")
	return remote
}

// refreshBaseRef performs the single bounded, non-interactive `git fetch <remote> <base>`
// for a Collection at integration-branch creation and reports the ref the integration
// branch should be seeded from. It is warn-and-continue by contract: it never fails or
// blocks the Collection. On a SUCCESSFUL fetch with a configured remote it returns the
// fresh remote-tracking ref `refs/remotes/<remote>/<base>` (this is the bug being fixed —
// integration previously seeded from the LOCAL base branch only); otherwise it returns the
// unchanged local baseBranch so offline/credential-less/no-remote/knob-off installs behave
// exactly as today. The knob (ProjectConfig.BaseFetchEnabled) gates the fetch; a project
// with no configured remote short-circuits before any git call or event.
func (w *GitWorkspace) refreshBaseRef(repo string, project, collection Row, baseBranch string) string {
	if !ProjectConfigFromRow(project).BaseFetchEnabled() {
		return baseBranch
	}
	remote := w.resolveBaseRemote(repo, baseBranch)
	if remote == "" {
		return baseBranch
	}
	pid, cid := S(project, "id"), S(collection, "id")
	tracked := "refs/remotes/" + remote + "/" + baseBranch
	ctx, cancel := context.WithTimeout(context.Background(), baseFetchTimeout)
	defer cancel()
	res := w.gitEnv(ctx, map[string]string{"GIT_TERMINAL_PROMPT": "0"}, repo, "fetch", remote, baseBranch)
	if res.Code != 0 {
		tail := redactFetchError(res.Stderr, res.Stdout)
		fmt.Fprintf(os.Stderr, "WARNING: could not fetch base ref %s/%s for collection %s (exit %d): continuing with the last known base. %s\n", remote, baseBranch, cid, res.Code, tail)
		_ = w.Store.Event(pid, cid, "", "", "BASE_FETCH_FAILED", Row{"remote": remote, "base": baseBranch, "exit_code": res.Code, "error_tail": tail})
		return baseBranch
	}
	_ = w.Store.Event(pid, cid, "", "", "BASE_FETCHED", Row{"remote": remote, "base": baseBranch, "exit_code": 0})
	if w.gitQuiet(repo, "rev-parse", "--verify", "--quiet", tracked).Code == 0 {
		return tracked
	}
	return baseBranch
}

// BaseFreshness is the structured, network-free base-freshness fact shared by all three
// surfaces (plan/dry-run output, the persisted pr_plans row, the PR footer). It is a pure
// read of local git state plus the latest BASE_FETCH* event; no rendering path requires
// network. The zero Outcome (with Rendered=="") is the byte-identical no_remote case.
type BaseFreshness struct {
	Outcome       string   `json:"outcome"`        // fresh | stale | fetch_failed | no_remote
	Remote        string   `json:"remote"`         // resolved remote, "" when none
	Base          string   `json:"base"`           // base branch name
	FetchedAt     string   `json:"fetched_at"`     // RFC3339 UTC, "" when never-fetched
	RefAge        string   `json:"ref_age"`        // human age, "" when never-fetched
	UpstreamAhead int      `json:"upstream_ahead"` // <base>..remote/base (world has, local lacks)
	LocalAhead    int      `json:"local_ahead"`    // remote/base..<base> (issue-literal)
	LocalLog      []string `json:"local_log"`      // capped oneline listing (issue-literal)
	NeverFetched  bool     `json:"never_fetched"`  // no fetch: reflog entry for the remote ref
	Attempted     bool     `json:"attempted"`      // a BASE_FETCH* event exists (a fetch ran)
	Detail        string   `json:"detail"`         // redacted short reason
}

// Rendered returns the single shared freshness line (plus a capped oneline listing) that
// every surface must reproduce verbatim. It returns "" for no_remote so a repository with
// no configured remote emits byte-identical text to today. This is the ONLY formatting
// site for base freshness; no surface may reformat it.
func (b BaseFreshness) Rendered() string {
	switch b.Outcome {
	case "", "no_remote":
		return ""
	case "fetch_failed":
		if !b.Attempted {
			// Never-attempted: a remote is configured but no fetch was ever issued (no
			// BASE_FETCH* event and no fetch: reflog). The line must claim neither a completed
			// nor a failed fetch — that is the whole point of R4 (shapes: no tracking ref and
			// no event, or the knob resolved OFF before any fetch).
			return fmt.Sprintf("Base freshness: fetch_failed - %s/%s fetch not attempted (no fetch was issued); continuing with the last known base ref", b.Remote, b.Base) + b.listing()
		}
		line := fmt.Sprintf("Base freshness: fetch_failed - %s/%s fetch did not complete", b.Remote, b.Base)
		if b.Detail != "" {
			line += ": " + b.Detail
		} else if b.NeverFetched {
			line += " (no fetched remote-tracking ref)"
		}
		line += "; continuing with the last known base ref"
		return line + b.listing()
	case "fresh":
		return fmt.Sprintf("Base freshness: fresh - %s/%s%s, upstream +0, local +0", b.Remote, b.Base, b.ageClause()) + b.listing()
	default: // stale
		line := fmt.Sprintf("Base freshness: stale - %s/%s%s, upstream +%d, local -%d", b.Remote, b.Base, b.ageClause(), b.UpstreamAhead, b.LocalAhead)
		return line + b.listing()
	}
}

// ageClause renders the " last fetched <ts> (<age> ago)" fragment (reflog-first source
// of truth), degrading to the explicit " (never-fetched)" qualifier when the remote
// tracking ref carries no fetch: reflog entry. There is no fifth outcome label; a
// never-fetched ref still classifies as fresh or stale by drift.
func (b BaseFreshness) ageClause() string {
	if b.NeverFetched || b.FetchedAt == "" {
		return " (never-fetched)"
	}
	if b.RefAge == "" {
		return " last fetched " + b.FetchedAt
	}
	return fmt.Sprintf(" last fetched %s (%s ago)", b.FetchedAt, b.RefAge)
}

func (b BaseFreshness) listing() string {
	if len(b.LocalLog) == 0 {
		return ""
	}
	s := ":\n"
	for _, l := range b.LocalLog {
		s += "  " + l + "\n"
	}
	return strings.TrimRight(s, "\n")
}

// baseFetchCap bounds the short git log --oneline listing rendered on a surface.
const baseFetchCap = 5

// BaseFreshness computes the network-free freshness fact for base against its resolved
// remote-tracking ref. base/remote are the same values the caller already uses for the
// plan/PR surface. It is read-only: it only runs local rev-parse/rev-list/log/reflog
// reads and reads the latest BASE_FETCH* event, never issuing a fetch.
func (w *GitWorkspace) BaseFreshness(repo string, project, collection Row, base, remote string) BaseFreshness {
	base = strings.TrimSpace(base)
	if base == "" {
		base = S(project, "base_branch")
	}
	if remote == "" {
		remote = w.resolveBaseRemote(repo, base)
	}
	bf := BaseFreshness{Outcome: "no_remote", Remote: remote, Base: base}
	if remote == "" {
		return bf // short-circuit: byte-identical output, no git call beyond what runs today
	}
	tracked := "refs/remotes/" + remote + "/" + base
	refOK := w.gitQuiet(repo, "rev-parse", "--verify", "--quiet", tracked).Code == 0
	// One read of the latest base-fetch event drives the truthfulness fields: Attempted is
	// true only when a BASE_FETCH* event actually exists (a fetch ran), and failed only when
	// that latest event is a failure. Absence of both (no event at all) is the never-attempted
	// state, which must render as neither a completed nor a failed fetch (R4).
	lastType := w.latestFetchType(S(collection, "id"))
	bf.Attempted = lastType != ""
	failed := lastType == "BASE_FETCH_FAILED"
	if !refOK {
		bf.Outcome = "fetch_failed"
		bf.NeverFetched = true
		if failed {
			bf.Detail = w.latestFetchDetail(S(collection, "id"))
		}
		return bf
	}
	bf.UpstreamAhead = w.countCommits(repo, base+".."+tracked)
	bf.LocalAhead = w.countCommits(repo, tracked+".."+base)
	bf.FetchedAt, bf.NeverFetched = w.remoteRefFetchedAt(repo, tracked)
	bf.RefAge = humanizeAge(bf.FetchedAt)
	if failed {
		bf.Outcome = "fetch_failed"
		bf.Detail = w.latestFetchDetail(S(collection, "id"))
	} else if bf.UpstreamAhead == 0 && bf.LocalAhead == 0 {
		bf.Outcome = "fresh"
	} else {
		bf.Outcome = "stale"
	}
	bf.LocalLog = w.driftLog(repo, base, tracked, bf.UpstreamAhead)
	return bf
}

// driftLog renders the short capped `git log --oneline` listing of the drift. It prefers
// the upstream-ahead side (the world's commits the local base lacks — the base-drift shape
// the incident is about) and falls back to the issue-literal local-ahead range.
func (w *GitWorkspace) driftLog(repo, base, tracked string, upstreamAhead int) []string {
	if upstreamAhead > 0 {
		return w.onelineLog(repo, base+".."+tracked, baseFetchCap)
	}
	return w.onelineLog(repo, tracked+".."+base, baseFetchCap)
}

// latestFetchDetail returns the redacted error_tail stored on the latest fetch event, if any.
func (w *GitWorkspace) latestFetchDetail(cid string) string {
	typ, payload := w.latestFetchEvent(cid)
	if typ != "BASE_FETCH_FAILED" {
		return ""
	}
	return S(payload, "error_tail")
}

func (w *GitWorkspace) latestFetchType(cid string) string {
	typ, _ := w.latestFetchEvent(cid)
	return typ
}

func (w *GitWorkspace) latestFetchEvent(cid string) (string, Row) {
	if w.Store == nil || cid == "" {
		return "", nil
	}
	// The selection semantics (created_at DESC, id DESC LIMIT 1 over the two base-fetch
	// types) live in exactly one place: the store's LatestEventByTypes accessor, on the
	// public Query path so the freshness read can never deadlock the write path.
	row, found, err := w.Store.LatestEventByTypes(cid, baseFetchEventTypes)
	if err != nil || !found {
		return "", nil
	}
	return S(row, "event_type"), JSONMap(S(row, "payload_json"))
}

func (w *GitWorkspace) countCommits(repo, revRange string) int {
	r := w.gitQuiet(repo, "rev-list", "--count", revRange)
	if r.Code != 0 {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(r.Stdout))
	return n
}

func (w *GitWorkspace) onelineLog(repo, revRange string, capN int) []string {
	r := w.gitQuiet(repo, "log", "--oneline", "-n", strconv.Itoa(capN), revRange)
	if r.Code != 0 {
		return nil
	}
	out := []string{}
	for _, ln := range strings.Split(strings.TrimRight(r.Stdout, "\r\n"), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	return out
}

// remoteRefFetchedAt reads the fetch time from the remote-tracking ref's reflog (source
// of truth: prefer the most recent `fetch:` reflog entry, fall back to any reflog entry)
// with .git/FETCH_HEAD mtime as the last resort; neverFetched is true only when none of
// them yields a timestamp. It never issues network.
func (w *GitWorkspace) remoteRefFetchedAt(repo, tracked string) (string, bool) {
	if r := w.gitQuiet(repo, "log", "-g", "--walk-reflogs", "--format=%ci", "--grep-reflog=fetch", "-n", "1", tracked); r.Code == 0 {
		if ts := parseGitTime(strings.TrimSpace(r.Stdout)); ts != "" {
			return ts, false
		}
	}
	if r := w.gitQuiet(repo, "log", "-g", "--format=%ci", "-n", "1", tracked); r.Code == 0 {
		if ts := parseGitTime(strings.TrimSpace(r.Stdout)); ts != "" {
			return ts, false
		}
	}
	if fi, err := os.Stat(filepath.Join(repo, "FETCH_HEAD")); err == nil {
		return fi.ModTime().UTC().Format(time.RFC3339), false
	}
	return "", true
}

func (w *GitWorkspace) taskPath(project, collection, task Row) string {
	return filepath.Join(w.Cfg.WorktreesDir(), S(project, "id"), S(collection, "id"), S(task, "id"))
}

// parseGitTime converts a git `--format=%ci`/ISO commit date into an RFC3339 UTC string,
// returning "" if it cannot be parsed. It is a pure time parse with no git call.
func parseGitTime(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05 -0700", "2006-01-02 15:04:05 -0700 -0700", time.RFC1123Z} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// humanizeAge renders a coarse "3h"/"5d"/"12m" style age from an RFC3339 timestamp, or ""
// when the timestamp is empty or unparseable (never-fetched).
func humanizeAge(rfc3339 string) string {
	if rfc3339 == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return ""
	}
	d := time.Since(t)
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	}
}

// redactFetchError produces a short, credential-safe error tail for the fetch-failed
// warning and audit event. Stripped URL userinfo (a scheme://user[:pass]@host remote would
// otherwise leak into the durable pr_plans row and a public PR body) and capped to a small
// tail; the raw git stderr is never echoed.
func redactFetchError(stderr, stdout string) string {
	s := strings.TrimSpace(stderr)
	if s == "" {
		s = strings.TrimSpace(stdout)
	}
	// Redact across the WHOLE text first (a credential-bearing URL can appear on any line),
	// then keep only a short trailing line, then cap the tail length.
	s = redactURLCredentials(s)
	lines := strings.Split(s, "\n")
	if len(lines) > 0 {
		s = strings.TrimSpace(lines[len(lines)-1])
	}
	if r := []rune(s); len(r) > 240 {
		s = "..." + string(r[len(r)-240:])
	}
	return s
}

// urlUserinfoRe matches a scheme://userinfo@ prefix so a fetch error naming the remote URL
// can be scrubbed of any embedded credential before it reaches a durable or public surface.
var urlUserinfoRe = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)[^/\s@]+@`)

// redactURLCredentials removes any user[:pass]@ userinfo component from URLs embedded in a
// string, leaving the scheme and host intact so the reason stays legible without leaking a
// credential.
func redactURLCredentials(s string) string {
	return urlUserinfoRe.ReplaceAllString(s, "${1}[redacted]@")
}

func (w *GitWorkspace) PrepareTask(project, collection, task Row) (string, error) {
	repo := w.RepoRoot(project)
	if _, err := w.EnsureCollection(project, collection); err != nil {
		return "", err
	}
	taskPath := w.taskPath(project, collection, task)
	if err := os.MkdirAll(filepath.Dir(taskPath), 0755); err != nil {
		return "", err
	}
	baseRef := S(task, "base_commit")
	if baseRef == "" {
		if S(task, "workspace_mode") == "isolated" {
			baseRef = S(project, "base_branch")
		} else {
			baseRef = S(collection, "integration_branch")
		}
	}

	if ReadOnlyProfiles[S(task, "profile")] {
		if !exists(filepath.Join(taskPath, ".git")) {
			if exists(taskPath) && dirNonEmpty(taskPath) {
				return "", fmt.Errorf("Task worktree path is not empty: %s", taskPath)
			}
			if _, err := w.git(repo, true, "worktree", "add", "--detach", taskPath, baseRef); err != nil {
				return "", err
			}
		} else {
			// A prior read-only worker may have attached this worktree to an
			// unrelated branch. Detach before resetting so recovery never moves
			// or destroys that branch while restoring the assigned candidate.
			if _, err := w.git(taskPath, true, "checkout", "--detach", "--force", baseRef); err != nil {
				return "", err
			}
			if _, err := w.git(taskPath, true, "clean", "-fd"); err != nil {
				return "", err
			}
		}
		h, err := w.git(taskPath, true, "rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		head := strings.TrimSpace(h.Stdout)
		state, err := w.WorkspaceSnapshot(taskPath)
		if err != nil {
			return "", err
		}
		if state.Branch != "" {
			return "", fmt.Errorf("Read-only task %s must use detached HEAD; found branch %s", S(task, "id"), state.Branch)
		}
		var base *string
		if S(task, "base_commit") != "" {
			v := S(task, "base_commit")
			base = &v
		}
		if err := w.Store.SetTaskWorkspace(S(task, "id"), strptr(taskPath), nil, base, strptr(head)); err != nil {
			return "", err
		}
		return taskPath, nil
	}

	branch := S(task, "branch_name")
	if branch == "" {
		branch = fmt.Sprintf("praector/tasks/%s/%s", strings.ToLower(S(collection, "id")), strings.ToLower(S(task, "id")))
	}
	branchExists, err := w.BranchExists(repo, branch)
	if err != nil {
		return "", err
	}
	if !exists(filepath.Join(taskPath, ".git")) {
		if exists(taskPath) && dirNonEmpty(taskPath) {
			return "", fmt.Errorf("Task worktree path is not empty: %s", taskPath)
		}
		if branchExists {
			if _, err = w.git(repo, true, "worktree", "add", taskPath, branch); err != nil {
				return "", err
			}
		} else if _, err = w.git(repo, true, "worktree", "add", "-b", branch, taskPath, baseRef); err != nil {
			return "", err
		}
	}
	state, err := w.validateAttachedBranch(taskPath, branch, "Implementation task "+S(task, "id"))
	if err != nil {
		return "", err
	}
	head := state.Head
	var base *string
	if S(task, "base_commit") != "" {
		v := S(task, "base_commit")
		base = &v
	} else if !branchExists {
		// A fresh collection-mode branch forks at baseRef, so its creation head IS
		// the durable base head. Recording it here (inherit-mode already carries one
		// from CheckpointForDelegation) gives the phantom-write floor an authoritative
		// commit-reachability anchor instead of leaving base_commit NULL.
		v := head
		base = &v
	}
	if err := w.Store.SetTaskWorkspace(S(task, "id"), strptr(taskPath), strptr(branch), base, strptr(head)); err != nil {
		return "", err
	}
	return taskPath, nil
}

func taskGitTitle(task Row) string {
	title := compactText(S(task, "title"), 100)
	if title == "" {
		title = compactText(S(task, "objective"), 100)
	}
	if title == "" {
		title = "Praector task " + S(task, "id")
	}
	return title
}

func taskGitCommitMessage(task Row, operation string, attemptNo int, subjectPrefix string) string {
	subject := taskGitTitle(task)
	if subjectPrefix != "" {
		subject = subjectPrefix + ": " + subject
	}
	lines := []string{subject}
	result := M(task, "result")
	summary := compactText(firstNonEmpty(S(result, "pr_summary"), S(result, "summary")), 700)
	if summary != "" && !strings.EqualFold(summary, taskGitTitle(task)) {
		lines = append(lines, "", summary)
	}
	lines = append(lines, "", "Praector-Collection: "+S(task, "collection_id"), "Praector-Task: "+S(task, "id"))
	if attemptNo > 0 {
		lines = append(lines, fmt.Sprintf("Praector-Attempt: %d", attemptNo))
	}
	if operation != "" {
		lines = append(lines, "Praector-Operation: "+operation)
	}
	return strings.Join(lines, "\n")
}

func (w *GitWorkspace) IsDirty(worktree string) (bool, error) {
	p, err := w.git(worktree, true, "status", "--porcelain")
	return strings.TrimSpace(p.Stdout) != "", err
}

func (w *GitWorkspace) Checkpoint(task Row, attemptNo int, operation string) (string, error) {
	path := S(task, "worktree_path")
	if path == "" || !exists(path) {
		return firstNonEmpty(S(task, "current_head"), S(task, "base_commit")), nil
	}
	if ReadOnlyProfiles[S(task, "profile")] {
		p, err := w.git(path, true, "rev-parse", "HEAD")
		return strings.TrimSpace(p.Stdout), err
	}
	branch := S(task, "branch_name")
	if branch == "" {
		return "", fmt.Errorf("Task %s has no assigned branch to checkpoint", S(task, "id"))
	}
	if _, err := w.validateAttachedBranch(path, branch, "Implementation task "+S(task, "id")); err != nil {
		return "", err
	}
	dirty, err := w.IsDirty(path)
	if err != nil {
		return "", err
	}
	if dirty {
		if _, err = w.git(path, true, "add", "-A"); err != nil {
			return "", err
		}
		message := taskGitCommitMessage(task, operation, attemptNo, "")
		if _, err = w.git(path, true, "-c", "user.name=praector", "-c", "user.email=praector@local", "commit", "-m", message); err != nil {
			return "", err
		}
	}
	state, err := w.validateAttachedBranch(path, branch, "Implementation task "+S(task, "id"))
	if err != nil {
		return "", err
	}
	head := state.Head
	if err := w.Store.SetTaskWorkspace(S(task, "id"), nil, nil, nil, strptr(head)); err != nil {
		return "", err
	}
	return head, nil
}

func (w *GitWorkspace) RollbackReadOnlyChanges(task Row) error {
	path := S(task, "worktree_path")
	if path == "" || !exists(path) {
		return nil
	}
	head := S(task, "current_head")
	if head == "" {
		p, err := w.git(path, true, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		head = strings.TrimSpace(p.Stdout)
	}
	if _, err := w.git(path, true, "checkout", "--detach", "--force", head); err != nil {
		return err
	}
	_, err := w.git(path, true, "clean", "-fd")
	return err
}

func (w *GitWorkspace) IntegrateTask(project, collection, task Row) (string, error) {
	if ReadOnlyProfiles[S(task, "profile")] {
		integration, err := w.EnsureCollection(project, collection)
		if err != nil {
			return "", err
		}
		p, err := w.git(integration, true, "rev-parse", "HEAD")
		return strings.TrimSpace(p.Stdout), err
	}
	branch := S(task, "branch_name")
	if branch == "" {
		return "", fmt.Errorf("Task %s has no branch to integrate", S(task, "id"))
	}
	currentHead := S(task, "current_head")
	if currentHead == "" {
		return "", fmt.Errorf("Task %s has no checkpoint commit to integrate", S(task, "id"))
	}
	path := S(task, "worktree_path")
	if path == "" || !exists(path) {
		return "", fmt.Errorf("Task %s has no available worktree to validate before integration", S(task, "id"))
	}
	state, err := w.validateAttachedBranch(path, branch, "Implementation task "+S(task, "id"))
	if err != nil {
		return "", err
	}
	if state.Head != currentHead {
		return "", fmt.Errorf("Task %s worktree HEAD %s does not match durable checkpoint %s", S(task, "id"), state.Head, currentHead)
	}
	repo := w.RepoRoot(project)
	branchHead, err := w.git(repo, true, "rev-parse", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if got := strings.TrimSpace(branchHead.Stdout); got != currentHead {
		return "", fmt.Errorf("Task %s assigned branch %s points to %s, not durable checkpoint %s", S(task, "id"), branch, got, currentHead)
	}
	target, label := "", ""
	parentID := S(task, "parent_task_id")
	if S(task, "workspace_mode") == "inherit" && parentID != "" {
		parent, err := w.Store.GetTask(parentID)
		if err != nil {
			return "", err
		}
		if S(parent, "profile") == "implement" && S(parent, "worktree_path") != "" {
			target, label = S(parent, "worktree_path"), parentID
			parentBranch := S(parent, "branch_name")
			if parentBranch == "" {
				return "", fmt.Errorf("Parent implementation task %s has no assigned branch", parentID)
			}
			if _, err := w.validateAttachedBranch(target, parentBranch, "Parent implementation task "+parentID); err != nil {
				return "", err
			}
		}
	}
	if target == "" {
		var err error
		target, err = w.EnsureCollection(project, collection)
		if err != nil {
			return "", err
		}
		label = S(collection, "id")
	}
	dirty, err := w.IsDirty(target)
	if err != nil {
		return "", err
	}
	if dirty {
		return "", fmt.Errorf("Integration target %s is dirty; refusing to merge task %s", target, S(task, "id"))
	}
	message := taskGitCommitMessage(task, "integration", 0, "Integrate")
	// Merge the immutable checkpoint SHA after proving the assigned branch
	// still names it. This closes the gap where a worker could switch to an
	// ad-hoc branch while Praector merged a stale managed branch successfully.
	p, err := w.git(target, false, "-c", "user.name=praector", "-c", "user.email=praector@local", "merge", "--no-ff", currentHead, "-m", message)
	if err != nil || p.Code != 0 {
		_, _ = w.git(target, false, "merge", "--abort")
		detail := strings.TrimSpace(firstNonEmpty(p.Stderr, p.Stdout))
		if err != nil && detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("Integration conflict for %s: %s", S(task, "id"), detail)
	}
	h, err := w.git(target, true, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(h.Stdout)
	contained, err := w.IsAncestor(target, currentHead, head)
	if err != nil {
		return "", err
	}
	if !contained {
		return "", fmt.Errorf("Integration verification failed for %s: checkpoint %s is not reachable from target HEAD %s", S(task, "id"), currentHead, head)
	}
	if label != S(collection, "id") {
		if err := w.Store.SetTaskWorkspace(label, nil, nil, nil, strptr(head)); err != nil {
			return "", err
		}
	}
	return head, nil
}

func (w *GitWorkspace) CheckpointForDelegation(taskID string) (string, error) {
	task, err := w.Store.GetTask(taskID)
	if err != nil {
		return "", err
	}
	if ReadOnlyProfiles[S(task, "profile")] {
		return firstNonEmpty(S(task, "current_head"), S(task, "base_commit")), nil
	}
	return w.Checkpoint(task, 0, "delegation-checkpoint")
}

func (w *GitWorkspace) CollectionDiff(project, collection Row, stat bool, target string) (string, error) {
	repo := w.RepoRoot(project)
	base := target
	if base == "" {
		base = S(project, "base_branch")
	}
	branch := S(collection, "integration_branch")
	args := []string{"diff"}
	if stat {
		args = append(args, "--stat")
	}
	args = append(args, base+"..."+branch)
	p, err := w.git(repo, true, args...)
	return p.Stdout, err
}

// gitCLIFlags are CLI flags and subcommand names of git itself that the
// candidate extraction must never report as introduced configuration knobs:
// Praector's own diff plumbing (including this helper) adds them in added
// lines constantly, and they are tool invocations, not project settings.
var gitCLIFlags = map[string]bool{
	"-z": true, "--name-only": true, "--stat": true, "--no-ff": true, "-m": true,
	"--abort": true, "--is-ancestor": true, "--porcelain": true, "--verify": true,
	"--quiet": true, "-b": true, "-C": true, "-e": true, "-U0": true, "--unified=0": true,
	"-c": true, "--full-name": true, "--no-color": true, "--abbrev-commit": true,
	"--no-renames": true, "--git-dir": true, "--name-status": true, "--shortstat": true,
	"--write-tree": true,
	"merge":        true, "diff": true, "status": true, "log": true, "show": true, "add": true,
	"commit": true, "init": true, "checkout": true, "branch": true, "worktree": true,
	"rev-parse": true, "show-ref": true, "merge-base": true, "ls-files": true,
	"update-ref": true, "symbolic-ref": true, "stash": true, "reset": true, "rm": true,
	"merge-tree": true,
}

// commonEnvVars are environment names so ubiquitous that reporting them as
// introduced knobs would be pure noise; the extraction skips them. The
// PRAECTOR_* set is the documented, pre-existing worker environment contract.
var commonEnvVars = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "SHELL": true, "TERM": true, "TMPDIR": true,
	"TEMP": true, "TMP": true, "LANG": true, "LC_ALL": true, "EDITOR": true, "PWD": true,
	"VIRTUAL_ENV": true, "GOPATH": true, "GOROOT": true, "PYTHONPATH": true, "CI": true,
	"PRAECTOR_HOME": true, "PRAECTOR_PROJECT_ID": true, "PRAECTOR_COLLECTION_ID": true,
	"PRAECTOR_TASK_ID": true, "PRAECTOR_ATTEMPT_ID": true, "PRAECTOR_SESSION_ID": true,
	"PRAECTOR_PROFILE": true, "PRAECTOR_WORKTREE": true, "PRAECTOR_CLI": true,
	"PRAECTOR_CDP_URL": true, "PRAECTOR_ARTIFACT_DIR": true, "PRAECTOR_DOLT": true,
}

var (
	flagLiteralRe     = regexp.MustCompile(`"(-{1,2}[a-z][a-z0-9]+(?:-[a-z0-9]+)+)"`)
	envNameRe         = regexp.MustCompile(`\b([A-Z][A-Z0-9]*(?:_[A-Z0-9]+){1,})\b`)
	quotedKeyRe       = regexp.MustCompile(`"([a-z][a-z0-9]*(?:[_-][a-z0-9]+)+)"`)
	settingWordRe     = regexp.MustCompile(`(?i)(config|setting|flag|option|enabled|disabled|toggle|mode)`)
	derivationSkipExt = map[string]bool{".md": true, ".txt": true, ".rst": true, ".license": true, ".lock": true, ".sum": true}
)

// ConfigCandidateOutcome pairs a diff-derived candidate list with an explicit
// basis-availability outcome so a submit or acceptance seam can distinguish
// "this change introduced no knobs" from "no diff basis could be derived".
// BasisUnavailable is empty whenever a derivable three-dot diff basis existed
// (regardless of whether any candidates were found) and non-empty — naming the
// missing ref or state — when the project root is not a Git repository or the
// base/integration branch is absent. A git invocation error against an EXISTING
// basis is returned as a non-nil error and is never folded into this field, so
// a hard git failure can never masquerade as an empty candidate list.
type ConfigCandidateOutcome struct {
	Candidates       []DerivedConfigCandidate
	BasisUnavailable string
}

// DeriveConfigCandidates heuristically derives candidate configuration knobs
// introduced between the project base branch and the collection integration
// branch. The diff basis is deliberately the same three-dot merge-base form
// used by CollectionDiff (`base...integration_branch`, never a two-dot diff,
// which would also count base-branch-side changes as introduced), and the
// changed-path listing uses `-z --name-only` so core.quotePath quoting,
// spaces, or unusual characters cannot silently drop a changed file. The
// added-line scan runs against the added side of the diff regardless of
// rename-detection setting, so a knob introduced via a move/clone is still
// enumerated.
//
// The result is a deterministic, sorted candidate list a passing review must
// account for — NOT a completeness proof: the extraction is narrow
// (flag/key literals, environment-variable names, config/table keys, and
// setting-like struct/map keys) and human-falsifiable in both directions.
// When the repo or either branch simply does not exist (e.g. a collection that
// never created Git state) it returns no candidates with no error; that is an
// ABSENT basis rather than a genuine no-knob diff, so callers that must tell
// the two apart use DeriveConfigCandidatesWithBasis. A git invocation failure
// against an existing basis is returned loudly rather than degraded to an
// empty list.
func (w *GitWorkspace) DeriveConfigCandidates(project, collection Row) ([]DerivedConfigCandidate, error) {
	outcome, err := w.DeriveConfigCandidatesWithBasis(project, collection)
	return outcome.Candidates, err
}

// DeriveConfigCandidatesWithBasis is DeriveConfigCandidates plus an explicit
// absent-basis outcome. An absent basis (a non-Git project root or an absent
// base/integration branch) yields no candidates AND a named
// ConfigCandidateOutcome.BasisUnavailable so a seam can record it as auditable
// state instead of letting it read as a clean no-knob diff. The three-dot
// `base...integration` basis, the `-z` path listing, and the `--no-renames`
// added-side scan are used unchanged on every path that DOES compute
// candidates. A git invocation error against an existing basis is a hard error,
// never an absent-basis outcome.
func (w *GitWorkspace) DeriveConfigCandidatesWithBasis(project, collection Row) (ConfigCandidateOutcome, error) {
	repo := w.RepoRoot(project)
	base := S(project, "base_branch")
	branch := S(collection, "integration_branch")
	// Distinguish the three states explicitly: a git invocation error at the
	// rev-parse gate is a hard error; a git run that reports "not a repository"
	// (non-zero exit, no run error) is an absent basis; and a repository whose
	// base or integration branch is missing is an absent basis naming the ref.
	repoCheck, err := w.git(repo, false, "rev-parse", "--git-dir")
	if err != nil {
		return ConfigCandidateOutcome{}, err
	}
	if repoCheck.Code != 0 {
		return ConfigCandidateOutcome{BasisUnavailable: fmt.Sprintf("project root %s is not a git repository", repo)}, nil
	}
	baseOK, err := w.BranchExists(repo, base)
	if err != nil {
		return ConfigCandidateOutcome{}, err
	}
	if !baseOK {
		return ConfigCandidateOutcome{BasisUnavailable: fmt.Sprintf("base branch %q does not exist", base)}, nil
	}
	branchOK, err := w.BranchExists(repo, branch)
	if err != nil {
		return ConfigCandidateOutcome{}, err
	}
	if !branchOK {
		return ConfigCandidateOutcome{BasisUnavailable: fmt.Sprintf("integration branch %q does not exist", branch)}, nil
	}
	paths, err := w.ChangedPaths(repo, base, branch)
	if err != nil {
		return ConfigCandidateOutcome{}, err
	}
	p, err := w.git(repo, true, "diff", "-z", "--unified=0", "--no-renames", base+"..."+branch)
	if err != nil {
		return ConfigCandidateOutcome{}, err
	}
	return ConfigCandidateOutcome{Candidates: extractConfigCandidates(paths, p.Stdout)}, nil
}

// ChangedPaths lists the files changed between base and head using the
// same three-dot basis as CollectionDiff, NUL-separated on the git side so
// quoting cannot drop a path (CLM-NAMEONLY-Z).
func (w *GitWorkspace) ChangedPaths(repo, base, head string) ([]string, error) {
	p, err := w.git(repo, true, "diff", "-z", "--name-only", base+"..."+head)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, path := range strings.Split(p.Stdout, "\x00") {
		if path = strings.TrimSpace(path); path != "" {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// extractConfigCandidates is the pure, deterministic token extraction over
// the added lines of a unified diff, restricted to the changed paths whose
// extension can plausibly carry a setting. It is separate from the Git call
// so determinism is directly testable.
func extractConfigCandidates(paths []string, diffText string) []DerivedConfigCandidate {
	scannable := map[string]bool{}
	for _, path := range paths {
		if ext := strings.ToLower(filepath.Ext(path)); ext != "" && derivationSkipExt[ext] {
			continue
		}
		scannable[path] = true
	}
	seen := map[string]bool{}
	out := []DerivedConfigCandidate{}
	current := ""
	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "diff --git") || strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "@@") {
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			current = strings.TrimPrefix(strings.TrimSpace(strings.SplitN(line[4:], "\t", 2)[0]), "b/")
			continue
		}
		if strings.HasPrefix(line, "--- ") || !strings.HasPrefix(line, "+") {
			continue
		}
		if current != "" && !scannable[current] {
			continue
		}
		for _, c := range candidateTokensFromLine(current, line[1:]) {
			key := strings.ToLower(c.Token) + "\x00" + c.Path
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Token != out[j].Token {
			return out[i].Token < out[j].Token
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// candidateTokensFromLine applies the narrow per-line heuristics: dashed
// flag literals, SCREAMING_SNAKE environment-variable names, and quoted
// snake_case key literals whose name suggests a setting (or whose file is a
// configuration format rather than Go source).
func candidateTokensFromLine(path, line string) []DerivedConfigCandidate {
	tokens := [][2]string{}
	isGo := strings.HasSuffix(strings.ToLower(path), ".go")
	for _, lit := range flagLiteralRe.FindAllStringSubmatch(line, -1) {
		if flag := lit[1]; !gitCLIFlags[flag] {
			tokens = append(tokens, [2]string{flag, path})
		}
	}
	for _, lit := range envNameRe.FindAllStringSubmatch(line, -1) {
		if name := lit[1]; !commonEnvVars[name] {
			tokens = append(tokens, [2]string{name, path})
		}
	}
	for _, lit := range quotedKeyRe.FindAllStringSubmatch(line, -1) {
		if key := lit[1]; settingWordRe.MatchString(key) || !isGo {
			tokens = append(tokens, [2]string{key, path})
		}
	}
	out := []DerivedConfigCandidate{}
	for _, t := range tokens {
		out = append(out, DerivedConfigCandidate{Token: t[0], Path: t[1]})
	}
	return out
}

func (w *GitWorkspace) BranchWorktree(repo, branch string) (string, error) {
	p, err := w.git(repo, true, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	current := ""
	for _, line := range strings.Split(p.Stdout, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			current = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
			if abs, e := filepath.Abs(current); e == nil {
				current = abs
			}
		} else if line == "branch refs/heads/"+branch && current != "" {
			return current, nil
		} else if strings.TrimSpace(line) == "" {
			current = ""
		}
	}
	return "", nil
}

func (w *GitWorkspace) BranchExists(repo, branch string) (bool, error) {
	p, err := w.git(repo, false, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	return p.Code == 0, nil
}

func (w *GitWorkspace) IsAncestor(repo, ancestor, descendant string) (bool, error) {
	p, err := w.git(repo, false, "merge-base", "--is-ancestor", ancestor, descendant)
	if err != nil {
		return false, err
	}
	return p.Code == 0, nil
}

// RefCommit resolves a branch/rev to its current commit SHA in the project's
// repository (empty string when the ref is unresolvable). It is the single place
// the PR plan/deliver head-SHA predicate reads a branch's live commit, so the plan
// and delivery paths cannot compute "same head" differently (DEC-48609e734f).
func (w *GitWorkspace) RefCommit(project Row, ref string) (string, error) {
	if ref == "" {
		return "", nil
	}
	repo := w.RepoRoot(project)
	p, err := w.git(repo, true, "rev-parse", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(p.Stdout), nil
}

// Re-integration conflict-probe verdicts (fix 4). They classify the outcome of a
// working-tree-free `git merge-tree --write-tree` probe, whose process EXIT CODE is
// the sole conflict predicate (official git spec: 0 clean, 1 conflict, anything
// else the probe could not run). Nothing here scans a resulting tree for conflict
// markers or treats an empty conflicted-file-info list as clean.
const (
	ReintegrateClean    = iota // exit 0: the re-integration would merge cleanly
	ReintegrateConflict        // exit 1: a persistent conflict — keep FAILED
	ReintegrateError           // probe could not run — keep FAILED, never retry the merge
)

// ProbeReintegration reports whether re-integrating the task's immutable checkpoint
// against the CURRENT collection integration HEAD would merge cleanly, using a
// working-tree-free plumbing probe that touches neither the integration worktree
// index nor its working tree. The probe never mutates state; the caller decides
// whether to re-invoke the real (merge --no-ff / merge --abort) integrate path. When
// the probe itself cannot run (an older git lacking merge-tree, or a git error) it
// reports ReintegrateError, which the scheduler treats as a safe FAILED outcome — the
// existing post-merge --is-ancestor containment verification (IsAncestor above) stays
// the documented probe-unavailable fallback, and no version floor is promised.
func (w *GitWorkspace) ProbeReintegration(project, collection Row, task Row) (int, error) {
	target, err := w.EnsureCollection(project, collection)
	if err != nil {
		return ReintegrateError, err
	}
	hp, err := w.git(target, true, "rev-parse", "HEAD")
	if err != nil {
		return ReintegrateError, err
	}
	integrationHead := strings.TrimSpace(hp.Stdout)
	checkpoint := S(task, "current_head")
	if checkpoint == "" {
		checkpoint = S(task, "base_commit")
	}
	if integrationHead == "" || checkpoint == "" {
		return ReintegrateError, nil
	}
	p, err := w.git(target, false, "merge-tree", "--write-tree", integrationHead, checkpoint)
	if err != nil {
		return ReintegrateError, err
	}
	switch p.Code {
	case 0:
		return ReintegrateClean, nil
	case 1:
		return ReintegrateConflict, nil
	default:
		return ReintegrateError, nil
	}
}

func (w *GitWorkspace) AcceptancePlan(project, collection Row, targetBranch string) (Row, error) {
	repo := w.RepoRoot(project)
	source := S(collection, "integration_branch")
	target := targetBranch
	if target == "" {
		target = S(project, "base_branch")
	}
	for _, b := range []string{source, target} {
		ok, err := w.BranchExists(repo, b)
		if err != nil {
			return nil, err
		}
		if !ok {
			if b == source {
				return nil, fmt.Errorf("Collection branch does not exist: %s", b)
			}
			return nil, fmt.Errorf("Target branch does not exist: %s", b)
		}
	}
	sp, err := w.git(repo, true, "rev-parse", source)
	if err != nil {
		return nil, err
	}
	tp, err := w.git(repo, true, "rev-parse", target)
	if err != nil {
		return nil, err
	}
	sc, tc := strings.TrimSpace(sp.Stdout), strings.TrimSpace(tp.Stdout)
	contained, err := w.IsAncestor(repo, sc, tc)
	if err != nil {
		return nil, err
	}
	ff, err := w.IsAncestor(repo, tc, sc)
	if err != nil {
		return nil, err
	}
	d, err := w.git(repo, true, "diff", "--stat", target+"..."+source)
	if err != nil {
		return nil, err
	}
	return Row{"source_branch": source, "source_commit": sc, "target_branch": target, "target_commit": tc, "already_contained": contained, "fast_forward": ff, "diff_stat": strings.TrimRight(d.Stdout, "\r\n")}, nil
}

func (w *GitWorkspace) AcceptCollection(project, collection Row, targetBranch string, noFF bool) (Row, error) {
	repo := w.RepoRoot(project)
	source := S(collection, "integration_branch")
	target := targetBranch
	if target == "" {
		target = S(project, "base_branch")
	}
	for _, b := range []string{source, target} {
		ok, err := w.BranchExists(repo, b)
		if err != nil {
			return nil, err
		}
		if !ok {
			if b == source {
				return nil, fmt.Errorf("Collection branch does not exist: %s", b)
			}
			return nil, fmt.Errorf("Target branch does not exist: %s", b)
		}
	}
	sp, err := w.git(repo, true, "rev-parse", source)
	if err != nil {
		return nil, err
	}
	tp, err := w.git(repo, true, "rev-parse", target)
	if err != nil {
		return nil, err
	}
	sc, before := strings.TrimSpace(sp.Stdout), strings.TrimSpace(tp.Stdout)
	// The CLI can spend time between planning and executing acceptance.
	// Validate again here and merge the resolved object, never a moving ref.
	if S(collection, "verification_level") != "" {
		tasks, e := w.Store.ListTasks(S(collection, "id"))
		if e != nil {
			return nil, e
		}
		if e = requireVerifiedHead(collection, tasks, sc); e != nil {
			return nil, e
		}
	}
	if ip := S(collection, "integration_worktree"); ip != "" && exists(ip) {
		dirty, err := w.IsDirty(ip)
		if err != nil {
			return nil, err
		}
		if dirty {
			return nil, fmt.Errorf("Collection integration worktree is dirty: %s. Resolve or checkpoint those changes before acceptance.", ip)
		}
	}
	contained, err := w.IsAncestor(repo, sc, before)
	if err != nil {
		return nil, err
	}
	if contained {
		return Row{"source_branch": source, "source_commit": sc, "target_branch": target, "target_before_commit": before, "accepted_commit": before, "merge_mode": "already-contained"}, nil
	}
	ff, err := w.IsAncestor(repo, before, sc)
	if err != nil {
		return nil, err
	}
	if !noFF && !ff {
		return nil, fmt.Errorf("Target branch %s has diverged from %s; refusing the safe fast-forward. Review the divergence and retry with `praector collection accept %s --target %s --no-ff` only if a merge commit is intended.", target, source, S(collection, "id"), target)
	}
	targetWT, err := w.BranchWorktree(repo, target)
	if err != nil {
		return nil, err
	}
	temporary := false
	if targetWT == "" {
		re := regexp.MustCompile(`[^A-Za-z0-9._-]+`)
		safe := strings.Trim(re.ReplaceAllString(target, "-"), "-")
		if safe == "" {
			safe = "target"
		}
		targetWT = filepath.Join(w.Cfg.WorktreesDir(), S(project, "id"), S(collection, "id"), "accept-"+safe)
		if err := os.MkdirAll(filepath.Dir(targetWT), 0755); err != nil {
			return nil, err
		}
		if exists(targetWT) && dirNonEmpty(targetWT) {
			return nil, fmt.Errorf("Acceptance worktree path is not empty: %s", targetWT)
		}
		if _, err = w.git(repo, true, "worktree", "add", targetWT, target); err != nil {
			return nil, err
		}
		temporary = true
	}
	if temporary {
		defer func() {
			_, _ = w.git(repo, false, "worktree", "remove", "--force", targetWT)
			_, _ = w.git(repo, false, "worktree", "prune")
		}()
	}
	dirty, err := w.IsDirty(targetWT)
	if err != nil {
		return nil, err
	}
	if dirty {
		return nil, fmt.Errorf("Target branch %s has uncommitted changes in %s; acceptance will not modify a dirty worktree.", target, targetWT)
	}
	mode := "ff-only"
	if noFF {
		p, mergeErr := w.git(targetWT, false, "merge", "--no-ff", sc, "-m", fmt.Sprintf("Accept %s: %s", S(collection, "id"), S(collection, "title")))
		if mergeErr != nil || p.Code != 0 {
			_, _ = w.git(targetWT, false, "merge", "--abort")
			return nil, fmt.Errorf("Acceptance merge conflict for %s into %s: %s", S(collection, "id"), target, strings.TrimSpace(firstNonEmpty(p.Stderr, p.Stdout)))
		}
		mode = "no-ff"
	} else if _, err = w.git(targetWT, true, "merge", "--ff-only", sc); err != nil {
		return nil, err
	}
	ap, err := w.git(targetWT, true, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	return Row{"source_branch": source, "source_commit": sc, "target_branch": target, "target_before_commit": before, "accepted_commit": strings.TrimSpace(ap.Stdout), "merge_mode": mode}, nil
}

func (w *GitWorkspace) CleanupCollection(project, collection Row, deleteBranches bool) (Row, error) {
	repo := w.RepoRoot(project)
	removedWT, removedBranches := []any{}, []any{}
	// skippedBranches is the ONE source of truth for branches the caller asked to
	// delete (deleteBranches true) but which the merged-branch guard declined. Each
	// entry is Row{"branch": name, "reason": category} with category in the small
	// explicit set {"not_merged", "refused"}. When deleteBranches is false the whole
	// branch block below is skipped, so this stays empty and renders as ABSENCE —
	// the "none requested" case never prints a line.
	skippedBranches := []any{}
	tasks, err := w.Store.ListTasks(S(collection, "id"))
	if err != nil {
		return nil, err
	}
	paths := []string{}
	for _, task := range tasks {
		if p := S(task, "worktree_path"); p != "" {
			paths = append(paths, p)
		}
	}
	if p := S(collection, "integration_worktree"); p != "" {
		paths = append(paths, p)
	}
	seen := map[string]bool{}
	for _, path := range paths {
		key := filepath.Clean(path)
		if abs, e := filepath.Abs(path); e == nil && exists(path) {
			key = abs
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if exists(path) {
			_, _ = w.git(repo, false, "worktree", "remove", "--force", path)
			if exists(path) {
				_ = os.RemoveAll(path)
			}
			removedWT = append(removedWT, path)
		}
	}
	_, _ = w.git(repo, false, "worktree", "prune")

	if deleteBranches {
		acceptance, err := w.Store.GetCollectionAcceptance(S(collection, "id"), "")
		if err != nil {
			return nil, err
		}
		// Mergedness reference for the non-forcing `git branch -d` safety: the
		// acceptance target when present; otherwise the project base branch. A
		// COMPLETE collection's work is integrated into the integration branch (which
		// is meant to land on base), so base is the safe "is this branch already
		// merged somewhere durable?" floor for the freely-cleanable task branches.
		target := ""
		if acceptance != nil {
			target = S(acceptance, "target_branch")
		}
		if target == "" {
			target = S(project, "base_branch")
		}
		tpSHA := ""
		if tp, te := w.git(repo, true, "rev-parse", target+"^{commit}"); te == nil {
			tpSHA = strings.TrimSpace(tp.Stdout)
		}
		// deleteIfMerged removes a branch with the non-forcing `git branch -d` ONLY
		// when it resolves and is an ancestor of the target — the same mergedness
		// safety the accepted path always used. A refused delete (unmerged branch) or
		// an unresolvable reference leaves the branch untouched; nothing here ever
		// force-deletes or removes a remote branch.
		deleteIfMerged := func(branch string) {
			if branch == "" || branch == target {
				return
			}
			if be, err := w.BranchExists(repo, branch); err != nil || !be {
				return
			}
			skip := func(reason string) {
				skippedBranches = append(skippedBranches, Row{"branch": branch, "reason": reason})
			}
			bp, e1 := w.git(repo, true, "rev-parse", branch+"^{commit}")
			if e1 != nil {
				skip("refused")
				return
			}
			bs := strings.TrimSpace(bp.Stdout)
			if bs == "" || tpSHA == "" {
				skip("refused")
				return
			}
			if ok, e := w.IsAncestor(repo, bs, tpSHA); e != nil || !ok {
				skip("not_merged")
				return
			}
			if p, _ := w.git(repo, false, "branch", "-d", branch); p.Code == 0 {
				removedBranches = append(removedBranches, branch)
			} else {
				skip("refused")
			}
		}
		// Task branches are freely cleanable: their work is integrated once the
		// collection is COMPLETE, so a merged task branch is deletable regardless of
		// acceptance (part C: task-branch cleanup is NOT acceptance-gated).
		for _, task := range tasks {
			deleteIfMerged(S(task, "branch_name"))
		}
		// The collection integration branch is the ONLY acceptance-gated branch. It is
		// deleted when the collection has been accepted OR carries an explicit discard
		// record (the non-status arm per DEC-de2c6ba1ce), and NEVER otherwise — this
		// holds under --force too, which the service layer resolves to a worktree-only
		// bypass that still reaches this branch guard without an acceptance.
		collectionAllowed := acceptance != nil
		if !collectionAllowed {
			discarded, derr := w.Store.CollectionExplicitlyDiscarded(S(collection, "id"))
			if derr != nil {
				return nil, derr
			}
			collectionAllowed = discarded
		}
		if collectionAllowed {
			deleteIfMerged(S(collection, "integration_branch"))
		}
	}
	return Row{"worktrees": removedWT, "branches": removedBranches, "skipped_branches": skippedBranches}, nil
}
