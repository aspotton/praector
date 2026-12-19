package praector

import (
	"sort"
	"strings"
	"testing"
)

// Superseded-dependency scheduler starvation (COL-32a11c4bb9). A READY task was permanently
// undispatchable because a depends_on edge pointed at a SUPERSEDED task whose replacement was
// also a dependency: RunnableTasks (dep.status=COMPLETE exactly) never fired while the lenient
// status projections reported "all deps complete". These durable-state tests drive the three
// coupled layers against the real store: (1) the Store.CreateTask / Store.AddDependency creation
// chokepoint substitution, (2) the extended repairSupersededReviewLineageFromRows self-heal sweep
// (add-then-delete), and (3) the observeStuckFloors starvation backstop. They funnel through the
// single shared successor-resolution helper currentSupersededEndpoints.

func sdsCollection(t *testing.T, objective string) (*Store, GlobalConfig, Row, Row) {
	t.Helper()
	s, cfg := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Superseded-dep starvation", objective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	return s, cfg, c, coord
}

// dependsOnPrereqs returns the sorted ids of the tasks a task depends_on (edges to=task,
// relation=depends_on) read straight from durable task_edges.
func dependsOnPrereqs(t *testing.T, s *Store, cid, taskID string) []string {
	t.Helper()
	edges, err := s.ListEdges(cid)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range edges {
		if S(e, "relation") == "depends_on" && S(e, "to_task_id") == taskID {
			out = append(out, S(e, "from_task_id"))
		}
	}
	sort.Strings(out)
	return out
}

// sdsStrandDirect inserts a depends_on edge by raw SQL, bypassing the CreateTask/AddDependency
// chokepoints, to reproduce an already-stranded graph (the shape layer 2 must self-heal).
func sdsStrandDirect(t *testing.T, s *Store, cid, prereqID, dependentID string) {
	t.Helper()
	if err := s.Mutate("INSERT IGNORE INTO task_edges (from_task_id,to_task_id,collection_id,relation,created_at) VALUES ("+SQLLiteral(prereqID)+","+SQLLiteral(dependentID)+","+SQLLiteral(cid)+",'depends_on',"+SQLLiteral(UTCNow())+")", "test: strand "+prereqID+" -> "+dependentID); err != nil {
		t.Fatal(err)
	}
}

// buildAsupersedeB makes implement A SUPERSEDED by a COMPLETE replacement implement B.
func buildAsupersedeB(t *testing.T, s *Store, c, coord Row) (a, b Row) {
	t.Helper()
	b, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Replacement B", Objective: "surviving", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(b, "id"), TaskComplete, "B integrated"); err != nil {
		t.Fatal(err)
	}
	a, _, err = s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Superseded A", Objective: "superseded", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(a, "id"), TaskComplete, "A integrated"); err != nil {
		t.Fatal(err)
	}
	if err := s.SupersedeTask(S(a, "id"), S(b, "id"), "A replaced by B"); err != nil {
		t.Fatal(err)
	}
	return a, b
}

// (a1) Layer-1 chokepoint: a review created via the real CreateTask path depending on BOTH a
// superseded implement A and its COMPLETE replacement B stores a depends_on set that contains
// ONLY B, and becomes immediately dispatchable (RunnableTasks).
func TestCreateTaskSubstitutesSupersededDepAtChokepoint(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), DependsOn: []string{S(a, "id"), S(b, "id")}, WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	deps := dependsOnPrereqs(t, s, S(c, "id"), S(review, "id"))
	if len(deps) != 1 || deps[0] != S(b, "id") {
		t.Fatalf("the chokepoint must substitute the superseded dep for its replacement; depends_on set=%v (A=%s B=%s)", deps, S(a, "id"), S(b, "id"))
	}
	r, _ := s.RunnableTasks(S(c, "id"), 10)
	if !containsTaskID(r, S(review, "id")) {
		t.Fatalf("after substitution the review must be dispatchable (depends only on COMPLETE B); runnable=%v", r)
	}
}

// (a2) Layer-2 self-heal: a graph already stranded by a direct edge insert heals via the sweep —
// the superseded edge is deleted, the replacement edge added, exactly ONE REVIEW_LINEAGE_REPAIRED
// event naming the delete, and a re-run is byte-idempotent (zero further events/writes).
func TestSweepHealsStrandedSupersededEdgeIdempotently(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	// A review created clean, then stranded by bypassing the chokepoint.
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Stranded review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a, "id"), S(review, "id"))
	// The stranded review depends only on SUPERSEDED A -> not dispatchable.
	if r, _ := s.RunnableTasks(S(c, "id"), 10); containsTaskID(r, S(review, "id")) {
		t.Fatal("precondition: the stranded review must not be runnable")
	}
	if _, err := s.UpdateCollectionTerminalState(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	deps := dependsOnPrereqs(t, s, S(c, "id"), S(review, "id"))
	if len(deps) != 1 || deps[0] != S(b, "id") {
		t.Fatalf("the sweep must delete the superseded edge and keep the replacement edge; depends_on=%v", deps)
	}
	ev := collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED")
	if len(ev) != 1 {
		t.Fatalf("the sweep must emit exactly one healing event, got %d", len(ev))
	}
	if !strings.Contains(S(ev[0], "payload_json"), "edges_deleted") {
		t.Fatalf("the healing event payload must name the deleted edge via edges_deleted, got %s", S(ev[0], "payload_json"))
	}
	if r, _ := s.RunnableTasks(S(c, "id"), 10); !containsTaskID(r, S(review, "id")) {
		t.Fatal("after healing the review must be dispatchable")
	}
	// Byte-idempotence: a second pass writes nothing and emits nothing.
	base := edgeCount(t, s, S(c, "id"))
	baseEv := len(collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED"))
	if _, err := s.UpdateCollectionTerminalState(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	if got := edgeCount(t, s, S(c, "id")); got != base {
		t.Fatalf("a re-run must be edge-idempotent: %d -> %d", base, got)
	}
	if got := len(collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED")); got != baseEv {
		t.Fatalf("a re-run must emit zero further healing events: %d -> %d", baseEv, got)
	}
}

// (b) The single successor-resolution helper resolves a superseded_by chain to its current
// endpoint, treating self/multi-successor/truncated/cyclic walks deterministically.
func TestCurrentSupersededEndpointsHelper(t *testing.T) {
	next := map[string][]string{
		"old":  {"rep"},
		"rep":  {"final"},
		"fork": {"e1", "e2"},
		"cycA": {"cycB"},
		"cycB": {"cycA"},
	}
	if eps, tr := currentSupersededEndpoints([]string{"current"}, next); tr || len(eps) != 1 || eps[0] != "current" {
		t.Fatalf("a non-superseded id must resolve to itself: eps=%v truncated=%v", eps, tr)
	}
	if eps, tr := currentSupersededEndpoints([]string{"old"}, next); tr || len(eps) != 1 || eps[0] != "final" {
		t.Fatalf("a two-link chain must resolve to its terminal endpoint 'final': eps=%v truncated=%v", eps, tr)
	}
	// Shape-1 + Shape-3: resolving old and final together dedups to just the surviving endpoint.
	if eps, _ := currentSupersededEndpoints([]string{"old", "final"}, next); len(eps) != 1 || eps[0] != "final" {
		t.Fatalf("old + final must dedup to the surviving implement 'final' (not the superseded sibling 'old'): eps=%v", eps)
	}
	if eps, tr := currentSupersededEndpoints([]string{"fork"}, next); tr || len(eps) != 2 {
		t.Fatalf("a multi-successor chain must resolve to BOTH endpoints: eps=%v truncated=%v", eps, tr)
	}
	if _, tr := currentSupersededEndpoints([]string{"cycA"}, next); !tr {
		t.Fatal("a cyclic superseded_by chain that never reaches an unsuperseded endpoint must report truncated so the caller retains the original edge")
	}
}

// (d) Layer-3 observer: a READY task starved by a SUPERSEDED dependency raises exactly one
// deduplicated Coordinator attention naming the exact edge + status, and stays silent for the
// two negative controls (a queued wait behind a RUNNING sibling; an already-healed edge).
func TestStarvationObserverNamesEdgeAndStaysSilentWhenHealthy(t *testing.T) {
	s, cfg, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	_ = b
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Starved review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a, "id"), S(review, "id"))
	sched := newFloorScheduler(t, s, cfg)
	sched.observeStuckFloors(S(c, "id"))
	first := coordinatorAttentionTasks(t, s, c)
	if len(first) != 1 {
		t.Fatalf("a starved READY task must raise exactly one Coordinator attention, got %d", len(first))
	}
	reason := S(first[0], "reason")
	if reason == "" {
		reason = S(first[0], "objective")
	}
	for _, want := range []string{S(a, "id"), S(review, "id"), "SUPERSEDED"} {
		if !strings.Contains(reason, want) {
			t.Fatalf("the starvation attention must name the exact edge/status %q; got %q", want, reason)
		}
	}
	// Storming guard: a second pass on the unchanged graph raises nothing new (fingerprint dedup).
	sched.observeStuckFloors(S(c, "id"))
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 1 {
		t.Fatalf("the starvation rule must dedup per fingerprint, got %d", len(got))
	}
}

func TestStarvationObserverSilentForHealthyQueuedWait(t *testing.T) {
	s, cfg, c, coord := sdsCollection(t, "Add feature")
	// A RUNNING sibling (not superseded): a real, still-moving wait the rule must not name.
	sibling, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Running sibling", Objective: "work", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(sibling, "id"), TaskRunning, "sibling running"); err != nil {
		t.Fatal(err)
	}
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Queued review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), DependsOn: []string{S(sibling, "id")}, WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(review, "id"), TaskReady, "review ready"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	sched := newFloorScheduler(t, s, cfg)
	sched.observeStuckFloors(S(c, "id"))
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 0 {
		t.Fatalf("a task queued behind a RUNNING (non-superseded) sibling must raise NOTHING, got %d", len(got))
	}
}

func TestStarvationObserverSilentAfterSelfHeal(t *testing.T) {
	s, cfg, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	_ = b
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Starved review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a, "id"), S(review, "id"))
	if _, err := s.UpdateCollectionTerminalState(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	sched := newFloorScheduler(t, s, cfg)
	sched.observeStuckFloors(S(c, "id"))
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 0 {
		t.Fatalf("an edge the sweep already healed must raise NOTHING, got %d", len(got))
	}
}

// (seam) Store.AddDependency is the second hard-edge creation seam: attaching a READY task to a
// SUPERSEDED implement routes the depends_on edge to the COMPLETE replacement (and the verifies
// carry too), matching the CreateTask chokepoint.
func TestAddDependencySubstitutesSupersededDep(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Review", Objective: "review", Reason: "coordinator", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddDependency(S(review, "id"), S(a, "id")); err != nil {
		t.Fatal(err)
	}
	deps := dependsOnPrereqs(t, s, S(c, "id"), S(review, "id"))
	if len(deps) != 1 || deps[0] != S(b, "id") {
		t.Fatalf("add-dependency on a superseded implement must point the edge at the replacement; depends_on=%v", deps)
	}
	edges, _ := s.ListEdges(S(c, "id"))
	var verifiesToB bool
	for _, e := range edges {
		if S(e, "relation") == "verifies" && S(e, "from_task_id") == S(b, "id") && S(e, "to_task_id") == S(review, "id") {
			verifiesToB = true
		}
	}
	if !verifiesToB {
		t.Fatal("the verifies carry must follow the substituted endpoint (surviving implement B)")
	}
}

// (cycle disposition) When substituting at the AddDependency seam would close a cycle, the seam
// retains the ORIGINAL superseded dependency and emits the audit event rather than hard-erroring,
// mirroring the CreateTask chokepoint.
func TestAddDependencyRetainsOriginalOnSubstitutionCycle(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	// A dependent X that B already depends on transitively: substituting a -> b for X would cycle.
	x, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "advise", Title: "X", Objective: "x", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddEdge(S(x, "id"), S(b, "id"), S(c, "id"), "depends_on"); err != nil { // x -> b (b depends on x)
		t.Fatal(err)
	}
	// Now b already transitively depends on x, so b -> x would cycle; substituting a -> b for x
	// must retain the original superseded edge a -> x (never bypass the guard).
	if err := s.AddDependency(S(x, "id"), S(a, "id")); err != nil {
		t.Fatalf("add-dependency must not hard-error merely because the dep was superseded; got %v", err)
	}
	deps := dependsOnPrereqs(t, s, S(c, "id"), S(x, "id"))
	if !containsInSlice(deps, S(a, "id")) {
		t.Fatalf("on a substitution cycle the seam must retain the ORIGINAL superseded dep; depends_on(x)=%v", deps)
	}
	if ev := collectionEventsFor(t, s, c, "DEPENDENCY_CYCLE_REJECTED"); len(ev) != 1 {
		t.Fatalf("the retain-original disposition must emit exactly one audit event, got %d", len(ev))
	}
}

// (parity + liveness) The batched snapshot path and the per-query wrapper converge on the same
// surviving-edge structure for the extended sweep, both are idempotent, and a healed starved edge
// leaves the collection runnable (the BLOCKED->RUNNING probe's precondition) — never BLOCKED.
func TestSweepParityBatchedVsPerQueryAndLiveness(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	a, b := buildAsupersedeB(t, s, c, coord)
	_ = b
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Stranded review", Objective: "review", Reason: "policy", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a, "id"), S(review, "id"))

	// Per-query wrapper path (UpdateCollectionTerminalState -> RepairSupersededReviewLineage).
	if _, err := s.UpdateCollectionTerminalState(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	perQuery := edgeProjection(t, s, c)
	perQueryEvents := len(collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED"))
	if state, err := s.reconcileCollectionBatched(S(c, "id")); err != nil {
		t.Fatal(err)
	} else if state == "BLOCKED" {
		t.Fatal("a healed collection whose only blocker was the superseded edge must no longer be BLOCKED")
	}
	batched := edgeProjection(t, s, c)
	if perQuery != batched {
		t.Fatalf("batched snapshot and per-query wrapper must produce an identical edge SET after the extended sweep:\nper-query:\n%s\nbatched:\n%s", perQuery, batched)
	}
	if r, _ := s.RunnableTasks(S(c, "id"), 10); !containsTaskID(r, S(review, "id")) {
		t.Fatal("after the sweep heals the edge, RunnableTasks must contain the starved review (liveness)")
	}
	// Re-running the batched path adds no further healing events (idempotent across ticks).
	if got := len(collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED")); got != perQueryEvents {
		t.Fatalf("a second tick must emit zero further healing events: %d -> %d", perQueryEvents, got)
	}
}

// edgeProjection renders a dependency-edge SET by role (relation + endpoint profile/status), not by
// task id, so two structurally-equivalent healings compare equal regardless of generated ids.
func edgeProjection(t *testing.T, s *Store, c Row) string {
	t.Helper()
	status, profile := map[string]string{}, map[string]string{}
	tasks, err := s.ListTasks(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range tasks {
		status[S(tk, "id")] = S(tk, "status")
		profile[S(tk, "id")] = S(tk, "profile")
	}
	edges, err := s.ListEdges(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	for _, e := range edges {
		from, to, rel := S(e, "from_task_id"), S(e, "to_task_id"), S(e, "relation")
		lines = append(lines, rel+": "+profile[from]+"/"+status[from]+" -> "+profile[to]+"/"+status[to])
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func containsInSlice(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// (cycle-resilience) A single supersede pair whose dependent-direction rewire would close a
// cycle must NOT abort the sweep: the cycle edge is skipped and left for the observer, while an
// independent superseded-implement pair in the same collection still self-heals. Proves the widened
// sweep never strands the remaining pairs or the delete phase on one bad pair.
func TestSweepIsCycleResilientAcrossSupersededPairs(t *testing.T) {
	s, _, c, coord := sdsCollection(t, "Add feature")
	// Pair 1 (cycle): A SUPERSEDED by B, dependent X already an ancestor of B, so (B,X) cycles.
	b, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "B", Objective: "b", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(b, "id"), TaskComplete, "B done"); err != nil {
		t.Fatal(err)
	}
	x, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "advise", Title: "X", Objective: "x", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddEdge(S(x, "id"), S(b, "id"), S(c, "id"), "depends_on"); err != nil { // B depends on X
		t.Fatal(err)
	}
	a, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "A", Objective: "a", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(a, "id"), TaskComplete, "A done"); err != nil {
		t.Fatal(err)
	}
	if err := s.SupersedeTask(S(a, "id"), S(b, "id"), "A by B"); err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a, "id"), S(x, "id")) // X depends on superseded A; (B,X) would cycle
	// Pair 2 (healable): A2 SUPERSEDED by B2, dependent Y2 depends only on A2.
	b2, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "B2", Objective: "b2", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(b2, "id"), TaskComplete, "B2 done"); err != nil {
		t.Fatal(err)
	}
	a2, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "A2", Objective: "a2", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(a2, "id"), TaskComplete, "A2 done"); err != nil {
		t.Fatal(err)
	}
	if err := s.SupersedeTask(S(a2, "id"), S(b2, "id"), "A2 by B2"); err != nil {
		t.Fatal(err)
	}
	y2, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Y2", Objective: "y2", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	sdsStrandDirect(t, s, S(c, "id"), S(a2, "id"), S(y2, "id")) // Y2 depends on superseded A2 (clean)
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "planning done"); err != nil {
		t.Fatal(err)
	}
	// A single heal pass must not abort: pair 2 heals while pair 1's cycle is skipped-and-left.
	if _, err := s.UpdateCollectionTerminalState(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	// Pair 2 healed: Y2 now depends on B2, not superseded A2.
	if deps := dependsOnPrereqs(t, s, S(c, "id"), S(y2, "id")); len(deps) != 1 || deps[0] != S(b2, "id") {
		t.Fatalf("the independent superseded pair must still heal despite the other pair's cycle; depends_on(y2)=%v", deps)
	}
	// Pair 1 left intact (never a partial/unsafe delete): X still depends on superseded A.
	if deps := dependsOnPrereqs(t, s, S(c, "id"), S(x, "id")); !containsInSlice(deps, S(a, "id")) {
		t.Fatalf("a cycle-blocked rewire must leave the original superseded edge for the observer, not drop ordering; depends_on(x)=%v", deps)
	}
	// And the legitimate (X,B) edge is untouched (the sweep never deletes it).
	if deps := dependsOnPrereqs(t, s, S(c, "id"), S(b, "id")); !containsInSlice(deps, S(x, "id")) {
		t.Fatalf("the sweep must not delete an unrelated legitimate edge (X->B); depends_on(b)=%v", deps)
	}
	if ev := collectionEventsFor(t, s, c, "REVIEW_LINEAGE_REPAIRED"); len(ev) != 1 {
		t.Fatalf("the sweep must emit exactly one healing event across the whole (partially healed) pass, got %d", len(ev))
	}
}
