package praector

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
)

// Planned-review coverage-deadlock heal + bounded escalation re-arm
// (Scheduler.backfillPlannedReviewCarryEdges, Store.RequestTask / Store.AddDependency
// creation-time verifies attachment, and the round-bounded observeStuckCollectionBlock).
//
// The incident (agents COL-a0076414f7): a fully-terminal, fully-passing Collection
// reconciles permanently BLOCKED with a named COVERAGE_GAP because a coordinator-planned
// review verified its implementation but carried ONLY a plain depends_on prerequisite (no
// verifies edge, not a review parent), which the coverage gate cannot see; and after one
// completed coordinator-attention round the collection-block liveness twin went permanently
// silent (its dedup marker keyed only on a fingerprint that coordinator repair never moves).
// These tests replay both durable shapes through the real reconcile / observeStuckFloors
// seams. TDD: TestPlannedReviewCarrySweepHealsIncidentShapeToComplete FAILS on the pre-change
// tree (the coherent collection flips to RUNNING via a spurious attention instead of COMPLETE,
// with zero PLANNED_REVIEW_CARRIED).

// plannedReviewIncidentCollection builds a COHERENT, terminal collection blocked ONLY by a
// coordinator-planned passing review that carries no verifies edge — the incident coverage-gap
// shape. When withReview is false the implement is covered by nothing at all (a non-healable
// coverage gap, for the escalation re-arm tests). A lone failed review is planted when failed.
func plannedReviewIncidentCollection(t *testing.T, withReview, failedReview bool) (*Store, Row, Row, Row, Row) {
	t.Helper()
	s, cfg := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Planned-review replay", "Add a feature to the product", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	impl, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Impl", Objective: "o", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetTaskStatus(S(impl, "id"), TaskComplete, "impl complete"); err != nil {
		t.Fatal(err)
	}
	if withReview {
		review, _, e := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "review", Title: "Planned review", Objective: "review", Reason: "review", ParentTaskID: S(coord, "id"), DependsOn: []string{S(impl, "id")}, WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
		if e != nil {
			t.Fatal(e)
		}
		verdict := "pass"
		if failedReview {
			verdict = "fail"
		}
		res := JSONDumps(Row{"status": "complete", "summary": "reviewed", "verdict": verdict})
		if !failedReview {
			res = JSONDumps(Row{"status": "complete", "summary": "reviewed", "verdict": "pass", "impact_enumeration": passingImpactEnumeration()})
		}
		if e := s.Mutate("UPDATE tasks SET status="+SQLLiteral(TaskComplete)+",result_json="+SQLLiteral(res)+",updated_at="+SQLLiteral(UTCNow())+" WHERE id="+SQLLiteral(S(review, "id")), "terminal review verdict="+verdict); e != nil {
			t.Fatal(e)
		}
		// No verifies edge onto the implement and the review is not its parent: the exact
		// coverage-blind shape.
		if from := verifiesToT(t, s, S(c, "id"), S(review, "id")); containsString(from, S(impl, "id")) {
			t.Fatal("precondition: the planned review must carry no verifies edge into the implement")
		}
	}
	if err = s.SetTaskStatus(S(coord, "id"), TaskComplete, "coord complete"); err != nil {
		t.Fatal(err)
	}
	if err = s.SetCollectionStatus(S(c, "id"), "BLOCKED", true); err != nil {
		t.Fatal(err)
	}
	_ = cfg
	return s, p, c, coord, impl
}

func eventCount(t *testing.T, s *Store, c Row, evType string) int {
	t.Helper()
	return len(collectionEventsFor(t, s, c, evType))
}

// verifiesEdgeCount counts ONLY verifies-relation edges, so the negative tests are not
// perturbed by the depends_on edges a planning re-stage or the spawned_by edge of a
// coordinator-attention escalation legitimately adds.
func verifiesEdgeCount(t *testing.T, s *Store, cid string) int {
	t.Helper()
	edges, err := s.ListEdges(cid)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range edges {
		if S(e, "relation") == "verifies" {
			n++
		}
	}
	return n
}

// (a) Incident heal: ONE reconcile tick attaches the verifies edge, emits exactly one
// PLANNED_REVIEW_CARRIED, and flips the collection COMPLETE in the SAME tick (no spurious
// coordinator attention, because the heal precedes the escalation sweep and the twin stays
// pure detection once the cores project no predicate).
func TestPlannedReviewCarrySweepHealsIncidentShapeToComplete(t *testing.T) {
	s, _, c, _, impl := plannedReviewIncidentCollection(t, true, false)
	if pred, off := s.CollectionBlockedReason(S(c, "id")); pred != "COVERAGE_GAP" || !containsString(strings.Split(off, ","), S(impl, "id")) {
		t.Fatalf("precondition: coherent BLOCKED collection must name COVERAGE_GAP over the implement, got %q / %q", pred, off)
	}
	baseVerifies := verifiesEdgeCount(t, s, S(c, "id"))
	if state := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("one reconcile tick must heal the incident shape to COMPLETE, got %s", state)
	}
	// The heal added EXACTLY one verifies edge (implement -> carrying review).
	if after := verifiesEdgeCount(t, s, S(c, "id")); after != baseVerifies+1 {
		t.Fatalf("the sweep must add exactly one verifies edge: %d -> %d", baseVerifies, after)
	}
	if got := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED"); got != 1 {
		t.Fatalf("the sweep must emit exactly one PLANNED_REVIEW_CARRIED, got %d", got)
	}
	if missing, err := s.ImplementationsMissingPassingReview(S(c, "id")); err != nil || len(missing) != 0 {
		t.Fatalf("the healed implement must satisfy the (unchanged) coverage rule, got %v %v", missing, err)
	}
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 0 {
		t.Fatalf("a deterministically healable gap must self-resolve with no coordinator attention, got %d", len(got))
	}
	if _, _, err := validateCollectionForAcceptance(s, c); err != nil {
		t.Fatalf("a healed collection must pass acceptance validation, got %v", err)
	}
}

// (b) Byte-idempotency: two further ticks add zero edges and zero further PLANNED_REVIEW_CARRIED
// events (asserting edge count and per-event-type counts, not merely the COMPLETE status).
func TestPlannedReviewCarrySweepIsByteIdempotent(t *testing.T) {
	s, _, c, _, _ := plannedReviewIncidentCollection(t, true, false)
	if state := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("first tick must heal to COMPLETE, got %s", state)
	}
	baseEdges := edgeCount(t, s, S(c, "id"))
	baseCarried := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED")
	baseBackfill := eventCount(t, s, c, "REPAIR_LINEAGE_BACKFILLED")
	for i := 0; i < 2; i++ {
		if got := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); got != "COMPLETE" {
			t.Fatalf("tick %d must keep the healed collection COMPLETE, got %s", i+2, got)
		}
	}
	if after := edgeCount(t, s, S(c, "id")); after != baseEdges {
		t.Fatalf("repeated ticks must be byte-idempotent on edges: %d -> %d", baseEdges, after)
	}
	if after := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED"); after != baseCarried {
		t.Fatalf("repeated ticks must emit zero further PLANNED_REVIEW_CARRIED: %d -> %d", baseCarried, after)
	}
	if after := eventCount(t, s, c, "REPAIR_LINEAGE_BACKFILLED"); after != baseBackfill {
		t.Fatalf("the heal must not perturb the repair-lineage sweep: %d -> %d", baseBackfill, after)
	}
}

// (c1) A passing review with NO depends_on relation to the coverage-missing implement is NOT
// healed into coverage: the detector only matches reviews that depend on the named implement.
func TestPlannedReviewCarrySweepIgnoresUnrelatedPassingReview(t *testing.T) {
	s, cfg := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Unrelated review", "Add a feature to the product", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	impl, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Impl", Objective: "o", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetTaskStatus(S(impl, "id"), TaskComplete, "impl complete")
	other, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "advise", Title: "Advice", Objective: "a", Reason: "a", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	// A passing review that depends on an UNRELATED advise task, never on the implement.
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "review", Title: "Stray review", Objective: "review", Reason: "review", ParentTaskID: S(coord, "id"), DependsOn: []string{S(other, "id")}, WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetTaskStatus(S(other, "id"), TaskComplete, "advise complete")
	res := JSONDumps(Row{"status": "complete", "summary": "reviewed", "verdict": "pass", "impact_enumeration": passingImpactEnumeration()})
	if err = s.Mutate("UPDATE tasks SET status="+SQLLiteral(TaskComplete)+",result_json="+SQLLiteral(res)+",updated_at="+SQLLiteral(UTCNow())+" WHERE id="+SQLLiteral(S(review, "id")), "stray pass review"); err != nil {
		t.Fatal(err)
	}
	_ = s.SetTaskStatus(S(coord, "id"), TaskComplete, "coord complete")
	if err = s.SetCollectionStatus(S(c, "id"), "BLOCKED", true); err != nil {
		t.Fatal(err)
	}
	beforeVerifies := verifiesEdgeCount(t, s, S(c, "id"))
	newFloorScheduler(t, s, cfg).reconcileCollectionSafely(S(c, "id"))
	if after := verifiesEdgeCount(t, s, S(c, "id")); after != beforeVerifies {
		t.Fatalf("a passing review unrelated to the implement must gain no verifies edge: %d -> %d", beforeVerifies, after)
	}
	if got := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED"); got != 0 {
		t.Fatalf("an unrelated passing review must produce no PLANNED_REVIEW_CARRIED, got %d", got)
	}
}

// (c2) A lone FAILED review with no passing successor is NOT healed: the detector matches
// verdict==pass only. (Complements the pre-existing repair-lineage lone-failed negative.)
func TestPlannedReviewCarrySweepIgnoresLoneFailedReview(t *testing.T) {
	s, _, c, _, impl := plannedReviewIncidentCollection(t, true, true)
	beforeVerifies := verifiesEdgeCount(t, s, S(c, "id"))
	if state := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); state == "COMPLETE" {
		t.Fatalf("a lone failed review must NOT be healed into coverage")
	}
	if after := verifiesEdgeCount(t, s, S(c, "id")); after != beforeVerifies {
		t.Fatalf("a lone failed review must gain no verifies edge: %d -> %d", beforeVerifies, after)
	}
	if got := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED"); got != 0 {
		t.Fatalf("a lone failed review must produce no PLANNED_REVIEW_CARRIED, got %d", got)
	}
	_ = impl
}

// (d) Creation-time attachment: a coordinator RequestTask of a review depending on an
// implement lands the verifies edge atomically with the task row (visible through the Graph
// read surface), and the sweep is then a strict no-op on the freshly-created graph.
func TestRequestTaskReviewAttachesVerifiesAtCreation(t *testing.T) {
	s, cfg := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Creation attach", "Add a feature to the product", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	impl, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Impl", Objective: "o", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.RequestTask(S(coord, "id"), RequestTaskOptions{Profile: "review", Title: "Coordinator review", Objective: "review the feature", Reason: "gate", DependsOn: []string{S(impl, "id")}, WorkspaceMode: "collection", Limits: DefaultLimits()}); err != nil {
		t.Fatal(err)
	}
	// The verifies edge is present the instant the review row is created.
	svc := &Service{store: s}
	out, err := svc.Graph(context.Background(), GraphInput{Collection: S(c, "id")})
	if err != nil {
		t.Fatal(err)
	}
	var reviewID string
	for _, tk := range out.Tasks {
		if S(tk, "profile") == "review" {
			reviewID = S(tk, "id")
		}
	}
	if reviewID == "" {
		t.Fatal("the requested review task is missing from the graph output")
	}
	if !containsString(out.Verifies[reviewID], S(impl, "id")) {
		t.Fatalf("creation must attach the implement->review verifies edge atomically, got %v", out.Verifies)
	}
	// A reconcile tick after creation adds no further verifies edge and emits no carry event.
	beforeVerifies := verifiesEdgeCount(t, s, S(c, "id"))
	newFloorScheduler(t, s, cfg).reconcileCollectionSafely(S(c, "id"))
	if after := verifiesEdgeCount(t, s, S(c, "id")); after != beforeVerifies {
		t.Fatalf("the sweep must add no verifies edge on a freshly-created covered graph: %d -> %d", beforeVerifies, after)
	}
	if got := eventCount(t, s, c, "PLANNED_REVIEW_CARRIED"); got != 0 {
		t.Fatalf("a creation-attached graph must produce no PLANNED_REVIEW_CARRIED, got %d", got)
	}
}

// (d2) Store.AddDependency for a review-dependent / implement-prerequisite pair attaches the
// verifies edge additively and idempotently alongside the depends_on insert.
func TestAddDependencyReviewImplementAttachesVerifies(t *testing.T) {
	s, _ := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "AddDependency attach", "Add a feature", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	impl, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Impl", Objective: "o", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	review, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "review", Title: "Review", Objective: "review", Reason: "review", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AddDependency(S(review, "id"), S(impl, "id")); err != nil {
		t.Fatal(err)
	}
	if !containsString(verifiesToT(t, s, S(c, "id"), S(review, "id")), S(impl, "id")) {
		t.Fatal("AddDependency(review, implement) must attach the verifies carry edge")
	}
	beforeEdges := edgeCount(t, s, S(c, "id"))
	if err = s.AddDependency(S(review, "id"), S(impl, "id")); err != nil { // idempotent re-add
		t.Fatal(err)
	}
	if after := edgeCount(t, s, S(c, "id")); after != beforeEdges {
		t.Fatalf("AddDependency verifies attach must be idempotent: %d -> %d", beforeEdges, after)
	}
}

// (e) Bounded escalation re-arm: a NON-healable coverage gap (implement covered by nothing)
// re-arms the collection-block twin exactly once per completed ineffective round, caps at 3
// total escalations, then emits exactly one ESCALATION_EXHAUSTED and no further attention
// across additional ticks.
func TestCollectionBlockEscalationReArmsBoundedly(t *testing.T) {
	s, cfg := newFakeStore(t)
	p, err := s.RegisterProject(testProjectConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Escalation re-arm", "Add a feature to the product", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	forceCollectionCreatedAt(t, s, S(c, "id"), postCutoffCreatedAt)
	impl, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "implement", Title: "Impl", Objective: "o", Reason: "r", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetTaskStatus(S(impl, "id"), TaskComplete, "impl complete")
	_ = s.SetTaskStatus(S(coord, "id"), TaskComplete, "coord complete")
	if err = s.SetCollectionStatus(S(c, "id"), "BLOCKED", true); err != nil {
		t.Fatal(err)
	}
	sched := newFloorScheduler(t, s, cfg)

	// Complete-and-resweep loop: after each sweep, mark the newest outstanding attention COMPLETE
	// so the round advances and re-arms the sweep (the predicate never moves).
	raised := 0
	for round := 0; round <= collectionEscalationRoundCap+1; round++ {
		sched.observeStuckFloors(S(c, "id"))
		atts := coordinatorAttentionTasks(t, s, c)
		// Any not-yet-completed attention is completed before the next sweep to advance the round.
		for _, a := range atts {
			if S(a, "status") != TaskComplete {
				if err = s.SetTaskStatus(S(a, "id"), TaskComplete, "attention round consumed"); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = atts
		raised = len(coordinatorAttentionTasks(t, s, c))
		if raised > collectionEscalationRoundCap {
			t.Fatalf("total coordinator-attention escalations must never exceed the cap: %d", raised)
		}
	}
	// At most 3 attention tasks were ever created; exactly one terminal exhausted event.
	if got := len(coordinatorAttentionTasks(t, s, c)); got != collectionEscalationRoundCap {
		t.Fatalf("exactly the cap count of escalations must exist, got %d", got)
	}
	if got := eventCount(t, s, c, "ESCALATION_EXHAUSTED"); got != 1 {
		t.Fatalf("exactly one ESCALATION_EXHAUSTED terminal event must be emitted, got %d", got)
	}
	// Further sweeps past the cap must add neither attention nor the terminal event.
	beforeAtts := len(coordinatorAttentionTasks(t, s, c))
	beforeExhausted := eventCount(t, s, c, "ESCALATION_EXHAUSTED")
	for i := 0; i < 3; i++ {
		sched.observeStuckFloors(S(c, "id"))
	}
	if got := len(coordinatorAttentionTasks(t, s, c)); got != beforeAtts {
		t.Fatalf("post-cap sweeps must raise zero further attention: %d -> %d", beforeAtts, got)
	}
	if got := eventCount(t, s, c, "ESCALATION_EXHAUSTED"); got != beforeExhausted {
		t.Fatalf("post-cap sweeps must not re-emit the terminal event: %d -> %d", beforeExhausted, got)
	}
}

// (f) Role-identity structural proof: the attention-title identity resolves through the
// single named isCoordinatorAttentionTask helper in BOTH store.go and scheduler.go, no new
// inline "Coordinator attention" equality is left in scheduler.go, and generationCoordinatorTitles
// is unchanged.
func TestCoordinatorAttentionTitleSingleNamedHelper(t *testing.T) {
	storeSrc, err := os.ReadFile("store.go")
	if err != nil {
		t.Fatal(err)
	}
	schedSrc, err := os.ReadFile("scheduler.go")
	if err != nil {
		t.Fatal(err)
	}
	ss, sc := string(storeSrc), string(schedSrc)
	if !strings.Contains(ss, `coordinatorAttentionTitle = "Coordinator attention"`) {
		t.Fatal(`the attention title must live in exactly one named source (coordinatorAttentionTitle)`)
	}
	if !strings.Contains(ss, "func isCoordinatorAttentionTask(") {
		t.Fatal("isCoordinatorAttentionTask must be the single named attention-title helper")
	}
	if !strings.Contains(ss, "Title: coordinatorAttentionTitle") {
		t.Fatal("RequestCoordinatorAttention must spawn through the named title constant")
	}
	// The store's own attention-identity use (the create call) must not retain an inline literal title.
	if strings.Contains(ss, `Title: "Coordinator attention"`) {
		t.Fatal("store.go must not retain an inline Coordinator attention title literal; use the constant")
	}
	// scheduler.go's outstanding check resolves through the helper; no inline title equality remains.
	if !strings.Contains(sc, "isCoordinatorAttentionTask(") {
		t.Fatal("scheduler.go must resolve the attention identity through isCoordinatorAttentionTask")
	}
	if strings.Contains(sc, `S(t, "title") == "Coordinator attention"`) {
		t.Fatal("scheduler.go must not retain an inline Coordinator attention title equality")
	}
	// generation identity stays a distinct, untouched list (a Coordinator attention is not a generation).
	if !slices.Equal(generationCoordinatorTitles, []string{"Initial coordination", "Acceptance revision"}) || isGenerationCoordinatorTitle(coordinatorAttentionTitle) {
		t.Fatal("generationCoordinatorTitles must remain unchanged and distinct from the attention title")
	}
}
