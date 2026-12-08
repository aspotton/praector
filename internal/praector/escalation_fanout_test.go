package praector

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// fanoutQuestions returns N distinct normalized research questions.
func fanoutQuestions(n int) []any {
	out := make([]any, n)
	for i := 0; i < n; i++ {
		out[i] = Row{"question": string(rune('a'+i)) + ": deterministic fanout probe question " + string(rune('A'+i))}
	}
	return out
}

func newFanoutCollection(t *testing.T, capOff bool) (*Store, *Scheduler, Row, Row, Row) {
	t.Helper()
	s, cfg := newFakeStore(t)
	pcfg := testProjectConfig(t.TempDir())
	if capOff {
		pcfg.Capabilities = DefaultProjectCapabilities()
		pcfg.Capabilities.CurrentExternalResearch = false
	}
	p, err := s.RegisterProject(pcfg)
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(p, "id"), "Fanout", "Fan out the escalation hatch.", "Plan")
	if err != nil {
		t.Fatal(err)
	}
	critic, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(p, "id"), CollectionID: S(c, "id"), Profile: "critic", Title: "Critic", Objective: "critique", Reason: "policy", ParentTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	sched, err := NewScheduler(s, cfg, 1)
	if err != nil {
		t.Fatal(err)
	}
	return s, sched, c, coord, critic
}

// callerChildren lists the hatch children of a caller in a deterministic order.
func callerChildren(t *testing.T, s *Store, cid, callerID, profile string) Rows {
	t.Helper()
	tasks, err := s.ListTasks(cid)
	if err != nil {
		t.Fatal(err)
	}
	var out Rows
	for _, task := range tasks {
		if S(task, "profile") == profile && S(task, "requested_by_task_id") == callerID {
			out = append(out, task)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if S(out[i], "created_at") == S(out[j], "created_at") {
			return S(out[i], "id") < S(out[j], "id")
		}
		return S(out[i], "created_at") < S(out[j], "created_at")
	})
	return out
}

// (a)+(b)+(c): a two-question critic result stages TWO concurrent children, each with a
// child-to-caller depends_on barrier edge; the caller resumes only after BOTH COMPLETE; the
// second reconcile pass creates zero rows.
func TestResearchHatchFanoutStagesAllQuestionsAndResumesOnFullBarrier(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	changed, err := sched.enforceResearchRequests(S(c, "id"))
	if err != nil || !changed {
		t.Fatalf("expected first fanout pass, got changed=%v err=%v", changed, err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids) != 2 {
		t.Fatalf("expected 2 concurrent research children, got %d: %v", len(kids), kids)
	}
	deps, _ := s.Dependencies(S(critic, "id"))
	for _, k := range kids {
		if !containsTaskID(deps, S(k, "id")) {
			t.Fatalf("critic must depend on child %s", S(k, "id"))
		}
	}
	// second pass: pure function of durable state creates nothing.
	changed, err = sched.enforceResearchRequests(S(c, "id"))
	if err != nil || changed {
		t.Fatalf("second fanout pass must create zero rows (changed=%v err=%v)", changed, err)
	}
	if got := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research"); len(got) != 2 {
		t.Fatalf("second pass duplicated children: %d", len(got))
	}
	// completing only one child must not resume the caller (AND-barrier).
	if _, e := s.SubmitResult(S(kids[0], "id"), validFreshResearchResult()); e != nil {
		t.Fatal(e)
	}
	if e := s.SetTaskStatus(S(kids[0], "id"), TaskComplete, "one complete"); e != nil {
		t.Fatal(e)
	}
	if _, e := s.RefreshWaitingTasks(S(c, "id")); e != nil {
		t.Fatal(e)
	}
	if got, _ := s.GetTask(S(critic, "id")); S(got, "status") != TaskWaiting {
		t.Fatalf("caller must stay WAITING with a non-COMPLETE child, got %s", S(got, "status"))
	}
	// completing the second releases the barrier.
	if _, e := s.SubmitResult(S(kids[1], "id"), validFreshResearchResult()); e != nil {
		t.Fatal(e)
	}
	if e := s.SetTaskStatus(S(kids[1], "id"), TaskComplete, "two complete"); e != nil {
		t.Fatal(e)
	}
	if _, e := s.RefreshWaitingTasks(S(c, "id")); e != nil {
		t.Fatal(e)
	}
	if got, _ := s.GetTask(S(critic, "id")); S(got, "status") != TaskReady {
		t.Fatalf("caller must resume READY with all children COMPLETE, got %s", S(got, "status"))
	}
}

// (d) daemon-restart-mid-fanout: one staged child is lost (CANCELLED) then re-run stages only
// the missing child, never duplicating the survivor.
func TestResearchHatchRestartMidFanoutStagesOnlyMissingChild(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids) != 2 {
		t.Fatalf("expected 2 children, got %d", len(kids))
	}
	if err := s.SetTaskStatus(S(kids[0], "id"), TaskCancelled, "simulated lost child"); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids2 := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	nonCancel := 0
	for _, k := range kids2 {
		if S(k, "status") != TaskCancelled {
			nonCancel++
		}
	}
	if nonCancel != 2 {
		t.Fatalf("restart-mid-fanout must stage exactly the missing child, got %d non-cancelled", nonCancel)
	}
	// survivor's objective identity is preserved (no duplicate for the same question).
	seen := map[string]bool{}
	for _, k := range kids2 {
		if S(k, "status") == TaskCancelled {
			continue
		}
		id := escalationHatchIdentity("research", S(k, "objective"))
		if seen[id] {
			t.Fatalf("duplicate identity across restart: %s", id)
		}
		seen[id] = true
	}
}

// (e) reordered/partially-repeated questions across attempts create nothing new.
func TestResearchHatchReorderedRepeatedQuestionsCreateNothing(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	// Reorder + duplicate the array. Identities are content-derived, so nothing new should appear.
	reordered := []any{fanoutQuestions(2)[1], fanoutQuestions(2)[0], fanoutQuestions(2)[0]}
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "retry", "research_required": reordered}); err != nil {
		t.Fatal(err)
	}
	changed, err := sched.enforceResearchRequests(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("reordered/repeated questions must not re-stage children")
	}
	if got := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research"); len(got) != 2 {
		t.Fatalf("expected still 2 children, got %d", len(got))
	}
}

// (f) one FAILED + one COMPLETE child keeps the barrier closed and does not resume the caller.
func TestResearchHatchFailedChildKeepsBarrierClosed(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids) != 2 {
		t.Fatalf("expected 2 children, got %d", len(kids))
	}
	if _, err := s.SubmitResult(S(kids[0], "id"), validFreshResearchResult()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(kids[0], "id"), TaskComplete, "ok"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(kids[1], "id"), TaskFailed, "worker died"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshWaitingTasks(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetTask(S(critic, "id"))
	if S(got, "status") != TaskWaiting {
		t.Fatalf("FAILED child must keep the barrier closed, got %s", S(got, "status"))
	}
	// A FAILED child counts as materialized; a re-run must not silently re-stage it.
	changed, err := sched.enforceResearchRequests(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("FAILED hatch child must not be re-staged by the fan-out (retry path is generic)")
	}
}

// Cap test: exactly escalationHatchFanoutCap live children at any time; a truncation event
// names the caller and dropped count; when one child completes the next drains in.
func TestResearchHatchCapBoundAndDrainAsSlotsFree(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "five gaps", "research_required": fanoutQuestions(escalationHatchFanoutCap + 2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids) != escalationHatchFanoutCap {
		t.Fatalf("cap must stage exactly %d live children, got %d", escalationHatchFanoutCap, len(kids))
	}
	// Second pass: cap-dropped questions must not be double-staged (still 3 live).
	changed, err := sched.enforceResearchRequests(S(c, "id"))
	if err != nil || changed {
		t.Fatalf("second pass at cap must stage zero, got changed=%v err=%v", changed, err)
	}
	if got := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research"); len(got) != escalationHatchFanoutCap {
		t.Fatalf("cap doubled: %d children", len(got))
	}
	// Truncation event names the caller and the dropped count.
	events, _ := s.EventsForCollection(S(c, "id"), 100)
	found := false
	for _, e := range events {
		if S(e, "event_type") != escalationFanoutTruncatedEvent {
			continue
		}
		if S(e, "task_id") != S(critic, "id") {
			t.Fatalf("truncation event must name the caller, got %s", S(e, "task_id"))
		}
		payload := JSONMap(S(e, "payload_json"))
		if I(payload, "dropped") != 2 {
			t.Fatalf("truncation event must report dropped=2, got %v", payload["dropped"])
		}
		if S(payload, "child_profile") != "research" {
			t.Fatalf("truncation event child_profile wrong: %v", payload["child_profile"])
		}
		found = true
	}
	if !found {
		t.Fatalf("missing ESCALATION_FANOUT_TRUNCATED event; events=%v", events)
	}
	// Drain-as-slots-free: completing one child frees exactly one cap slot.
	if _, err := s.SubmitResult(S(kids[0], "id"), validFreshResearchResult()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(S(kids[0], "id"), TaskComplete, "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	totalNonTerminal := 0
	seen := map[string]bool{}
	kids2 := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	for _, k := range kids2 {
		if TerminalTaskStatuses[S(k, "status")] {
			continue
		}
		totalNonTerminal++
		id := escalationHatchIdentity("research", S(k, "objective"))
		if seen[id] {
			t.Fatalf("drain re-staged an already-materialized identity: %s", id)
		}
		seen[id] = true
	}
	if totalNonTerminal != escalationHatchFanoutCap {
		t.Fatalf("live set must stay at cap after drain, got %d", totalNonTerminal)
	}
	if len(kids2) != escalationHatchFanoutCap+1 {
		t.Fatalf("expected cap+1 rows (1 complete + 3 live), got %d", len(kids2))
	}
}

// Capability fail-closed: a two-question result fans out zero children AND still returns the
// ResearchCapabilityError so the reconcile quarantine path fires unchanged.
func TestResearchHatchCapabilityOffFansOutZero(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, true)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	_, err := sched.enforceResearchRequests(S(c, "id"))
	var capErr *ResearchCapabilityError
	if !errors.As(err, &capErr) {
		t.Fatalf("expected ResearchCapabilityError, got %v", err)
	}
	if got := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research"); len(got) != 0 {
		t.Fatalf("capability-off must stage ZERO research children, got %d", len(got))
	}
	// EXPLORE twin fans out regardless of the research capability.
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two local gaps", "explore_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceExploreRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	if got := callerChildren(t, s, S(c, "id"), S(critic, "id"), "explore"); len(got) != 2 {
		t.Fatalf("EXPLORE twin must fan out regardless of the research capability, got %d", len(got))
	}
}

// Superseded hatch child is treated as already-materialized: no re-stage, no barrier re-arm.
func TestResearchHatchSupersededChildNotRestaged(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "two gaps", "research_required": fanoutQuestions(2)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids) != 2 {
		t.Fatalf("expected 2 children, got %d", len(kids))
	}
	replacement, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(kids[0], "project_id"), CollectionID: S(c, "id"), Profile: "research", Title: "manual replacement", Objective: "different question", Reason: "manual", ParentTaskID: S(critic, "id"), RequestedByTaskID: S(critic, "id"), WorkspaceMode: "collection", Depth: 2, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SupersedeTask(S(kids[0], "id"), S(replacement, "id"), "operator repair"); err != nil {
		t.Fatal(err)
	}
	// Re-running the fan-out must NOT re-stage the superseded question: the only new research
	// row is the operator's manual replacement, and enforce itself reports changed==false.
	changed, err := sched.enforceResearchRequests(S(c, "id"))
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("superseded hatch child must not be re-staged by the fan-out")
	}
	kids2 := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	if len(kids2) != 3 {
		t.Fatalf("expected the two original children + one manual replacement, got %d: %v", len(kids2), kids2)
	}
	// The surviving original child (kids[1]) is the only non-superseded, non-manual child whose
	// objective matches a fan-out question, so the superseded original's question is not duplicated.
	seen := map[string]bool{}
	for _, k := range kids2 {
		id := escalationHatchIdentity("research", S(k, "objective"))
		if seen[id] {
			t.Fatalf("supersede caused a duplicate identity for the same question: %s", id)
		}
		seen[id] = true
	}
}

// Cross-process determinism oracle for the identity helper: a golden vector frozen as constants
// plus a subprocess re-computation must match. A maphash-based choice (process-local seed) would
// fail the subprocess assertion while passing every same-process test.
func TestEscalationHatchIdentityGoldenVector(t *testing.T) {
	objective := "Resolve this bounded fresh external research question before critic T-GOLDEN resumes:  What does the current standard require? Use current authoritative retrieval."
	const goldenResearch = "986dbb5929e79ae27fd524c504ad7aaf"
	if got := escalationHatchIdentity("research", objective); got != goldenResearch {
		t.Fatalf("research identity drift from golden vector: got %s want %s", got, goldenResearch)
	}
	exploreObj := "Answer this bounded question using read-only discovery of the repository only, before critic T-GOLDEN resumes:  What depends on X? Do not perform external retrieval."
	const goldenExplore = "efda5f04f1ab690492c37144419e3fe2"
	if got := escalationHatchIdentity("explore", exploreObj); got != goldenExplore {
		t.Fatalf("explore identity drift from golden vector: got %s want %s", got, goldenExplore)
	}
	if a, b := escalationHatchIdentity("research", objective), escalationHatchIdentity("research", objective); a != b {
		t.Fatal("identity helper must be pure")
	}
	// Subprocess assertion: re-compute in a fresh process so a per-process seed (maphash) would
	// differ across processes while passing every same-process test. The program mirrors the
	// crypto/sha256-of-NormalizeText DedupeKey contract (util.go:34) independently.
	dir := t.TempDir()
	prog := filepath.Join(dir, "idcheck.go")
	src := `package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
)

func main() {
	prof := os.Args[1]
	obj := os.Args[2]
	normalized := strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(obj)), " "))
	h := sha256.Sum256([]byte(prof + "\n" + normalized))
	fmt.Print(hex.EncodeToString(h[:])[:32])
}
`
	if err := os.WriteFile(prog, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", prog, "research", objective)
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("go run subprocess unavailable: %v", err)
	}
	if string(out) != goldenResearch {
		t.Fatalf("cross-process identity mismatch: subprocess=%s want=%s", string(out), goldenResearch)
	}
}

// Cap truncation / staging is order-invariant: within ONE caller, the SAME set of questions is
// staged regardless of the array submission order, because selection is by lexicographic identity,
// never Go map or array order. We cancel the first-staged children and re-submit shuffled so all
// questions become candidates again.
func TestResearchHatchStagingIsOrderInvariant(t *testing.T) {
	questions := fanoutQuestions(escalationHatchFanoutCap + 2)
	letters := []string{"a", "b", "c", "d", "e"}
	s, sched, c, _, critic := newFanoutCollection(t, false)
	stagedLetters := func(arr []any) map[string]bool {
		if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "cap", "research_required": arr}); err != nil {
			t.Fatal(err)
		}
		if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
		for _, k := range kids {
			if S(k, "status") == TaskCancelled {
				continue
			}
			for i, l := range letters {
				if strings.Contains(S(k, "objective"), l+": deterministic fanout probe question "+strings.ToUpper(l)) {
					_ = i
					out[l] = true
				}
			}
		}
		if len(out) != escalationHatchFanoutCap {
			t.Fatalf("expected exactly cap distinct staged questions, got %v", out)
		}
		return out
	}
	a := stagedLetters(questions)
	// Cancel the staged children so all five questions are candidates again, then re-submit shuffled.
	for _, k := range callerChildren(t, s, S(c, "id"), S(critic, "id"), "research") {
		if err := s.SetTaskStatus(S(k, "id"), TaskCancelled, "reset"); err != nil {
			t.Fatal(err)
		}
	}
	shuffled := []any{questions[4], questions[1], questions[3], questions[0], questions[2]}
	b := stagedLetters(shuffled)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("staged question set differs under array shuffle: %v vs %v", a, b)
	}
}

// The eventLevel map must expose the truncation event at warning (precedent parity).
func TestEscalationHatchTruncatedEventAtWarning(t *testing.T) {
	if got := eventLevel(escalationFanoutTruncatedEvent); got != "warning" {
		t.Fatalf("ESCALATION_FANOUT_TRUNCATED must be at warning level, got %s", got)
	}
}

// Empty/fallback questions must collapse to exactly ONE generic child (identity computed AFTER
// the empty fallback).
func TestResearchHatchEmptyQuestionsCollapseToOneChild(t *testing.T) {
	s, sched, c, _, critic := newFanoutCollection(t, false)
	// Blank STRING entries trim to "" and hit the generic fallback (researchRequestQuestion's
	// string branch); map-shaped empties resolve to a stable non-empty token via fmt.Sprint(nil)
	// and still collapse to one child by identity. Both paths must collapse without duplicating.
	arr := []any{"", "   ", Row{"question": "real question A"}, Row{"question": "real question A"}}
	if _, err := s.SubmitResult(S(critic, "id"), Row{"status": "waiting", "summary": "mostly empty", "research_required": arr}); err != nil {
		t.Fatal(err)
	}
	if _, err := sched.enforceResearchRequests(S(c, "id")); err != nil {
		t.Fatal(err)
	}
	kids := callerChildren(t, s, S(c, "id"), S(critic, "id"), "research")
	// Two empties collapse to one generic child; the duplicated real question collapses to one.
	if len(kids) != 2 {
		t.Fatalf("two empty + one duplicated real must yield 2 children, got %d", len(kids))
	}
	generic := 0
	real := 0
	for _, k := range kids {
		if strings.Contains(S(k, "objective"), "Resolve the externally-verifiable uncertainty identified by the requesting task.") {
			generic++
		}
		if strings.Contains(S(k, "objective"), "real question A") {
			real++
		}
	}
	if generic != 1 || real != 1 {
		t.Fatalf("expected 1 generic + 1 real child, got generic=%d real=%d", generic, real)
	}
}
