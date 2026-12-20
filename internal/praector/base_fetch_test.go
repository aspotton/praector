package praector

// Tests for the once-per-Collection origin base refresh and the three-surface freshness
// rendering added for GitHub issue #10. All tests are network-free: they use a local bare
// repository as the remote (advanced out of band via plumbing) and assert durable behavior,
// not just helper-level outputs. The worker container has no `make` and no `docker`, so
// these are run directly via `go test ./internal/praector/ -run TestBase`.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gitBare inits a bare repository without the -C flag (git's -C cannot be empty) and points
// HEAD at a dangling ref so plumbing fetches into refs/heads/main are never refused as a
// "fetch into currently checked-out branch".
func gitBare(t *testing.T, bare string) {
	t.Helper()
	git, err := RequireBinary("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	if _, e := Run(context.Background(), []string{git, "init", "--bare", bare}, "", nil, "", true); e != nil {
		t.Fatal(e)
	}
	if _, e := Run(context.Background(), []string{git, "-C", bare, "symbolic-ref", "HEAD", "refs/heads/praector-dangling"}, "", nil, "", true); e != nil {
		t.Fatal(e)
	}
}

// seedBareFromRepo creates a bare repository whose refs/heads/main equals src's current
// HEAD, populated via a plumbing fetch (git-push is policy-denied in the worker).
func seedBareFromRepo(t *testing.T, src string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote.git")
	gitBare(t, bare)
	gitTest(t, bare, "fetch", src, "HEAD:refs/heads/main")
	return bare
}

// advanceBareOutBand moves the bare's refs/heads/main forward by one commit created in a
// throwaway branch of src, leaving src's own main unchanged (the out-of-band upstream merge).
func advanceBareOutBand(t *testing.T, bare, src string) string {
	t.Helper()
	gitTest(t, src, "checkout", "-b", "advance", "main")
	if err := os.WriteFile(filepath.Join(src, "upstream.txt"), []byte("upstream\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, src, "add", "upstream.txt")
	gitTest(t, src, "commit", "-m", "upstream drift commit")
	newSHA := gitTest(t, src, "rev-parse", "HEAD")
	gitTest(t, bare, "fetch", src, "refs/heads/advance:refs/heads/main")
	gitTest(t, src, "checkout", "main")
	gitTest(t, src, "branch", "-D", "advance")
	return newSHA
}

func freshWorkspaceWithRemote(t *testing.T) (*Store, *GitWorkspace, Row, Row, string, string) {
	t.Helper()
	repo := t.TempDir()
	git, err := RequireBinary("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	if _, err = Run(context.Background(), []string{git, "init", "-b", "main", repo}, "", nil, "", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "config", "user.email", "praector@test")
	gitTest(t, repo, "config", "user.name", "Praector Test")
	if err = os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	gitTest(t, repo, "commit", "-m", "first")
	if err = os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\nsecond\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "README.md")
	gitTest(t, repo, "commit", "-m", "second")
	bare := seedBareFromRepo(t, repo)
	gitTest(t, repo, "remote", "add", "origin", bare)
	gitTest(t, repo, "config", "--add", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")

	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(repo))
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateCollectionWithCoordinator(S(project, "id"), "Base freshness", "Exercise base freshness (https://github.com/o/r/issues/10)", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewGitWorkspace(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, w, project, c, repo, bare
}

func newCollectionIn(t *testing.T, s *Store, project Row, title string) Row {
	t.Helper()
	c, _, err := s.CreateCollectionWithCoordinator(S(project, "id"), title, title, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fetchCountForCollection(t *testing.T, s *Store, cid string) int {
	t.Helper()
	r, err := s.Query("SELECT COUNT(*) AS n FROM events WHERE collection_id=" + SQLLiteral(cid) + " AND event_type IN ('BASE_FETCHED','BASE_FETCH_FAILED')")
	if err != nil || len(r) == 0 {
		return 0
	}
	return I(r[0], "n")
}

// AC2 + MUST HAVE 2: integration seeds from the freshly-fetched remote ref, fetched exactly
// once per Collection (never again on a later EnsureCollection whose branch already exists).
func TestBaseFetchFreshIntegrationRunsOncePerCollection(t *testing.T) {
	s, w, project, c, repo, bare := freshWorkspaceWithRemote(t)
	localMain := gitTest(t, repo, "rev-parse", "main")
	advanced := advanceBareOutBand(t, bare, repo)
	if advanced == localMain {
		t.Fatal("advanceBareOutBand must move the bare, not the local main")
	}
	if got := fetchCountForCollection(t, s, S(c, "id")); got != 0 {
		t.Fatalf("no fetch may run before EnsureCollection (count %d)", got)
	}
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, repo, "rev-parse", S(c, "integration_branch")); got != advanced {
		t.Fatalf("integration branch must seed from the advanced origin/main: got %s want %s", got, advanced)
	}
	if got := fetchCountForCollection(t, s, S(c, "id")); got != 1 {
		t.Fatalf("EnsureCollection must record exactly one BASE_FETCH* event, got %d", got)
	}
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatal(err)
	}
	if got := fetchCountForCollection(t, s, S(c, "id")); got != 1 {
		t.Fatalf("a second EnsureCollection on an existing branch must not refetch, got %d", got)
	}
}

// AC4 + MUST HAVE 4: a broken remote warns and continues; the Collection is neither FAILED
// nor BLOCKED, integration keeps the last-known base, and a redacted BASE_FETCH_FAILED event
// is recorded.
func TestBaseFetchFailureWarnsAndContinues(t *testing.T) {
	s, w, project, c, repo, _ := freshWorkspaceWithRemote(t)
	localMain := gitTest(t, repo, "rev-parse", "main")
	gitTest(t, repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "does-not-exist.git"))
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatalf("a fetch failure must not fail EnsureCollection: %v", err)
	}
	if got := gitTest(t, repo, "rev-parse", S(c, "integration_branch")); got != localMain {
		t.Fatalf("on fetch failure the integration branch must stay on the last-known local base: got %s want %s", got, localMain)
	}
	rows, err := s.Query("SELECT payload_json FROM events WHERE collection_id=" + SQLLiteral(S(c, "id")) + " AND event_type='BASE_FETCH_FAILED'")
	if err != nil || len(rows) == 0 {
		t.Fatalf("BASE_FETCH_FAILED event missing: rows=%d err=%v", len(rows), err)
	}
	p := JSONMap(S(rows[0], "payload_json"))
	if _, ok := p["error_tail"]; !ok {
		t.Fatalf("BASE_FETCH_FAILED payload must include an error_tail: %#v", p)
	}
	if c2, err := s.GetCollection(S(c, "id")); err != nil {
		t.Fatal(err)
	} else if st := S(c2, "status"); st == "BLOCKED" || st == "FAILED" {
		t.Fatalf("a fetch failure must never fail or block the Collection (status %q)", st)
	}
}

// redactFetchError must strip credential userinfo and cap the tail (MUST NOT credential
// leak into durable/public surfaces; directive planner_directive:6).
func TestRedactFetchErrorStripsCredentials(t *testing.T) {
	raw := `fatal: Authentication failed for 'https://user:secret@github.com/o/r.git/'`
	got := redactFetchError(raw, "")
	if strings.Contains(got, "user:secret") || strings.Contains(got, "secret@") {
		t.Fatalf("credential leaked through redaction: %q", got)
	}
	if !strings.Contains(got, "[redacted]@") {
		t.Fatalf("expected redacted userinfo marker, got %q", got)
	}
	long := strings.Repeat("x", 5000)
	if len(redactFetchError(long, "")) > 300 {
		t.Fatal("error tail must be capped to a short tail")
	}
}

// AC1 + MUST HAVE 7/8: the four outcomes render distinctly across the shared renderer, and
// the PR footer reproduces it verbatim.
func TestBaseFreshnessRendersFourOutcomes(t *testing.T) {
	_, w, project, c, repo, bare := freshWorkspaceWithRemote(t)
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatal(err)
	}
	fresh := w.BaseFreshness(repo, project, c, S(project, "base_branch"), "")
	if fresh.Outcome != "fresh" || !strings.HasPrefix(fresh.Rendered(), "Base freshness: fresh - ") {
		t.Fatalf("after a fresh fetch the outcome must be fresh, got %#v rendered=%q", fresh, fresh.Rendered())
	}
	advanceBareOutBand(t, bare, repo)
	gitTest(t, repo, "fetch", "origin", "main")
	stale := w.BaseFreshness(repo, project, c, S(project, "base_branch"), "")
	if stale.Outcome != "stale" || stale.UpstreamAhead == 0 || !strings.HasPrefix(stale.Rendered(), "Base freshness: stale - ") {
		t.Fatalf("after out-of-band upstream drift the outcome must be stale, got %#v", stale)
	}
	// fetch_failed: a fresh collection whose only fetch attempt targets a dead remote.
	gitTest(t, repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	c2 := newCollectionIn(t, w.Store, project, "fetch-failed-collection")
	if _, err := w.EnsureCollection(project, c2); err != nil {
		t.Fatal(err)
	}
	ff := w.BaseFreshness(repo, project, c2, S(project, "base_branch"), "")
	if ff.Outcome != "fetch_failed" || !strings.HasPrefix(ff.Rendered(), "Base freshness: fetch_failed - ") {
		t.Fatalf("after a fetch failure the outcome must be fetch_failed, got %#v rendered=%q", ff, ff.Rendered())
	}
	// The PR footer carries the same rendered text via BuildPullRequestBody's extras.
	tasks := Rows{{"profile": "implement", "status": "COMPLETE", "title": "i", "result": Row{"pr_summary": "s"}}}
	cRow := Row{"id": S(c2, "id"), "title": "T", "objective": "O", "integration_branch": S(c2, "integration_branch")}
	footer := BuildPullRequestBody(cRow, tasks, "abcdef123456", ff.Rendered())
	if !strings.Contains(footer, "Base freshness: fetch_failed - ") {
		t.Fatalf("PR footer must carry the shared freshness text:\n%s", footer)
	}
	// no_remote short-circuits to empty rendering.
	nrRepo := t.TempDir()
	git, _ := RequireBinary("git")
	if _, err := Run(context.Background(), []string{git, "init", "-b", "main", nrRepo}, "", nil, "", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, nrRepo, "config", "user.email", "p@t")
	gitTest(t, nrRepo, "config", "user.name", "P")
	_ = os.WriteFile(filepath.Join(nrRepo, "x"), []byte("x"), 0644)
	gitTest(t, nrRepo, "add", ".")
	gitTest(t, nrRepo, "commit", "-m", "c")
	s2, cfg2 := newFakeStore(t)
	p2, err := s2.RegisterProject(testProjectConfig(nrRepo))
	if err != nil {
		t.Fatal(err)
	}
	cn := newCollectionIn(t, s2, p2, "no-remote")
	w2, err := NewGitWorkspace(s2, cfg2)
	if err != nil {
		t.Fatal(err)
	}
	if nr := w2.BaseFreshness(nrRepo, p2, cn, "main", ""); nr.Outcome != "no_remote" || nr.Rendered() != "" {
		t.Fatalf("a no-remote repo must short-circuit to empty rendering, got %#v rendered=%q", nr, nr.Rendered())
	}
}

// AC3: no-remote projects record zero fetch events and the PR body stays byte-identical.
func TestBaseFetchNoRemoteControl(t *testing.T) {
	repo := t.TempDir()
	git, err := RequireBinary("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	if _, err = Run(context.Background(), []string{git, "init", "-b", "main", repo}, "", nil, "", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "config", "user.email", "p@t")
	gitTest(t, repo, "config", "user.name", "P")
	if err = os.WriteFile(filepath.Join(repo, "a"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "a")
	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(repo))
	if err != nil {
		t.Fatal(err)
	}
	c := newCollectionIn(t, s, project, "no-remote")
	w, err := NewGitWorkspace(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatal(err)
	}
	if after := fetchCountForCollection(t, s, S(c, "id")); after != 0 {
		t.Fatalf("a project with no configured remote must record zero BASE_FETCH* events, got %d", after)
	}
	cRow := Row{"id": "COL-x", "title": "T", "objective": "O", "integration_branch": "i"}
	tasks := Rows{{"profile": "implement", "status": "COMPLETE", "title": "i", "result": Row{"pr_summary": "s", "changes": []any{"c1"}}}}
	if BuildPullRequestBody(cRow, tasks, "abcdef123456") != BuildPullRequestBody(cRow, tasks, "abcdef123456", "") {
		t.Fatal("BuildPullRequestBody must stay byte-identical when the shared renderer returns empty")
	}
}

// MUST HAVE 3 / qa_directive:4: the exec site is non-interactive and bounded, so an
// unreachable remote fails fast as BASE_FETCH_FAILED rather than hanging.
func TestBaseFetchNonInteractiveFailuresDontHang(t *testing.T) {
	s, w, project, c, repo, _ := freshWorkspaceWithRemote(t)
	gitTest(t, repo, "remote", "set-url", "origin", "file:///nonexistent/praector-test-repo.git")
	if _, err := w.EnsureCollection(project, c); err != nil {
		t.Fatalf("the fetch failure path must not error out: %v", err)
	}
	if got := fetchCountForCollection(t, s, S(c, "id")); got != 1 {
		t.Fatalf("exactly one BASE_FETCH event must be recorded, got %d", got)
	}
}

// MUST HAVE 11 / qa_directive:6: the PR body references and closes the originating issue
// derived deterministically from the objective, and omits the line otherwise.
func TestPRLinkReferencesOriginatingIssue(t *testing.T) {
	c := Row{"id": "COL-1", "title": "T", "objective": "Fix bug (see https://github.com/o/r/issues/10).", "integration_branch": "i"}
	tasks := Rows{{"profile": "implement", "status": "COMPLETE", "title": "i", "result": Row{"pr_summary": "s"}}}
	body := BuildPullRequestBody(c, tasks, "abcdef123456")
	for _, x := range []string{"Issue: https://github.com/o/r/issues/10", "Closes: https://github.com/o/r/issues/10"} {
		if !strings.Contains(body, x) {
			t.Fatalf("body must contain %q:\n%s", x, body)
		}
	}
	c2 := Row{"id": "COL-2", "title": "T", "objective": "No URL here", "integration_branch": "i"}
	if body2 := BuildPullRequestBody(c2, tasks, "abcdef123456"); strings.Contains(body2, "- Issue:") || strings.Contains(body2, "- Closes:") {
		t.Fatalf("issue line must not appear when the objective has no GitHub issue URL:\n%s", body2)
	}
}

// MUST HAVE 8 + never-fetched qualifier: pin the exact renderer shape quoted in the report.
func TestBaseFreshnessRendererShape(t *testing.T) {
	stale := BaseFreshness{Outcome: "stale", Remote: "origin", Base: "main", FetchedAt: "2026-12-20T15:13:30Z", RefAge: "3h", UpstreamAhead: 2, LocalAhead: 1, LocalLog: []string{"abc1234 upstream drift"}}
	got := stale.Rendered()
	for _, x := range []string{"Base freshness: stale - origin/main last fetched 2026-12-20T15:13:30Z (3h ago), upstream +2, local -1", "abc1234 upstream drift"} {
		if !strings.Contains(got, x) {
			t.Fatalf("stale rendering missing %q:\n%s", x, got)
		}
	}
	// R4: a never-attempted fetch (remote configured, no BASE_FETCH* event) must NOT claim a
	// completed or failed fetch. The old assertion pinned this defect (it required the
	// "never-fetched" wording produced by the pre-fix fetch_failed path); it is deliberately
	// corrected to require never-attempted text instead.
	na := BaseFreshness{Outcome: "fetch_failed", Remote: "origin", Base: "main", NeverFetched: true}
	gna := na.Rendered()
	if !strings.Contains(gna, "fetch not attempted") {
		t.Fatalf("never-attempted must render a not-attempted line:\n%s", gna)
	}
	for _, forbidden := range []string{"did not complete", "succeeded", " completed"} {
		if strings.Contains(strings.ToLower(gna), strings.ToLower(forbidden)) {
			t.Fatalf("never-attempted text must claim neither a completed nor a failed fetch, found %q:\n%s", forbidden, gna)
		}
	}
	if (BaseFreshness{Outcome: "no_remote"}).Rendered() != "" {
		t.Fatal("no_remote must render empty")
	}
}

// R4/qa_directive:4: the THREE never-attempted-adjacent shapes must render distinctly —
// fetch-attempted-and-failed, fetch-never-attempted, and no-remote — so the label is truthful
// rather than asserting a fetch that never happened. Green tests alone are NOT R4 evidence;
// this test is the checkable artifact.
func TestBaseFreshnessNeverAttemptedDistinct(t *testing.T) {
	// (1) fetch attempted and failed: a BASE_FETCH_FAILED event exists -> Attempted, error_tail.
	failed := BaseFreshness{Outcome: "fetch_failed", Remote: "origin", Base: "main", Attempted: true, Detail: "authentication required"}
	gf := failed.Rendered()
	if !strings.Contains(gf, "fetch did not complete") || !strings.Contains(gf, "authentication required") {
		t.Fatalf("attempted-and-failed must render a did-not-complete line with the reason:\n%s", gf)
	}
	// (2) fetch never attempted: no event at all.
	na := BaseFreshness{Outcome: "fetch_failed", Remote: "origin", Base: "main", NeverFetched: true}
	gn := na.Rendered()
	if !strings.Contains(gn, "fetch not attempted") {
		t.Fatalf("never-attempted must render the not-attempted line:\n%s", gn)
	}
	// (3) no remote configured: empty.
	nr := (BaseFreshness{Outcome: "no_remote"}).Rendered()
	// All three renderings must be mutually distinct.
	if gf == gn || gn == nr || gf == nr {
		t.Fatalf("the three shapes must render distinctly:\nfailed=%q\nnever=%q\nno_remote=%q", gf, gn, nr)
	}
	// The never-attempted text claims neither a completed nor a failed fetch.
	for _, forbidden := range []string{"did not complete", "succeeded"} {
		if strings.Contains(strings.ToLower(gn), strings.ToLower(forbidden)) {
			t.Fatalf("never-attempted text must not claim %q:\n%s", forbidden, gn)
		}
	}
}

// MUST HAVE 6: the single PRAECTOR_BASE_FETCH env override is pure env-wins-over-file.
func TestBaseFetchEnvOverridePosture(t *testing.T) {
	base := ProjectConfig{Capabilities: DefaultProjectCapabilities()} // default ON
	t.Setenv("PRAECTOR_BASE_FETCH", "0")
	if base.BaseFetchEnabled() {
		t.Fatal("falsey env must force the knob off even though the default is on")
	}
	t.Setenv("PRAECTOR_BASE_FETCH", "true")
	if !base.BaseFetchEnabled() {
		t.Fatal("truthy env must force the knob on")
	}
	t.Setenv("PRAECTOR_BASE_FETCH", "   ")
	if !base.BaseFetchEnabled() {
		t.Fatal("a whitespace-only env value must leave the file setting untouched")
	}
	t.Setenv("PRAECTOR_BASE_FETCH", "not-a-boolean")
	if !base.BaseFetchEnabled() {
		t.Fatal("an unrecognized env value must leave the file setting untouched")
	}
	off := ProjectConfig{Capabilities: ProjectCapabilities{BaseFetch: false, CurrentExternalResearch: true, explicit: true}}
	t.Setenv("PRAECTOR_BASE_FETCH", "yes")
	if !off.BaseFetchEnabled() {
		t.Fatal("truthy env must override a file-disabled setting (env wins)")
	}
}

// R2: the PR (cli resolvePRRemote) and base-fetch (workspace resolveBaseRemote) call sites
// must resolve to the SAME remote for the SAME configuration (both funnel through the one
// shared resolveRemoteFrom ladder), and the base path must fail soft where the PR path errors.
func TestRemoteResolverSharedLadderAgreement(t *testing.T) {
	git, err := RequireBinary("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	newRepo := func(remotes ...[2]string) string {
		dir := t.TempDir()
		if _, e := Run(context.Background(), []string{git, "init", "-b", "main", dir}, "", nil, "", true); e != nil {
			t.Fatal(e)
		}
		gitTest(t, dir, "config", "user.email", "p@t")
		gitTest(t, dir, "config", "user.name", "P")
		for _, r := range remotes {
			gitTest(t, dir, "remote", "add", r[0], r[1])
		}
		return dir
	}
	s, cfg := newFakeStore(t)
	w, e := NewGitWorkspace(s, cfg)
	if e != nil {
		t.Fatal(e)
	}
	cases := []struct {
		name        string
		remotes     [][2]string
		wantResolve string
		baseEmpty   bool // true => base path yields "" (fail-soft); PR path may error
	}{
		{"origin", [][2]string{{"origin", "/x.git"}}, "origin", false},
		{"lone-non-origin", [][2]string{{"upstream", "/x.git"}}, "upstream", false},
		{"none", nil, "", true},
		{"ambiguous-two", [][2]string{{"alpha", "/a.git"}, {"beta", "/b.git"}}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := newRepo(tc.remotes...)
			got := w.resolveBaseRemote(dir, "main")
			if tc.baseEmpty {
				if got != "" {
					t.Fatalf("base path must fail soft to no-remote, got %q", got)
				}
			} else if got != tc.wantResolve {
				t.Fatalf("base resolver chose %q want %q", got, tc.wantResolve)
			}
			// The PR call site agrees on the positive cases (no explicit override).
			if !tc.baseEmpty {
				pr, pe := resolvePRRemote(dir, "main", "")
				if pe != nil {
					t.Fatalf("PR resolver must not error here: %v", pe)
				}
				if pr != got {
					t.Fatalf("PR resolver %q diverges from base resolver %q for the same config", pr, got)
				}
			}
		})
	}
}

// R5: the auto-Closes inference is guarded to a single DISTINCT github.com issue. Repeated
// identical URLs still close (AC7); several distinct issues reference only (no keyword) with an
// explicit no-auto-close note; a non-github.com /issues/N URL gains NO closing keyword.
func TestPRLinkGuardsClosingKeyword(t *testing.T) {
	tasks := Rows{{"profile": "implement", "status": "COMPLETE", "title": "i", "result": Row{"pr_summary": "s"}}}
	build := func(obj string) string {
		return BuildPullRequestBody(Row{"id": "COL-1", "title": "T", "objective": obj, "integration_branch": "i"}, tasks, "abcdef123456")
	}
	// Single github issue -> reference + close (AC7 preserved).
	single := build("Fix per https://github.com/o/r/issues/10.")
	if !strings.Contains(single, "- Closes: https://github.com/o/r/issues/10") {
		t.Fatalf("single distinct issue must still close:\n%s", single)
	}
	// Repeated SAME url -> still exactly one close (distinct-identity, not occurrence).
	dup := build("See https://github.com/o/r/issues/10 and again https://github.com/o/r/issues/10.")
	if !strings.Contains(dup, "- Closes: https://github.com/o/r/issues/10") {
		t.Fatalf("a repeated identical URL must still close:\n%s", dup)
	}
	if n := strings.Count(dup, "- Closes:"); n != 1 {
		t.Fatalf("repeated URL must emit exactly one Closes keyword, got %d:\n%s", n, dup)
	}
	// Two DISTINCT github issues -> references only, no closing keyword, explicit note.
	multi := build("Relates https://github.com/o/r/issues/10 and supersedes https://github.com/o/r/issues/11")
	if strings.Contains(multi, "- Closes:") || strings.Contains(multi, "Closes ") {
		t.Fatalf("multi-distinct issues must NOT emit any closing keyword:\n%s", multi)
	}
	for _, u := range []string{"issues/10", "issues/11"} {
		if !strings.Contains(multi, u) {
			t.Fatalf("multi case must reference %s:\n%s", u, multi)
		}
	}
	if !strings.Contains(multi, "none are auto-closed") {
		t.Fatalf("multi case must state nothing is auto-closed:\n%s", multi)
	}
	// A non-github /issues/N URL gains no keyword (and is not referenced).
	gitlab := build("See https://gitlab.com/o/r/issues/10 for context")
	if strings.Contains(gitlab, "Closes") || strings.Contains(gitlab, "gitlab.com/o/r/issues/10") {
		t.Fatalf("a non-github.com issue URL must gain no closing keyword or reference:\n%s", gitlab)
	}
	// Trailing sentence punctuation must be stripped from the emitted link.
	punct := build("Fix https://github.com/o/r/issues/10.")
	if !strings.Contains(punct, "- Closes: https://github.com/o/r/issues/10\n") && !strings.HasSuffix(strings.TrimSpace(punct), "issues/10") {
		if strings.Contains(punct, "issues/10.") {
			t.Fatalf("trailing punctuation must be stripped:\n%s", punct)
		}
	}
}
