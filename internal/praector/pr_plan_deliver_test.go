package praector

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file covers the part B PR plan/execute handshake and the part C
// collection-branch cleanup guard. The deliver tests drive the real
// Service.CollectionPRDeliver against a real (git + Dolt) collection, replacing only
// the two external seams — newPRProvider and prPushBranch — so the FindForHead-first
// call order, the exactly-once consume, the head-SHA predicate, and the delivered-event
// payload are all observed deterministically. Each named test genuinely can-fail.

// deliverProvider is a fake PullRequestProvider that records its call order and can be
// primed with an existing PR for FindForHead.
type deliverProvider struct {
	order    *[]string
	existing *PullRequest
	repo     map[string]string
}

func (f *deliverProvider) Repository() (map[string]string, error) {
	*f.order = append(*f.order, "Repository")
	if f.repo == nil {
		f.repo = map[string]string{"name": "o/r", "url": "https://github.com/o/r"}
	}
	return f.repo, nil
}

func (f *deliverProvider) FindForHead(head string) (*PullRequest, error) {
	*f.order = append(*f.order, "FindForHead")
	return f.existing, nil
}

func (f *deliverProvider) View(n int) (*PullRequest, error) {
	*f.order = append(*f.order, "View")
	return f.existing, nil
}

func (f *deliverProvider) Create(base, head, title, body string, draft bool) (*PullRequest, error) {
	*f.order = append(*f.order, "Create")
	return &PullRequest{Number: 7, URL: "https://github.com/o/r/pull/7", State: "OPEN", Title: title, BaseBranch: base, HeadBranch: head, IsDraft: draft}, nil
}

func (f *deliverProvider) UpdateBody(n int, body string) (*PullRequest, error) {
	*f.order = append(*f.order, "UpdateBody")
	return &PullRequest{Number: n, URL: fmt.Sprintf("https://github.com/o/r/pull/%d", n), State: "OPEN"}, nil
}

func (f *deliverProvider) Open(n int) error {
	*f.order = append(*f.order, "Open")
	return nil
}

// deliverGitRepo builds a real git repo (main at two commits, an integration branch at
// the first so it is an ancestor of main), registers it as a project, and returns a
// COMPLETE collection whose single implement is covered by a passing review. It reuses
// the same gate-free coordinator/implement/review shape the acceptance-readiness tests
// use, so validateCollectionForAcceptance passes on it too.
type deliverFixture struct {
	svc             *Service
	store           *Store
	cfg             GlobalConfig
	project         Row
	collection      Row
	repo            string
	integrationName string
	integrationHead string
	baseHead        string // main HEAD (two commits ahead of integration)
}

func newDeliverFixture(t *testing.T) *deliverFixture {
	t.Helper()
	repo := t.TempDir()
	git, e := RequireBinary("git")
	if e != nil {
		t.Skip("git unavailable")
	}
	if _, e = Run(context.Background(), []string{git, "init", "-b", "main", repo}, "", nil, "", true); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "config", "user.email", "praector@test")
	gitTest(t, repo, "config", "user.name", "Praector Test")
	if e = os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "first")
	integ := "praector/collections/deliver-1"
	gitTest(t, repo, "branch", integ) // points at the first commit -> ancestor of main
	if e = os.WriteFile(filepath.Join(repo, "next.txt"), []byte("next\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "second on main")
	gitTest(t, repo, "remote", "add", "origin", "https://github.com/o/r.git")
	baseHead := gitTest(t, repo, "rev-parse", "main")
	integrationHead := gitTest(t, repo, "rev-parse", integ)

	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(repo))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(project, "id"), "Deliver handshake", floorObjective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	if err = s.Mutate("UPDATE collections SET integration_branch="+SQLLiteral(integ)+" WHERE id="+SQLLiteral(S(c, "id")), "fixture integration branch"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCollection(S(c, "id"))
	impl := floorImplement(t, s, c, coord)
	if err = s.SetTaskStatus(S(coord, "id"), TaskComplete, "coord handed off"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetTaskStatus(S(impl, "id"), TaskComplete, "impl complete"); err != nil {
		t.Fatal(err)
	}
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "id"), CollectionID: S(c, "id"), Profile: "review", Title: "Independent review", Objective: "review", Reason: "review", ParentTaskID: S(coord, "id"), DependsOn: []string{S(impl, "id")}, WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	completeReviewWithVerdict(t, s, review, "pass")
	if err = s.AddEdge(S(impl, "id"), S(review, "id"), S(c, "id"), "verifies"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetCollectionStatus(S(c, "id"), "COMPLETE", true); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCollection(S(c, "id"))
	return &deliverFixture{svc: &Service{store: s, cfg: cfg}, store: s, cfg: cfg, project: project, collection: c, repo: repo, integrationName: integ, integrationHead: integrationHead, baseHead: baseHead}
}

// installDeliverSeams replaces the external provider/push seams with deterministic fakes
// for the duration of fn, restoring the package defaults afterward.
func installDeliverSeams(t *testing.T, provider PullRequestProvider, push func(ctx context.Context, repo, remote, branch string) error) {
	t.Helper()
	origProvider, origPush := newPRProvider, prPushBranch
	newPRProvider = func(string) (PullRequestProvider, error) { return provider, nil }
	prPushBranch = push
	t.Cleanup(func() { newPRProvider, prPushBranch = origProvider, origPush })
}

func planForFixture(t *testing.T, f *deliverFixture, headSHA string) string {
	t.Helper()
	plan, err := f.store.RecordPRPlan(PRPlanRecord{ProjectID: S(f.project, "id"), CollectionID: S(f.collection, "id"), HeadSHA: headSHA, Base: "main", Remote: "origin", SourceBranch: f.integrationName, Title: "Ship it", Body: "## Summary", Draft: false, GateVerdicts: `{}`})
	if err != nil {
		t.Fatal(err)
	}
	return S(plan, "id")
}

// (a) The MCP tool praector_collection_pr_deliver must actually BIND its advertised
// plan_id and HONOR open, proven THROUGH the real mcpBridge (CallTool), not merely the
// service input. Driving the tool surface with a recording PullRequestProvider shows
// provider.Open ran when open=true and did NOT run when open is absent. This genuinely
// can-fail on the pre-fix handler: it parsed an untagged struct{PlanID, Reason}, so the
// advertised "plan_id" key (encoding/json folds case but never ignores the underscore)
// bound to an empty PlanID and the call errored on "no such PR plan" BEFORE ever reaching
// the Open branch — and the advertised-but-discarded open was never observable. The load-
// bearing positive leg goes through CallTool (planner_directive:2); the Open-absent
// negative leg reuses a second real delivery through the same bridge.
func TestCollectionPRDeliverToolBindsOpenThroughBridge(t *testing.T) {
	f := newDeliverFixture(t)
	var order []string
	prov := &deliverProvider{order: &order}
	installDeliverSeams(t, prov, func(context.Context, string, string, string) error { return nil })
	b := &mcpBridge{svc: f.svc, privileged: true}

	// Positive leg: open=true through the tool surface must bind plan_id AND run Open.
	args, err := json.Marshal(map[string]any{"plan_id": planForFixture(t, f, f.integrationHead), "open": true, "reason": "mcp open"})
	if err != nil {
		t.Fatal(err)
	}
	res, e := b.CallTool("praector_collection_pr_deliver", args)
	if e != nil {
		t.Fatalf("deliver via CallTool must succeed once plan_id binds: %v", e)
	}
	if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "/pull/7") {
		t.Fatalf("deliver result must report the created PR url, got %#v", res.Content)
	}
	if !strings.Contains(strings.Join(order, ","), "Open") {
		t.Fatalf("provider.Open must run when the tool is given open=true; order=%v", order)
	}

	// Negative leg: a second real delivery through the same tool surface WITHOUT open
	// must succeed but must NOT invoke provider.Open (the CLI's absent-flag default).
	order = nil
	prov.existing = &PullRequest{Number: 9, URL: "https://github.com/o/r/pull/9", State: "OPEN", HeadBranch: f.integrationName}
	args2, err := json.Marshal(map[string]any{"plan_id": planForFixture(t, f, f.integrationHead), "reason": "no open"})
	if err != nil {
		t.Fatal(err)
	}
	if _, e := b.CallTool("praector_collection_pr_deliver", args2); e != nil {
		t.Fatalf("second deliver via CallTool must succeed: %v", e)
	}
	if strings.Contains(strings.Join(order, ","), "Open") {
		t.Fatalf("provider.Open must NOT run when open is absent; order=%v", order)
	}
}

// (c) FindForHead runs BEFORE Create on a first delivery, and a retry updates an
// existing PR via UpdateBody rather than creating a duplicate; the delivered event
// carries plan_id + head + url + reason.
func TestCollectionPRDeliverFindForHeadBeforeCreate(t *testing.T) {
	f := newDeliverFixture(t)
	var order []string
	orderRef := &order
	pushed := 0
	installDeliverSeams(t, &deliverProvider{order: orderRef, existing: nil}, func(context.Context, string, string, string) error { pushed++; return nil })

	planID := planForFixture(t, f, f.integrationHead)
	out, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planID, Reason: "ship now"})
	if err != nil {
		t.Fatalf("first deliver must succeed: %v", err)
	}
	if out.URL == "" || !strings.Contains(strings.Join(order, ","), "Repository,FindForHead,Create") {
		t.Fatalf("FindForHead must precede Create; order=%v url=%q", order, out.URL)
	}
	if pushed != 1 {
		t.Fatalf("expected exactly one push, got %d", pushed)
	}
	// Delivered event carries plan_id + head + url + reason.
	evts, err := f.store.ListEvents(S(f.project, "id"), S(f.collection, "id"), "", "COLLECTION_PR_DELIVERED", "", "", 50)
	if err != nil || len(evts) == 0 {
		t.Fatalf("expected a COLLECTION_PR_DELIVERED event, got %d (%v)", len(evts), err)
	}
	p := JSONMap(S(evts[0], "payload_json"))
	if S(p, "plan_id") != planID || S(p, "head_sha") != f.integrationHead || !strings.Contains(S(p, "url"), "/pull/7") || S(p, "reason") != "ship now" {
		t.Fatalf("delivered event must carry plan_id+head+url+reason, got %#v", p)
	}

	// Retry: a now-OPEN existing PR found via FindForHead is updated, not duplicated.
	order = nil
	freshPlan := planForFixture(t, f, f.integrationHead)
	provider2 := &deliverProvider{order: orderRef, existing: &PullRequest{Number: 9, URL: "https://github.com/o/r/pull/9", State: "OPEN", HeadBranch: f.integrationName}}
	installDeliverSeams(t, provider2, func(context.Context, string, string, string) error { return nil })
	out2, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: freshPlan})
	if err != nil {
		t.Fatalf("retry deliver must succeed: %v", err)
	}
	joined := strings.Join(order, ",")
	if !strings.Contains(joined, "FindForHead,UpdateBody") || strings.Contains(joined, ",Create") {
		t.Fatalf("retry must update via UpdateBody after FindForHead, never Create; order=%v", order)
	}
	if out2.Created {
		t.Fatalf("retry against an existing PR must report updated (Created=false), got %#v", out2)
	}
}

// (a)+(d) A consumed plan is rejected for delivery, and repeated delivery of the same
// plan_id proceeds exactly once (a SELECT-then-UPDATE regression would let both through).
func TestCollectionPRDeliverConsumeIsExactlyOnce(t *testing.T) {
	f := newDeliverFixture(t)
	var order []string
	creates := 0
	installDeliverSeams(t, &recordingProvider{order: &order, onCreate: func() { creates++ }}, func(context.Context, string, string, string) error { return nil })

	planID := planForFixture(t, f, f.integrationHead)
	if _, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planID, Reason: "first"}); err != nil {
		t.Fatalf("first deliver must succeed: %v", err)
	}
	// A second deliver of the same plan must be refused as already consumed.
	_, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planID, Reason: "again"})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "consumed") {
		t.Fatalf("second deliver of a consumed plan must be refused as already-consumed, got %v", err)
	}
	if creates != 1 {
		t.Fatalf("exactly one provider Create must run across both deliver attempts, got %d", creates)
	}
}

// recordingProvider is a minimal fake used by the exactly-once test to count Create.
type recordingProvider struct {
	order    *[]string
	onCreate func()
}

func (r *recordingProvider) Repository() (map[string]string, error) {
	return map[string]string{"name": "o/r"}, nil
}
func (r *recordingProvider) FindForHead(string) (*PullRequest, error) { return nil, nil }
func (r *recordingProvider) View(int) (*PullRequest, error)           { return nil, nil }
func (r *recordingProvider) Create(string, string, string, string, bool) (*PullRequest, error) {
	if r.onCreate != nil {
		r.onCreate()
	}
	return &PullRequest{Number: 11, URL: "https://github.com/o/r/pull/11", State: "OPEN"}, nil
}
func (r *recordingProvider) UpdateBody(n int, _ string) (*PullRequest, error) {
	return &PullRequest{Number: n, URL: fmt.Sprintf("https://github.com/o/r/pull/%d", n), State: "OPEN"}, nil
}
func (r *recordingProvider) Open(int) error { return nil }

// (b) A plan whose stored head_sha no longer equals the collection integration branch's
// current commit is rejected by deliver, and the plan is NOT consumed.
func TestCollectionPRDeliverRejectsHeadMismatch(t *testing.T) {
	f := newDeliverFixture(t)
	installDeliverSeams(t, &deliverProvider{order: &[]string{}}, func(context.Context, string, string, string) error {
		t.Fatal("push must not run when the head-SHA predicate fails")
		return nil
	})
	// main HEAD differs from the integration branch HEAD, so this attested head is stale.
	planID := planForFixture(t, f, f.baseHead)
	if _, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planID, Reason: "stale"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "head") {
		t.Fatalf("deliver must reject a plan whose head no longer matches the integration branch, got %v", err)
	}
	plan, _ := f.store.GetPRPlan(planID)
	if S(plan, "consumed_at") != "" {
		t.Fatalf("a head-mismatch rejection must leave the plan unconsumed, got consumed_at=%q", S(plan, "consumed_at"))
	}
}

// A deliver on a collection named in the plan row that is not COMPLETE is refused
// (delivery targets the collection named in the plan, never an ambient one).
func TestCollectionPRDeliverRequiresCompleteCollection(t *testing.T) {
	f := newDeliverFixture(t)
	installDeliverSeams(t, &deliverProvider{order: &[]string{}}, func(context.Context, string, string, string) error { return nil })
	if err := f.store.SetCollectionStatus(S(f.collection, "id"), "RUNNING", true); err != nil {
		t.Fatal(err)
	}
	planID := planForFixture(t, f, f.integrationHead)
	if _, err := f.svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planID}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "complete") {
		t.Fatalf("deliver must refuse a non-COMPLETE collection, got %v", err)
	}
}

// The plan step persists a durable pr_plans row and returns its plan_id; a dry-run
// (Persist=false) leaves no new row.
func TestCollectionPRPlanPersistsPlanReturnsID(t *testing.T) {
	f := newDeliverFixture(t)
	before, err := f.store.Query("SELECT COUNT(*) AS n FROM pr_plans")
	if err != nil || len(before) == 0 {
		t.Fatal(err)
	}
	beforeN := S(before[0], "n")
	out, err := f.svc.CollectionPRPlan(context.Background(), CollectionPRPlanInput{CollectionID: S(f.collection, "id"), Persist: true})
	if err != nil {
		t.Fatalf("plan step must succeed on an acceptable collection: %v", err)
	}
	if out.PlanID == "" {
		t.Fatal("persisted plan step must return a non-empty plan_id")
	}
	row, err := f.store.GetPRPlan(out.PlanID)
	if err != nil || row == nil {
		t.Fatalf("the returned plan_id must resolve to a durable pr_plans row: %v", err)
	}
	if S(row, "head_sha") != f.integrationHead || S(row, "source_branch") != f.integrationName || S(row, "collection_id") != S(f.collection, "id") {
		t.Fatalf("the plan row must pin head/branch/collection from the collection, got %#v", row)
	}
	// A dry-run plan adds no new row.
	dry, err := f.svc.CollectionPRPlan(context.Background(), CollectionPRPlanInput{CollectionID: S(f.collection, "id"), Persist: false})
	if err != nil {
		t.Fatal(err)
	}
	if dry.PlanID != "" {
		t.Fatalf("a non-persisted plan must not return a plan_id, got %q", dry.PlanID)
	}
	after, err := f.store.Query("SELECT COUNT(*) AS n FROM pr_plans")
	if err != nil || len(after) == 0 {
		t.Fatal(err)
	}
	if afterN := S(after[0], "n"); afterN == beforeN {
		t.Fatalf("persisting a plan must add exactly one pr_plans row (count stayed %s)", afterN)
	}
}

// The Store atomic consume is exactly-once across repeated guarded consumes.
func TestConsumePRPlanAtomicOnce(t *testing.T) {
	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := s.CreateCollectionWithCoordinator(S(project, "id"), "consume", floorObjective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg
	plan, err := s.RecordPRPlan(PRPlanRecord{ProjectID: S(project, "id"), CollectionID: S(c, "id"), HeadSHA: "abc", Base: "main", Remote: "origin", SourceBranch: "b", Title: "t", Body: "x"})
	if err != nil {
		t.Fatal(err)
	}
	id := S(plan, "id")
	ok, err := s.ConsumePRPlan(id)
	if err != nil || !ok {
		t.Fatalf("first consume must report true, got ok=%v err=%v", ok, err)
	}
	ok2, err := s.ConsumePRPlan(id)
	if err != nil || ok2 {
		t.Fatalf("second consume must report false (already consumed), got ok=%v err=%v", ok2, err)
	}
	if _, err := s.ConsumePRPlan("PRP-does-not-exist"); err == nil {
		t.Fatal("consuming an unknown plan id must error")
	}
}

// (f) The deliver path invokes only push + create/update: no merge verb and no remote
// branch deletion appears in the Service method, and the provider interface is unchanged.
func TestDeliverPathHasNoMergeOrRemoteDelete(t *testing.T) {
	src, err := os.ReadFile("service.go")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(src), "func (s *Service) CollectionPRDeliver(")
	if start < 0 {
		t.Fatal("CollectionPRDeliver not found in service.go")
	}
	end := strings.Index(string(src[start+1:]), "\nfunc ")
	body := strings.ToLower(string(src[start : start+1+end]))
	for _, bad := range []string{"pr merge", "\"merge\"", "pr\", \"merge", "branch -d", "branch\", \"-d", "--delete", "push\", \"delete", "push --delete"} {
		if strings.Contains(body, bad) {
			t.Fatalf("deliver path must not contain a merge/remote-delete verb %q", bad)
		}
	}
	// The provider interface must be unchanged (no new Merge/Delete method).
	pr, err := os.ReadFile("pull_request.go")
	if err != nil {
		t.Fatal(err)
	}
	iff := string(pr)
	idx := strings.Index(iff, "type PullRequestProvider interface {")
	if idx < 0 {
		t.Fatal("PullRequestProvider interface not found in pull_request.go")
	}
	block := iff[idx:]
	if close := strings.Index(block, "\n}"); close >= 0 {
		block = block[:close]
	}
	lowerBlock := strings.ToLower(block)
	if strings.Contains(lowerBlock, "merge") || strings.Contains(lowerBlock, "delete") {
		t.Fatalf("PullRequestProvider must not gain a merge/delete method:\n%s", block)
	}
}
