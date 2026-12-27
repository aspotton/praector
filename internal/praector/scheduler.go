package praector

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type ResearchCapabilityError struct{ CollectionID string }

func (e *ResearchCapabilityError) Error() string {
	return fmt.Sprintf("collection %s requires fresh external research, but project capability current_external_research=false", e.CollectionID)
}

type Scheduler struct {
	Store               *Store
	Cfg                 GlobalConfig
	Workspace           *GitWorkspace
	MaxWorkersOverride  int
	quarantined         map[string]bool
	reportedQuarantines map[string]bool
	readySwept          map[string]time.Time
	// recoverySwept rate-limits the cold recovery/repair sweeps (the planned-review
	// carry heal, the repair-lineage carry backfill, and the stuck-floor observation
	// twins) per collection, cloning readySwept's shape and semantics. It is consulted
	// only at the reconcileCollection call site, never inside a sweep body, and the
	// three sweeps share this ONE entry so they always run all-or-none in their
	// documented order. See recoverySweepCooldown and docs/PERFORMANCE.md Phase 3.6.
	recoverySwept map[string]time.Time
}

func NewScheduler(store *Store, cfg GlobalConfig, maxWorkers int) (*Scheduler, error) {
	workspace, err := NewGitWorkspace(store, cfg)
	if err != nil {
		return nil, err
	}
	return &Scheduler{Store: store, Cfg: cfg, Workspace: workspace, MaxWorkersOverride: maxWorkers, quarantined: map[string]bool{}, reportedQuarantines: map[string]bool{}, readySwept: map[string]time.Time{}, recoverySwept: map[string]time.Time{}}, nil
}

func (s *Scheduler) ExclusiveScheduler() (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(s.Cfg.SchedulerLock()), 0755); err != nil {
		return nil, err
	}
	lock, err := AcquireFileLock(s.Cfg.SchedulerLock(), true)
	if err != nil {
		return nil, fmt.Errorf("Another praector scheduler/daemon is already running")
	}
	return lock, nil
}

func (s *Scheduler) RecoverStaleSessions() (int, error) {
	rows, err := s.Store.RunningSessions()
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, row := range rows {
		if pid := I(row, "pid"); pid > 0 {
			terminateStalePID(pid)
		}
		if err := s.Store.AbortStaleSession(S(row, "id"), S(row, "attempt_id"), S(row, "task_id")); err != nil {
			return recovered, err
		}
		recovered++
	}
	return recovered, nil
}

func (s *Scheduler) limits(project Row) Limits { return ProjectConfigFromRow(project).Limits }

func reverseProfile(tasks Rows, profile string) Row {
	for i := len(tasks) - 1; i >= 0; i-- {
		if S(tasks[i], "profile") == profile {
			return tasks[i]
		}
	}
	return nil
}

func activeTasks(tasks Rows) Rows {
	out := Rows{}
	for _, task := range tasks {
		if S(task, "status") != TaskCancelled && S(task, "status") != TaskSuperseded {
			out = append(out, task)
		}
	}
	return out
}

func (s *Scheduler) recordTaskInputLineage(task, attempt Row) error {
	collection, err := s.Store.GetCollection(S(task, "collection_id"))
	if err != nil {
		return err
	}
	fp, err := s.Store.MaterialPlanFingerprint(S(collection, "id"), false)
	if err != nil {
		return err
	}
	deps, err := s.Store.Dependencies(S(task, "id"))
	if err != nil {
		return err
	}
	depIDs := make([]any, 0, len(deps))
	for _, dep := range deps {
		depIDs = append(depIDs, S(dep, "id"))
	}
	return s.Store.Event(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), S(attempt, "id"), "TASK_INPUT_LINEAGE", Row{
		"material_plan_fingerprint": fp,
		"dependency_lineage_digest": DependencyLineageDigest(deps),
		"dependency_ids":            depIDs,
		"profile":                   S(task, "profile"),
	})
}

func (s *Scheduler) taskInputLineageChanged(task Row) (Row, bool, error) {
	start, err := s.Store.TaskInputLineage(S(task, "id"))
	if err != nil || start == nil {
		return start, false, err
	}
	fp, err := s.Store.MaterialPlanFingerprint(S(task, "collection_id"), false)
	if err != nil {
		return start, false, err
	}
	deps, err := s.Store.Dependencies(S(task, "id"))
	if err != nil {
		return start, false, err
	}
	currentDep := DependencyLineageDigest(deps)
	changed := S(start, "material_plan_fingerprint") != fp || S(start, "dependency_lineage_digest") != currentDep
	if !changed {
		return start, false, nil
	}
	return Row{
		"start_material_plan_fingerprint":   S(start, "material_plan_fingerprint"),
		"current_material_plan_fingerprint": fp,
		"start_dependency_lineage_digest":   S(start, "dependency_lineage_digest"),
		"current_dependency_lineage_digest": currentDep,
		"attempt_id":                        S(start, "attempt_id"),
	}, true, nil
}

func (s *Scheduler) materialFingerprint(collection Row, tasks Rows, legacy bool) (string, error) {
	edges, err := s.Store.ListEdges(S(collection, "id"))
	if err != nil {
		return "", err
	}
	return materialFingerprintFromRows(S(collection, "objective"), tasks, edges, legacy), nil
}

func (s *Scheduler) ensureMaterialCriticRevalidation(collection Row, active Rows, policy PlanningPolicy, critic, planReview Row) (Row, bool, error) {
	if !policy.CriticRequired || critic == nil || S(critic, "status") != TaskComplete {
		return critic, false, nil
	}
	baseline, err := s.Store.CriticPlanBaseline(S(critic, "id"))
	if err != nil {
		return critic, false, err
	}
	if baseline == nil || S(baseline, "fingerprint") == "" {
		return critic, false, nil
	}
	current, err := s.materialFingerprint(collection, active, false)
	if err != nil {
		return critic, false, err
	}
	legacy, err := s.materialFingerprint(collection, active, true)
	if err != nil {
		return critic, false, err
	}
	edges, err := s.Store.ListEdges(S(collection, "id"))
	if err != nil {
		return critic, false, err
	}
	v021 := MaterialPlanFingerprintV021(S(collection, "objective"), active, edges, false)
	v021Legacy := MaterialPlanFingerprintV021(S(collection, "objective"), active, edges, true)
	sealed := S(baseline, "fingerprint")
	if sealed == current || sealed == legacy || sealed == v021 || sealed == v021Legacy {
		return critic, false, nil
	}
	for _, task := range active {
		st := S(task, "status")
		if S(task, "profile") == "coordinator" && (st == TaskPending || st == TaskReady || st == TaskRunning || st == TaskVerifying) {
			return critic, false, nil
		}
	}
	parent := reverseProfile(active, "coordinator")
	depth := 1
	parentID := ""
	if parent != nil {
		depth = I(parent, "depth") + 1
		parentID = S(parent, "id")
	}
	researchDeps := []string{}
	for _, task := range active {
		if S(task, "profile") == "research" {
			researchDeps = append(researchDeps, S(task, "id"))
		}
	}
	fresh, created, err := s.Store.CreateTask(CreateTaskOptions{
		ProjectID: S(collection, "project_id"), CollectionID: S(collection, "id"), Profile: "critic", Title: "Revalidate materially changed plan",
		Objective: "Re-run the independent planning preflight because the durable material plan changed after the previous critic was sealed. Inspect the CURRENT implementation/research/advice contracts and dependencies. Consume all current research dependencies and explicitly check their structured claim ids for evidence-to-directive consistency. Identify any new hidden requirements, security/state/concurrency hazards, scope changes, assumptions, and executable QA changes introduced by the new plan. Return concrete MUST/MUST NOT/VERIFY guidance. Do not implement or mutate the graph.",
		Reason:    fmt.Sprintf("Material plan fingerprint changed after critic %s: %s -> %s", S(critic, "id"), S(baseline, "fingerprint"), current), ParentTaskID: parentID,
		DependsOn: researchDeps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
	})
	if err != nil {
		return critic, false, err
	}
	if !created {
		return fresh, false, nil
	}
	if err := s.Store.RecordCriticPlanBaseline(S(fresh, "id"), current, "material_revalidation", ""); err != nil {
		return nil, false, err
	}
	if parent != nil {
		_ = s.Store.AddEdge(S(parent, "id"), S(fresh, "id"), S(collection, "id"), "spawned_by")
	}
	repair, _, err := s.Store.CreateTask(CreateTaskOptions{
		ProjectID: S(collection, "project_id"), CollectionID: S(collection, "id"), Profile: "coordinator", Title: "Apply critic revalidation",
		Objective: fmt.Sprintf("Consume critic %s after material plan change. Re-evaluate the current graph using its findings. If the findings require material changes, make them; Praector will require another critic round. If no material change is required, preserve the material contracts. Ensure there is exactly one final blocking plan-review gate; if an existing nonterminal plan_review already gates the graph, do not create a duplicate.", S(fresh, "id")),
		Reason:    fmt.Sprintf("Fresh critic %s must be incorporated before final plan review.", S(fresh, "id")), ParentTaskID: S(fresh, "id"), DependsOn: []string{S(fresh, "id")}, WorkspaceMode: "collection", Depth: I(fresh, "depth") + 1, AllowDedupe: false,
	})
	if err != nil {
		return nil, false, err
	}
	_ = s.Store.AddEdge(S(fresh, "id"), S(repair, "id"), S(collection, "id"), "spawned_by")
	if planReview != nil && S(planReview, "status") != TaskComplete && S(planReview, "status") != TaskCancelled && S(planReview, "status") != TaskSuperseded {
		if err := s.Store.AddDependency(S(planReview, "id"), S(fresh, "id")); err != nil {
			return nil, false, err
		}
		if err := s.Store.AddDependency(S(planReview, "id"), S(repair, "id")); err != nil {
			return nil, false, err
		}
	}
	_ = s.Store.Event(S(collection, "project_id"), S(collection, "id"), S(fresh, "id"), "", "CRITIC_REVALIDATION_REQUIRED", Row{
		"stale_critic_task_id": S(critic, "id"), "fresh_critic_task_id": S(fresh, "id"), "coordinator_task_id": S(repair, "id"), "previous_fingerprint": S(baseline, "fingerprint"), "current_fingerprint": current, "plan_review_task_id": func() any {
			if planReview != nil {
				return S(planReview, "id")
			}
			return nil
		}(),
	})
	return fresh, true, nil
}

func (s *Scheduler) enforceDeliveryPolicy(collectionID string) (bool, error) {
	collection, err := s.Store.GetCollection(collectionID)
	if err != nil {
		return false, err
	}
	policy := ClassifyDeliveryPolicy(S(collection, "objective"))
	if !policy.ImplementationRequired {
		return false, nil
	}
	tasks, err := s.Store.ListTasks(collectionID)
	if err != nil {
		return false, err
	}
	active := activeTasks(tasks)
	for _, t := range active {
		if S(t, "profile") == "implement" {
			return false, nil
		}
	}
	for _, t := range active {
		p, st := S(t, "profile"), S(t, "status")
		planning := p == "coordinator" || p == "explore" || p == "critic" || p == "plan_review" || p == "research" || p == "advise"
		if planning && (st == TaskPending || st == TaskReady || st == TaskRunning || st == TaskWaiting || st == TaskVerifying) {
			return false, nil
		}
	}
	for _, t := range tasks {
		if S(t, "profile") == "coordinator" && strings.HasPrefix(S(t, "reason"), "Deterministic delivery policy") {
			return false, nil
		}
	}
	latestCoordinator := reverseProfile(active, "coordinator")
	var latestCritic Row
	for i := len(active) - 1; i >= 0; i-- {
		if S(active[i], "profile") == "critic" && S(active[i], "status") == TaskComplete {
			latestCritic = active[i]
			break
		}
	}
	deps := []string{}
	if latestCritic != nil {
		deps = append(deps, S(latestCritic, "id"))
	}
	if latestCoordinator != nil && S(latestCoordinator, "status") == TaskComplete {
		deps = append(deps, S(latestCoordinator, "id"))
	}
	depth := 1
	parentID := ""
	if latestCoordinator != nil {
		depth = I(latestCoordinator, "depth") + 1
		parentID = S(latestCoordinator, "id")
	}
	repair, created, err := s.Store.CreateTask(CreateTaskOptions{ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "coordinator", Title: "Delivery policy repair", Objective: "The Collection objective is a direct change request, but the durable graph contains no implementation task. Use completed critic/coordinator evidence to create at least one decision-complete implement task and any required pre-write gates. Do not declare the Collection delivered until durable implementation work exists and can receive independent review.", Reason: "Deterministic delivery policy: implementation-required objective has no implementation task", ParentTaskID: parentID, DependsOn: deps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false})
	if err != nil {
		return false, err
	}
	if created && latestCoordinator != nil {
		_ = s.Store.AddEdge(S(latestCoordinator, "id"), S(repair, "id"), collectionID, "spawned_by")
	}
	_ = s.Store.Event(S(collection, "project_id"), collectionID, S(repair, "id"), "", "DELIVERY_POLICY_ENFORCED", Row{"implementation_required": true, "categories": policy.Categories, "repair_coordinator_task_id": S(repair, "id")})
	if S(collection, "status") == "BLOCKED" {
		_ = s.Store.SetCollectionStatus(collectionID, "RUNNING", false)
	}
	return true, nil
}

func containsTaskID(rows Rows, id string) bool {
	for _, r := range rows {
		if S(r, "id") == id {
			return true
		}
	}
	return false
}
func depsIDSet(rows Rows) map[string]bool {
	m := map[string]bool{}
	for _, r := range rows {
		m[S(r, "id")] = true
	}
	return m
}

func researchRequestQuestion(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		q := strings.TrimSpace(fmt.Sprint(x["question"]))
		if q == "" {
			q = strings.TrimSpace(fmt.Sprint(x["query"]))
		}
		return q
	case Row:
		q := strings.TrimSpace(S(x, "question"))
		if q == "" {
			q = strings.TrimSpace(S(x, "query"))
		}
		return q
	}
	return ""
}

// escalationHatchFanoutCap bounds the total number of LIVE (non-terminal) escalation-hatch
// children one WAITING caller may have in flight, shared by BOTH the RESEARCH and EXPLORE
// enforce* twins. A reconcile pass stages at most (cap - live) NEW children for a caller;
// cap-dropped questions stay in the persisted result and drain on a later pass once a staged
// child reaches terminal and frees a slot. reconcileCollection invokes each twin TWICE per
// tick, so bounding TOTAL LIVE (not newly-staged-per-invocation) keeps a single tick within
// cap and makes the second invocation stage zero once the first has filled it. Like
// stuckFloorRefusalThreshold / collectionEscalationRoundCap it is an internal constant by
// design: no config knob, CLI flag, or schema column (DEC-9777cb9f95 / DEC-cb64ed2646).
const escalationHatchFanoutCap = 3

// escalationFanoutTruncatedEvent is the distinct, auditable event naming a caller whose
// fan-out was capped this pass (task_id carries the caller). It is registered at "warning"
// in the mcp_sse.go eventLevel map and listed in docs/OPERATIONS.md's emitted-event set.
const escalationFanoutTruncatedEvent = "ESCALATION_FANOUT_TRUNCATED"

// escalationHatchIdentity is the SINGLE named content identity of one escalation-hatch
// child, consumed by BOTH enforce* twins (never inline per-twin hashing). It is the existing
// DedupeKey primitive (crypto-sha256-of-NormalizeText) over the child profile plus the child
// objective. Because the hatch objective template embeds the caller profile, the caller id,
// and the normalized question, identity is exactly per-(caller, question) content identity
// and equals the child row's persisted dedupe_key, so a per-question existence check needs no
// new column (MUST NOT: schema migration). It MUST NOT be derived from hash/maphash or Go's
// built-in map-key hash, which are process-local and would pass every same-process test while
// silently breaking crash-restart and tick idempotency (research c-maphash-not-persistable /
// c-maphash-must-not). Callers compute it from the exact objective string they pass to
// CreateTask, so helper and persisted identity cannot drift.
func escalationHatchIdentity(childProfile, objective string) string {
	return DedupeKey(childProfile, objective)
}

// escalationHatchCandidate is one distinct normalized question and the deterministic child
// objective + content identity that the twin would use to materialize it.
type escalationHatchCandidate struct {
	identity  string
	objective string
	question  string
}

// escalationHatchSpec is the static per-twin shape of the shared escalation-hatch fan-out
// core. The two enforce* twins differ only in these fields (child profile, result key, event
// name, title/reason prefixes, the empty-question fallback, whether the CurrentExternalResearch
// capability gate applies, and the byte-identical child objective template), so the whole
// fan-out/barrier/cap/identity algorithm lives in ONE place and cannot drift between twins.
type escalationHatchSpec struct {
	childProfile       string
	resultKey          string
	eventType          string
	titlePrefix        string
	reasonPrefix       string
	emptyFallback      string
	capabilityGated    bool
	includeConformance bool
	objective          func(callerProfile, callerID, q string) string
}

// enforceResearchRequests materializes EVERY distinct question a WAITING critic/review/
// plan_review/advise caller submitted under research_required as its own blocking research
// child (bounded fan-out), not only the first. It is a thin projection of the shared
// enforceEscalationHatch core carrying the research twin's deltas, including the fail-closed
// CurrentExternalResearch capability gate evaluated exactly once per caller before any child.
func (s *Scheduler) enforceResearchRequests(collectionID string) (bool, error) {
	return s.enforceEscalationHatch(collectionID, escalationHatchSpec{
		childProfile:       "research",
		resultKey:          "research_required",
		eventType:          "RESEARCH_REQUIRED",
		titlePrefix:        "Research requested by ",
		reasonPrefix:       "Structured RESEARCH_REQUIRED escalation from ",
		emptyFallback:      "Resolve the externally-verifiable uncertainty identified by the requesting task.",
		capabilityGated:    true,
		includeConformance: true,
		objective: func(callerProfile, callerID, q string) string {
			return fmt.Sprintf("Resolve this bounded fresh external research question before %s %s resumes: %s Use current authoritative retrieval rather than model memory. Return structured as_of, sources, claims, verification_oracles, risks, unresolved, summary. Each source must include id, authority, authority_level, reference, and version/publication_date when available; authority_level must be one of official_specification, official_standard, official_release_notes, official_sdk, first_party, vendor_documentation, secondary, community. Each claim must have a stable id, reference one source id, and include claim, authority, normative_level, planner_directive, directive_effect, confidence. Any legacy top-level planner_directives must exactly match structured claim planner_directives. Classify verification oracles and surface contradictions explicitly.", callerProfile, callerID, q)
		},
	})
}

// enforceExploreRequests is the repository-internal EXPLORE twin of enforceResearchRequests:
// the same per-question fan-out through the shared core, with the intentional delta that it
// has NO capability gate (local read-only discovery is always available).
func (s *Scheduler) enforceExploreRequests(collectionID string) (bool, error) {
	return s.enforceEscalationHatch(collectionID, escalationHatchSpec{
		childProfile:  "explore",
		resultKey:     "explore_required",
		eventType:     "EXPLORE_REQUIRED",
		titlePrefix:   "Explore requested by ",
		reasonPrefix:  "Structured EXPLORE_REQUIRED escalation from ",
		emptyFallback: "Resolve the repository-internal uncertainty identified by the requesting task.",
		objective: func(callerProfile, callerID, q string) string {
			return fmt.Sprintf("Answer this bounded question using read-only discovery of the repository only, before %s %s resumes: %s Do not perform external retrieval; the answer must come from the current working tree. Trace what depends on the relevant targets across every medium, establish negative findings with exact commands and scope, and report concrete paths, symbols, tests, configuration, and docs. Return structured summary, findings, evidence, assumptions, risks, and unresolved.", callerProfile, callerID, q)
		},
	})
}

// enforceEscalationHatch is the durable fan-out core shared by both escalation twins. For each
// eligible WAITING caller it materializes every DISTINCT question (deduplicated by content
// identity within the result array, after the empty-question fallback) as an individual blocking
// child carrying the existing child-to-caller depends_on barrier via BlockingCallerTaskID, capped
// at escalationHatchFanoutCap LIVE children per caller. It is a pure function of durable state:
// questions that already have a hatch child (matched caller-scoped by identity, including
// COMPLETE/FAILED/SUPERSEDED, excluding only CANCELLED) are never re-staged, so a daemon restart
// mid-fan-out stages only the missing children and a reordered or partially-repeated re-submission
// across attempts creates nothing. Selection and cap truncation are driven by the result array
// order and a lexicographic identity sort, never Go map iteration, so the staged/dropped set is
// reproducible across ticks and restarts. A single-question result is byte-identical to the
// historical one-child path (same objective/title/reason template, capability gate, Depth, and
// retry-then-coordinator-attention failure path). The resume barrier itself is REUSED, never
// rebuilt: N children release the WAITING caller only when every one reaches COMPLETE
// (RefreshWaitingTasks's COUNT(non-COMPLETE depends_on)==0), and a FAILED child keeps it closed.
func (s *Scheduler) enforceEscalationHatch(collectionID string, h escalationHatchSpec) (bool, error) {
	tasks, err := s.Store.ListTasks(collectionID)
	if err != nil {
		return false, err
	}
	collection, err := s.Store.GetCollection(collectionID)
	if err != nil {
		return false, err
	}
	var policy PlanningPolicy
	if h.includeConformance {
		policy = effectivePlanningPolicy(collection)
	}
	edges, err := s.Store.ListEdges(collectionID)
	if err != nil {
		return false, err
	}
	changed := false
	for _, caller := range tasks {
		if S(caller, "status") != TaskWaiting {
			continue
		}
		profile := S(caller, "profile")
		if profile != "critic" && profile != "review" && profile != "plan_review" && profile != "advise" {
			continue
		}
		requests := Slice(M(caller, "result"), h.resultKey)
		if len(requests) == 0 {
			continue
		}
		callerID := S(caller, "id")
		// Scan the result array in order, apply the empty-question fallback, and drop questions
		// whose identity already appears (in-array duplicates and the empty-collapse case). The
		// map is membership-only; iteration order comes from the slice, then a stable lexicographic
		// identity sort makes the cap cut reproducible under reordering/shuffling.
		seen := map[string]bool{}
		candidates := []escalationHatchCandidate{}
		for _, req := range requests {
			q := researchRequestQuestion(req)
			if q == "" {
				q = h.emptyFallback
			}
			objective := h.objective(profile, callerID, q)
			id := escalationHatchIdentity(h.childProfile, objective)
			if seen[id] {
				continue
			}
			seen[id] = true
			candidates = append(candidates, escalationHatchCandidate{identity: id, objective: objective, question: q})
		}
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].identity < candidates[j].identity })
		materialized, live := s.escalationHatchCallerSet(h.childProfile, callerID, tasks, edges)
		staged, dropped := 0, 0
		gateChecked := false
		for _, c := range candidates {
			if materialized[c.identity] {
				continue
			}
			if live+staged >= escalationHatchFanoutCap {
				dropped++
				continue
			}
			if h.capabilityGated && !gateChecked {
				gateChecked = true
				projectRow, e := s.Store.GetProject(S(collection, "project_id"))
				if e != nil {
					return changed, e
				}
				if !ProjectConfigFromRow(projectRow).Capabilities.CurrentExternalResearch {
					return changed, &ResearchCapabilityError{CollectionID: collectionID}
				}
			}
			_, _, e := s.Store.CreateTask(CreateTaskOptions{ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: h.childProfile, Title: h.titlePrefix + callerID, Objective: c.objective, Reason: h.reasonPrefix + profile, ParentTaskID: callerID, RequestedByTaskID: callerID, WorkspaceMode: "collection", Depth: I(caller, "depth") + 1, AllowDedupe: false, SpawnedByTaskID: callerID, BlockingCallerTaskID: callerID})
			if e != nil {
				return changed, e
			}
			materialized[c.identity] = true
			if h.includeConformance {
				_ = s.Store.Event(S(collection, "project_id"), collectionID, callerID, "", h.eventType, Row{"requesting_profile": profile, "question": c.question, "external_conformance_required": policy.ExternalConformanceRequired})
			} else {
				_ = s.Store.Event(S(collection, "project_id"), collectionID, callerID, "", h.eventType, Row{"requesting_profile": profile, "question": c.question})
			}
			staged++
			changed = true
		}
		if dropped > 0 {
			_ = s.Store.Event(S(collection, "project_id"), collectionID, callerID, "", escalationFanoutTruncatedEvent, Row{"requesting_profile": profile, "child_profile": h.childProfile, "dropped": dropped})
		}
	}
	return changed, nil
}

// escalationHatchCallerSet returns, for one caller and one hatch child profile, the set of
// per-question content identities already materialized on disk and the count of LIVE (non-
// terminal) hatch children the caller currently has. Existence is caller-scoped (profile +
// requested_by_task_id == caller) so a hatch child never collides with the deterministic
// planning-policy explore/research preflight, and COMPLETE children count as materialized (no
// re-staging after completion). Per DEC-fdbe674e3c a FAILED or SUPERSEDED child also counts as
// materialized (excluding only CANCELLED), and a SUPERSEDED child additionally contributes the
// identities of its surviving descendants reached through the bounded superseded_by walk
// (supersedeWalkBound, matching the supersededCurrentImplements convention) so a superseded
// hatch child never re-stages an already-answered question nor re-blocks a resumed caller.
func (s *Scheduler) escalationHatchCallerSet(childProfile, callerID string, tasks Rows, edges Rows) (map[string]bool, int) {
	materialized := map[string]bool{}
	live := 0
	counted := map[string]bool{}
	var superseded []string
	for _, t := range tasks {
		if S(t, "profile") != childProfile || S(t, "requested_by_task_id") != callerID {
			continue
		}
		// A CANCELLED child frees its question for a fresh staging attempt (DEC-fdbe674e3c:
		// the already-materialized set excludes ONLY CANCELLED).
		if S(t, "status") == TaskCancelled {
			continue
		}
		id := S(t, "id")
		if id == "" || counted[id] {
			continue
		}
		counted[id] = true
		materialized[escalationHatchIdentity(childProfile, S(t, "objective"))] = true
		if TerminalTaskStatuses[S(t, "status")] {
			if S(t, "status") == TaskSuperseded {
				superseded = append(superseded, id)
			}
			continue
		}
		live++
	}
	// Bounded transitive superseded_by walk from any superseded hatch child: its replacement's
	// question identity also counts as materialized so the fan-out never re-creates resolved work.
	seen := map[string]bool{}
	for _, id := range superseded {
		seen[id] = true
	}
	queue := append([]string{}, superseded...)
	for len(queue) > 0 && len(seen) <= supersedeWalkBound {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range edges {
			if S(e, "relation") != "superseded_by" || S(e, "from_task_id") != cur {
				continue
			}
			nxt := S(e, "to_task_id")
			if nxt == "" || seen[nxt] {
				continue
			}
			seen[nxt] = true
			queue = append(queue, nxt)
			for _, t := range tasks {
				if S(t, "id") != nxt {
					continue
				}
				if !counted[nxt] {
					counted[nxt] = true
					materialized[escalationHatchIdentity(S(t, "profile"), S(t, "objective"))] = true
					if S(t, "profile") == childProfile && S(t, "requested_by_task_id") == callerID && !TerminalTaskStatuses[S(t, "status")] {
						live++
					}
				}
				break
			}
			if len(seen) > supersedeWalkBound {
				break
			}
		}
	}
	return materialized, live
}

func (s *Scheduler) enforcePlanningPolicy(collectionID string) (bool, error) {
	collection, err := s.Store.GetCollection(collectionID)
	if err != nil {
		return false, err
	}
	policy := effectivePlanningPolicy(collection)
	gateFree := !policy.ExploreRequired && !policy.ResearchRequired && !policy.CriticRequired && !policy.PlanReviewRequired
	if gateFree {
		// The artifact-derived plan-review floor makes final-plan-review staging a
		// graph invariant rather than only a planning_policy boolean: a COHERENT
		// (post-cutoff) Collection whose classifier requested no gate may still
		// carry write work, and that work must not run before a terminal plan-review
		// decision exists. Keep the staging path reachable for such a Collection;
		// every policy-conditioned preflight branch below self-disables when all
		// four gates are false, the PLANNING_POLICY_ENFORCED emit stays off for
		// gate-free work, and a gate-free Collection that creates no implement task
		// returns before reaching the staging guard. Legacy (pre-cutoff) Collections
		// keep the exact classifier-driven behavior and return early here.
		if !planningGateCoherent(collection) {
			return false, nil
		}
	}
	tasks, err := s.Store.ListTasks(collectionID)
	if err != nil {
		return false, err
	}
	active := activeTasks(tasks)
	changed := false
	reasonText := strings.Join(policy.Reasons, "; ")
	if reasonText == "" {
		reasonText = "Deterministic planning policy requires pre-write gates."
	}

	// Implementation Collections begin with deterministic discovery and critique
	// before the coordinator is allowed to shape the material plan. This makes
	// current-system understanding a durable input instead of incidental planner
	// behavior. Reconciliation also applies to revisions, so the preflight is
	// refreshed when a completed Collection is reopened for additional work.
	selectGenerationCoordinator := func(rows Rows) Row {
		// A RUNNING Collection keeps its latest initial/revision coordinator as
		// the generation anchor even after that coordinator completed. This is
		// required for upgrade reconciliation: an old critic may only become
		// invalid under a stronger engine contract after the coordinator already
		// handed off to plan review. Historical COMPLETE Collections are never
		// reopened by this compatibility path. Avoid mutating an actively executing
		// coordinator; claim-time gates keep downstream write work stopped until
		// it reaches a stable READY/WAITING/COMPLETE state.
		if S(collection, "status") == "COMPLETE" {
			return nil
		}
		for i := len(rows) - 1; i >= 0; i-- {
			st := S(rows[i], "status")
			stableGenerationState := st == TaskPending || st == TaskReady || st == TaskWaiting
			// Only research-bound generations need a completed coordinator to remain
			// addressable after an engine upgrade. Keeping COMPLETE coordinators as
			// anchors for every implementation policy changes the established
			// material-plan revalidation semantics of ordinary non-research work.
			if policy.ResearchRequired && st == TaskComplete {
				stableGenerationState = true
			}
			// Deliberately stricter than the shared claim/staging floor: it resolves the
			// generation-title SET through the single named isGenerationCoordinatorTitle
			// helper, but additionally requires a stable generation state, so it stays a
			// separate stricter variant and is never merged with the floor predicate.
			if S(rows[i], "profile") == "coordinator" && isGenerationCoordinatorTitle(S(rows[i], "title")) && stableGenerationState {
				return rows[i]
			}
		}
		return nil
	}
	latestCoordinator := selectGenerationCoordinator(active)
	latestForCoordinator := func(profile string) Row {
		for i := len(active) - 1; i >= 0; i-- {
			if S(active[i], "profile") != profile {
				continue
			}
			if latestCoordinator == nil || S(active[i], "requested_by_task_id") == S(latestCoordinator, "id") {
				return active[i]
			}
		}
		return nil
	}
	latestExplore := latestForCoordinator("explore")
	if policy.ExploreRequired && latestCoordinator != nil && latestExplore == nil {
		pid := ""
		depth := 1
		blocking := ""
		if latestCoordinator != nil {
			pid = S(latestCoordinator, "id")
			depth = I(latestCoordinator, "depth") + 1
			st := S(latestCoordinator, "status")
			if st == TaskPending || st == TaskReady || st == TaskWaiting {
				blocking = pid
			}
		}
		_, _, err = s.Store.CreateTask(CreateTaskOptions{
			ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "explore",
			Title:        "Explore current implementation surface",
			Objective:    "Before planning, inspect the existing repository/system surface relevant to the Collection objective. Map relevant files/modules, entry points, callers/dependencies, shared state, configuration/runtime boundaries, tests, documentation, similar existing patterns, and compatibility/concurrency/platform constraints. Return a concise evidence-grounded current-state map for the critic and coordinator. Do not design the solution or implement changes; for a greenfield repository, say so explicitly and stop early.",
			Reason:       "Deterministic planning policy: repository exploration is required before implementation planning.",
			ParentTaskID: pid, RequestedByTaskID: pid, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
			SpawnedByTaskID: pid, BlockingCallerTaskID: blocking,
		})
		if err != nil {
			return false, err
		}
		changed = true
		tasks, _ = s.Store.ListTasks(collectionID)
		active = activeTasks(tasks)
		latestCoordinator = selectGenerationCoordinator(active)
		latestExplore = latestForCoordinator("explore")
	}

	latestResearch := latestForCoordinator("research")
	if policy.ResearchRequired && latestCoordinator != nil && latestResearch == nil {
		projectRow, e := s.Store.GetProject(S(collection, "project_id"))
		if e != nil {
			return false, e
		}
		if !ProjectConfigFromRow(projectRow).Capabilities.CurrentExternalResearch {
			return false, &ResearchCapabilityError{CollectionID: collectionID}
		}
		pid := S(latestCoordinator, "id")
		depth := I(latestCoordinator, "depth") + 1
		blocking := ""
		st := S(latestCoordinator, "status")
		if st == TaskPending || st == TaskReady || st == TaskWaiting {
			blocking = pid
		}
		oracleText := "Classify verification oracles as internal_test, black_box_test, independent_implementation, official_reference_oracle, or live_provider_oracle."
		if policy.ExternalConformanceRequired {
			oracleText += " At least one authoritative independent oracle is required when practical; an implementation-owned hand-written client is black_box_test, not official conformance."
		}
		_, _, e = s.Store.CreateTask(CreateTaskOptions{
			ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "research",
			Title:        "Fresh external research preflight",
			Objective:    fmt.Sprintf("Before critique/material planning, research the CURRENT external facts that can change correctness for this Collection. Use fresh retrieval from authoritative first-party/standards sources rather than model memory. Deterministic policy categories: %s. Return structured JSON with as_of, sources, claims, verification_oracles, risks, unresolved, and summary. Each source MUST be an object with id, authority, authority_level, reference, and version/publication_date when available; authority_level must be one of official_specification, official_standard, official_release_notes, official_sdk, first_party, vendor_documentation, secondary, community. Each claim MUST have a stable id, MUST reference one source id, and MUST include claim, authority, normative_level (MUST/MUST_NOT/SHOULD/MAY/FACT/INFERENCE), planner_directive, directive_effect (preserve/strengthen/exception), confidence, and exception_decision_id when directive_effect=exception. Structured claims are authoritative; any legacy top-level planner_directives MUST exactly match claim planner_directives. Prefer current official specifications/standards, official release notes, official SDK/reference implementations, then other primary sources. Explicitly surface source conflicts and version/date scope. %s If no authoritative independent oracle is practical, state authoritative_oracle_unavailable_reason rather than misclassifying an implementation-owned black-box test. Do not implement or mutate the graph.", strings.Join(policy.Categories, ", "), oracleText),
			Reason:       "Deterministic planning policy: fresh external evidence is required before critique/planning.",
			ParentTaskID: pid, RequestedByTaskID: pid, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
			SpawnedByTaskID: pid, BlockingCallerTaskID: blocking,
		})
		if e != nil {
			return false, e
		}
		changed = true
		tasks, _ = s.Store.ListTasks(collectionID)
		active = activeTasks(tasks)
		latestCoordinator = selectGenerationCoordinator(active)
		latestExplore = latestForCoordinator("explore")
		latestResearch = latestForCoordinator("research")
	}

	criticObjective := fmt.Sprintf("Independently preflight the Collection objective before material planning. Consume completed repository exploration and fresh external research as primary evidence when present; explicitly compare local reality to authoritative external requirements and challenge any evidence->directive contradiction. Deterministic policy categories: %s. Treat inherited_research_constraints as canonical: for every research claim, preserve the exact inherited directive, strengthen it without replacing it, or cite a durable explicit exception. research_consistency.claims must record one disposition per inherited claim. Identify hidden requirements, scope hazards, security/state/concurrency semantics, assumptions, executable QA directives, and any acceptance contradiction. For network/security trust boundaries, explicitly threat-model exposure/bind behavior, authn/authz, origin/rebinding/CSRF-style threats where applicable, secrets/non-disclosure, privilege boundaries, input validation, rate/bounds, and auditability. For external protocol/provider work, require an authoritative independent oracle when practical and distinguish official reference evidence from implementation-owned black-box tests. Return concrete MUST/MUST NOT/VERIFY guidance for the coordinator; do not implement or mutate the graph.", func() string {
		if len(policy.Categories) > 0 {
			return strings.Join(policy.Categories, ", ")
		}
		return "implementation"
	}())

	latestCritic := latestForCoordinator("critic")
	if policy.ResearchRequired && latestCoordinator != nil && latestCritic != nil && S(latestCritic, "status") == TaskComplete {
		researchDeps, e := s.Store.ResearchAncestors(S(latestCritic, "id"))
		if e != nil {
			return false, e
		}
		if len(researchDeps) > 0 {
			if consistencyErr := ValidateResearchConsumerResult(M(latestCritic, "result"), researchDeps, false); consistencyErr != nil {
				deps := []string{}
				if latestExplore != nil {
					deps = append(deps, S(latestExplore, "id"))
				}
				if latestResearch != nil {
					deps = append(deps, S(latestResearch, "id"))
				}
				replacement, _, createErr := s.Store.CreateTask(CreateTaskOptions{
					ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "critic",
					Title: "Revalidate inherited research constraints", Objective: criticObjective,
					Reason:       "Current planning policy requires per-claim inherited research dispositions; prior critic result is not valid under the active generation contract: " + consistencyErr.Error(),
					ParentTaskID: S(latestCoordinator, "id"), RequestedByTaskID: S(latestCoordinator, "id"), DependsOn: deps, WorkspaceMode: "collection", Depth: I(latestCoordinator, "depth") + 1, AllowDedupe: false,
				})
				if createErr != nil {
					return false, createErr
				}
				if e := s.Store.SupersedeTask(S(latestCritic, "id"), S(replacement, "id"), "Revalidate active-generation critic under the current inherited research-constraint contract."); e != nil {
					return false, e
				}
				repairCoordinatorID := ""
				if S(latestCoordinator, "status") == TaskComplete {
					repair, _, repairErr := s.Store.CreateTask(CreateTaskOptions{
						ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "coordinator", Title: "Apply inherited research revalidation",
						Objective:    fmt.Sprintf("Consume replacement critic %s after engine-contract revalidation. Reconcile the CURRENT material task contracts against inherited_research_constraints. Remove or correct any task-objective prose that conflicts with canonical research directives. Preserve scope otherwise. Ensure a fresh final plan-review gate evaluates the reconciled graph before any write task runs.", S(replacement, "id")),
						Reason:       "The original planning coordinator had already completed before the stronger research-constraint contract was applied; a fresh coordinator must reconcile its material contracts.",
						ParentTaskID: S(replacement, "id"), RequestedByTaskID: S(replacement, "id"), DependsOn: []string{S(replacement, "id")}, WorkspaceMode: "collection", Depth: I(replacement, "depth") + 1, AllowDedupe: false,
					})
					if repairErr != nil {
						return false, repairErr
					}
					repairCoordinatorID = S(repair, "id")
				}
				_ = s.Store.Event(S(collection, "project_id"), collectionID, S(latestCritic, "id"), "", "RESEARCH_CONSISTENCY_REVALIDATION_REQUIRED", Row{"replacement_critic_task_id": S(replacement, "id"), "repair_coordinator_task_id": nullable(repairCoordinatorID), "reason": consistencyErr.Error()})
				changed = true
				tasks, _ = s.Store.ListTasks(collectionID)
				active = activeTasks(tasks)
				latestCritic = nil
				for i := len(active) - 1; i >= 0; i-- {
					if S(active[i], "profile") == "critic" && S(active[i], "status") != TaskSuperseded && S(active[i], "status") != TaskCancelled {
						latestCritic = active[i]
						break
					}
				}
			}
		}
	}

	if policy.CriticRequired && latestCoordinator != nil && latestCritic == nil {
		pid := ""
		depth := 1
		blocking := ""
		if latestCoordinator != nil {
			pid = S(latestCoordinator, "id")
			depth = I(latestCoordinator, "depth") + 1
			st := S(latestCoordinator, "status")
			if st == TaskPending || st == TaskReady || st == TaskWaiting {
				blocking = pid
			}
		}
		deps := []string{}
		if latestExplore != nil {
			deps = append(deps, S(latestExplore, "id"))
		}
		if latestResearch != nil {
			deps = append(deps, S(latestResearch, "id"))
		}
		_, _, err = s.Store.CreateTask(CreateTaskOptions{
			ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "critic",
			Title:        "Preflight implementation plan",
			Objective:    criticObjective,
			Reason:       "Deterministic planning policy: every implementation Collection receives an independent critic.",
			ParentTaskID: pid, RequestedByTaskID: pid, DependsOn: deps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
			SpawnedByTaskID: pid, BlockingCallerTaskID: blocking,
		})
		if err != nil {
			return false, err
		}
		changed = true
		tasks, _ = s.Store.ListTasks(collectionID)
		active = activeTasks(tasks)
	}

	s.observeDirectiveTraceabilityGaps(collectionID, active, latestCritic)

	writeTasks := Rows{}
	for _, t := range active {
		if S(t, "profile") == "implement" && (S(t, "status") == TaskPending || S(t, "status") == TaskReady) {
			writeTasks = append(writeTasks, t)
		}
	}
	if len(writeTasks) == 0 {
		return changed, nil
	}
	planReviews := Rows{}
	for _, t := range active {
		if S(t, "profile") == "plan_review" {
			planReviews = append(planReviews, t)
		}
	}
	writeIDs := map[string]bool{}
	for _, t := range writeTasks {
		writeIDs[S(t, "id")] = true
	}
	// Artifact-derived preflight symmetry floor (gate-free path). A COHERENT
	// (post-cutoff) Collection whose objective-text classifier required NO gate
	// may still carry write work. Just as the plan-review floor makes a final
	// plan-review decision a graph invariant rather than only a planning_policy
	// boolean, this floor makes the repository-exploration + critic preflight a
	// graph invariant for such a Collection: a gate-free write-bearing Collection
	// must never gate write work on plan_review evidence alone with zero preflight
	// evidence. This path is deliberately separate from the classifier-conditioned
	// explore/critic staging branches above (which self-disable when all four
	// policy gates classify false) and never reuses their PLANNING_POLICY_ENFORCED
	// audit event; it emits the dedicated PREFLIGHT_FLOOR_STAGED event instead.
	// Generation existence reuses the same requested_by_task_id-of-the-coordinator
	// logic as latestForCoordinator above and is evaluated PER PROFILE, matching the
	// independent explore/critic requirement of preflightFloorAllowsClaimLocked: a
	// coordinator that authored BOTH its own preflights (a COL-4274d1d8d9-shaped graph)
	// takes exactly zero staging mutations, while one that authored only ONE of the
	// pair has just the missing half backfilled rather than being held permanently.
	// Pre-cutoff Collections never reach this block: the gateFree early return above
	// already keeps them on the exact classifier-driven path.
	if gateFree {
		var floorCoordinator Row
		for i := len(active) - 1; i >= 0; i-- {
			st := S(active[i], "status")
			if S(active[i], "profile") == "coordinator" && st != TaskCancelled && st != TaskSuperseded && isGenerationCoordinatorTitle(S(active[i], "title")) {
				floorCoordinator = active[i]
				break
			}
		}
		genProfile := func(profile string) Row {
			if floorCoordinator == nil {
				return nil
			}
			for i := len(active) - 1; i >= 0; i-- {
				st := S(active[i], "status")
				if S(active[i], "profile") == profile && S(active[i], "requested_by_task_id") == S(floorCoordinator, "id") && st != TaskCancelled && st != TaskSuperseded {
					return active[i]
				}
			}
			return nil
		}
		genHasProfile := func(profile string) bool { return genProfile(profile) != nil }
		// Per-profile (INDEPENDENT) existence, mirroring preflightFloorAllowsClaimLocked
		// which requires this generation's explore AND critic each to exist and reach
		// terminal COMPLETE. A coordinator that authored only ONE of the paired preflight
		// (an explore-only or critic-only graph) must have the missing half backfilled
		// rather than being held permanently, since the classifier critic/explore staging
		// branches above are CriticRequired/ExploreRequired-gated and off in gate-free
		// mode. With BOTH authored, both checks evaluate false so this stays zero-mutation.
		if floorCoordinator != nil && (!genHasProfile("explore") || !genHasProfile("critic")) {
			pid := S(floorCoordinator, "id")
			depth := I(floorCoordinator, "depth") + 1
			blocking := ""
			if st := S(floorCoordinator, "status"); st == TaskPending || st == TaskReady || st == TaskWaiting {
				blocking = pid
			}
			staged := false
			var stagedExplore Row
			if !genHasProfile("explore") {
				var e error
				stagedExplore, _, e = s.Store.CreateTask(CreateTaskOptions{
					ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "explore",
					Title:        "Explore current implementation surface",
					Objective:    "Before planning, inspect the existing repository/system surface relevant to the Collection objective. Map relevant files/modules, entry points, callers/dependencies, shared state, configuration/runtime boundaries, tests, documentation, similar existing patterns, and compatibility/concurrency/platform constraints. Return a concise evidence-grounded current-state map for the critic and coordinator. Do not design the solution or implement changes; for a greenfield repository, say so explicitly and stop early.",
					Reason:       "Artifact preflight floor: a gate-free coherent write-bearing Collection must have repository-exploration evidence before write work.",
					ParentTaskID: pid, RequestedByTaskID: pid, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
					SpawnedByTaskID: pid, BlockingCallerTaskID: blocking,
				})
				if e != nil {
					return false, e
				}
				staged = true
			}
			var stagedCritic Row
			if !genHasProfile("critic") {
				// The staged critic depends on THIS generation's explore (the newly staged
				// one if present, else the pre-existing generation explore) plus any
				// pre-existing generation research, degrading to explore-only when no
				// research exists (the all-false gate-free classification never stages one).
				deps := []string{}
				if genExplore := stagedExplore; genExplore != nil {
					deps = append(deps, S(genExplore, "id"))
				} else if genExplore := genProfile("explore"); genExplore != nil {
					deps = append(deps, S(genExplore, "id"))
				}
				for i := len(active) - 1; i >= 0; i-- {
					st := S(active[i], "status")
					if S(active[i], "profile") == "research" && S(active[i], "requested_by_task_id") == pid && st != TaskCancelled && st != TaskSuperseded {
						deps = append(deps, S(active[i], "id"))
						break
					}
				}
				var e error
				stagedCritic, _, e = s.Store.CreateTask(CreateTaskOptions{
					ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "critic",
					Title:        "Preflight implementation plan",
					Objective:    criticObjective,
					Reason:       "Artifact preflight floor: a gate-free coherent write-bearing Collection must have an independent critic preflight before write work.",
					ParentTaskID: pid, RequestedByTaskID: pid, DependsOn: deps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false,
					SpawnedByTaskID: pid, BlockingCallerTaskID: blocking,
				})
				if e != nil {
					return false, e
				}
				staged = true
			}
			if staged {
				changed = true
				// The tasks that now satisfy this generation's floor: the newly staged ones,
				// falling back to the pre-existing generation task for whichever half was
				// not backfilled.
				floorExplore := stagedExplore
				if floorExplore == nil {
					floorExplore = genProfile("explore")
				}
				floorCritic := stagedCritic
				if floorCritic == nil {
					floorCritic = genProfile("critic")
				}
				// Atomically attach the floor critic as a prerequisite of any existing
				// nonterminal final plan review, reusing the cycle-guard-reject pattern so
				// no cycle and no second plan-review generation is ever created. When only
				// the explore was backfilled and a generation critic already exists, no
				// explore->critic edge is added: the claim floor is terminal-COMPLETE-only,
				// so the pre-existing critic and the newly staged explore each independently
				// reaching COMPLETE is sufficient, and rewriting a coordinator-authored
				// critic's dependencies would be an unnecessary, more invasive mutation.
				if floorCritic != nil {
					for _, pr := range planReviews {
						st := S(pr, "status")
						if st == TaskComplete || st == TaskFailed || st == TaskCancelled || st == TaskSuperseded {
							continue
						}
						prDeps, _ := s.Store.Dependencies(S(pr, "id"))
						if depsIDSet(prDeps)[S(floorCritic, "id")] {
							continue
						}
						if path, _ := s.Store.DependencyPath(S(pr, "id"), S(floorCritic, "id")); path != nil {
							continue
						}
						if e := s.Store.AddDependency(S(pr, "id"), S(floorCritic, "id")); e != nil {
							var cyc *DependencyCycleError
							if errors.As(e, &cyc) {
								_ = s.Store.Event(S(collection, "project_id"), collectionID, S(pr, "id"), "", "DEPENDENCY_CYCLE_REJECTED", Row{"from_task_id": S(floorCritic, "id"), "to_task_id": S(pr, "id"), "context": "preflight_floor_staging", "error": e.Error()})
								continue
							}
							return false, e
						}
					}
				}
				_ = s.Store.Event(S(collection, "project_id"), collectionID, "", "", "PREFLIGHT_FLOOR_STAGED", Row{"coordinator_task_id": pid, "explore_task_id": S(floorExplore, "id"), "critic_task_id": S(floorCritic, "id")})
				tasks, _ = s.Store.ListTasks(collectionID)
				active = activeTasks(tasks)
				writeTasks = Rows{}
				writeIDs = map[string]bool{}
				planReviews = Rows{}
				for _, t := range active {
					if S(t, "profile") == "implement" && (S(t, "status") == TaskPending || S(t, "status") == TaskReady) {
						writeTasks = append(writeTasks, t)
						writeIDs[S(t, "id")] = true
					}
					if S(t, "profile") == "plan_review" {
						planReviews = append(planReviews, t)
					}
				}
			}
		}
	}
	// Remove coordinator->review edges that participate in a transitive cycle.
	type cycleRepair struct {
		review, coord Row
		path          []string
	}
	repairs := []cycleRepair{}
	for _, review := range planReviews {
		deps, _ := s.Store.Dependencies(S(review, "id"))
		for _, dep := range deps {
			if S(dep, "profile") != "coordinator" {
				continue
			}
			p, _ := s.Store.DependencyPath(S(review, "id"), S(dep, "id"))
			if p != nil {
				repairs = append(repairs, cycleRepair{review, dep, p})
			}
		}
	}
	for _, r := range repairs {
		if err := s.Store.RemoveDependency(S(r.review, "id"), S(r.coord, "id")); err != nil {
			return false, err
		}
		_ = s.Store.Event(S(collection, "project_id"), collectionID, S(r.review, "id"), "", "PLAN_REVIEW_COORDINATOR_CYCLE_REPAIRED", Row{"plan_review_task_id": S(r.review, "id"), "coordinator_task_id": S(r.coord, "id"), "removed_edge": S(r.coord, "id") + "->" + S(r.review, "id"), "existing_return_path": r.path})
		changed = true
	}
	unstarted := Rows{}
	for _, t := range planReviews {
		st := S(t, "status")
		if st == TaskPending || st == TaskReady || st == TaskWaiting {
			unstarted = append(unstarted, t)
		}
	}
	if len(unstarted) > 1 {
		survivor := unstarted[len(unstarted)-1]
		for _, obsolete := range unstarted[:len(unstarted)-1] {
			if err := s.Store.SupersedeTask(S(obsolete, "id"), S(survivor, "id"), "Collapse redundant unstarted final plan-review gates after graph repair."); err != nil {
				return false, err
			}
			_ = s.Store.Event(S(collection, "project_id"), collectionID, S(obsolete, "id"), "", "REDUNDANT_PLAN_REVIEW_COLLAPSED", Row{"obsolete_plan_review_task_id": S(obsolete, "id"), "surviving_plan_review_task_id": S(survivor, "id")})
			changed = true
		}
		tasks, _ = s.Store.ListTasks(collectionID)
		active = activeTasks(tasks)
		writeTasks = Rows{}
		writeIDs = map[string]bool{}
		planReviews = Rows{}
		for _, t := range active {
			if S(t, "profile") == "implement" && (S(t, "status") == TaskPending || S(t, "status") == TaskReady) {
				writeTasks = append(writeTasks, t)
				writeIDs[S(t, "id")] = true
			}
			if S(t, "profile") == "plan_review" {
				planReviews = append(planReviews, t)
			}
		}
	}
	for _, review := range planReviews {
		deps, _ := s.Store.Dependencies(S(review, "id"))
		reviewIDs := depsIDSet(deps)
		for implID := range writeIDs {
			if !reviewIDs[implID] {
				continue
			}
			ideps, _ := s.Store.Dependencies(implID)
			if !depsIDSet(ideps)[S(review, "id")] {
				continue
			}
			if err := s.Store.RemoveDependency(S(review, "id"), implID); err != nil {
				return false, err
			}
			_ = s.Store.Event(S(collection, "project_id"), collectionID, S(review, "id"), "", "PLAN_REVIEW_DEPENDENCY_CYCLE_REPAIRED", Row{"plan_review_task_id": S(review, "id"), "implement_task_id": implID, "removed_edge": implID + "->" + S(review, "id"), "preserved_gate": S(review, "id") + "->" + implID})
			changed = true
		}
	}
	critics := Rows{}
	for _, t := range active {
		if S(t, "profile") == "critic" {
			critics = append(critics, t)
		}
	}
	var critic Row
	if len(critics) > 0 {
		critic = critics[len(critics)-1]
	}
	researches := Rows{}
	for _, t := range active {
		if S(t, "profile") == "research" {
			researches = append(researches, t)
		}
	}
	var researchTask Row
	if len(researches) > 0 {
		researchTask = researches[len(researches)-1]
	}
	if policy.ResearchRequired && researchTask == nil {
		projectRow, e := s.Store.GetProject(S(collection, "project_id"))
		if e != nil {
			return false, e
		}
		if !ProjectConfigFromRow(projectRow).Capabilities.CurrentExternalResearch {
			return false, &ResearchCapabilityError{CollectionID: collectionID}
		}
		parent := reverseProfile(active, "coordinator")
		pid := ""
		depth := 1
		if parent != nil {
			pid = S(parent, "id")
			depth = I(parent, "depth") + 1
		}
		researchTask, _, err = s.Store.CreateTask(CreateTaskOptions{ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "research", Title: "Policy fresh external research", Objective: fmt.Sprintf("Research current authoritative external facts required by this Collection before write work. Categories: %s. Use fresh retrieval, not model memory. Return structured as_of, sources, claims, verification_oracles, risks, unresolved, summary. Sources require id, authority, authority_level, reference; claims require stable id, source, authority, normative_level, planner_directive, directive_effect, confidence. Structured claims are authoritative; any top-level planner_directives must exactly match claim directives. Distinguish black-box tests from official_reference_oracle/live_provider_oracle and surface contradictions explicitly. If no authoritative independent oracle is practical, state authoritative_oracle_unavailable_reason.", strings.Join(policy.Categories, ", ")), Reason: "Deterministic planning policy: fresh external evidence required", ParentTaskID: pid, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false})
		if err != nil {
			return false, err
		}
		researches = append(researches, researchTask)
		changed = true
	}
	if policy.CriticRequired && critic == nil {
		parent := reverseProfile(active, "coordinator")
		depth := 1
		pid := ""
		if parent != nil {
			depth = I(parent, "depth") + 1
			pid = S(parent, "id")
		}
		criticDeps := []string{}
		for _, research := range researches {
			criticDeps = append(criticDeps, S(research, "id"))
		}
		if researchTask != nil && !containsString(criticDeps, S(researchTask, "id")) {
			criticDeps = append(criticDeps, S(researchTask, "id"))
		}
		critic, _, err = s.Store.CreateTask(CreateTaskOptions{ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "critic", Title: "Policy preflight critic", Objective: fmt.Sprintf("Independently preflight the Collection objective and current work graph before write work begins. Deterministic policy categories: %s. Consume fresh research when required and trace normative external requirements into MUST/MUST NOT/VERIFY guidance. Challenge evidence-to-directive contradictions and unsupported assumptions. For network/security work, perform an explicit threat-model challenge. For external protocols/providers, distinguish implementation-owned black-box tests from authoritative official/live conformance oracles. Identify hidden requirements, security/state semantics, scope hazards, assumptions, executable QA directives, and any task contract that knowingly violates a Collection MUST/MUST NOT or acceptance requirement. Treat known acceptance violations as planning blockers; do not accept a plan merely because a later review could catch or repair them. Return concrete guidance; do not implement or mutate the graph.", func() string {
			if len(policy.Categories) > 0 {
				return strings.Join(policy.Categories, ", ")
			}
			return "risk"
		}()), Reason: "Deterministic planning policy: " + reasonText, ParentTaskID: pid, DependsOn: criticDeps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false})
		if err != nil {
			return false, err
		}
		if parent != nil {
			_ = s.Store.AddEdge(S(parent, "id"), S(critic, "id"), collectionID, "spawned_by")
		}
		changed = true
	}
	planReviews = Rows{}
	for _, t := range active {
		if S(t, "profile") == "plan_review" {
			planReviews = append(planReviews, t)
		}
	}
	var planReview Row
	if len(planReviews) > 0 {
		planReview = planReviews[len(planReviews)-1]
	}
	if policy.CriticRequired && critic != nil && S(critic, "status") == TaskComplete && planReview != nil {
		base, e := s.Store.CriticPlanBaseline(S(critic, "id"))
		if e != nil {
			return false, e
		}
		if base == nil {
			fp, e := s.materialFingerprint(collection, active, false)
			if e != nil {
				return false, e
			}
			if e = s.Store.RecordCriticPlanBaseline(S(critic, "id"), fp, "compatibility_plan_seal", S(planReview, "id")); e != nil {
				return false, e
			}
			changed = true
		}
	}
	critic, reval, err := s.ensureMaterialCriticRevalidation(collection, active, policy, critic, planReview)
	if err != nil {
		return false, err
	}
	if reval {
		changed = true
		tasks, _ = s.Store.ListTasks(collectionID)
		active = activeTasks(tasks)
		critics = Rows{}
		planReviews = Rows{}
		writeTasks = Rows{}
		for _, t := range active {
			if S(t, "profile") == "critic" {
				critics = append(critics, t)
			}
			if S(t, "profile") == "plan_review" {
				planReviews = append(planReviews, t)
			}
			if S(t, "profile") == "implement" && (S(t, "status") == TaskPending || S(t, "status") == TaskReady) {
				writeTasks = append(writeTasks, t)
			}
		}
		if len(critics) > 0 {
			critic = critics[len(critics)-1]
		}
		if len(planReviews) > 0 {
			planReview = planReviews[len(planReviews)-1]
		}
	}
	if planReview != nil && S(planReview, "status") == TaskComplete {
		reviewed := S(planReview, "updated_at")
		newestWrite := ""
		for _, t := range writeTasks {
			if S(t, "created_at") > newestWrite {
				newestWrite = S(t, "created_at")
			}
		}
		newestCoord := ""
		for _, t := range active {
			st := S(t, "status")
			if S(t, "profile") == "coordinator" && st != TaskComplete && st != TaskCancelled && st != TaskSuperseded && S(t, "updated_at") > newestCoord {
				newestCoord = S(t, "updated_at")
			}
		}
		criticNotIncluded := policy.CriticRequired && critic != nil && (S(critic, "status") != TaskComplete || S(critic, "updated_at") > reviewed)
		researchNotIncluded := false
		if policy.ResearchRequired {
			for _, research := range researches {
				if S(research, "status") != TaskComplete || S(research, "updated_at") > reviewed {
					researchNotIncluded = true
					break
				}
			}
		}
		if reviewed < newestWrite || reviewed < newestCoord || criticNotIncluded || researchNotIncluded {
			planReview = nil
		}
	}
	if planReview != nil {
		deps, _ := s.Store.Dependencies(S(planReview, "id"))
		ids := depsIDSet(deps)
		for _, t := range writeTasks {
			if ids[S(t, "id")] {
				planReview = nil
				break
			}
		}
	}
	if planReview != nil && S(planReview, "status") != TaskComplete {
		deps, _ := s.Store.Dependencies(S(planReview, "id"))
		reviewDeps := depsIDSet(deps)
		if policy.ResearchRequired {
			for _, research := range researches {
				if !reviewDeps[S(research, "id")] {
					if err := s.Store.AddDependency(S(planReview, "id"), S(research, "id")); err != nil {
						return false, err
					}
					reviewDeps[S(research, "id")] = true
					changed = true
				}
			}
		}
		if policy.CriticRequired && critic != nil && !reviewDeps[S(critic, "id")] {
			if err := s.Store.AddDependency(S(planReview, "id"), S(critic, "id")); err != nil {
				return false, err
			}
			reviewDeps[S(critic, "id")] = true
			changed = true
		}
		for _, coord := range active {
			st := S(coord, "status")
			if S(coord, "profile") != "coordinator" || !(st == TaskPending || st == TaskReady || st == TaskRunning || st == TaskVerifying) {
				continue
			}
			path, _ := s.Store.DependencyPath(S(planReview, "id"), S(coord, "id"))
			if path != nil {
				continue
			}
			if !reviewDeps[S(coord, "id")] {
				if err := s.Store.AddDependency(S(planReview, "id"), S(coord, "id")); err != nil {
					var cyc *DependencyCycleError
					if errors.As(err, &cyc) {
						_ = s.Store.Event(S(collection, "project_id"), collectionID, S(planReview, "id"), "", "DEPENDENCY_CYCLE_REJECTED", Row{"from_task_id": S(coord, "id"), "to_task_id": S(planReview, "id"), "context": "planning_policy_strengthen", "error": err.Error()})
						continue
					}
					return false, err
				}
				reviewDeps[S(coord, "id")] = true
				changed = true
			}
		}
	}
	activeCoordinators := Rows{}
	activeShapers := Rows{}
	for _, t := range active {
		st := S(t, "status")
		if S(t, "profile") != "coordinator" {
			continue
		}
		// The policy-required path keeps its exact graph-shaping semantics: any
		// non-terminal coordinator (still including WAITING) counts as an active
		// shaper so an implementation-classified Collection produces the same
		// graph as today. A gate-free (artifact-floor) Collection additionally treats
		// a WAITING coordinator as having already handed off (the single-flight
		// handoff rule), so it does not suppress the artifact-floor staging.
		if st == TaskPending || st == TaskReady || st == TaskRunning || st == TaskWaiting || st == TaskVerifying {
			activeCoordinators = append(activeCoordinators, t)
		}
		if st == TaskPending || st == TaskReady || st == TaskRunning || st == TaskVerifying {
			activeShapers = append(activeShapers, t)
		}
	}
	stageFinalReview := planReview == nil && ((policy.PlanReviewRequired && len(activeCoordinators) == 0) || (gateFree && len(activeShapers) == 0))
	if stageFinalReview {
		deps := []string{}
		if critic != nil {
			deps = append(deps, S(critic, "id"))
		}
		for _, research := range researches {
			if !containsString(deps, S(research, "id")) {
				deps = append(deps, S(research, "id"))
			}
		}
		parent := reverseProfile(active, "coordinator")
		depth := 1
		pid := ""
		if parent != nil {
			depth = I(parent, "depth") + 1
			pid = S(parent, "id")
		}
		var bc Row
		fp, source := "", ""
		if critic != nil && S(critic, "status") == TaskComplete {
			base, _ := s.Store.CriticPlanBaseline(S(critic, "id"))
			if base == nil {
				bc = critic
				fp, _ = s.materialFingerprint(collection, active, false)
				source = "initial_policy_plan_seal"
			}
		}
		planReview, _, err = s.Store.CreateTask(CreateTaskOptions{ProjectID: S(collection, "project_id"), CollectionID: collectionID, Profile: "plan_review", Title: "Policy plan review", Objective: fmt.Sprintf("Independently review the current durable work graph before any implementation runs. Deterministic policy categories: %s. Use completed critic directives and required fresh research as authoritative planning inputs. Trace material external-contract directives back to research claims/sources; independently challenge contradictions, dropped MUST/MUST_NOT requirements, unsupported assumptions, stale evidence, and misclassified conformance oracles. Verify that implementation tasks are decision-complete, security/threat-model semantics are explicit, dependencies are coherent, verification is executable, and executing the graph exactly as written can satisfy every Collection MUST/MUST NOT and acceptance requirement without knowingly requiring a later repair for an already-visible defect. Return verdict pass/fail; a known acceptance violation is a true blocker. Name at most three actionable blockers.", func() string {
			if len(policy.Categories) > 0 {
				return strings.Join(policy.Categories, ", ")
			}
			return "risk"
		}()), Reason: "Deterministic planning policy: " + reasonText, ParentTaskID: pid, DependsOn: deps, WorkspaceMode: "collection", Depth: depth, AllowDedupe: false, GateImplementTasks: true, CriticBaselineTaskID: S(bc, "id"), CriticBaselineFingerprint: fp, CriticBaselineSource: source})
		if err != nil {
			return false, err
		}
		if parent != nil {
			_ = s.Store.AddEdge(S(parent, "id"), S(planReview, "id"), collectionID, "spawned_by")
		}
		changed = true
	}
	// Wire the staged final plan review as a prerequisite of any write task that
	// appeared after staging already created it, so the review->implement edge
	// holds at the RunnableTasks level too. The store claim floor is the
	// defense-in-depth backstop; this mirrors the policy-required path exactly.
	if (policy.PlanReviewRequired || gateFree) && planReview != nil {
		for _, wt := range writeTasks {
			deps, _ := s.Store.Dependencies(S(wt, "id"))
			if !depsIDSet(deps)[S(planReview, "id")] {
				if err := s.Store.AddDependency(S(wt, "id"), S(planReview, "id")); err != nil {
					return false, err
				}
				changed = true
			}
		}
	}
	if changed {
		// A gate-free Collection reached this point only through the artifact-floor
		// staging path, which must not reuse the policy-required PLANNING_POLICY_ENFORCED
		// audit event (its claim-held reason is the dedicated PLAN_REVIEW_FLOOR_HELD
		// event emitted on the claim path).
		if !gateFree {
			_ = s.Store.Event(S(collection, "project_id"), collectionID, "", "", "PLANNING_POLICY_ENFORCED", Row{"gate_derivation": gateDerivationLabel(collection), "explore_required": policy.ExploreRequired, "research_required": policy.ResearchRequired, "critic_required": policy.CriticRequired, "plan_review_required": policy.PlanReviewRequired, "external_conformance_required": policy.ExternalConformanceRequired, "threat_model_required": policy.ThreatModelRequired, "categories": policy.Categories, "critic_task_id": func() any {
				if critic != nil {
					return S(critic, "id")
				}
				return nil
			}(), "plan_review_task_id": func() any {
				if planReview != nil {
					return S(planReview, "id")
				}
				return nil
			}(), "gated_implement_tasks": func() []string {
				x := []string{}
				for _, t := range writeTasks {
					x = append(x, S(t, "id"))
				}
				return x
			}()})
		}
		if S(collection, "status") == "BLOCKED" {
			_ = s.Store.SetCollectionStatus(collectionID, "RUNNING", false)
		}
	}
	return changed, nil
}

func (s *Scheduler) deferCompletion(taskID, attemptID string) (bool, error) {
	current, err := s.Store.GetTask(taskID)
	if err != nil {
		return false, err
	}
	if S(current, "status") != TaskVerifying {
		return false, nil
	}
	deps, err := s.Store.Dependencies(taskID)
	if err != nil {
		return false, err
	}
	unmet := []string{}
	for _, d := range deps {
		if S(d, "status") != TaskComplete {
			unmet = append(unmet, S(d, "id"))
		}
	}
	if len(unmet) == 0 {
		return false, nil
	}
	if err = s.Store.SetTaskStatus(taskID, TaskWaiting, "task "+taskID+": completion deferred for dependencies "+strings.Join(unmet, ",")); err != nil {
		return false, err
	}
	_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), taskID, attemptID, "TASK_COMPLETION_DEFERRED", Row{"unmet_dependencies": unmet})
	return true, nil
}

func (s *Scheduler) handleMissingReviewVerdict(cfg ProjectConfig, task, attempt Row) string {
	msg := "Review task exited without submitting an explicit structured pass/fail verdict."
	if I(attempt, "attempt_no") < cfg.Limits.MaxAttemptsPerTask {
		_ = s.Store.SetTaskStatus(S(task, "id"), TaskReady, "task "+S(task, "id")+": retry after missing review verdict")
		_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), S(attempt, "id"), "REVIEW_PROTOCOL_RETRY", Row{"attempt_no": I(attempt, "attempt_no"), "reason": msg})
	} else {
		_, _ = s.Store.SubmitResult(S(task, "id"), Row{"status": "failed", "summary": msg, "risks": []any{"Missing review verdict after retry budget exhausted"}})
	}
	return msg
}

func (s *Scheduler) handleReadOnlyCapabilityViolation(cfg ProjectConfig, task, attempt Row, detail ...string) string {
	msg := "Read-only task mutated its workspace identity or files; changes were discarded."
	if len(detail) > 0 && strings.TrimSpace(detail[0]) != "" {
		msg += " " + strings.TrimSpace(detail[0])
	}
	if I(attempt, "attempt_no") < cfg.Limits.MaxAttemptsPerTask {
		_ = s.Store.SetTaskStatus(S(task, "id"), TaskReady, "task "+S(task, "id")+": retry after read-only capability violation")
		_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), S(attempt, "id"), "READ_ONLY_CAPABILITY_RETRY", Row{"attempt_no": I(attempt, "attempt_no"), "reason": msg})
	} else {
		_, _ = s.Store.SubmitResult(S(task, "id"), Row{"status": "failed", "summary": msg, "artifacts": []any{}, "risks": []any{"Capability boundary violation after retry budget exhausted"}})
	}
	return msg
}

// handlePhantomImplementation is the artifact-derived phantom-write floor: an
// implement attempt that exited 0 WITHOUT a structured result and WITHOUT a single
// new commit versus its durable base is an execution/protocol failure, not a
// completion. It is shaped like handleMissingReviewVerdict /
// handleReadOnlyCapabilityViolation: within the attempt budget it returns the task
// to READY with a dedicated IMPLEMENT_PHANTOM_COMPLETION_REJECTED event carrying a
// tail of the final text as evidence; on budget exhaustion it submits a failed
// result so the shared coordinator-attention tail in ExecuteTask fires. The
// caller only reaches this inside the no-structured-result fallback, so a
// structured completion claiming success is never mechanically phantom-flagged
// (semantic review, not this floor, catches dishonest-but-structured results).
func (s *Scheduler) handlePhantomImplementation(cfg ProjectConfig, task, attempt Row, finalText string) string {
	msg := "Implementation attempt exited with a clean success, no structured result, and no new commits versus its base commit; treated as a phantom completion, not a result."
	if I(attempt, "attempt_no") < cfg.Limits.MaxAttemptsPerTask {
		_ = s.Store.SetTaskStatus(S(task, "id"), TaskReady, "task "+S(task, "id")+": retry after phantom implementation completion")
		_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), S(attempt, "id"), "IMPLEMENT_PHANTOM_COMPLETION_REJECTED", Row{"attempt_no": I(attempt, "attempt_no"), "reason": msg, "final_text_tail": tailText(finalText, 2000)})
	} else {
		_, _ = s.Store.SubmitResult(S(task, "id"), Row{"status": "failed", "summary": msg, "artifacts": []any{}, "risks": []any{"Phantom implementation (no new commits and no structured result) after retry budget exhausted", "final_text_tail: " + tailText(finalText, 2000)}})
	}
	return msg
}

// submitFallbackTextCompletion records the exit-0 no-structured-result auto-complete
// fallback (the only completion fallback path) for any profile. Because the
// transcript is the only content, the durable result is explicitly marked
// fallback_text_result=true and a RESULT_FALLBACK_TEXT audit-level event is emitted
// (task+attempt scope, visible to ListEvents / praector events) so reviews and
// traceability can mechanically distrust a transcript-style result. A worker-submitted
// structured result never passes through here and therefore carries neither marker.
// SubmitResult serializes the whole Row verbatim into result_json, so no schema change
// is required. The other SubmitResult fallback sites (harness-failure and
// checkpoint/integration-failure in ExecuteTask) record a failed status, not a
// completion, so they intentionally carry no marker.
func (s *Scheduler) submitFallbackTextCompletion(task, attempt Row, summary string) (Row, error) {
	res, err := s.Store.SubmitResult(S(task, "id"), Row{"status": "complete", "summary": summary, "findings": []any{}, "evidence": []any{}, "artifacts": []any{}, "risks": []any{}, "unresolved": []any{}, "memory_candidates": []any{}, "decisions": []any{}, "fallback_text_result": true})
	if err != nil {
		return res, err
	}
	_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), S(attempt, "id"), "RESULT_FALLBACK_TEXT", Row{"profile": S(task, "profile"), "fallback_text_result": true})
	return res, nil
}

func (s *Scheduler) processResultMetadata(task Row) {
	refreshed, err := s.Store.GetTask(S(task, "id"))
	if err != nil {
		return
	}
	result := M(refreshed, "result")
	for _, raw := range Slice(result, "memory_candidates") {
		text, kind := "", "finding"
		switch x := raw.(type) {
		case string:
			text = x
		case map[string]any:
			r := Row(x)
			text = strings.TrimSpace(firstNonEmpty(S(r, "text"), S(r, "content")))
			if k := firstNonEmpty(S(r, "kind"), S(r, "type")); k != "" {
				kind = k
			}
		case Row:
			text = strings.TrimSpace(firstNonEmpty(S(x, "text"), S(x, "content")))
			if k := firstNonEmpty(S(x, "kind"), S(x, "type")); k != "" {
				kind = k
			}
		}
		if text != "" {
			_, _ = s.Store.AddMemory(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), "collection", "candidate", kind, text, nil)
		}
	}
	for _, raw := range Slice(result, "decisions") {
		statement, rationale := "", ""
		var evidence, alts any = []any{}, []any{}
		switch x := raw.(type) {
		case string:
			statement = x
		case map[string]any:
			r := Row(x)
			statement = strings.TrimSpace(S(r, "statement"))
			rationale = strings.TrimSpace(S(r, "rationale"))
			if r["evidence"] != nil {
				evidence = r["evidence"]
			}
			if r["alternatives"] != nil {
				alts = r["alternatives"]
			}
		case Row:
			statement = strings.TrimSpace(S(x, "statement"))
			rationale = strings.TrimSpace(S(x, "rationale"))
			if x["evidence"] != nil {
				evidence = x["evidence"]
			}
			if x["alternatives"] != nil {
				alts = x["alternatives"]
			}
		}
		if statement != "" {
			_, _ = s.Store.AddDecision(S(task, "project_id"), S(task, "collection_id"), S(task, "id"), statement, rationale, evidence, alts)
		}
	}
}

// observeDirectiveTraceabilityGaps surfaces completed dispositioning
// consumers (review/plan_review) whose inherited planning directives are not
// dispositioned. The durable gates live at SubmitResult and at the claim-time
// planning gates; this observation is operator-visible only and never rewrites
// history or strands an already-accepted collection. Legacy collections are
// exempted only through the documented single-decision exception.
func (s *Scheduler) observeDirectiveTraceabilityGaps(collectionID string, consumers Rows, latestCritic Row) {
	if s.Store == nil {
		return
	}
	seenEvents, err := s.Store.EventsForCollection(collectionID, 200)
	if err != nil {
		return
	}
	observed := map[string]bool{}
	harvested := map[string]bool{}
	for _, ev := range seenEvents {
		switch S(ev, "event_type") {
		case "DIRECTIVE_TRACEABILITY_GAP":
			observed[S(ev, "task_id")] = true
		case "DIRECTIVE_TRACEABILITY_EMPTY_HARVEST":
			harvested[S(ev, "task_id")] = true
		}
	}
	for _, consumer := range consumers {
		profile := S(consumer, "profile")
		if (profile != "review" && profile != "plan_review") || S(consumer, "status") != TaskComplete || observed[S(consumer, "id")] {
			continue
		}
		ancestors, e := s.Store.DirectiveAncestors(S(consumer, "id"))
		if e != nil {
			return
		}
		directives := InheritedDirectives(ancestors)
		if len(directives) == 0 {
			// A directive-bearing ancestor (a completed critic/plan_review/
			// advise) that yields zero harvestable directives is recorded, once
			// per consumer, so a silently-empty ancestor is not mistaken for no
			// ancestor at all. A genuinely directive-free lineage (no such
			// ancestor) stays a silent clean pass. This seam is outside the
			// store lock, so Store.Event is safe; it is observability only and
			// never blocks.
			if len(ancestors) > 0 && !harvested[S(consumer, "id")] {
				ids := []string{}
				for _, ancestor := range ancestors {
					ids = append(ids, S(ancestor, "id"))
				}
				_ = s.Store.RecordEmptyDirectiveHarvest(S(consumer, "project_id"), collectionID, S(consumer, "id"), ids)
				harvested[S(consumer, "id")] = true
			}
			continue
		}
		result := M(consumer, "result")
		if len(result) == 0 {
			result = JSONMap(S(consumer, "result_json"))
		}
		gapErr := ValidateDirectiveTraceability(result, directives, true, nil)
		if gapErr == nil {
			continue
		}
		decisions, e := s.Store.ListDecisions(S(consumer, "project_id"), S(consumer, "collection_id"))
		if e != nil {
			return
		}
		if len(LegacyGateTraceabilityExceptionIDs(decisions, S(consumer, "collection_id"))) > 0 {
			continue
		}
		_ = s.Store.Event(S(consumer, "project_id"), collectionID, S(consumer, "id"), "", "DIRECTIVE_TRACEABILITY_GAP", Row{"reason": gapErr.Error()})
	}
}

// stuckFloorRefusalThreshold is the number of floor-held refusals observed for the
// same task within one no-graph-movement window before the stuck-floor liveness rule
// raises a single non-blocking Coordinator attention. RunnableTasks re-attempts a
// floor-held READY implement on every daemon poll cycle (it filters only on status +
// dependency completion, never on the claim floor), so a permanently-held task emits a
// *_FLOOR_HELD label each cycle. 3 is a small, conservative multiple of that cadence:
// it ignores a one- or two-cycle transient (a prerequisite completing, a preflight
// just staged) without waiting so long that a genuine floor-predicate disagreement
// (the generation-anchor mismatch shape) keeps looking healthy to every existing
// liveness mechanism. It is an internal constant by design: there is NO config knob,
// CLI flag, or schema column for it.
const stuckFloorRefusalThreshold = 3

// collectionEscalationRoundCap bounds the total collection-block escalation escalations at 3
// rounds (rounds 0-2 each raise one Coordinator attention). From round 3 the collection twin
// raises NO further attention and emits a single terminal ESCALATION_EXHAUSTED marker instead.
// Like stuckFloorRefusalThreshold it is an internal constant by design: no config knob, CLI
// flag, or schema column.
const collectionEscalationRoundCap = 3

// escalationExhaustedEvent is the terminal, once-per-fingerprint marker emitted when the
// collection-block escalation cap is reached. It is listed in stuckFloorNonMovementEvents so
// its own emission never masquerades as graph movement for the per-task twin.
const escalationExhaustedEvent = "ESCALATION_EXHAUSTED"

// stuckFloorNonMovementEvents are scheduler-internal labels that must NOT count as
// graph movement in the stuck-floor liveness predicate. A floor-held READY implement
// re-emits a PREFLIGHT_FLOOR_HELD / PLAN_REVIEW_FLOOR_HELD label every poll cycle, so
// if those label events (or the COORDINATOR_ATTENTION_REQUESTED / STUCK_FLOOR_ATTENTION
// events this rule itself raises) were treated as movement, the "no graph movement
// since the last refusal" gate could never fire — the exact self-catch failure this
// rule exists to prevent. Every OTHER event (a real task status transition, a
// TASK_CREATED, an integration or result write) IS graph movement and suppresses the
// rule, which also makes a successful later claim (task status -> RUNNING) reset it.
// ESCALATION_EXHAUSTED is a terminal observability label, so it is listed; the heal
// PLANNED_REVIEW_CARRIED is NOT (it is a real verifies-edge mutation and must count as
// movement, mirroring REPAIR_LINEAGE_BACKFILLED's deliberate exclusion).
var stuckFloorNonMovementEvents = map[string]bool{
	"PREFLIGHT_FLOOR_HELD":            true,
	"PLAN_REVIEW_FLOOR_HELD":          true,
	"COORDINATOR_ATTENTION_REQUESTED": true,
	"STUCK_FLOOR_ATTENTION":           true,
	"ESCALATION_EXHAUSTED":            true,
	acceptanceReadinessEvent:          true,
}

// stuckFloorStuckStatuses are task states that mean the graph may still move on its
// own (active or pending work), so the per-task rule must not fire.
var stuckFloorStuckStatuses = map[string]bool{
	TaskPending: true, TaskReady: true, TaskRunning: true, TaskWaiting: true, TaskVerifying: true,
}

// stuckFloorActiveAttentionStatuses are the states in which a "Coordinator attention"
// coordinator is still an outstanding graph shaper, so a stuck condition is already
// being handled and the rule must not stack another attention on top of it (storm guard).
var stuckFloorActiveAttentionStatuses = map[string]bool{
	TaskPending: true, TaskReady: true, TaskRunning: true, TaskWaiting: true, TaskVerifying: true,
}

// observeStuckFloors is the scheduler-side stuck-floor liveness sweep. It runs from
// reconcileCollection (both RunCollection and the Daemon loop, and the Daemon reconciles
// BLOCKED collections too), so a floor-class bug that leaves a READY implement
// permanently held or a Collection permanently BLOCKED with no active work surfaces as
// exactly one non-blocking Coordinator attention instead of silently repeating an
// identical refusal forever while crash recovery (RUNNING attempts) and attempt budgets
// (FAILED tasks) both stay silent. It is keyed off the *_FLOOR_HELD labels and gated on
// gate coherence, so pre-cutoff and policy-required collections are byte-identical by
// construction (those modes never emit the labels and never reach the coherent branches).
// It never fails reconciliation: every durable error is tolerated silently.
func (s *Scheduler) observeStuckFloors(collectionID string) {
	if s.Store == nil {
		return
	}
	// Phase 3.6 zero-semantics read win: the GetCollection + ListTasks + ListEdges (through
	// materialFingerprint) trio is now ONE batched snapshot carrying the same rows in the
	// same ORDER BY created_at sequence, and the fingerprint runs through the existing
	// materialFingerprintFromRows core. The collection twin deliberately keeps calling the
	// cid-facing Store.CollectionBlockedReason wrapper below, at the same point in the
	// sequence it already occupied: a coordinator attention raised by the holds twin just
	// above is a fresh NONTERMINAL task, and the wrapper's own later read is what makes the
	// projection see it. Folding that read into this earlier snapshot would let both twins
	// escalate on one tick, so it is not taken.
	snaps, err := s.Store.loadCollectionRows([]string{collectionID})
	if err != nil {
		return
	}
	sn := snaps[collectionID]
	if sn == nil || sn.collection == nil || !planningGateCoherent(sn.collection) {
		return
	}
	c, tasks := sn.collection, sn.tasks
	fp := materialFingerprintFromRows(S(c, "objective"), tasks, sn.edges, false)
	s.observeStuckFloorHolds(c, tasks, fp)
	s.observeStuckCollectionBlock(c, tasks, fp)
	s.observeStuckFloorStarvation(c, tasks, sn.edges, fp)
}

// observeStuckFloorHolds raises a single deduplicated Coordinator attention for a
// READY implement that has been floor-refused repeatedly with no graph movement and no
// chance of the answer changing (no prerequisite RUNNING/WAITING, no movement since the
// last refusal). It mirrors the non-blocking attention call shape at the integration-
// failed and task-failed sites but drives the movement check through ListEvents with the
// last floor-held event's (created_at,id) exclusive cursor, never a bounded tail.
func (s *Scheduler) observeStuckFloorHolds(c Row, tasks Rows, fp string) {
	pid, cid := S(c, "project_id"), S(c, "id")
	for _, t := range tasks {
		if S(t, "profile") != "implement" || S(t, "status") != TaskReady {
			continue
		}
		tid := S(t, "id")
		last, heldCount, holdKind, ok := s.stuckFloorLastRefusal(pid, cid, tid)
		if !ok || heldCount < stuckFloorRefusalThreshold {
			continue
		}
		// A prerequisite or a blocking parent that is RUNNING/WAITING means the graph
		// may still move; a legitimate wait is not a stuck floor.
		if s.stuckFloorPrereqActive(t) {
			continue
		}
		// Any non-label event after the last refusal is graph movement; it suppresses
		// the rule and a successful later claim (status -> RUNNING) resets the window.
		if s.stuckFloorMovedSince(pid, cid, last) {
			continue
		}
		// Dedup key is (task, material-plan fingerprint) so a genuinely stuck graph
		// raises attention once and a real change re-arms it. An outstanding attention
		// is already handling the condition (the attention task itself changes the
		// fingerprint, so the marker alone would re-arm on the next cycle).
		if s.stuckFloorAttentionRaised(pid, cid, tid, fp, -1) || s.stuckFloorAttentionOutstanding(tasks) {
			continue
		}
		reason := "Implement " + tid + " is held by the artifact " + holdKind +
			" and has been refused repeatedly with no graph movement since the last refusal; the floor predicate may be disagreeing with the graph."
		s.raiseStuckFloorAttention(pid, cid, tid, fp, holdKind, tid, reason, nil)
	}
}

// observeStuckCollectionBlock is the collection-level twin: a Collection that is
// BLOCKED yet whose graph contains no nonterminal (or blocking) task can never move on
// its own, so it is flagged once. The root cause of the BLOCKED-with-a-passing-review
// exemplar (a missing repair-lineage verifies carry edge) is now CLOSED in the daemon by
// the retroactive backfill sweep (backfillRepairLineageCarryEdges), which runs earlier in
// this same reconcile pass and heals such a collection to COMPLETE before it can look
// stuck. This twin stays PURE DETECTION for any remaining structural stuck cause: it only
// flags via the same fingerprint dedup and must not relax the independent-passing-review
// coverage rule.
func (s *Scheduler) observeStuckCollectionBlock(c Row, tasks Rows, fp string) {
	if S(c, "status") != "BLOCKED" || s.stuckFloorAttentionOutstanding(tasks) {
		return
	}
	pid, cid := S(c, "project_id"), S(c, "id")
	caller := ""
	for _, t := range tasks {
		if stuckFloorStuckStatuses[S(t, "status")] {
			return // active/pending work exists; the graph may still move
		}
		if caller == "" && S(t, "profile") != "coordinator" && S(t, "status") == TaskComplete {
			caller = S(t, "id") // a concrete non-coordinator COMPLETE task to anchor the attention
		}
	}
	if caller == "" {
		return // RequestCoordinatorAttention rejects a coordinator caller; need a concrete non-coordinator task
	}
	// Name the mechanical predicate the terminal-decision cores are actually
	// holding this collection on, projected from the SAME cores as
	// terminalStateForCollection (never a parallel predicate), instead of the
	// former speculative recovery/floor-predicate guess.
	predicate, offending := s.Store.CollectionBlockedReason(cid)
	// An empty predicate means the decision cores are NOT holding this collection:
	// it is BLOCKED only transiently and the terminal recompute at the tail of this
	// same reconcile pass will flip it to COMPLETE/RUNNING. That is not a structural
	// stuck cause, so the twin stays pure detection and does not escalate it. This is
	// what lets the planned-review carry sweep above resolve a healable coverage gap
	// in the same tick without a spurious coordinator attention.
	if predicate == "" {
		return
	}
	// Round-bounded escalation re-arm (DEC-C). The dedup marker is keyed to the
	// material-plan fingerprint, which is invariant under coordinator graph repair
	// (coordinator attentions are not material profiles), so an ineffective round that
	// leaves the named predicate unchanged would otherwise suppress re-escalation
	// forever. Including the COMPLETED attention round re-arms the sweep exactly once
	// more per completed ineffective round. An outstanding (nonterminal) attention still
	// suppresses above, unchanged. Cross-source sensitivity is intended and documented:
	// the round counts every COMPLETED "Coordinator attention" task regardless of source;
	// the cap bounds the total.
	round := s.stuckFloorEscalationRound(tasks)
	if round >= collectionEscalationRoundCap {
		s.raiseEscalationExhausted(pid, cid, fp, round)
		return
	}
	if s.stuckFloorAttentionRaised(pid, cid, "", fp, round) {
		return
	}
	reason := "Collection " + cid + " is BLOCKED but its graph contains no nonterminal or blocking task, so no graph movement can occur; the holding predicate is " + predicate + "."
	if offending != "" {
		reason += " Offending task(s): " + offending + "."
	}
	s.raiseStuckFloorAttention(pid, cid, "", fp, "collection_block", caller, reason, Row{"blocked_reason": predicate, "offending": offending, "round": round})
}

// observeStuckFloorStarvation is the layer-3 observability backstop (COL-32a11c4bb9). A
// READY/PENDING task on a RUNNING/BLOCKED collection with no active session that is ABSENT from
// RunnableTasks because one of its depends_on prerequisites is SUPERSEDED raises exactly ONE
// deduplicated non-blocking Coordinator attention naming the exact starving edge (task -> dep,
// dep status, and the resolved superseded_by chain endpoint if any). This is the strict-vs-lenient
// dependency-predicate disagreement made loud: the lenient terminal-satisfied set counts
// SUPERSEDED as satisfied (so `task show`/`status` report nothing wrong) while RunnableTasks
// requires dep.status=COMPLETE exactly, so the task is never dispatched. It is the loud counterpart
// to the layer-1 creation chokepoint and the layer-2 self-heal sweep — any edge neither could
// normalize becomes visible instead of silently starving forever.
//
// Scoping is deliberate so it NEVER fires on an ordinary queued wait: the trigger is a depends_on
// prerequisite whose status is exactly SUPERSEDED — a PENDING/RUNNING/WAITING sibling (a real,
// still-moving wait, or a FAILED/CANCELLED dep that recovery will retry/supersede) matches
// nothing. The rule reuses the existing observeStuckFloors machinery (the same batched snapshot,
// the planningGateCoherent gate applied by the caller, and the stuckFloorAttentionOutstanding +
// stuckFloorAttentionRaised fingerprint dedup helpers) — no fourth sweep gate, no config knob, no
// new counter. It stays silent after a successful self-heal because a healed edge has no
// SUPERSEDED prerequisite left, so the predicate itself goes false. The >= 2-tick floor is
// structural, not a counter: observeStuckFloors is cooldown-gated (recoverySweepDue, 30s) while
// the layer-2 heal runs on EVERY terminal-recompute tick, so a transient starving edge the sweep
// can heal is already gone before this observer is reached again, and the fingerprint dedup
// collapses any residual observation into a single attention. A READY/PENDING task has no running
// attempt, so "no active session" holds by its status.
func (s *Scheduler) observeStuckFloorStarvation(c Row, tasks, edges Rows, fp string) {
	if s.Store == nil {
		return
	}
	if st := S(c, "status"); st != "RUNNING" && st != "BLOCKED" {
		return
	}
	if s.stuckFloorAttentionOutstanding(tasks) {
		return
	}
	next := supersededAdjacencyFromRows(edges)
	if len(next) == 0 {
		return // no superseded tasks exist: nothing can starve on a superseded edge
	}
	pid, cid := S(c, "project_id"), S(c, "id")
	statusOf := map[string]string{}
	for _, t := range tasks {
		statusOf[S(t, "id")] = S(t, "status")
	}
	// depends_on prerequisites per dependent (edge from=prerequisite, to=dependent).
	prereqs := map[string][]string{}
	for _, e := range edges {
		if S(e, "relation") == "depends_on" {
			prereqs[S(e, "to_task_id")] = append(prereqs[S(e, "to_task_id")], S(e, "from_task_id"))
		}
	}
	for _, t := range tasks {
		st := S(t, "status")
		if st != TaskReady && st != TaskPending {
			continue
		}
		tid := S(t, "id")
		if tid == "" || s.stuckFloorAttentionRaised(pid, cid, tid, fp, -1) {
			continue
		}
		pr := append([]string{}, prereqs[tid]...)
		sort.Strings(pr) // deterministic named edge across ticks
		hitDep := ""
		for _, dep := range pr {
			if statusOf[dep] == TaskSuperseded {
				hitDep = dep
				break
			}
		}
		if hitDep == "" {
			continue
		}
		endpoint := "unresolved"
		if eps, tr := currentSupersededEndpoints([]string{hitDep}, next); !tr && len(eps) > 0 {
			endpoint = strings.Join(eps, ",")
		}
		reason := fmt.Sprintf("Task %s is %s but not dispatchable: its dependency %s is SUPERSEDED (edge %s -> %s, dep status %s, superseded_by chain endpoint %s). A strict-vs-lenient dependency predicate disagreement may be starving this edge.",
			tid, st, hitDep, hitDep, tid, TaskSuperseded, endpoint)
		s.raiseStuckFloorAttention(pid, cid, tid, fp, "starved_superseded_dependency", tid, reason, Row{
			"starving_edge":  hitDep + " -> " + tid,
			"dep_task_id":    hitDep,
			"dep_status":     TaskSuperseded,
			"chain_endpoint": endpoint,
		})
	}
}

// raiseStuckFloorAttention emits the durable STUCK_FLOOR_ATTENTION marker (the dedup
// record keyed to the graph-state fingerprint) and requests a single NON-blocking
// Coordinator attention. It tolerates the RequestCoordinatorAttention error (task/depth
// caps) WITHOUT emitting a marker or crashing reconciliation, so the sweep can retry on
// a later cycle rather than falsely satisfying its own dedup on a no-op. The optional
// extra payload (for the collection-block twin: the named COLLECTION_BLOCKED_REASON /
// COVERAGE_GAP holding predicate and its offending ids) rides on the same dedup marker
// so operators see the mechanical blocker without a speculative guess.
func (s *Scheduler) raiseStuckFloorAttention(pid, cid, taskID, fp, holdKind, callerID, reason string, extra Row) {
	if _, _, err := s.Store.RequestCoordinatorAttention(callerID, reason, false, s.projectLimits(pid)); err != nil {
		return
	}
	payload := Row{"fingerprint": fp, "hold_kind": holdKind}
	for k, v := range extra {
		payload[k] = v
	}
	_ = s.Store.Event(pid, cid, taskID, "", "STUCK_FLOOR_ATTENTION", payload)
}

// acceptanceReadinessEvent is the durable dedup marker for the acceptance-readiness
// observability sweep. Like the stuck-floor twin it is a scheduler-internal label and is
// listed in stuckFloorNonMovementEvents so its own emission never masquerades as graph
// movement for that sweep.
const acceptanceReadinessEvent = "ACCEPTANCE_READINESS_WOULD_BLOCK"

// acceptanceReadinessCooldown rate-limits the idle acceptance-readiness observability
// sweep per collection. An idle daemon previously walked every COMPLETE collection's
// read-only acceptance predicate on every 1s poll tick, spawning a dolt child each call
// (~8/s observed with zero durable work). Cost scales as 1/interval, so 30s removes ~97%
// of that churn; 60s buys an unmeasurable extra ~0.5 invocations/s while doubling the only
// real downside. Deliberately NOT the 60s the Phase 3 tracker sketch suggested.
const acceptanceReadinessCooldown = 30 * time.Second

// recoverySweepCooldown rate-limits the daemon's COLD recovery sweeps per collection
// (docs/PERFORMANCE.md Phase 3.6): the planned-review carry heal, the repair-lineage carry
// backfill, and the stuck-floor observation twins. None of them can change what the SAME
// tick's readiness, staging, reconciliation or terminal-state checks decide about a graph
// that has not moved since the last sweep, yet on an idle daemon they were re-evaluated on
// every 1s poll tick, which is the background read cost that dominated inter-hop latency.
// Like acceptanceReadinessCooldown the interval is an internal constant by design — no
// config key, CLI flag, or schema column — and the interval is deliberately the same 30s
// so both sweeps for one collection share one mental cadence.
//
// The visible trade is heal latency: a graph whose healable gap appears during a cooling
// window is healed on the next sweep tick, up to 30s later, instead of on the tick it
// appeared. The tick that decides BLOCKED is still per-tick, and the daemon's
// BLOCKED -> RUNNING probe plus the next sweep tick are the existing recovery path for
// exactly that shape; only the speed of the self-heal changes, never its outcome.
const recoverySweepCooldown = 30 * time.Second

// recoverySweepDue reports whether the cold recovery sweeps run for this collection on
// this tick, cloning the readySwept semantics exactly: the entry is recorded before the
// sweeps run, a nil map or an absent/zero entry falls through and sweeps immediately, and
// the comparison is a monotonic-preserving now.Sub so a step/NTP clock change cannot
// freeze or prematurely re-arm the sweep. Because the map is nil-safe, a Scheduler built
// without NewScheduler (test fixtures, any future literal construction) sweeps on its
// first reconcile — which is what keeps the existing direct-sweep suites, each of which
// drives a fresh scheduler, byte-identical AND what pins post-restart recovery.
func (s *Scheduler) recoverySweepDue(collectionID string) bool {
	now := time.Now()
	if last, ok := s.recoverySwept[collectionID]; ok && !last.IsZero() && now.Sub(last) < recoverySweepCooldown {
		return false
	}
	if s.recoverySwept == nil {
		s.recoverySwept = map[string]time.Time{}
	}
	s.recoverySwept[collectionID] = now
	return true
}

// observeAcceptanceReadiness is the acceptance-readiness observability twin of
// observeStuckFloors. The reconcile loop only visits RUNNING/BLOCKED collections, so a
// Collection that has already reached COMPLETE but whose graph cannot actually be accepted
// is invisible until the operator runs `collection accept` and discovers it. This sweep
// runs the SAME read-only acceptance decision checks the accept/PR path applies (via
// acceptanceBlockReason) against a COMPLETE Collection and, when one would refuse it,
// records exactly ONE deduplicated ACCEPTANCE_READINESS_WOULD_BLOCK event naming the first
// would-block reason. It is observability ONLY: it never blocks, gates, pre-empts,
// auto-accepts, or auto-merges; it never calls UpdateCollectionTerminalState (so a COMPLETE
// Collection is never regressed to BLOCKED and no revision is satisfied); and it makes no
// Git fast-forward probe (so it cannot mistake a git error for true divergence — the
// fast-forward state remains the accept-time AcceptancePlan's authoritative call, per
// research C-isancestor-error-conflation). Dedup is keyed on the current material-plan
// fingerprint, so an unchanged Collection reports once and any real graph change re-arms it.
func (s *Scheduler) observeAcceptanceReadiness(collectionID string) {
	if s.Store == nil {
		return
	}
	// ponytail: per-collection cooldown gate for the idle observability sweep. Ceiling:
	// an out-of-band edit to an already-settled COMPLETE collection reports its would-block
	// marker up to acceptanceReadinessCooldown (30s) late, and Go's monotonic clock stops
	// while the machine is suspended (so a suspend/step-clock edge can delay a re-sweep; a
	// long-running server daemon is not expected to suspend, and this is advisory only).
	// Upgrade path: invalidate the entry from the store's event-emit seam on a real change
	// instead — but Store.emitter is a single optional SSE-only sink installed only by the
	// SSE hub and nil when MCP is disabled, so this is not a one-line reuse. It is also no
	// longer the dominant cost lever: the predicate itself now evaluates from ONE batched
	// snapshot read per collection (the directive/research ancestry walk runs over loaded
	// rows instead of one dolt sql per BFS node), so a cooled-down window costs at most one
	// read plus the dedup ListEvents. readySwept is
	// never pruned, sharing quarantined/reportedQuarantines' lifecycle.
	// A collection with no entry (nil map or zero time) falls through and is swept now, so
	// a collection newly flipped to COMPLETE is observed on the flip tick; the cooldown only
	// ever delays re-evaluation of something already swept.
	now := time.Now()
	if last, ok := s.readySwept[collectionID]; ok && !last.IsZero() && now.Sub(last) < acceptanceReadinessCooldown {
		return
	}
	if s.readySwept == nil {
		s.readySwept = map[string]time.Time{}
	}
	s.readySwept[collectionID] = now
	// Phase 3.5: one batched snapshot per swept collection replaces the previous
	// GetCollection + ListTasks + ListEdges + ListDecisions + EventsForCollection +
	// one-read-per-BFS-node shape. The snapshot already carries the tasks, edges,
	// critic-baseline events, durable decisions, and the 200-row harvest window the
	// predicate consumes, so the shared rows cores run with zero further reads.
	// The predicate is still invoked with recordEmptyHarvest=false (purely
	// read-only: no audit-event write), without Git-derived config candidates
	// (matching the no-workspace-access caller path, leaving the deterministic
	// store validators as the would-block source), and WITHOUT any
	// UpdateCollectionTerminalState or git fast-forward probe.
	snaps, err := s.Store.loadCollectionRowsWithAcceptance([]string{collectionID})
	if err != nil {
		return
	}
	sn := snaps[collectionID]
	if sn == nil || S(sn.collection, "status") != "COMPLETE" {
		return
	}
	fp := materialFingerprintFromRows(S(sn.collection, "objective"), sn.tasks, sn.edges, false)
	if _, e := acceptanceBlockReasonFromRows(s.Store, sn.collection, S(sn.collection, "status"), false, sn); e != nil {
		s.raiseAcceptanceReadinessWarning(S(sn.collection, "project_id"), collectionID, fp, e.Error())
	}
}

// raiseAcceptanceReadinessWarning emits the single deduplicated would-block marker for the
// collection at the current fingerprint. A prior marker at the same fingerprint suppresses
// re-emission; a genuine graph change (new fingerprint) re-arms it, matching the stuck-floor
// dedup precedent.
func (s *Scheduler) raiseAcceptanceReadinessWarning(pid, cid, fp, reason string) {
	evts, err := s.Store.ListEvents(pid, cid, "", acceptanceReadinessEvent, "", "", 0)
	if err == nil {
		for _, ev := range evts {
			if S(JSONMap(S(ev, "payload_json")), "fingerprint") == fp {
				return
			}
		}
	}
	_ = s.Store.Event(pid, cid, "", "", acceptanceReadinessEvent, Row{"fingerprint": fp, "reason": reason})
}

// stuckFloorLastRefusal resolves the most recent floor-held label for the task by
// (created_at,id) ordering plus the total label count and hold kind. It is the anchor
// whose exact created_at string is fed back to ListEvents as the exclusive cursor
// (research R1/R2), so no raw datetime-string equality is introduced.
func (s *Scheduler) stuckFloorLastRefusal(pid, cid, tid string) (lastEvent Row, count int, holdKind string, ok bool) {
	rows, err := s.Store.Query("SELECT id,created_at,event_type FROM events WHERE project_id=" + SQLLiteral(pid) + " AND collection_id=" + SQLLiteral(cid) + " AND task_id=" + SQLLiteral(tid) + " AND event_type IN ('PREFLIGHT_FLOOR_HELD','PLAN_REVIEW_FLOOR_HELD') ORDER BY created_at,id")
	if err != nil || len(rows) == 0 {
		return nil, 0, "", false
	}
	last := rows[len(rows)-1]
	return last, len(rows), strings.TrimSuffix(S(last, "event_type"), "_HELD"), true
}

// stuckFloorMovedSince reports whether any non-label event occurred strictly after the
// anchor floor-held event, using its (created_at,id) exclusive cursor via ListEvents.
func (s *Scheduler) stuckFloorMovedSince(pid, cid string, anchor Row) bool {
	if anchor == nil {
		return true
	}
	after, err := s.Store.ListEvents(pid, cid, "", "", S(anchor, "created_at"), S(anchor, "id"), 0)
	if err != nil {
		return true
	}
	for _, ev := range after {
		if !stuckFloorNonMovementEvents[S(ev, "event_type")] {
			return true
		}
	}
	return false
}

// stuckFloorPrereqActive reuses the blocking-parent RUNNING check plus WAITING status:
// a hard dependency or a blocking parent that is not terminal means the graph may move.
func (s *Scheduler) stuckFloorPrereqActive(task Row) bool {
	deps, err := s.Store.Dependencies(S(task, "id"))
	if err == nil {
		for _, dep := range deps {
			if st := S(dep, "status"); st == TaskRunning || st == TaskWaiting {
				return true
			}
		}
	}
	if parentID := S(task, "parent_task_id"); parentID != "" {
		if parent, err := s.Store.GetTask(parentID); err == nil {
			if st := S(parent, "status"); st == TaskRunning || st == TaskWaiting {
				return true
			}
		}
	}
	return false
}

// stuckFloorAttentionRaised reports whether a STUCK_FLOOR_ATTENTION marker already
// exists for this scope at the CURRENT material-plan fingerprint. Matching on the
// fingerprint (the same graph state the no-movement gate uses) means a stuck graph fires
// once and a genuine change (a new fingerprint) re-arms the rule.
//
// The optional round component (DEC-C): when round is negative the match is fingerprint-only,
// exactly the per-task twin's historical behaviour. When round is >= 0 the marker must ALSO
// carry the same escalation round, so a completed ineffective round (which does NOT move the
// fingerprint) re-arms the collection-block twin once more. Markers written before this change
// carry no round field, and I() over an absent field is 0, so a legacy marker matches round 0
// byte-compatibly.
func (s *Scheduler) stuckFloorAttentionRaised(pid, cid, tid, fp string, round int) bool {
	evts, err := s.Store.ListEvents(pid, cid, tid, "STUCK_FLOOR_ATTENTION", "", "", 0)
	if err != nil {
		return false
	}
	for _, ev := range evts {
		payload := JSONMap(S(ev, "payload_json"))
		if S(payload, "fingerprint") != fp {
			continue
		}
		if round >= 0 && I(payload, "round") != round {
			continue
		}
		return true
	}
	return false
}

// stuckFloorAttentionOutstanding reports whether a "Coordinator attention" coordinator
// is already nonterminal (running / ready / waiting). That attention is itself the
// advisory graph-shaping response to a stuck state; stacking another every cycle would
// storm, so the sweep waits for the coordinator to be handled. The attention identity
// resolves through the single named isCoordinatorAttentionTask helper.
func (s *Scheduler) stuckFloorAttentionOutstanding(tasks Rows) bool {
	for _, t := range tasks {
		if isCoordinatorAttentionTask(t) && stuckFloorActiveAttentionStatuses[S(t, "status")] {
			return true
		}
	}
	return false
}

// stuckFloorEscalationRound counts the COMPLETED "Coordinator attention" tasks in a
// collection as the escalation round number. Coordinator attentions are not material
// profiles, so the material-plan fingerprint never moves when one completes — this count
// is the only lever that re-arms the collection-block twin after an ineffective round. It
// is deliberately cross-source (a completed attention raised by any seam advances it); the
// cap bounds the total. The attention-title identity resolves through the single named
// isCoordinatorAttentionTask helper (never a new inline title query).
func (s *Scheduler) stuckFloorEscalationRound(tasks Rows) int {
	round := 0
	for _, t := range tasks {
		if isCoordinatorAttentionTask(t) && S(t, "status") == TaskComplete {
			round++
		}
	}
	return round
}

// raiseEscalationExhausted emits the single terminal ESCALATION_EXHAUSTED marker once the
// collection-block escalation cap is reached. Like the acceptance-readiness would-block
// marker it dedups on the material-plan fingerprint via its own existence check, so a
// post-cap graph never storms regardless of how many further ticks run. ESCALATION_EXHAUSTED
// is listed in stuckFloorNonMovementEvents so emitting it never counts as graph movement and
// never suppresses the per-task twin.
func (s *Scheduler) raiseEscalationExhausted(pid, cid, fp string, round int) {
	evts, err := s.Store.ListEvents(pid, cid, "", escalationExhaustedEvent, "", "", 0)
	if err == nil {
		for _, ev := range evts {
			if S(JSONMap(S(ev, "payload_json")), "fingerprint") == fp {
				return
			}
		}
	}
	_ = s.Store.Event(pid, cid, "", "", escalationExhaustedEvent, Row{"fingerprint": fp, "rounds": round})
}

// projectLimits resolves a project's durable limits for RequestCoordinatorAttention.
func (s *Scheduler) projectLimits(pid string) Limits {
	if p, err := s.Store.GetProject(pid); err == nil {
		return s.limits(p)
	}
	return DefaultLimits()
}

// supersedeWalkBound bounds every transitive superseded_by walk so a supersede chain
// (even a self-referential or pathological one) can never loop the resolver or backfill.
const supersedeWalkBound = 64

// supersededCurrentImplements walks superseded_by edges transitively (bounded by
// supersedeWalkBound and a per-walk visited set) from startID and returns the COMPLETE
// implement-profile tasks that currently carry its work. It exists so a repair reached
// through superseded intermediates still resolves: the incident repair chain passed
// through several supersedes, so the failed review's surviving implementation is a
// supersede-descendant rather than a direct neighbor. The edges argument is the caller's
// already-loaded edge set so the walk adds no extra Dolt reads.
func (s *Scheduler) supersededCurrentImplements(edges Rows, startID string) []string {
	out := []string{}
	if startID == "" {
		return out
	}
	seen := map[string]bool{startID: true}
	queue := []string{startID}
	for len(queue) > 0 && len(seen) <= supersedeWalkBound {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range edges {
			if S(e, "relation") != "superseded_by" || S(e, "from_task_id") != cur {
				continue
			}
			nxt := S(e, "to_task_id")
			if nxt == "" || seen[nxt] {
				continue
			}
			seen[nxt] = true
			queue = append(queue, nxt)
			if t, e2 := s.Store.GetTask(nxt); e2 == nil && t != nil && S(t, "profile") == "implement" && S(t, "status") == TaskComplete {
				out = append(out, nxt)
			}
		}
	}
	return out
}

// repairOriginalImplementations is the SINGLE discovery rule that resolves the
// original implementation tasks a failed review verified. It is shared verbatim
// by the trigger-time seam (ensureReview) and the retroactive daemon reconcile
// backfill sweep, so the carry-edge invariant is one rule and cannot fork between
// the paths that wire it live and the path that heals it later. Four shapes are
// resolved, exactly as ensureReview always has (the first two) plus the two the
// incident repair-lineage gap needs (the third and fourth):
//
//  1. verifies edges INTO the failed review (scheduler-created review shape): the
//     edge's from_task_id is an implementation the failed review was created to
//     verify.
//  2. the coordinator-created shape: a review requested with
//     `praector task request --profile review` carries only depends_on edges and
//     NO verifies edge, so a verifies-edge-only scan leaves its original
//     implementation uncovered and the collection permanently BLOCKED. Every
//     COMPLETE implement-profile depends_on prerequisite of the failed review is
//     an implementation it reviewed.
//  3. the superseded-intermediate shape: the incident's original (or a shape-1/2
//     source) may itself now be SUPERSEDED because the repair chain passed through
//     supersedes. Such a source is supersede-normalized transitively (bounded) so the
//     surviving COMPLETE implementation is a carry member too.
//  4. the chained-failed-review shape: when a resolved source implementation is itself
//     a repair that depends_on ANOTHER verdict=fail review, that other failed review's
//     originals (resolved through shapes 1-3 via the same walk) are carry members as
//     well. The recursion is bounded by a shared visited-reviews set so a supersede or
//     failed-review cycle cannot loop.
//
// excludeIDs are sources already accounted for elsewhere (the repair
// implementation or deps already collected) and are skipped. The verifies edges
// this rule feeds are INSERT IGNORE with no dependency cycle guard, but they are
// not part of the dependency DAG (dependencyEdgesLocked filters relation='depends_on'),
// so they cannot close a cycle. Order is stable: verifies-edge sources first, then
// depends_on-prerequisite sources, with supersede-normalized and chained sources
// appended after their origin shape.
func (s *Scheduler) repairOriginalImplementations(cid string, failedReview Row, excludeIDs []string) ([]string, error) {
	edges, err := s.Store.ListEdges(cid)
	if err != nil {
		return nil, err
	}
	sources := []string{}
	addSource := func(id string) {
		if id == "" || containsString(excludeIDs, id) || containsString(sources, id) {
			return
		}
		sources = append(sources, id)
	}
	visitedReviews := map[string]bool{}
	var walk func(fr Row) error
	walk = func(fr Row) error {
		if fr == nil {
			return nil
		}
		id := S(fr, "id")
		if id == "" || visitedReviews[id] {
			return nil
		}
		visitedReviews[id] = true
		direct := []string{}
		addDirect := func(x string) {
			if x == "" || containsString(excludeIDs, x) || containsString(direct, x) {
				return
			}
			direct = append(direct, x)
		}
		// Shape 1: verifies edges INTO the failed review.
		for _, edge := range edges {
			if S(edge, "relation") == "verifies" && S(edge, "to_task_id") == id {
				addDirect(S(edge, "from_task_id"))
			}
		}
		// Shape 2: the coordinator-created shape — COMPLETE implement depends_on
		// prerequisites of the failed review.
		for _, edge := range edges {
			if S(edge, "relation") != "depends_on" || S(edge, "to_task_id") != id {
				continue
			}
			source := S(edge, "from_task_id")
			if source == "" || containsString(excludeIDs, source) || containsString(direct, source) {
				continue
			}
			src, e := s.Store.GetTask(source)
			if e != nil || src == nil || S(src, "profile") != "implement" || S(src, "status") != TaskComplete {
				continue
			}
			addDirect(source)
		}
		// Shape 3: supersede-normalize a source that is now SUPERSEDED so the
		// surviving COMPLETE implementation is also a carry member.
		for _, source := range append([]string{}, direct...) {
			src, e := s.Store.GetTask(source)
			if e == nil && src != nil && S(src, "profile") == "implement" && S(src, "status") == TaskSuperseded {
				for _, cur := range s.supersededCurrentImplements(edges, source) {
					addDirect(cur)
				}
			}
		}
		for _, source := range direct {
			addSource(source)
		}
		// Shape 4: a source implementation that is itself a repair depending on another
		// verdict=fail review folds in that other failed review's originals (bounded).
		for _, source := range direct {
			src, e := s.Store.GetTask(source)
			if e != nil || src == nil || S(src, "profile") != "implement" || S(src, "status") != TaskComplete {
				continue
			}
			for _, edge := range edges {
				if S(edge, "relation") != "depends_on" || S(edge, "to_task_id") != S(src, "id") {
					continue
				}
				fr2 := S(edge, "from_task_id")
				if fr2 == "" || visitedReviews[fr2] {
					continue
				}
				review, e2 := s.Store.GetTask(fr2)
				if e2 != nil || review == nil || S(review, "profile") != "review" || S(review, "status") != TaskComplete {
					continue
				}
				if strings.ToLower(strings.TrimSpace(S(M(review, "result"), "verdict"))) != "fail" {
					continue
				}
				if err := walk(review); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(failedReview); err != nil {
		return nil, err
	}
	return sources, nil
}

func (s *Scheduler) ensureReview(project, collection, impl Row) error {
	var failedParentReview Row
	if parentID := S(impl, "parent_task_id"); parentID != "" {
		parent, err := s.Store.GetTask(parentID)
		if err == nil && S(parent, "profile") == "review" && strings.ToLower(strings.TrimSpace(S(M(parent, "result"), "verdict"))) == "fail" {
			failedParentReview = parent
		}
	}
	existing, err := s.Store.FindRelatedReview(S(impl, "id"))
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	lineage, reconciliationRequired, err := s.taskInputLineageChanged(impl)
	if err != nil {
		return err
	}
	deps := []string{S(impl, "id")}
	policy := effectivePlanningPolicy(collection)
	if policy.ResearchRequired {
		tasks, e := s.Store.ListTasks(S(collection, "id"))
		if e != nil {
			return e
		}
		for _, task := range tasks {
			if S(task, "profile") == "research" && S(task, "status") == TaskComplete && !containsString(deps, S(task, "id")) {
				deps = append(deps, S(task, "id"))
			}
		}
	}
	title := "Review " + S(impl, "title")
	objective := fmt.Sprintf("Independently review implementation task %s against its objective and acceptance intent. Inspect the integrated code, run appropriate checks, and return verdict pass/fail. If repair is required, request a blocking implement task rather than changing code yourself.", S(impl, "id"))
	reason := "Praector policy requires independent review of every implementation task."
	originalVerificationSources := []string{}
	if failedParentReview != nil {
		// Both the scheduler-created verifies-edge shape and the coordinator-created
		// depends_on-prerequisite shape are resolved through the single shared
		// repairOriginalImplementations rule so trigger-time wiring and the
		// retroactive reconcile backfill sweep can never fork discovery semantics.
		sources, e := s.repairOriginalImplementations(S(impl, "collection_id"), failedParentReview, deps)
		if e != nil {
			return e
		}
		originalVerificationSources = sources
		for _, source := range sources {
			if !containsString(deps, source) {
				deps = append(deps, source)
			}
		}
		// The failed review is a durable verification source of the fresh
		// review, not just a one-line summary in an objective: completed
		// dependencies project findings/evidence through the envelope. The
		// repair already depends_on the failed review, so this direct edge
		// is transitively redundant and cannot create a cycle.
		if !containsString(deps, S(failedParentReview, "id")) {
			deps = append(deps, S(failedParentReview, "id"))
		}
		title = "Fresh review after repair " + S(impl, "title")
		objective = fmt.Sprintf("Perform a fresh independent post-repair review. Repair implementation %s was created because review %s returned verdict=fail. Its findings and evidence are part of your completed dependencies: independently re-run the relevant checks against the repaired integrated candidate and re-check or explicitly refute each carried finding, stating which; the prior verdict itself is not authoritative and must not be adopted as your conclusion. Re-evaluate the repaired candidate against the original acceptance intent and the repair objective. Return verdict pass/fail.", S(impl, "id"), S(failedParentReview, "id"))
		reason = "A semantic review failure was repaired; policy requires a fresh independent review task/context that carries the failed review's findings."
	}
	if reconciliationRequired {
		baseTitle := title
		title = "Reconcile and review " + S(impl, "title")
		objective = fmt.Sprintf("Input lineage changed while implementation %s was running. Reconcile the completed/integrated work against the CURRENT accepted material plan, fresh research evidence, and prerequisite state before returning verdict pass/fail. Do not assume the implementation's starting evidence is still valid. Starting material fingerprint=%s; current=%s; starting dependency digest=%s; current=%s. Re-run the relevant verification against the current integrated candidate. If compatibility requires code changes, request a blocking repair implementation rather than changing code yourself. This reconciliation also satisfies the normal independent review obligation. Prior review framing: %s", S(impl, "id"), S(lineage, "start_material_plan_fingerprint"), S(lineage, "current_material_plan_fingerprint"), S(lineage, "start_dependency_lineage_digest"), S(lineage, "current_dependency_lineage_digest"), baseTitle)
		reason = "The implementation ran against prerequisite/planning evidence that changed before integration; durable reconciliation is required before acceptance."
	}
	review, _, err := s.Store.CreateTask(CreateTaskOptions{
		ProjectID: S(impl, "project_id"), CollectionID: S(impl, "collection_id"), Profile: "review", Title: title,
		Objective: objective,
		Reason:    reason, ParentTaskID: S(impl, "id"), DependsOn: deps, WorkspaceMode: "collection", Depth: I(impl, "depth") + 1, AllowDedupe: true,
	})
	if err != nil {
		return err
	}
	if err := s.Store.AddEdge(S(impl, "id"), S(review, "id"), S(collection, "id"), "verifies"); err != nil {
		return err
	}
	for _, source := range originalVerificationSources {
		if err := s.Store.AddEdge(source, S(review, "id"), S(collection, "id"), "verifies"); err != nil {
			return err
		}
	}
	if failedParentReview != nil {
		_ = s.Store.Event(S(impl, "project_id"), S(impl, "collection_id"), S(review, "id"), "", "POST_REPAIR_REVIEW_CREATED", Row{"failed_review_task_id": S(failedParentReview, "id"), "repair_task_id": S(impl, "id"), "original_implementation_task_ids": originalVerificationSources})
	}
	if reconciliationRequired {
		payload := Row{}
		for k, v := range lineage {
			payload[k] = v
		}
		payload["implementation_task_id"] = S(impl, "id")
		payload["reconciliation_review_task_id"] = S(review, "id")
		_ = s.Store.Event(S(impl, "project_id"), S(impl, "collection_id"), S(impl, "id"), "", "RECONCILIATION_REQUIRED", payload)
	}
	if S(impl, "workspace_mode") == "inherit" && S(impl, "parent_task_id") != "" {
		parent, err := s.Store.GetTask(S(impl, "parent_task_id"))
		if err == nil && S(parent, "status") == TaskWaiting {
			if err := s.Store.AddEdge(S(review, "id"), S(parent, "id"), S(collection, "id"), "depends_on"); err != nil {
				return err
			}
		}
	}
	return nil
}

// repairFindingsDigest renders a failed review's concrete blockers/findings from
// its durable result so an auto-created repair objective carries the real,
// actionable items instead of bare "address the review findings" text. The
// rendering is deterministic (ordered findings then blockers then risks then
// unresolved, deduped, verbatim) and bounded to the top 10 items and an explicit
// byte cap; a truncation marker names the omitted count. Envelope-injected
// decisions remain additive — this is not the sole evidence carrier.
func repairFindingsDigest(result Row) string {
	const itemCap = 10
	const byteCap = 4000
	keys := []string{"blockers", "findings", "risks", "unresolved"}
	seen := map[string]bool{}
	items := []string{}
	for _, k := range keys {
		for _, v := range Slice(result, k) {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			items = append(items, s)
		}
	}
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	omitted := 0
	used := 0
	for i, it := range items {
		if i >= itemCap {
			omitted = len(items) - itemCap
			break
		}
		line := "\n- " + it
		if used+len(line) > byteCap {
			omitted = len(items) - i
			break
		}
		used += len(line)
		b.WriteString(line)
	}
	out := "\nReview findings/blockers (verbatim, bounded):" + b.String()
	if omitted > 0 {
		out += fmt.Sprintf("\n(+%d further findings/blockers omitted by the repair-seeding cap; see the failed review's durable result)", omitted)
	}
	return out
}

func (s *Scheduler) handleFailedReview(project, task Row) error {
	current, err := s.Store.GetTask(S(task, "id"))
	if err != nil {
		return err
	}
	result := M(current, "result")
	if S(current, "profile") != "review" || S(current, "status") != TaskVerifying || strings.ToLower(S(result, "verdict")) != "fail" {
		return nil
	}
	summary := S(result, "summary")
	if summary == "" {
		summary = "Review found defects requiring repair."
	}
	objective := fmt.Sprintf("Address the review findings from %s. Review summary: %s%s", S(current, "id"), summary, repairFindingsDigest(result))
	repair, _, err := s.Store.RequestTask(S(current, "id"), RequestTaskOptions{Profile: "implement", Title: "Repair findings from " + S(current, "id"), Objective: objective, Reason: "Independent review returned verdict=fail. The failed review will complete as historical evidence; this repair must receive a fresh independent review task after integration.", Blocking: false, DependsOn: []string{S(current, "id")}, WorkspaceMode: "collection", Limits: s.limits(project)})
	if err != nil {
		return err
	}
	_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), S(current, "id"), "", "REVIEW_REPAIR_CREATED", Row{"repair_task_id": S(repair, "id")})
	return nil
}

func (s *Scheduler) handleFailedPlanReview(project, task Row) error {
	current, err := s.Store.GetTask(S(task, "id"))
	if err != nil {
		return err
	}
	result := M(current, "result")
	if S(current, "profile") != "plan_review" || S(current, "status") != TaskVerifying || strings.ToLower(S(result, "verdict")) != "fail" {
		return nil
	}
	summary := S(result, "summary")
	if summary == "" {
		summary = "Plan review found blocking gaps."
	}
	coord, _, err := s.Store.RequestCoordinatorAttention(S(current, "id"), fmt.Sprintf("Plan review %s rejected the current graph. Repair the plan before execution continues. Summary: %s", S(current, "id"), summary), true, s.limits(project))
	if err != nil {
		return err
	}
	_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), S(current, "id"), "", "PLAN_REVIEW_REPAIR_REQUESTED", Row{"coordinator_task_id": S(coord, "id")})
	return nil
}

func (s *Scheduler) finalizeBlockingCoordinatorAfterPlanReview(planReview Row) (bool, error) {
	ids := []string{}
	if p := firstNonEmpty(S(planReview, "requested_by_task_id"), S(planReview, "parent_task_id")); p != "" {
		ids = append(ids, p)
	}
	deps, err := s.Store.Dependents(S(planReview, "id"))
	if err != nil {
		return false, err
	}
	for _, d := range deps {
		if S(d, "profile") == "coordinator" {
			ids = append(ids, S(d, "id"))
		}
	}
	seen := map[string]bool{}
	finalized := false
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		coord, err := s.Store.GetTask(id)
		if err != nil {
			continue
		}
		if S(coord, "profile") != "coordinator" || S(coord, "status") != TaskWaiting {
			continue
		}
		hard, err := s.Store.Dependencies(id)
		if err != nil {
			return finalized, err
		}
		hasReview := false
		unmet := false
		for _, d := range hard {
			if S(d, "id") == S(planReview, "id") {
				hasReview = true
			}
			if S(d, "status") != TaskComplete {
				unmet = true
			}
		}
		if !hasReview || unmet {
			continue
		}
		if len(M(coord, "result")) == 0 {
			_, _ = s.Store.SubmitResult(id, Row{"status": "complete", "summary": fmt.Sprintf("Planning graph accepted by plan review %s.", S(planReview, "id")), "findings": []any{}, "evidence": []any{fmt.Sprintf("plan_review %s verdict=pass", S(planReview, "id"))}, "artifacts": []any{}, "risks": []any{}, "unresolved": []any{}, "memory_candidates": []any{}, "decisions": []any{}})
		}
		if err := s.Store.SetTaskStatus(id, TaskComplete, fmt.Sprintf("task %s: finalized after passing plan review %s", id, S(planReview, "id"))); err != nil {
			return finalized, err
		}
		_ = s.Store.Event(S(coord, "project_id"), S(coord, "collection_id"), id, "", "COORDINATOR_FINALIZED_AFTER_PLAN_REVIEW", Row{"plan_review_task_id": S(planReview, "id")})
		finalized = true
	}
	return finalized, nil
}

func tailText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func (s *Scheduler) ExecuteTask(taskID string) {
	initial, err := s.Store.GetTask(taskID)
	if err != nil {
		return
	}
	project, err := s.Store.GetProject(S(initial, "project_id"))
	if err != nil {
		return
	}
	projectCfg := ProjectConfigFromRow(project)
	task, attempt, err := s.Store.ClaimTask(taskID, projectCfg.Limits.MaxAttemptsPerTask)
	if err != nil || task == nil || attempt == nil {
		return
	}
	collection, err := s.Store.GetCollection(S(task, "collection_id"))
	if err != nil {
		return
	}
	logPath := filepath.Join(s.Cfg.LogsDir(), S(collection, "id"), S(attempt, "id")+".log")
	_ = s.Store.SetAttemptLogPath(S(attempt, "id"), logPath)
	var session Row
	protocolFailure := ""
	workdir := ""
	var readOnlyBaseline WorkspaceSnapshot
	haveReadOnlyBaseline := false
	phantomRejected := false
	var harnessResult HarnessResult
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Fprintf(os.Stderr, "praector: executor panic for %s: %v\n", taskID, rec)
		}
	}()

	handleErr := func(execErr error) {
		if session != nil {
			_ = s.Store.FinishSession(S(session, "id"), "", "FAILED")
		}
		current, e := s.Store.GetTask(taskID)
		if e == nil && S(current, "status") == TaskRunning {
			if I(attempt, "attempt_no") < projectCfg.Limits.MaxAttemptsPerTask {
				_ = s.Store.SetTaskStatus(taskID, TaskReady, "task "+taskID+": retry after executor error")
			} else {
				_, _ = s.Store.SubmitResult(taskID, Row{"status": "failed", "summary": "Executor error: " + execErr.Error()})
			}
		}
		_ = s.Store.FinishAttempt(S(attempt, "id"), AttemptFailed, nil, Row{"error": execErr.Error()}, "", logPath)
		_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), taskID, S(attempt, "id"), "EXECUTOR_ERROR", Row{"error": execErr.Error()})
	}

	if err = s.recordTaskInputLineage(task, attempt); err != nil {
		handleErr(fmt.Errorf("record task input lineage: %w", err))
		return
	}

	workdir, err = s.Workspace.PrepareTask(project, collection, task)
	if err != nil {
		handleErr(err)
		return
	}
	task, err = s.Store.GetTask(taskID)
	if err != nil {
		handleErr(err)
		return
	}
	if verificationRole(S(task, "profile")) {
		p, e := taskVerificationPlan(task)
		if e != nil {
			handleErr(e)
			return
		}
		if p.Level == "basic" {
			if e = s.finishVerification(project, task, attempt, true); e != nil {
				handleErr(e)
				return
			}
			finished, _ := s.Store.GetTask(taskID)
			_ = s.Store.FinishAttempt(S(attempt, "id"), AttemptSucceeded, nil, M(finished, "result"), "", logPath)
			return
		}
	}
	if ReadOnlyProfiles[S(task, "profile")] {
		readOnlyBaseline, err = s.Workspace.WorkspaceSnapshot(workdir)
		if err != nil {
			handleErr(fmt.Errorf("capture read-only workspace identity: %w", err))
			return
		}
		haveReadOnlyBaseline = true
	}
	session, err = s.Store.CreateSession(S(attempt, "id"), projectCfg.Harness, workdir)
	if err != nil {
		handleErr(err)
		return
	}
	prompt, err := BuildTaskEnvelope(s.Store, project, collection, task, attempt)
	if err != nil {
		handleErr(err)
		return
	}
	harness, err := CreateHarness(projectCfg.Harness, projectCfg.OpenCodeCommand)
	if err != nil {
		handleErr(err)
		return
	}
	env := map[string]string{
		"PRAECTOR_HOME": s.Cfg.Home, "PRAECTOR_PROJECT_ID": S(task, "project_id"), "PRAECTOR_COLLECTION_ID": S(task, "collection_id"), "PRAECTOR_TASK_ID": taskID, "PRAECTOR_ATTEMPT_ID": S(attempt, "id"), "PRAECTOR_SESSION_ID": S(session, "id"), "PRAECTOR_PROFILE": S(task, "profile"), "PRAECTOR_WORKTREE": workdir,
	}
	// Propagate the single dolt-resolver override knob to the worker environment so
	// a daemon and a worker resolve the dolt binary identically. PRAECTOR_HOME is
	// already injected (so the $PRAECTOR_HOME/bin bundled candidate is worker-
	// reachable); PRAECTOR_DOLT must be carried explicitly or an override set on
	// the daemon would be invisible to a worker's control-plane praector calls.
	// When unset (the default) nothing is added and resolution is byte-identical.
	if ov := strings.TrimSpace(os.Getenv("PRAECTOR_DOLT")); ov != "" {
		env["PRAECTOR_DOLT"] = ov
	}
	// The browser grant is derived ONCE here from the single named BrowserGranted
	// predicate and threaded explicitly to the harness (header + inline config). It is
	// never read back out of the merged worker process environment, so a stray
	// PRAECTOR_CDP_URL inherited from the parent/daemon can never forge an "on" grant
	// or an audit record disagreeing with the injected env. For non-granted profiles
	// both PRAECTOR_CDP_URL and PRAECTOR_ARTIFACT_DIR are deliberately omitted, so a
	// capability-off (or non-granted-profile) attempt is byte-identical to today.
	browserGranted := projectCfg.BrowserGranted(S(task, "profile"))
	browserCDPURL := projectCfg.BrowserCDPURL()
	if browserGranted {
		env["PRAECTOR_CDP_URL"] = browserCDPURL
		artifactDir := s.Cfg.ArtifactsDir(taskID, I(attempt, "attempt_no"))
		// Created strictly outside any worktree so screenshots/probe dumps written by
		// the granted attempt can never trip the worktree-scoped read-only mutation check.
		_ = os.MkdirAll(artifactDir, 0755)
		env["PRAECTOR_ARTIFACT_DIR"] = artifactDir
	}
	_ = s.Store.Event(S(task, "project_id"), S(task, "collection_id"), taskID, S(attempt, "id"), "SESSION_STARTED", Row{"workdir": workdir})
	harnessResult, err = harness.RunTask(prompt, workdir, S(task, "profile"), projectCfg.ModelFor(S(task, "profile")), env, browserGranted, browserCDPURL, logPath, time.Duration(projectCfg.Limits.TaskTimeoutSeconds)*time.Second, func(pid int) { _ = s.Store.SetSessionPID(S(session, "id"), pid) })
	if err != nil {
		handleErr(err)
		return
	}
	sessionStatus := "FAILED"
	if harnessResult.TimedOut {
		sessionStatus = "TIMED_OUT"
	} else if harnessResult.ExitCode == 0 {
		sessionStatus = "COMPLETE"
	}
	if verificationRole(S(task, "profile")) {
		// Keep the session recoverable through scheduler-owned test execution.
		// The harness PID has already exited and must not be signalled on recovery.
		_ = s.Store.SetSessionPID(S(session, "id"), 0)
		defer func() { _ = s.Store.FinishSession(S(session, "id"), harnessResult.ExternalSessionID, sessionStatus) }()
	} else {
		_ = s.Store.FinishSession(S(session, "id"), harnessResult.ExternalSessionID, sessionStatus)
	}
	current, err := s.Store.GetTask(taskID)
	if err != nil {
		handleErr(err)
		return
	}
	if ReadOnlyProfiles[S(task, "profile")] && haveReadOnlyBaseline {
		if e := s.Workspace.ValidateReadOnlyWorkspace(workdir, readOnlyBaseline); e != nil {
			detail := e.Error()
			if restoreErr := s.Workspace.RestoreReadOnlyWorkspace(workdir, readOnlyBaseline); restoreErr != nil {
				detail += "; restore failed: " + restoreErr.Error()
			}
			protocolFailure = s.handleReadOnlyCapabilityViolation(projectCfg, task, attempt, detail)
			current, _ = s.Store.GetTask(taskID)
		}
	}
	if S(current, "status") == TaskRunning {
		if harnessResult.ExitCode == 0 {
			if S(task, "profile") == "review" || S(task, "profile") == "plan_review" || verificationRole(S(task, "profile")) {
				protocolFailure = s.handleMissingReviewVerdict(projectCfg, task, attempt)
			} else {
				// Phantom-write floor. This branch only runs while the task is still
				// RUNNING, i.e. no structured result was submitted; a structured
				// zero-commit completion is therefore exempt by construction. For the
				// implement profile, an attempt that produced no new commit versus its
				// durable base is an execution/protocol failure, not a completion. The
				// zero-commit test is a commit-reachability probe on the live worktree
				// (base_commit..HEAD), never a diff and never the mutable current_head
				// that Checkpoint overwrites. The candidate worktree is reset first so a
				// phantom attempt's leftover edits/untracked files cannot leak into the
				// next attempt or be auto-committed by the checkpoint tail below.
				phantom := false
				if S(task, "profile") == "implement" {
					if hasNew, probeErr := s.Workspace.NewCommitsFrom(workdir, S(current, "base_commit")); probeErr == nil && !hasNew {
						phantom = true
					}
				}
				if phantom {
					if resetErr := s.Workspace.ResetImplementTaskToBase(current); resetErr != nil {
						_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), taskID, S(attempt, "id"), "IMPLEMENT_WORKSPACE_RESET_FAILED", Row{"error": resetErr.Error()})
					}
					protocolFailure = s.handlePhantomImplementation(projectCfg, task, attempt, harnessResult.FinalText)
					phantomRejected = true
				} else {
					summary := harnessResult.FinalText
					if summary == "" {
						summary = "OpenCode task completed without an explicit structured result."
					}
					_, _ = s.submitFallbackTextCompletion(current, attempt, summary)
				}
			}
		} else {
			if I(attempt, "attempt_no") < projectCfg.Limits.MaxAttemptsPerTask {
				_ = s.Store.SetTaskStatus(taskID, TaskReady, "task "+taskID+": retry after harness failure")
			} else {
				risk := "Harness failure"
				if harnessResult.Stderr != "" {
					risk = tailText(harnessResult.Stderr, 4000)
				}
				_, _ = s.Store.SubmitResult(taskID, Row{"status": "failed", "summary": fmt.Sprintf("OpenCode exited with code %d.", harnessResult.ExitCode), "risks": []any{risk}})
			}
		}
	}
	current, _ = s.Store.GetTask(taskID)
	if deferred, _ := s.deferCompletion(taskID, S(attempt, "id")); deferred {
		current, _ = s.Store.GetTask(taskID)
	}
	profile := S(task, "profile")
	// Per-attempt single-attention latch (fix 5): an integration-failed implement and
	// the generic task-failed site reference the SAME root failure, so they must yield
	// exactly ONE Coordinator attention. The latch starts unset for this attempt, so an
	// unrelated later failure still raises its own attention.
	attentionRaised := false
	if profile == "implement" && !phantomRejected {
		head, e := s.Workspace.Checkpoint(current, I(attempt, "attempt_no"), "attempt-checkpoint")
		if e != nil {
			protocolFailure = "Implementation workspace checkpoint failed: " + e.Error()
			_, _ = s.Store.SubmitResult(taskID, Row{"status": "failed", "summary": protocolFailure, "risks": []any{"Git workspace identity or checkpoint validation failed; no integration was attempted"}})
			_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), taskID, S(attempt, "id"), "IMPLEMENTATION_WORKSPACE_VIOLATION", Row{"error": e.Error()})
		} else {
			if head != "" {
				_ = s.Store.SetTaskWorkspace(taskID, nil, nil, nil, strptr(head))
			}
			current, _ = s.Store.GetTask(taskID)
			if S(current, "status") == TaskVerifying {
				integrated, e := s.integrateWithConflictRetry(project, collection, current, S(attempt, "id"))
				if e == nil {
					_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), taskID, S(attempt, "id"), "TASK_INTEGRATED", Row{"head": integrated, "checkpoint": S(current, "current_head")})
					e = s.ensureReview(project, collection, current)
				}
				if e == nil {
					_ = s.Store.SetTaskStatus(taskID, TaskComplete, "task "+taskID+": integration complete")
				} else {
					_, _ = s.Store.SubmitResult(taskID, Row{"status": "failed", "summary": "Implementation completed but integration failed: " + e.Error(), "risks": []any{"Git integration or workspace identity validation failed"}})
					s.raiseTaskFailureAttention(&attentionRaised, project, taskID, "Integration failed for "+taskID+": "+e.Error())
				}
			}
		}
	} else if verificationRole(profile) && S(current, "status") == TaskVerifying {
		if e := s.finishVerification(project, current, attempt, harnessResult.ExitCode == 0 && !harnessResult.TimedOut && protocolFailure == ""); e != nil {
			protocolFailure = e.Error()
		}
	} else if profile == "review" {
		_ = s.handleFailedReview(project, current)
		current, _ = s.Store.GetTask(taskID)
		if S(current, "status") == TaskVerifying {
			_ = s.Store.SetTaskStatus(taskID, TaskComplete, "task "+taskID+": review complete")
		}
	} else if profile == "plan_review" {
		_ = s.handleFailedPlanReview(project, current)
		current, _ = s.Store.GetTask(taskID)
		if S(current, "status") == TaskVerifying {
			_ = s.Store.SetTaskStatus(taskID, TaskComplete, "task "+taskID+": plan review complete")
			fresh, _ := s.Store.GetTask(taskID)
			_, _ = s.finalizeBlockingCoordinatorAfterPlanReview(fresh)
		}
	} else if S(current, "status") == TaskVerifying {
		_ = s.Store.SetTaskStatus(taskID, TaskComplete, "task "+taskID+": complete")
	}
	s.processResultMetadata(task)
	finalTask, _ := s.Store.GetTask(taskID)
	if S(finalTask, "status") == TaskFailed && S(finalTask, "profile") != "coordinator" {
		// Fix 5: the integration-failed site above already raised the single attention
		// for this root failure; the generic site is skipped so one failure yields one
		// attention. An unrelated FAILED (no integration attention raised) still gets one.
		s.raiseTaskFailureAttention(&attentionRaised, project, taskID, fmt.Sprintf("Task %s (%s) failed and may require replacement or graph repair.", taskID, S(finalTask, "title")))
	}
	attemptStatus := AttemptSucceeded
	if harnessResult.TimedOut {
		attemptStatus = AttemptTimedOut
	} else if harnessResult.ExitCode != 0 || protocolFailure != "" || S(finalTask, "status") == TaskFailed {
		attemptStatus = AttemptFailed
	}
	attemptResult := M(finalTask, "result")
	if len(attemptResult) == 0 && protocolFailure != "" {
		attemptResult = Row{"error": protocolFailure}
	}
	ec := harnessResult.ExitCode
	_ = s.Store.FinishAttempt(S(attempt, "id"), attemptStatus, &ec, attemptResult, harnessResult.ExternalSessionID, logPath)
	_ = s.Store.Event(S(finalTask, "project_id"), S(finalTask, "collection_id"), taskID, S(attempt, "id"), "ATTEMPT_FINISHED", Row{"task_status": S(finalTask, "status"), "attempt_status": attemptStatus})
}

// isIntegrationConflict reports whether an IntegrateTask error is a git merge
// CONFLICT (the incident's README-only auto-merge failure against an integrated
// sibling) as opposed to a workspace-identity, dirty-target, or verification
// failure. Only the exact "Integration conflict for" marker emitted by
// GitWorkspace.IntegrateTask on a merge that was already aborted is treated as a
// retryable conflict, so an identity/verification failure is never retried as if
// it were a content conflict.
func isIntegrationConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "Integration conflict for ")
}

// integrateWithConflictRetry integrates a task checkpoint, and on a git merge
// CONFLICT makes EXACTLY ONE automatic re-integration against a freshly re-read
// collection integration HEAD (fix 4). The decision to re-attempt is gated by a
// working-tree-free `git merge-tree --write-tree` probe whose process EXIT CODE is
// the sole conflict predicate:
//
//   - probe clean (exit 0): emit one audited INTEGRATION_RETRY event and re-invoke
//     the existing --no-ff integrate semantics (IntegrateTask re-reads the current
//     integration HEAD itself); a clean merge then succeeds;
//   - probe conflict (exit 1) or probe error: keep FAILED with the ORIGINAL
//     conflict detail and DO NOT retry the merge (a probe failure is never read as
//     clean or as a resolvable conflict).
//
// No rebase, cherry-pick, side-picking, or branch mutation is ever performed; the
// re-integration is the same immutable-checkpoint --no-ff merge with merge --abort
// on conflict, so fast-forward-safe acceptance stays byte-identical.
func (s *Scheduler) integrateWithConflictRetry(project, collection Row, current Row, attemptID string) (string, error) {
	integrated, err := s.Workspace.IntegrateTask(project, collection, current)
	if err == nil || !isIntegrationConflict(err) {
		return integrated, err
	}
	verdict, perr := s.Workspace.ProbeReintegration(project, collection, current)
	if perr != nil || verdict != ReintegrateClean {
		return integrated, err // persistent conflict or probe unavailable: keep FAILED with conflict detail
	}
	_ = s.Store.Event(S(current, "project_id"), S(current, "collection_id"), S(current, "id"), attemptID, "INTEGRATION_RETRY", Row{"checkpoint": S(current, "current_head"), "reason": "clean re-integration against current integration HEAD"})
	retry, rerr := s.Workspace.IntegrateTask(project, collection, current)
	if rerr != nil {
		return integrated, rerr
	}
	return retry, nil
}

// raiseTaskFailureAttention requests one NON-blocking Coordinator attention for a
// failed task (fix 5). The per-attempt `raised` latch collapses the integration-
// failed site and the generic task-failed site — the SAME root failure — into a
// single attention, while a distinct later failure in the attempt still raises its
// own. It preserves RequestCoordinatorAttention's blocking=false / AllowDedupe:false
// semantics exactly (only the call-site count is deduplicated); the blocking
// plan-review-rejection attention and the stuck-floor attention sweeps are separate
// call sites and untouched.
func (s *Scheduler) raiseTaskFailureAttention(raised *bool, project Row, taskID, reason string) {
	if raised != nil {
		if *raised {
			return
		}
		*raised = true
	}
	_, _, _ = s.Store.RequestCoordinatorAttention(taskID, reason, false, s.limits(project))
}

func (s *Scheduler) maxWorkersFor(collectionID string) int {
	if s.MaxWorkersOverride > 0 {
		return s.MaxWorkersOverride
	}
	if collectionID != "" {
		c, e := s.Store.GetCollection(collectionID)
		if e == nil {
			p, e := s.Store.GetProject(S(c, "project_id"))
			if e == nil {
				return ProjectConfigFromRow(p).Limits.MaxParallelTasks
			}
		}
	}
	projects, e := s.Store.ListProjects()
	if e != nil || len(projects) == 0 {
		return 4
	}
	max := 1
	for _, p := range projects {
		if n := ProjectConfigFromRow(p).Limits.MaxParallelTasks; n > max {
			max = n
		}
	}
	return max
}

// backfillRepairLineageCarryEdges is the retroactive, per-tick enforcement of the
// repair-lineage carry invariant that ensureReview only wires at trigger time. A
// failed-review -> repair -> fresh-passing-review cycle that settled under an older
// binary, or where the daemon died between integration and wiring, leaves the carrying
// pass review with no verifies edge onto the ORIGINAL implementation. Because
// Store.ImplementationsMissingPassingReview counts coverage ONLY via verifies edges or
// a review parent, no coordinator- or worker-reachable graph movement can ever flip such
// a collection: it stays permanently BLOCKED while every signal reads reviewed-and-good
// (this fired live for infinitum COL-4274d1d8d9).
//
// For every COMPLETE review whose result verdict=fail, the original implementation set is
// resolved through the SINGLE shared repairOriginalImplementations rule (never a parallel
// discovery query). Every later COMPLETE verdict=pass review that directly depends_on that
// failed review — exactly the shape ensureReview would have wired at the time (its deps
// always carry the failed review) — receives the missing implement->review verifies edges
// via Store.AddEdge('verifies'), bypassing the dependency cycle guard by relation just as
// the trigger-time edges do. Multi-generation repair chains reach a fixed point with a
// for-changed loop, mirroring Store.RepairSupersededReviewLineage. The membership is
// deliberately NOT widened to any passing review whose depends_on prerequisites happen to
// include implements, so plain depends_on never counts as coverage (the coverage rule
// stays zero-diff).
//
// The carrying-review discovery is extended beyond the direct depends_on shape to heal the
// lemmings incident graph (COL-9d6d965db0), where the passing review exists only on the
// final re-integrated repair and NO passing review directly depends_on the failed review:
// a passing review that verifies a repair which (directly, or via a bounded transitive
// superseded_by walk from a superseded dependent) belongs to the failed review's repair
// lineage is also treated as a carrier. This is a genuine lineage membership test, not a
// widening: the carrier's implementation is reachable from the failed review's own repair
// dependents, so a passing review of an unrelated implementation (the negative guard test)
// still gains no carry. The originals wired to these carriers are exactly what the shared
// resolver resolves, so the coverage rule is unchanged and healthy graphs stay zero-diff.
//
// It is a strict Go-side no-op when the edge already exists: the existing (from,to,
// relation) keys are loaded from ListEdges first because AddEdge('verifies') commits even
// on a zero-row INSERT IGNORE, so an unconditional per-tick write would churn Dolt on
// healthy collections. It emits exactly one REPAIR_LINEAGE_BACKFILLED audit event per
// carrying review only when an edge is genuinely added (detect-then-emit), so repeated
// ticks and a simulated daemon restart are byte-idempotent. The status flip to COMPLETE is
// left entirely to the existing UpdateCollectionTerminalState call already at the tail of
// reconcileCollection (all-terminal + ImplementationsMissingPassingReview==empty); no
// extra terminal wiring is added. Errors are tolerated by the caller so a sweep never
// fails reconciliation.
func (s *Scheduler) backfillRepairLineageCarryEdges(cid string) (int, error) {
	if s.Store == nil {
		return 0, nil
	}
	tasks, err := s.Store.ListTasks(cid)
	if err != nil {
		return 0, err
	}
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	edges, err := s.Store.ListEdges(cid)
	if err != nil {
		return 0, err
	}
	keys := map[string]bool{}
	depFromFailed := map[string][]string{}
	verifiesFrom := map[string][]string{}
	for _, e := range edges {
		keys[S(e, "from_task_id")+"\x00"+S(e, "to_task_id")+"\x00"+S(e, "relation")] = true
		if S(e, "relation") == "depends_on" {
			depFromFailed[S(e, "from_task_id")] = append(depFromFailed[S(e, "from_task_id")], S(e, "to_task_id"))
		}
		if S(e, "relation") == "verifies" {
			verifiesFrom[S(e, "from_task_id")] = append(verifiesFrom[S(e, "from_task_id")], S(e, "to_task_id"))
		}
	}
	failedReviews := []Row{}
	for _, t := range tasks {
		if S(t, "profile") == "review" && S(t, "status") == TaskComplete && strings.ToLower(strings.TrimSpace(S(M(t, "result"), "verdict"))) == "fail" {
			failedReviews = append(failedReviews, t)
		}
	}
	// isPassingReview is the carrier predicate: a COMPLETE review whose durable verdict
	// is pass. Coverage only counts such reviews, so a carrier must be exactly one.
	isPassingReview := func(r Row) bool {
		return r != nil && S(r, "profile") == "review" && S(r, "status") == TaskComplete && strings.ToLower(strings.TrimSpace(S(M(r, "result"), "verdict"))) == "pass"
	}
	// carryingReviews resolves the set of passing reviews that may carry this failed
	// review's originals: (a) the direct shape — passing reviews that directly
	// depends_on the failed review, exactly what ensureReview wires at trigger time —
	// plus (b) the incident shape — passing reviews that verify a repair which is in
	// the failed review's repair lineage (a depends_on dependent, supersede-normalized
	// through a bounded transitive superseded_by walk). Membership is a genuine lineage
	// reachability test, never a widening to unrelated passing reviews.
	carryingReviews := func(fr Row) []Row {
		out := []Row{}
		seen := map[string]bool{}
		add := func(r Row) {
			if r == nil {
				return
			}
			rid := S(r, "id")
			if rid == "" || seen[rid] {
				return
			}
			seen[rid] = true
			out = append(out, r)
		}
		for _, toID := range depFromFailed[S(fr, "id")] {
			dep := by[toID]
			if dep == nil {
				continue
			}
			// (a) direct: the dependent itself is a passing review.
			if isPassingReview(dep) {
				add(dep)
			}
			if S(dep, "profile") != "implement" {
				continue
			}
			// (b) lineage: the dependent is a repair implementation (COMPLETE, or a
			// SUPERSEDED repair whose surviving implementation is reached by the
			// bounded supersede walk) — every passing review verifying it is a carrier.
			lineageImplements := []string{}
			if S(dep, "status") == TaskComplete {
				lineageImplements = append(lineageImplements, toID)
			} else if S(dep, "status") == TaskSuperseded {
				lineageImplements = append(lineageImplements, s.supersededCurrentImplements(edges, toID)...)
			}
			for _, implID := range lineageImplements {
				for _, rid := range verifiesFrom[implID] {
					if cr := by[rid]; isPassingReview(cr) {
						add(cr)
					}
				}
			}
		}
		return out
	}
	added := 0
	changed := true
	for changed {
		changed = false
		for _, fr := range failedReviews {
			originals, err := s.repairOriginalImplementations(cid, fr, nil)
			if err != nil {
				return added, err
			}
			if len(originals) == 0 {
				continue
			}
			for _, carrier := range carryingReviews(fr) {
				var carried []string
				for _, impl := range originals {
					k := impl + "\x00" + S(carrier, "id") + "\x00verifies"
					if keys[k] {
						continue
					}
					if err := s.Store.AddEdge(impl, S(carrier, "id"), cid, "verifies"); err != nil {
						return added, err
					}
					keys[k] = true
					added++
					changed = true
					carried = append(carried, impl)
				}
				if len(carried) > 0 {
					c, _ := s.Store.GetCollection(cid)
					// REPAIR_LINEAGE_BACKFILLED is deliberately kept OUT of
					// stuckFloorNonMovementEvents: a backfill is a real graph
					// mutation, so counting it as movement (which suppresses the
					// stuck-floor / acceptance-readiness twins on the next tick) is
					// the intended, stated choice rather than a silent side effect.
					_ = s.Store.Event(S(c, "project_id"), cid, S(carrier, "id"), "", "REPAIR_LINEAGE_BACKFILLED", Row{"carrying_review_task_id": S(carrier, "id"), "failed_review_task_id": S(fr, "id"), "backfilled_implementation_task_ids": carried})
				}
			}
		}
	}
	return added, nil
}

// plannedReviewCarrySweepEvent is the durable audit event naming a passing
// coordinator-planned review whose only link to an implementation was a depends_on
// prerequisite: the sweep attaches the missing implementation->review verifies carry
// edge and emits exactly one event per carrying review. Like REPAIR_LINEAGE_BACKFILLED
// it is a real graph mutation and is deliberately kept OUT of
// stuckFloorNonMovementEvents so the heal itself counts as movement.
const plannedReviewCarrySweepEvent = "PLANNED_REVIEW_CARRIED"

// backfillPlannedReviewCarryEdges is the daemon-side heal for the planned-review
// coverage deadlock: a fully-terminal, fully-passing Collection that reconciles
// permanently BLOCKED with a named COVERAGE_GAP because a coordinator-planned review
// verified its implementation but carried ONLY a plain depends_on prerequisite (never a
// verifies edge and never the review-parent shape), a shape that ensureReview's
// FindRelatedReview guard silently skipped. It is the recovery NET for graphs whose
// verifies edges were never attached at creation (the creation seams now attach them).
//
// Gating (DEC-A): the sweep runs ONLY for a COHERENT (planningGateCoherent) Collection
// that is currently BLOCKED with the shared collectionBlockedReason projection naming
// COVERAGE_GAP, and it heals exactly the implements that predicate already names. The
// projection requires all tasks terminal and the cores to be holding on coverage, so a
// pre-cutoff collection (TestRepairLineageBackfillIgnoresPassingReviewOutsideLineage's
// forced 2020-01-01 fixture), a policy-required collection, and any collection the cores
// are NOT blocking are byte-identical no-ops by construction, and an already-healthy
// graph performs zero writes.
//
// The detector is DISJOINT from backfillRepairLineageCarryEdges: that sweep anchors on a
// COMPLETE verdict=fail review; this one anchors on none. A passing review whose only link
// is a depends_on onto a coverage-missing COMPLETE implement is exactly the shape the
// repair-lineage sweep pins UNHEALED, and the coherence+COVERAGE_GAP gate is what keeps the
// two from double-healing or relaxing the pinned negative. The coverage rule
// (ImplementationsMissingPassingReviewFromRows) is NEVER widened: this adds verifies edges
// and events only. A plain depends_on never counts as coverage on its own; the heal is what
// converts a genuinely-passing planned review into counted coverage.
func (s *Scheduler) backfillPlannedReviewCarryEdges(cid string) (int, error) {
	if s.Store == nil {
		return 0, nil
	}
	// Phase 3.6 zero-semantics read win: this sweep used to pay GetCollection, then a
	// whole snapshot inside CollectionBlockedReason, then ListTasks and ListEdges for
	// rows the same pass had already loaded. One snapshot now serves the status/coherence
	// check, the shared COVERAGE_GAP projection, and the task/edge rows below. The
	// projection call is literally the one Store.CollectionBlockedReason delegates to, so
	// the gate predicate is identical by construction, and the snapshot's tasks/edges are
	// the same ORDER BY created_at rows ListTasks/ListEdges return for one collection. The
	// sweep performs no read after its AddEdge writes, so nothing downstream can observe a
	// staleness difference.
	snaps, err := s.Store.loadCollectionRows([]string{cid})
	if err != nil {
		return 0, err
	}
	sn := snaps[cid]
	if sn == nil || sn.collection == nil {
		return 0, fmt.Errorf("collection not found: %s", cid)
	}
	c := sn.collection
	if S(c, "status") != "BLOCKED" || !planningGateCoherent(c) {
		return 0, nil
	}
	predicate, offending := blockedReasonFromSnapshot(c, sn)
	if predicate != blockedReasonCoverageGap {
		return 0, nil
	}
	covMissing := map[string]bool{}
	for _, id := range strings.Split(offending, ",") {
		if id != "" {
			covMissing[id] = true
		}
	}
	if len(covMissing) == 0 {
		return 0, nil
	}
	tasks, edges := sn.tasks, sn.edges
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	// Strict Go-side key set (the existing ListEdges pre-check pattern) so a repeated tick
	// is a genuine byte-idempotent no-op: a zero-row INSERT IGNORE through AddEdge's verifies
	// branch still commits a Dolt transaction every tick, so healthy graphs must never reach
	// AddEdge at all.
	keys := map[string]bool{}
	// depTargets indexes each depends_on edge by its prerequisite so a coverage-missing
	// implement can enumerate the reviews that were created to review it.
	depTargets := map[string][]string{}
	for _, e := range edges {
		keys[S(e, "from_task_id")+"\x00"+S(e, "to_task_id")+"\x00"+S(e, "relation")] = true
		if S(e, "relation") == "depends_on" {
			depTargets[S(e, "from_task_id")] = append(depTargets[S(e, "from_task_id")], S(e, "to_task_id"))
		}
	}
	added := 0
	for _, impl := range tasks {
		if S(impl, "profile") != "implement" || !covMissing[S(impl, "id")] {
			continue
		}
		// carriedByReview groups healed edges so one PLANNED_REVIEW_CARRIED is emitted per
		// carrying review even when the same review depends on several coverage-missing
		// implements (it ran once against the shared integrated candidate).
		carriedByReview := map[string][]string{}
		for _, to := range depTargets[S(impl, "id")] {
			r := by[to]
			if r == nil || S(r, "profile") != "review" || S(r, "status") != TaskComplete {
				continue
			}
			if strings.ToLower(strings.TrimSpace(S(M(r, "result"), "verdict"))) != "pass" {
				continue
			}
			k := S(impl, "id") + "\x00" + S(r, "id") + "\x00verifies"
			if keys[k] {
				continue
			}
			// The verifies edge bypasses the depends_on cycle guard by relation, exactly like
			// every existing carry edge (AddEdge's non-depends_on branch is a bare INSERT IGNORE).
			if err := s.Store.AddEdge(S(impl, "id"), S(r, "id"), cid, "verifies"); err != nil {
				return added, err
			}
			keys[k] = true
			added++
			carriedByReview[S(r, "id")] = append(carriedByReview[S(r, "id")], S(impl, "id"))
		}
		for rid, carried := range carriedByReview {
			// PLANNED_REVIEW_CARRIED is deliberately kept OUT of stuckFloorNonMovementEvents:
			// the heal is a real graph mutation, so counting it as movement (which suppresses
			// the stuck-floor / acceptance-readiness twins on the next tick) is the intended,
			// stated choice rather than a silent side effect.
			_ = s.Store.Event(S(c, "project_id"), cid, rid, "", plannedReviewCarrySweepEvent, Row{"carrying_review_task_id": rid, "carried_implementation_task_ids": carried})
		}
	}
	return added, nil
}

func (s *Scheduler) reconcileCollection(collectionID string) (string, error) {
	_, cycle, err := s.Store.RepairLegacyDependencyCycles(collectionID)
	if err != nil {
		return "", err
	}
	if cycle != nil {
		return "", &DependencyCycleError{Msg: fmt.Sprintf("Existing hard-dependency cycle in %s: %s", collectionID, strings.Join(cycle, " -> "))}
	}
	if _, err = s.Store.EnsureCollectionEntrypoint(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforceResearchRequests(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforceExploreRequests(collectionID); err != nil {
		return "", err
	}
	if _, err = s.Store.RefreshWaitingTasks(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforcePlanningPolicy(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforceResearchRequests(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforceExploreRequests(collectionID); err != nil {
		return "", err
	}
	if _, err = s.Store.RefreshWaitingTasks(collectionID); err != nil {
		return "", err
	}
	if _, err = s.enforceDeliveryPolicy(collectionID); err != nil {
		return "", err
	}
	if _, err = s.Store.RefreshWaitingTasks(collectionID); err != nil {
		return "", err
	}
	// Phase 3.6 recovery-sweep cooldown: the three cold heal/escalation sweeps below
	// share ONE gate at this call site, cloning Scheduler.readySwept's per-collection
	// pattern (recoverySweepDue). They are deliberately gated HERE and never inside a
	// sweep body: the existing suites call each sweep function directly and repeatedly
	// on one scheduler, and the gate keeps those call sites byte-identical. The gate is
	// all-or-none so the documented sweep-before-twin ORDER is preserved on every tick
	// that sweeps, and on a cooled tick no sweep and no escalation twin runs at all — a
	// heal that the carry sweep would have attached cannot be paired with the
	// stuck-floor/escalation attention for the same gap in the same tick.
	//
	// Readiness, reconciliation, staging and the terminal recompute stay PER TICK: only
	// these cold recovery passes are rate-limited, and the first tick after a daemon
	// (re)start always runs them, because their whole purpose is healing a graph that
	// survived a crash (recovery is never delayed up to the interval).
	if s.recoverySweepDue(collectionID) {
		// Planned-review coverage carry backfill: heal a settled COHERENT BLOCKED Collection
		// whose only blocker is a COVERAGE_GAP over a COMPLETE implement that a coordinator-
		// planned COMPLETE review already verified by a passing verdict carried ONLY as a
		// depends_on prerequisite (no verifies edge, no review parent). It is a strict no-op on
		// every other graph and runs BEFORE the stuck-floor escalation below so a deterministically
		// healable coverage gap self-resolves instead of escalating a spurious coordinator
		// attention; observeStuckFloors stays pure detection for any remaining structural stuck
		// cause. It is disjoint from the repair-lineage sweep below (that one requires a
		// verdict=fail anchor; this one requires none). Errors tolerated; never fails reconcile.
		if _, err := s.backfillPlannedReviewCarryEdges(collectionID); err != nil {
			fmt.Printf("praector: collection %s planned-review carry sweep failed: %v\n", collectionID, err)
		}
		// Stuck-floor liveness: surface a permanently-held READY implement or a permanently
		// BLOCKED no-work Collection as one non-blocking Coordinator attention. It never
		// fails reconciliation (all durable errors are tolerated internally) so a stuck graph
		// escalates instead of looking healthy while every other liveness mechanism stays silent.
		s.observeStuckFloors(collectionID)
		// Retroactive repair-lineage carry-edge backfill: heal a settled BLOCKED
		// Collection whose failed-review -> repair -> fresh-passing-review cycle settled
		// before/without ensureReview wiring. It is a strict no-op on healthy graphs and
		// runs BEFORE the terminal recompute below so the same-tick
		// UpdateCollectionTerminalState can flip a healed collection to COMPLETE. Its
		// errors are tolerated internally so a sweep never fails reconciliation.
		if _, err := s.backfillRepairLineageCarryEdges(collectionID); err != nil {
			fmt.Printf("praector: collection %s repair-lineage backfill sweep failed: %v\n", collectionID, err)
		}
	}
	// Phase 3.6 tick-tail batching: the terminal recompute runs off ONE batched snapshot
	// (loadCollectionRows + the shared reconcileCollectionSnapshot core the batched
	// `status` path already uses) instead of UpdateCollectionTerminalState's per-query
	// read fan-out. Loading it here — after every mid-pass mutation: the staging writes,
	// all three RefreshWaitingTasks release points above, and the heal sweeps — keeps the
	// snapshot exactly as fresh as those per-query reads were toward same-tick writes, and
	// preserves the heal-to-COMPLETE-in-the-same-tick contract the carry sweeps rely on.
	// Only a commit racing this single batched read changes direction: it is observed on
	// the NEXT tick instead of partway through the pass (docs/PERFORMANCE.md Phase 3.6).
	return s.Store.reconcileCollectionBatched(collectionID, s.stageVerification)
}

func (s *Scheduler) reconcileCollectionSafely(collectionID string) string {
	state, err := s.reconcileCollection(collectionID)
	if err == nil {
		delete(s.quarantined, collectionID)
		return state
	}
	var capErr *ResearchCapabilityError
	if errors.As(err, &capErr) {
		s.quarantined[collectionID] = true
		c, _ := s.Store.GetCollection(collectionID)
		if S(c, "status") != "BLOCKED" {
			_ = s.Store.SetCollectionStatus(collectionID, "BLOCKED", true)
		}
		events, _ := s.Store.EventsForCollection(collectionID, 50)
		recorded := false
		for _, e := range events {
			if S(e, "event_type") == "RESEARCH_CAPABILITY_REQUIRED" && S(JSONMap(S(e, "payload_json")), "error") == err.Error() {
				recorded = true
				break
			}
		}
		if !recorded {
			_ = s.Store.Event(S(c, "project_id"), collectionID, "", "", "RESEARCH_CAPABILITY_REQUIRED", Row{"error": err.Error(), "required_capability": "current_external_research"})
		}
		if !s.reportedQuarantines[collectionID] {
			fmt.Printf("praector: collection %s blocked: %v\n", collectionID, err)
			s.reportedQuarantines[collectionID] = true
		}
		return "BLOCKED"
	}
	var cyc *DependencyCycleError
	if !errors.As(err, &cyc) {
		fmt.Fprintf(os.Stderr, "praector: reconciliation error for %s: %v\n", collectionID, err)
		return "BLOCKED"
	}
	s.quarantined[collectionID] = true
	c, _ := s.Store.GetCollection(collectionID)
	if S(c, "status") != "BLOCKED" {
		_ = s.Store.SetCollectionStatus(collectionID, "BLOCKED", true)
	}
	events, _ := s.Store.EventsForCollection(collectionID, 50)
	recorded := false
	for _, e := range events {
		if S(e, "event_type") != "DEPENDENCY_CYCLE_QUARANTINED" {
			continue
		}
		p := JSONMap(S(e, "payload_json"))
		if S(p, "error") == err.Error() {
			recorded = true
			break
		}
	}
	if !recorded {
		_ = s.Store.Event(S(c, "project_id"), collectionID, "", "", "DEPENDENCY_CYCLE_QUARANTINED", Row{"error": err.Error()})
	}
	if !s.reportedQuarantines[collectionID] {
		fmt.Printf("praector: collection %s quarantined by dependency cycle: %v\n", collectionID, err)
		s.reportedQuarantines[collectionID] = true
	}
	return "BLOCKED"
}

type taskDone struct{ id string }

func (s *Scheduler) RunCollection(collectionID string, poll time.Duration) (string, error) {
	lock, err := s.ExclusiveScheduler()
	if err != nil {
		return "", err
	}
	defer lock.Close()
	_, _ = s.RecoverStaleSessions()
	maxWorkers := s.maxWorkersFor(collectionID)
	sem := make(chan struct{}, maxWorkers)
	done := make(chan taskDone, maxWorkers*4)
	running := map[string]bool{}
	var mu sync.Mutex
	launch := func(id string) {
		mu.Lock()
		if running[id] {
			mu.Unlock()
			return
		}
		running[id] = true
		mu.Unlock()
		sem <- struct{}{}
		go func() { defer func() { <-sem; done <- taskDone{id: id} }(); s.ExecuteTask(id) }()
	}
	for {
		state := s.reconcileCollectionSafely(collectionID)
		if state == "COMPLETE" {
			return state, nil
		}
		if s.quarantined[collectionID] {
			return "BLOCKED", nil
		}
		drain := true
		for drain {
			select {
			case d := <-done:
				mu.Lock()
				delete(running, d.id)
				mu.Unlock()
			default:
				drain = false
			}
		}
		mu.Lock()
		capacity := maxWorkers - len(running)
		mu.Unlock()
		if capacity > 0 {
			tasks, _ := s.Store.RunnableTasks(collectionID, capacity)
			for _, t := range tasks {
				launch(S(t, "id"))
			}
		}
		mu.Lock()
		count := len(running)
		mu.Unlock()
		if count == 0 {
			r, _ := s.Store.RunnableTasks(collectionID, 1)
			if len(r) == 0 {
				if state != "COMPLETE" {
					_ = s.Store.SetCollectionStatus(collectionID, "BLOCKED", true)
				}
				return "BLOCKED", nil
			}
		}
		if poll <= 0 {
			poll = 500 * time.Millisecond
		}
		time.Sleep(poll)
	}
}

func (s *Scheduler) Daemon(once bool, poll time.Duration) error {
	lock, err := s.ExclusiveScheduler()
	if err != nil {
		return err
	}
	defer lock.Close()
	_, _ = s.RecoverStaleSessions()
	maxWorkers := s.maxWorkersFor("")
	sem := make(chan struct{}, maxWorkers)
	done := make(chan taskDone, maxWorkers*4)
	running := map[string]bool{}
	var mu sync.Mutex
	launch := func(id string) {
		mu.Lock()
		if running[id] {
			mu.Unlock()
			return
		}
		running[id] = true
		mu.Unlock()
		sem <- struct{}{}
		go func() { defer func() { <-sem; done <- taskDone{id: id} }(); s.ExecuteTask(id) }()
	}
	for {
		activeIDs := []string{}
		collections, e := s.Store.ListCollections("")
		if e != nil {
			return e
		}
		for _, c := range collections {
			if S(c, "status") != "RUNNING" && S(c, "status") != "BLOCKED" {
				if S(c, "status") == "COMPLETE" {
					// Acceptance-readiness observability: the reconcile pass only reaches
					// RUNNING/BLOCKED Collections, so a COMPLETE one is swept here instead.
					s.observeAcceptanceReadiness(S(c, "id"))
				}
				continue
			}
			_ = s.reconcileCollectionSafely(S(c, "id"))
			if s.quarantined[S(c, "id")] {
				continue
			}
			activeIDs = append(activeIDs, S(c, "id"))
			r, _ := s.Store.RunnableTasks(S(c, "id"), 1)
			if len(r) > 0 && S(c, "status") == "BLOCKED" {
				_ = s.Store.SetCollectionStatus(S(c, "id"), "RUNNING", false)
			}
		}
		drain := true
		for drain {
			select {
			case d := <-done:
				mu.Lock()
				delete(running, d.id)
				mu.Unlock()
			default:
				drain = false
			}
		}
		mu.Lock()
		capacity := maxWorkers - len(running)
		mu.Unlock()
		for _, cid := range activeIDs {
			if capacity <= 0 {
				break
			}
			tasks, _ := s.Store.RunnableTasks(cid, capacity)
			for _, t := range tasks {
				mu.Lock()
				already := running[S(t, "id")]
				mu.Unlock()
				if already {
					continue
				}
				launch(S(t, "id"))
				capacity--
				if capacity <= 0 {
					break
				}
			}
		}
		if once {
			mu.Lock()
			count := len(running)
			mu.Unlock()
			if count == 0 {
				has := false
				for _, cid := range activeIDs {
					r, _ := s.Store.RunnableTasks(cid, 1)
					if len(r) > 0 {
						has = true
						break
					}
				}
				if !has {
					return nil
				}
			}
		}
		if poll <= 0 {
			poll = time.Second
		}
		time.Sleep(poll)
	}
}
