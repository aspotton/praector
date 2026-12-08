package praector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Phase 3.6 daemon-tick reconcile batching + recovery-sweep cooldown.
//
// Two behavior-preserving changes are pinned here:
//
//  1. Scheduler.reconcileCollection performs its tick-tail terminal recompute through ONE
//     batched snapshot (Store.reconcileCollectionBatched -> the shared
//     reconcileCollectionSnapshot core) instead of Store.UpdateCollectionTerminalState's
//     per-query fan-out. The visibility horizon moves only in the safe direction: a commit
//     landing after that load is applied on the NEXT tick instead of partway through the
//     pass (TestReconcileMidPassCompletionAppliesOnNextTick).
//  2. The three cold recovery sweeps at the reconcileCollection call site (the planned-review
//     carry heal, the stuck-floor observation twins, and the repair-lineage carry backfill)
//     share ONE per-collection cooldown, cloning the readySwept pattern. Readiness,
//     staging, reconciliation and the terminal recompute stay per-tick. The gate is
//     all-or-none and nil-map-safe, so a fresh scheduler always sweeps on its first tick
//     (post-restart recovery) and a cooled tick runs no sweep AND no escalation twin.
//
// Read counts are asserted through the counting fake-Dolt seam (PRAECTOR_FAKE_DOLT_LOG),
// never through event tallies alone, per the docs/PERFORMANCE.md methodology warning.

// healableBlockedCollection builds a coherent BLOCKED collection whose only blocker is a
// COVERAGE_GAP over a COMPLETE implement that a coordinator-planned COMPLETE pass review
// verified with nothing but a depends_on prerequisite: exactly what
// Scheduler.backfillPlannedReviewCarryEdges heals, so the sweep's work (and therefore the
// cooldown gate around it) is observable rather than hypothetical.
func healableBlockedCollection(t *testing.T) (*Store, Row, Row, Row) {
	t.Helper()
	s, _, c, _, impl := plannedReviewIncidentCollection(t, true, false)
	if pred, off := s.CollectionBlockedReason(S(c, "id")); pred != blockedReasonCoverageGap || !containsString(strings.Split(off, ","), S(impl, "id")) {
		t.Fatalf("precondition: the fixture must name COVERAGE_GAP over the implement, got %q / %q", pred, off)
	}
	return s, c, impl, plannedReviewOfCollection(t, s, c)
}

// plannedReviewOfCollection returns the collection's single coordinator-planned pass review
// (the carrier the heal sweep attaches the verifies edge onto).
func plannedReviewOfCollection(t *testing.T, s *Store, c Row) Row {
	t.Helper()
	tasks, err := s.ListTasks(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if S(task, "profile") == "review" && S(task, "status") == TaskComplete && strings.EqualFold(strings.TrimSpace(S(M(task, "result"), "verdict")), "pass") {
			return task
		}
	}
	t.Fatal("the healable fixture must contain a COMPLETE pass review")
	return nil
}

func resetSweepLog(t *testing.T, path string) {
	t.Helper()
	if err := os.Truncate(path, 0); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

// (a) Mid-pass visibility. A worker completion that lands AFTER the tick's batched snapshot
// load must not be observed by that tick's terminal decision: the tick that already loaded
// its rows decides from those rows, and the completion is applied on the NEXT reconcile.
// This drives the same same-package seam the daemon tail now uses
// (loadCollectionRows -> reconcileCollectionSnapshot), which is exactly what
// Store.reconcileCollectionBatched calls at the tick tail.
func TestReconcileMidPassCompletionAppliesOnNextTick(t *testing.T) {
	s, c, impl, _ := healableBlockedCollection(t)
	// Load the rows a tick would load, then let an external completion land.
	snaps, err := s.loadCollectionRows([]string{S(c, "id")})
	if err != nil {
		t.Fatal(err)
	}
	sn := snaps[S(c, "id")]
	if sn == nil || sn.collection == nil {
		t.Fatal("the fixture snapshot must carry the collection row")
	}
	// The completion: a fresh independent pass review that verifies the implement, landing
	// after the load above.
	late, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "review", Title: "Late independent review", Objective: "review", Reason: "late completion", ParentTaskID: "", WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	completeReviewWithVerdict(t, s, late, "pass")
	if err := s.AddEdge(S(impl, "id"), S(late, "id"), S(c, "id"), "verifies"); err != nil {
		t.Fatal(err)
	}
	// The tick that already loaded its rows must not see it: still BLOCKED, no flip write.
	if err := s.reconcileCollectionSnapshot(sn); err != nil {
		t.Fatal(err)
	}
	if got := S(mustGetCollection(t, s, c), "status"); got != "BLOCKED" {
		t.Fatalf("a completion landing after the snapshot load must not flip the decision mid-pass, got %s", got)
	}
	// The NEXT tick loads fresh rows and applies it.
	if state := newFloorScheduler(t, s, GlobalConfig{Home: t.TempDir()}).reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("the next reconcile tick must apply the completion that landed mid-pass, got %s", state)
	}
}

// (b1) Cooldown skip: on a tick whose recovery sweeps are gated out, the sweep-attributable
// reads and sweep events are both ZERO. The stuck-floor twin's floor-label probe is a query
// shape no other reconcile stage issues, so the counting seam proves the sweep did not run at
// all rather than merely inferring it from an unchanged event tally.
func TestRecoverySweepCooldownSkipsSweepReadsAndEvents(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sqlops.log")
	assertFloorObjectiveAllFalse(t)
	s, _, c, coord := gateFreeFloorCollection(t, floorObjective)
	impl := floorImplement(t, s, c, coord)
	if err := s.SetTaskStatus(S(coord, "id"), TaskComplete, "coordinator handed off"); err != nil {
		t.Fatal(err)
	}
	// Accumulate floor-held refusals so the stuck-floor twin has something to probe on the
	// ticks where it runs.
	forceFloorHeld(t, s, impl, stuckFloorRefusalThreshold+1)
	t.Setenv("PRAECTOR_FAKE_DOLT_LOG", logPath)
	sched := newFloorScheduler(t, s, GlobalConfig{Home: t.TempDir()})

	// First tick: fresh scheduler, so the sweeps run (recovery is never delayed).
	resetSweepLog(t, logPath)
	sched.reconcileCollectionSafely(S(c, "id"))
	sweepTickReads := countSQLOperations(t, logPath)
	if n := countSQLMatching(t, logPath, "'PREFLIGHT_FLOOR_HELD','PLAN_REVIEW_FLOOR_HELD'"); n == 0 {
		t.Fatalf("a sweep-run tick must issue the stuck-floor label probe (0 of %d reads matched)", sweepTickReads)
	}

	// Cooldown-suppressed ticks: the label probe is gone entirely and no sweep event fires.
	for i := 0; i < 3; i++ {
		resetSweepLog(t, logPath)
		sched.reconcileCollectionSafely(S(c, "id"))
		if n := countSQLMatching(t, logPath, "'PREFLIGHT_FLOOR_HELD','PLAN_REVIEW_FLOOR_HELD'"); n != 0 {
			t.Fatalf("a cooldown-skipped tick must issue zero sweep-attributable reads, got %d on iteration %d", n, i)
		}
		if total := countSQLOperations(t, logPath); total >= sweepTickReads {
			t.Fatalf("a cooldown-skipped tick must cost fewer reads than a sweep tick (%d >= %d)", total, sweepTickReads)
		}
	}
	if got := collectionEventsFor(t, s, c, "STUCK_FLOOR_ATTENTION"); len(got) != 0 {
		t.Fatalf("the sweep-run tick must not have raised a stuck-floor marker for a graph with no floor-held label gap, got %d", len(got))
	}
}

// (b2) Convergence across the cooldown: sweep-skipped ticks and sweep-run ticks leave the
// durable state byte-identical. The heal happens once (first tick); the cooled ticks add
// nothing, and re-arming the gate by making the timestamp stale runs the sweeps again with a
// still-identical state, pinning every existing sweep byte-idempotence guarantee across the
// cooldown boundary.
func TestRecoverySweepConvergesAcrossSkippedAndRunTicks(t *testing.T) {
	s, c, _, _ := healableBlockedCollection(t)
	sched := newFloorScheduler(t, s, GlobalConfig{Home: t.TempDir()})
	if state := sched.reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("the first reconcile tick must heal the coverage gap to COMPLETE, got %s", state)
	}
	if got := eventCount(t, s, c, plannedReviewCarrySweepEvent); got != 1 {
		t.Fatalf("the first tick must attach exactly one heal, got %d", got)
	}
	afterHeal := statusStoreSnapshot(t, s)
	for i := 0; i < 2; i++ {
		if state := sched.reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
			t.Fatalf("cooldown-skipped tick %d must keep the collection COMPLETE, got %s", i+2, state)
		}
	}
	if got := statusStoreSnapshot(t, s); got != afterHeal {
		t.Fatalf("cooldown-skipped ticks must not mutate durable state:\n%s\n--- vs ---\n%s", afterHeal, got)
	}
	// Stale the gate so the sweeps run again: the heal is already present, so the sweep tick
	// must converge to the identical durable state rather than re-writing or re-emitting.
	sched.recoverySwept[S(c, "id")] = time.Now().Add(-recoverySweepCooldown - time.Second)
	if state := sched.reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("the re-armed sweep tick must keep the collection COMPLETE, got %s", state)
	}
	if got := statusStoreSnapshot(t, s); got != afterHeal {
		t.Fatalf("a re-armed sweep tick must converge to byte-identical durable state:\n%s\n--- vs ---\n%s", afterHeal, got)
	}
	if got := eventCount(t, s, c, plannedReviewCarrySweepEvent); got != 1 {
		t.Fatalf("the sweep must stay byte-idempotent across the cooldown boundary, got %d heal events", got)
	}
}

// (c) Co-gating negative: the heal and the escalation twins share ONE gate, so a tick that
// skips the heal must also raise no stuck-floor / escalation attention for the same gap. The
// cooldown therefore cannot manufacture a spurious coordinator attention for a graph the
// daemon could have healed — it only defers both halves together.
func TestRecoverySweepHealAndEscalationAreCoGated(t *testing.T) {
	s, c, impl, review := healableBlockedCollection(t)
	sched := newFloorScheduler(t, s, GlobalConfig{Home: t.TempDir()})
	// Arm the gate as if a sweep had just run, so this tick is a cooldown-skipped tick.
	sched.recoverySwept[S(c, "id")] = time.Now()
	if state := sched.reconcileCollectionSafely(S(c, "id")); state == "COMPLETE" {
		t.Fatal("a cooldown-skipped tick must not heal the coverage gap")
	}
	if got := eventCount(t, s, c, plannedReviewCarrySweepEvent); got != 0 {
		t.Fatalf("a cooldown-skipped tick must attach no heal, got %d %s events", got, plannedReviewCarrySweepEvent)
	}
	if got := eventCount(t, s, c, "STUCK_FLOOR_ATTENTION"); got != 0 {
		t.Fatalf("a tick that skipped the heal sweep must raise no stuck-floor attention, got %d", got)
	}
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 0 {
		t.Fatalf("a tick that skipped the heal sweep must escalate nothing, got %d coordinator attentions", len(got))
	}
	if got := verifiesToT(t, s, S(c, "id"), S(review, "id")); containsString(got, S(impl, "id")) {
		t.Fatalf("no verifies carry edge may appear on a cooldown-skipped tick, got %v", got)
	}
	// Re-arming the gate heals, and still without any escalation: the carry sweep runs before
	// the twins in the same block, so the gap self-resolves instead of being reported.
	sched.recoverySwept[S(c, "id")] = time.Now().Add(-recoverySweepCooldown - time.Second)
	if state := sched.reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("the re-armed sweep tick must heal the gap to COMPLETE, got %s", state)
	}
	if got := eventCount(t, s, c, plannedReviewCarrySweepEvent); got != 1 {
		t.Fatalf("the re-armed sweep tick must attach exactly one heal, got %d", got)
	}
	if got := coordinatorAttentionTasks(t, s, c); len(got) != 0 {
		t.Fatalf("a deterministically healable gap must self-resolve with no coordinator attention, got %d", len(got))
	}
}

// (d) Post-restart recovery: the sweeps must run on the FIRST reconcile of a freshly started
// daemon, never be delayed up to the cooldown interval. A Scheduler built the way a new
// process builds one (no gate entries at all) heals on its very first reconcile tick.
func TestRecoverySweepRunsOnFirstReconcileAfterRestart(t *testing.T) {
	s, c, impl, review := healableBlockedCollection(t)
	// backfillReconcileSched is the zero-gate-state shape of a daemon that just started: both
	// cooldown maps are nil, exactly as a fresh process's are (readySwept's precedent pins the
	// same fall-through at acceptance_readiness_cooldown_test.go).
	if state := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("a fresh scheduler's first reconcile must run the recovery sweeps, got %s", state)
	}
	if got := eventCount(t, s, c, plannedReviewCarrySweepEvent); got != 1 {
		t.Fatalf("the first reconcile after (re)start must heal immediately, got %d heal events", got)
	}
	if got := verifiesToT(t, s, S(c, "id"), S(review, "id")); !containsString(got, S(impl, "id")) {
		t.Fatalf("the first reconcile after (re)start must attach the carry edge, got %v", got)
	}
	// And a second fresh scheduler (another restart) likewise sweeps first, even though the
	// graph is already healthy: the sweep is a no-op, not a skipped gate.
	if state := backfillReconcileSched(s).reconcileCollectionSafely(S(c, "id")); state != "COMPLETE" {
		t.Fatalf("a restarted daemon must keep the healed collection COMPLETE, got %s", state)
	}
}

// Read-budget floor: the tick-tail batch plus the sweep duplicate-read wins must hold the
// per-tick `dolt sql` count below the pre-Phase-3.6 shape, and a sweep-skipped tick must be
// strictly cheaper than a sweep-run tick. The exact counts are recorded in
// docs/PERFORMANCE.md; this guard fails if the batching silently regresses.
func TestReconcileTickReadCountDropsOnSweepSkippedTicks(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sqlops.log")
	s, c, _, _ := healableBlockedCollection(t)
	t.Setenv("PRAECTOR_FAKE_DOLT_LOG", logPath)
	sched := newFloorScheduler(t, s, GlobalConfig{Home: t.TempDir()})
	resetSweepLog(t, logPath)
	sched.reconcileCollectionSafely(S(c, "id"))
	sweepTick := countSQLOperations(t, logPath)
	resetSweepLog(t, logPath)
	sched.reconcileCollectionSafely(S(c, "id"))
	skippedTick := countSQLOperations(t, logPath)
	t.Logf("phase3.6 per-tick dolt sql: sweep-run tick=%d sweep-skipped tick=%d", sweepTick, skippedTick)
	if skippedTick >= sweepTick {
		t.Fatalf("a sweep-skipped tick must issue fewer dolt sql reads than a sweep-run tick, got %d >= %d", skippedTick, sweepTick)
	}
	// The documented pre-Phase-3.6 idle shape measured 33 dolt sql per collection per tick for
	// a two-task idle RUNNING collection; the same-shape guard is that a cooled tick stays well
	// under a third of that (it must not silently regress to per-query reads).
	//
	// Integration branches: with COL-3ee125d35b merged, the escalation-hatch fan-out core adds
	// one ListEdges read per twin pass (per-caller identity/supersede existence, scheduler.go
	// enforceEscalationHatch) and reconcileCollection invokes both twins per tick, moving a
	// cooled tick from ~19 to ~25 reads on this fixture. The Phase 4 enforce* row-ification
	// (docs/PERFORMANCE.md) is the documented path to reclaim these reads onto the tick
	// snapshot; until then this floor is 26 and still well under the 33 pre-batching shape.
	if skippedTick >= 26 {
		t.Fatalf("a sweep-skipped reconcile tick must stay under 26 dolt sql reads, got %d", skippedTick)
	}
}

// Call-site shape guard: the cooldown gate must stay ONE block at the reconcileCollection
// call site covering all three sweeps in their documented order, and the tick tail must go
// through the batched sibling. A gate moved inside a sweep body, or a per-sweep gate that
// can run one sweep while skipping another, would silently break the sweep-before-twin
// self-resolve contract.
func TestReconcileSweepGateStaysAtCallSite(t *testing.T) {
	src, err := os.ReadFile("scheduler.go")
	if err != nil {
		t.Fatal(err)
	}
	body := schedulerReconcileCollectionBody(string(src))
	if !strings.Contains(body, "if s.recoverySweepDue(collectionID) {") {
		t.Fatal("the recovery-sweep cooldown must gate at the reconcileCollection call site")
	}
	for _, sweep := range []string{"s.backfillPlannedReviewCarryEdges(collectionID)", "s.observeStuckFloors(collectionID)", "s.backfillRepairLineageCarryEdges(collectionID)"} {
		if !strings.Contains(body, sweep) {
			t.Fatalf("reconcileCollection must keep invoking %s", sweep)
		}
		if strings.Count(string(src), sweep) != 1 {
			t.Fatalf("%s must be invoked from the one gated reconcile call site only", sweep)
		}
	}
	// Order is contractual: heal before the escalation twin, twin before the repair-lineage
	// carry, all before the terminal recompute.
	heal := strings.Index(body, "s.backfillPlannedReviewCarryEdges(")
	twin := strings.Index(body, "s.observeStuckFloors(")
	repair := strings.Index(body, "s.backfillRepairLineageCarryEdges(")
	tail := strings.Index(body, "s.Store.reconcileCollectionBatched(")
	if !(heal >= 0 && heal < twin && twin < repair && repair < tail) {
		t.Fatalf("the sweep-before-twin-before-terminal-recompute order must be preserved, got %d/%d/%d/%d", heal, twin, repair, tail)
	}
	if strings.Contains(body, "s.Store.UpdateCollectionTerminalState(") {
		t.Fatal("the daemon tick tail must use the batched sibling, not the per-query wrapper")
	}
	if n := strings.Count(string(src), "s.recoverySweepDue("); n != 1 {
		t.Fatalf("the cooldown gate must have exactly one call site, got %d", n)
	}
}

// schedulerReconcileCollectionBody returns the source of Scheduler.reconcileCollection only,
// so a guard cannot be satisfied by an identically-shaped block elsewhere in the file.
func schedulerReconcileCollectionBody(src string) string {
	start := strings.Index(src, "func (s *Scheduler) reconcileCollection(collectionID string)")
	if start < 0 {
		return ""
	}
	rest := src[start+len("func (s *Scheduler) reconcileCollection(collectionID string)"):]
	end := strings.Index(rest, "\n}\n")
	if end < 0 {
		return rest
	}
	return rest[:end]
}
