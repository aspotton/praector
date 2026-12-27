package praector

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// This file holds the pure decision cores behind the `praector status` read path
// and the single batched snapshot loader that feeds them (docs/PERFORMANCE.md
// Phase 2). Each status-path decision is split into a *core* that operates on
// already-loaded rows plus the existing cid wrapper that loads then calls the
// core (DEC-3db2c25cd9). The scheduler, claim, delivery-plan, and
// CollectionShow/CollectionRevise callers keep calling the unchanged cid wrapper
// methods, so they share exactly one decide implementation with the batched
// Status path and cannot drift from it.
//
// Dolt contract scope: the batched read is a single `dolt sql -r json -q`
// multi-SELECT built on queryManyLocked (see its contract). The verified
// document shape (one document per statement, `{}` for an empty member) was
// oracle-checked on Dolt 2.7.2 and re-run green against a real 2.8.0 binary —
// the version now pinned in DOLT_VERSION and bundled into the release archives
// (research C-8). It is not treated as a permanent cross-version guarantee.
// Intra-batch consistency rests solely on the OS store lock serializing writers;
// no BEGIN/transaction is introduced (research C-7). Phase 2 invokes only local
// dolt sql/add/commit subprocesses and exposes no network/remote/protocol
// surface, so the threat-model and external-conformance gates are waived per
// DEC-dc25765062 (research C-9) rather than silently dropped.

// collectionSnapshot is one collection's already-loaded rows: the batched
// snapshot a status-path core consumes instead of re-reading the same tables per
// decision. The loader fills every field; the reconcile cores then mutate the
// edges and openRevisions buckets IN PLACE to reflect the writes they perform
// (RepairSupersededReviewLineage AddEdge / ReconcileCollectionRevisions
// SATISFIED) so downstream cores observe the identical POST-write row set the
// per-query path would have read. flipped records the revision ids a reconcile
// just satisfied so the display path reflects those flips.
type collectionSnapshot struct {
	collection     Row
	tasks          Rows
	edges          Rows
	allRevisions   Rows
	openRevisions  Rows
	acceptance     Row
	pr             Row
	runnable       bool
	runningSession bool
	baselineEvents Rows
	// decisions and events are filled ONLY by the acceptance variant of the
	// loader (loadCollectionRowsWithAcceptance): the durable-decision inventory
	// and the events harvest-marker window the acceptance predicate reads. The
	// status-path loader leaves them nil.
	decisions Rows
	events    Rows
	flipped   []string
}

// ---------------------------------------------------------------------------
// Pure decision cores
// ---------------------------------------------------------------------------

// implementationsMissingPassingReviewFromRows is the decide body of
// Store.ImplementationsMissingPassingReview over already-loaded task/edge rows.
// The cid wrapper loads then calls it; the batched Status path calls it directly.
func implementationsMissingPassingReviewFromRows(tasks, edges Rows) []string {
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	ver := map[string][]string{}
	for _, e := range edges {
		if S(e, "relation") == "verifies" {
			ver[S(e, "from_task_id")] = append(ver[S(e, "from_task_id")], S(e, "to_task_id"))
		}
	}
	missing := []string{}
	for _, t := range tasks {
		if S(t, "profile") != "implement" || S(t, "status") != TaskComplete {
			continue
		}
		cand := append([]string{}, ver[S(t, "id")]...)
		pid := S(t, "parent_task_id")
		if pid != "" && S(by[pid], "profile") == "review" {
			cand = append(cand, pid)
		}
		pass := false
		for _, rid := range cand {
			r := by[rid]
			if r != nil && S(r, "status") == TaskComplete && strings.ToLower(strings.TrimSpace(S(M(r, "result"), "verdict"))) == "pass" {
				pass = true
				break
			}
		}
		if !pass {
			missing = append(missing, S(t, "id"))
		}
	}
	return missing
}

// repairSupersededReviewLineageFromRows is the decide body of
// Store.RepairSupersededReviewLineage. It performs the same AddEdge writes and
// the same REVIEW_LINEAGE_REPAIRED event, and mirrors every edge it creates or
// deletes in *edges so a caller holding an in-memory snapshot observes the
// post-repair edge set without re-reading task_edges. When *edges is a throwaway
// (the cid wrapper) the mutation is harmless; downstream per-query reads in that
// path stay fresh.
//
// It closes two superseded-lineage shapes:
//
//  1. The pre-existing prerequisite repair: an edge INTO a superseded
//     review/plan_review is re-pointed at its replacement so the lineage survives
//     (its verifies copy stays review-only). A per-edge cycle now SKIPS+audits and
//     continues instead of aborting the whole sweep, so one bad supersede pair can
//     never strand the remaining pairs or the new delete below.
//  2. The COL-32a11c4bb9 starving-edge repair (WIDENED to SUPERSEDED IMPLEMENTS):
//     a post-repair review left depending on a superseded implement — via an edge
//     that slipped past SupersedeTask because it was created AFTER supersession —
//     is permanently undispatchable because RunnableTasks needs every depends_on
//     dep to be COMPLETE. For a depends_on edge FROM a superseded task to its
//     dependent, this adds the replacement/chain-endpoint edge first, then DELETES
//     the starving old edge once every current chain endpoint already carries a
//     depends_on edge to that dependent (add-then-delete, so a manually-repaired
//     store and an unrepaired one converge on the identical surviving-edge SET).
//
// Every candidate comes from a deterministic (from,to,relation)-sorted snapshot,
// never Go-map iteration, so the batched snapshot and the per-query wrapper and
// repeated ticks produce a byte-identical surviving-edge SET and event payload
// (research C4). The sweep is byte-idempotent: a no-op pass writes and emits
// nothing. Coverage/verifies semantics are untouched — the widening touches
// depends_on edges only, verifies copying stays review-only, and
// ImplementationsMissingPassingReview is zero-diff. The chain walk reuses the ONE
// successor-resolution helper (currentSupersededEndpoints), and the cycle-on-delete
// disposition (retain when an endpoint edge is unsatisfied) is decided by the
// layer-1 creation seams and the starvation observer, never a per-tick event here
// (the sweep runs on every terminal recompute; a per-tick cycle event would spam).
func (s *Store) repairSupersededReviewLineageFromRows(cid string, tasks Rows, edges *Rows) (int, error) {
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	edgeKey := func(from, to, rel string) string { return from + "\x00" + to + "\x00" + rel }
	keys := map[string]bool{}
	for _, e := range *edges {
		keys[edgeKey(S(e, "from_task_id"), S(e, "to_task_id"), S(e, "relation"))] = true
	}
	// next is the superseded_by successor adjacency for the single successor-resolution helper.
	next := supersededAdjacencyFromRows(*edges)
	addEdge := func(from, to, rel string) {
		keys[edgeKey(from, to, rel)] = true
		*edges = append(*edges, Row{"from_task_id": from, "to_task_id": to, "relation": rel})
	}
	dropEdge := func(from, to, rel string) {
		delete(keys, edgeKey(from, to, rel))
		kept := (*edges)[:0]
		for _, e := range *edges {
			if S(e, "from_task_id") == from && S(e, "to_task_id") == to && S(e, "relation") == rel {
				continue
			}
			kept = append(kept, e)
		}
		*edges = kept
	}
	// directedEdges is a deterministically sorted snapshot of the CURRENT edge set, so both add
	// passes and the delete phase iterate a total order (research C4), never a Go map.
	directedEdges := func() [][3]string {
		out := make([][3]string, 0, len(*edges))
		for _, e := range *edges {
			out = append(out, [3]string{S(e, "from_task_id"), S(e, "to_task_id"), S(e, "relation")})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i][0] != out[j][0] {
				return out[i][0] < out[j][0]
			}
			if out[i][1] != out[j][1] {
				return out[i][1] < out[j][1]
			}
			return out[i][2] < out[j][2]
		})
		return out
	}
	isGate := func(id string) bool {
		p := S(by[id], "profile")
		return p == "review" || p == "plan_review"
	}
	isImpl := func(id string) bool { return S(by[id], "profile") == "implement" }
	// A superseded task is healable for the dependent-direction when it is superseded and is a
	// review/plan_review (kept general, already rewired by SupersedeTask so a no-op normally) or
	// a SUPERSEDED implement — the widened COL-32a11c4bb9 gate.
	healableDependent := func(id string) bool {
		if len(next[id]) == 0 {
			return false
		}
		return isGate(id) || isImpl(id)
	}

	added, cycleSkipped := 0, 0
	var firstErr error
	fatal := false
	cycleTried := map[string]bool{}
	// Phase 1 (add). A `changed` fixpoint propagates a superseded_by chain (old -> rep -> rep2)
	// in deterministic order, exactly as the add-only path always did.
	for changed := true; changed && !fatal; {
		changed = false
		cur := directedEdges()
		for _, x := range cur {
			// (1) prerequisite-direction (INTO old): re-point edges whose TARGET is a superseded
			// review/plan_review at its replacement, copying depends_on and, for review, verifies.
			if isGate(x[1]) && len(next[x[1]]) > 0 {
				rel := x[2]
				if rel != "depends_on" && !(rel == "verifies" && S(by[x[1]], "profile") == "review") {
					continue
				}
				for _, rep := range next[x[1]] {
					if S(by[x[1]], "profile") != S(by[rep], "profile") {
						continue
					}
					k := edgeKey(x[0], rep, rel)
					if keys[k] || cycleTried[k] {
						continue
					}
					if er := s.AddEdge(x[0], rep, cid, rel); er != nil {
						var cyc *DependencyCycleError
						if errors.As(er, &cyc) {
							cycleTried[k] = true
							cycleSkipped++
							continue
						}
						if firstErr == nil {
							firstErr = er
						}
						fatal = true
						break
					}
					addEdge(x[0], rep, rel)
					added++
					changed = true
				}
				if fatal {
					break
				}
			}
			// (2) dependent-direction (FROM old): ensure the replacement edge exists for a
			// depends_on edge FROM a superseded (widened to implement) task, so the DELETE phase
			// below can drop the starving old edge. Additive/idempotent; the chain fixpoint
			// propagates this to the far endpoint on a later pass.
			if x[2] == "depends_on" && healableDependent(x[0]) {
				for _, rep := range next[x[0]] {
					if S(by[x[0]], "profile") != S(by[rep], "profile") {
						continue
					}
					k := edgeKey(rep, x[1], "depends_on")
					if keys[k] || cycleTried[k] {
						continue
					}
					if er := s.AddEdge(rep, x[1], cid, "depends_on"); er != nil {
						var cyc *DependencyCycleError
						if errors.As(er, &cyc) {
							cycleTried[k] = true
							cycleSkipped++
							continue
						}
						if firstErr == nil {
							firstErr = er
						}
						fatal = true
						break
					}
					addEdge(rep, x[1], "depends_on")
					added++
					changed = true
				}
				if fatal {
					break
				}
			}
		}
	}

	// Phase 2 (delete): for each depends_on edge (old -> X) FROM a superseded task, delete the
	// old edge ONLY once every current chain endpoint already has a depends_on edge to X (presence
	// gated, never replacement status). A truncated chain or an unsatisfied multi-successor
	// endpoint is left intact (never a partial delete that drops ordering) so the starvation
	// observer names it. Deterministic candidate order keeps the surviving SET + event byte-stable.
	deleted := 0
	delCands := [][2]string{}
	for _, x := range directedEdges() {
		if x[2] == "depends_on" && healableDependent(x[0]) && by[x[0]] != nil {
			delCands = append(delCands, [2]string{x[0], x[1]})
		}
	}
	sort.Slice(delCands, func(i, j int) bool {
		if delCands[i][0] != delCands[j][0] {
			return delCands[i][0] < delCands[j][0]
		}
		return delCands[i][1] < delCands[j][1]
	})
	for _, dc := range delCands {
		eps, truncated := currentSupersededEndpoints([]string{dc[0]}, next)
		if truncated || len(eps) == 0 {
			continue
		}
		satisfied := true
		for _, z := range eps {
			if !keys[edgeKey(z, dc[1], "depends_on")] {
				satisfied = false
				break
			}
		}
		if !satisfied {
			continue
		}
		if er := s.Mutate("DELETE FROM task_edges WHERE from_task_id="+SQLLiteral(dc[0])+" AND to_task_id="+SQLLiteral(dc[1])+" AND relation='depends_on'", "task "+dc[0]+": drop superseded dependency edge onto "+dc[1]); er != nil {
			if firstErr == nil {
				firstErr = er
			}
			continue
		}
		dropEdge(dc[0], dc[1], "depends_on")
		deleted++
	}

	if added+deleted > 0 {
		c, _ := s.GetCollection(cid)
		_ = s.Event(S(c, "project_id"), cid, "", "", "REVIEW_LINEAGE_REPAIRED", Row{"edges_added": added, "edges_deleted": deleted, "edges_cycle_skipped": cycleSkipped})
	}
	return added + deleted, firstErr
}

// reconcileRevisionsFromRows is the decide body of
// Store.ReconcileCollectionRevisions over already-loaded OPEN revisions and task
// /edge rows. The SATISFIED UPDATE and COLLECTION_REVISION_SATISFIED event are
// unchanged; satisfied revisions are removed from *openRevisions and their ids
// returned in flipped so a snapshot caller sees the post-reconcile OPEN set and
// can reflect the flip in its displayed (all) revisions. The cid wrapper ignores
// both side effects and re-reads OPEN fresh in the unchanged wrapper path.
func (s *Store) reconcileRevisionsFromRows(cid string, openRevisions *Rows, tasks, edges Rows) (int, []string, error) {
	revs := *openRevisions
	if len(revs) == 0 {
		return 0, nil, nil
	}
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	ver := map[string][]string{}
	for _, e := range edges {
		if S(e, "relation") == "verifies" {
			ver[S(e, "from_task_id")] = append(ver[S(e, "from_task_id")], S(e, "to_task_id"))
		}
	}
	term := map[string]bool{TaskComplete: true, TaskCancelled: true, TaskSuperseded: true}
	sat := 0
	var flipped []string
	for _, rev := range revs {
		created := S(rev, "created_at")
		post := Rows{}
		for _, t := range tasks {
			if S(t, "created_at") > created {
				post = append(post, t)
			}
		}
		impl := Rows{}
		bad := false
		for _, t := range post {
			if S(t, "profile") == "implement" {
				impl = append(impl, t)
			}
			if !term[S(t, "status")] {
				bad = true
			}
		}
		if len(impl) == 0 || bad {
			continue
		}
		completed := Rows{}
		for _, t := range impl {
			if S(t, "status") == TaskComplete {
				completed = append(completed, t)
			}
		}
		if len(completed) == 0 {
			continue
		}
		rids := []string{}
		all := true
		for _, im := range completed {
			passed := ""
			for _, rid := range ver[S(im, "id")] {
				r := by[rid]
				if r != nil && S(r, "status") == TaskComplete && S(r, "created_at") > created && strings.ToLower(strings.TrimSpace(S(M(r, "result"), "verdict"))) == "pass" {
					passed = rid
					break
				}
			}
			if passed == "" {
				all = false
				break
			}
			rids = append(rids, passed)
		}
		if !all {
			continue
		}
		now := UTCNow()
		if er := s.Mutate("UPDATE collection_revisions SET status='SATISFIED',satisfied_at="+SQLLiteral(now)+" WHERE id="+SQLLiteral(S(rev, "id"))+" AND status='OPEN'", "collection "+cid+": satisfy revision "+S(rev, "id")); er != nil {
			return sat, flipped, er
		}
		c, _ := s.GetCollection(cid)
		ids := []string{}
		for _, t := range completed {
			ids = append(ids, S(t, "id"))
		}
		_ = s.Event(S(c, "project_id"), cid, "", "", "COLLECTION_REVISION_SATISFIED", Row{"revision_id": S(rev, "id"), "implementation_task_ids": ids, "review_task_ids": rids})
		sat++
		flipped = append(flipped, S(rev, "id"))
		// Reflect the SATISFIED flip in the in-memory OPEN bucket so the terminal
		// core sees the same post-reconcile OPEN set the per-query path would read.
		kept := (*openRevisions)[:0]
		for _, r := range *openRevisions {
			if S(r, "id") != S(rev, "id") {
				kept = append(kept, r)
			}
		}
		*openRevisions = kept
	}
	return sat, flipped, nil
}

// criticRevalidationFromRows is the decide body of Store.CriticRevalidationState
// over already-loaded collection/task/edge rows and the collection's
// CRITIC_PLAN_BASELINE events. It reuses the existing pure
// MaterialPlanFingerprint / MaterialPlanFingerprintV021 functions and re-derives
// the LATEST non-cancelled/non-superseded critic task (in created_at order) to
// select its sealed baseline — keyed by critic TASK id, not by a per-collection
// "latest baseline" (planner_directive:4).
func criticRevalidationFromRows(collection Row, tasks, edges Rows, baselineEvents Rows) Row {
	var latest Row
	for _, t := range tasks {
		if S(t, "profile") == "critic" && S(t, "status") != TaskCancelled && S(t, "status") != TaskSuperseded {
			latest = t
		}
	}
	obj := S(collection, "objective")
	cur := MaterialPlanFingerprint(obj, tasks, edges, false)
	legacy := MaterialPlanFingerprint(obj, tasks, edges, true)
	v021 := MaterialPlanFingerprintV021(obj, tasks, edges, false)
	v021Legacy := MaterialPlanFingerprintV021(obj, tasks, edges, true)
	var base Row
	if latest != nil {
		// baselineEvents arrive in created_at (ascending) order, so the last match
		// is the latest event for that critic task (== ORDER BY created_at DESC
		// LIMIT 1 in CriticPlanBaseline).
		for _, e := range baselineEvents {
			if S(e, "task_id") == S(latest, "id") {
				p := JSONMap(S(e, "payload_json"))
				if _, ok := p["created_at"]; !ok {
					p["created_at"] = S(e, "created_at")
				}
				base = p
			}
		}
	}
	sealed := S(base, "fingerprint")
	compatible := ""
	if sealed != "" && sealed != cur {
		switch {
		case sealed == legacy:
			compatible = "legacy_raw_base_commit"
		case sealed == v021:
			compatible = "v0.2.1_material_plan"
		case sealed == v021Legacy:
			compatible = "v0.2.1_legacy_raw_base_commit"
		}
	}
	return Row{"latest_critic_task_id": S(latest, "id"), "latest_critic_status": S(latest, "status"), "current_material_plan_fingerprint": cur, "sealed_fingerprint": sealed, "baseline_source": S(base, "source"), "compatible_via": nullable(compatible), "stale": latest != nil && sealed != "" && sealed != cur && compatible == ""}
}

// collectionTerminalFlags computes the three aggregate task-status flags the
// terminal decide block consumes. It is a single named source so the core and
// the wrapper's read-optimization gate (which decides whether a session/critic
// probe is even needed) cannot drift from the branch condition the core uses.
func collectionTerminalFlags(tasks Rows) (allTerm, hasComplete, hasExec bool) {
	successful := map[string]bool{TaskComplete: true, TaskCancelled: true, TaskSuperseded: true}
	allTerm = true
	for _, t := range tasks {
		st := S(t, "status")
		if !successful[st] {
			allTerm = false
		}
		if st == TaskComplete {
			hasComplete = true
		}
		if st == TaskRunning || st == TaskVerifying {
			hasExec = true
		}
	}
	return
}

// terminalStateForCollection is the decide block of
// Store.UpdateCollectionTerminalState over already-loaded rows. It performs no
// writes and no reads; runnable/runningSession are the batched existence
// probes and criticRow is the output of criticRevalidationFromRows. The empty
// collection short-circuit matches the wrapper's `if len(tasks) == 0` return.
func terminalStateForCollection(collection Row, tasks, edges Rows, openRevisions Rows, runnable, runningSession bool, criticRow Row) string {
	if len(tasks) == 0 {
		return S(collection, "status")
	}
	allTerm, hasComplete, hasExec := collectionTerminalFlags(tasks)
	if !hasExec && !runnable && runningSession {
		hasExec = true
	}
	desired := "BLOCKED"
	if len(openRevisions) > 0 {
		if hasExec || runnable {
			desired = "RUNNING"
		}
	} else if allTerm && hasComplete {
		dp := ClassifyDeliveryPolicy(S(collection, "objective"))
		completedImpl := 0
		for _, t := range tasks {
			if S(t, "profile") == "implement" && S(t, "status") == TaskComplete {
				completedImpl++
			}
		}
		missingDelivery := dp.ImplementationRequired && completedImpl == 0
		mr := implementationsMissingPassingReviewFromRows(tasks, edges)
		pp := effectivePlanningPolicy(collection)
		stale := pp.CriticRequired && B(criticRow, "stale")
		if !missingDelivery && len(mr) == 0 && !stale {
			d := decideVerification(collection, tasks)
			if d.pending() {
				desired = "RUNNING"
			} else if d.blocked == "" {
				desired = "COMPLETE"
			}
		}
	} else if hasExec || runnable {
		desired = "RUNNING"
	}
	return desired
}

// Collection blocked-reason predicates. A terminal Collection that reconciles
// BLOCKED always has one mechanical reason holding it there; these names replace
// the former speculative recovery / floor-predicate guess string. They are
// projected from the SAME decision cores as
// terminalStateForCollection (implementationsMissingPassingReviewFromRows, the
// open-revision bucket, critic revalidation staleness, and the delivery-policy
// classifier) so no parallel predicate can drift from the one that actually
// decided BLOCKED. They are observability labels only and change no decision.
const (
	blockedReasonCoverageGap     = "COVERAGE_GAP"
	blockedReasonOpenRevisions   = "OPEN_REVISIONS"
	blockedReasonCriticStale     = "CRITIC_STALE"
	blockedReasonDeliveryPending = "DELIVERY_POLICY"
)

// collectionBlockedReason projects the single mechanical reason a terminal
// Collection is being held BLOCKED, mirroring terminalStateForCollection exactly
// over the already-loaded snapshot rows. It returns the empty predicate when the
// cores would NOT hold the collection BLOCKED (i.e. they would call it COMPLETE
// or RUNNING), so callers never name a reason for a collection the decision
// cores are not actually blocking. The detail names the offending ids where the
// core produces them (coverage-gap implement ids, or open-revision ids).
func collectionBlockedReason(collection Row, tasks, edges Rows, openRevisions Rows, runnable, runningSession bool, criticRow Row) (predicate string, detail string) {
	if len(tasks) == 0 {
		return "", ""
	}
	allTerm, hasComplete, hasExec := collectionTerminalFlags(tasks)
	if !hasExec && !runnable && runningSession {
		hasExec = true
	}
	if len(openRevisions) > 0 {
		if hasExec || runnable {
			return "", ""
		}
		ids := make([]string, 0, len(openRevisions))
		for _, r := range openRevisions {
			ids = append(ids, S(r, "id"))
		}
		return blockedReasonOpenRevisions, strings.Join(ids, ",")
	}
	if allTerm && hasComplete {
		dp := ClassifyDeliveryPolicy(S(collection, "objective"))
		completedImpl := 0
		for _, t := range tasks {
			if S(t, "profile") == "implement" && S(t, "status") == TaskComplete {
				completedImpl++
			}
		}
		missingDelivery := dp.ImplementationRequired && completedImpl == 0
		mr := implementationsMissingPassingReviewFromRows(tasks, edges)
		stale := effectivePlanningPolicy(collection).CriticRequired && B(criticRow, "stale")
		if missingDelivery {
			return blockedReasonDeliveryPending, ""
		}
		if len(mr) > 0 {
			return blockedReasonCoverageGap, strings.Join(mr, ",")
		}
		if stale {
			return blockedReasonCriticStale, ""
		}
		if d := decideVerification(collection, tasks); d.blocked != "" {
			return "VERIFICATION_FAILED", d.blocked
		}
	}
	return "", ""
}

// ---------------------------------------------------------------------------
// Pure ancestry-walk core (Phase 3.5)
// ---------------------------------------------------------------------------

// The four ancestry walks (ResearchAncestors / researchAncestorsLocked /
// DirectiveAncestors / directiveAncestorsLocked) and the direct-dependency read
// (Dependencies) share the single BFS body below. Each wrapper is a load-then-call
// delegator, exactly like the terminal-state cores above, so no caller can drift
// from another and a caller that already holds the collection's rows pays zero
// additional reads.
//
// Membership semantics: the walk traverses the depends_on edges of the collection
// that owns the start task. The removed per-node SQL carried no collection_id
// predicate at all, so a cross-collection depends_on edge was the only way the
// two could disagree; production edge writers derive collection_id exclusively
// from the task's own collection and the dependency mutations reject
// cross-collection task pairs, so no seam creates such an edge (pinned by
// TestAncestryWalkCrossCollectionEdgeIsWriterInvariant). The collection-scoped
// membership of the rows path is therefore the intended semantics.

// dependsOnAdjacency indexes collection-scoped depends_on edges by to_task_id.
// Each frontier is ordered by (created_at, from_task_id): the removed standalone
// read ordered by e.created_at only, and Dolt row order among equal created_at
// values is not a contract, so the from_task_id tie-break is what pins a
// deterministic VISIT order that never depends on Go map iteration order.
func dependsOnAdjacency(edges Rows) map[string]Rows {
	adj := map[string]Rows{}
	for _, e := range edges {
		if S(e, "relation") != "depends_on" {
			continue
		}
		to := S(e, "to_task_id")
		adj[to] = append(adj[to], e)
	}
	for _, frontier := range adj {
		sort.SliceStable(frontier, func(i, j int) bool {
			a, b := S(frontier[i], "created_at"), S(frontier[j], "created_at")
			if a == b {
				return S(frontier[i], "from_task_id") < S(frontier[j], "from_task_id")
			}
			return a < b
		})
	}
	return adj
}

// ancestorWalkFromRows is the ONE BFS body behind every ancestry walk: the
// completed ancestors of tid, reachable through collection-scoped depends_on
// edges, whose profile is accepted by acceptProfile. It performs no reads; the
// only per-caller difference between the four walks is that predicate, and the
// two legal forms live in ancestorProfileIsResearch /
// ancestorProfileIsDirectiveSource so no new inline identity query can appear.
// The output order is the walks' existing contract (created_at, then id), which
// makes membership the only observable semantic.
func ancestorWalkFromRows(tasks, edges Rows, tid string, acceptProfile func(profile string) bool) Rows {
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	adj := dependsOnAdjacency(edges)
	seen := map[string]bool{tid: true}
	queue := []string{tid}
	byID := map[string]Row{}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, e := range adj[cur] {
			dep := by[S(e, "from_task_id")]
			if dep == nil {
				continue
			}
			id := S(dep, "id")
			if id == "" {
				continue
			}
			if acceptProfile(S(dep, "profile")) && S(dep, "status") == TaskComplete {
				out := make(Row, len(dep))
				for k, v := range dep {
					out[k] = v
				}
				out["result"] = JSONMap(S(out, "result_json"))
				byID[id] = out
			}
			if !seen[id] {
				seen[id] = true
				queue = append(queue, id)
			}
		}
	}
	out := make(Rows, 0, len(byID))
	for _, row := range byID {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := S(out[i], "created_at"), S(out[j], "created_at")
		if a == b {
			return S(out[i], "id") < S(out[j], "id")
		}
		return a < b
	})
	return out
}

// dependsOnFrontierFromRows is the already-loaded form of the per-task direct
// dependency read: the task rows of every depends_on prerequisite of tid, in the
// same deterministic (edge created_at, from_task_id) order the standalone
// `... WHERE e.to_task_id=<tid> ... ORDER BY e.created_at` read visits them.
func dependsOnFrontierFromRows(tasks, edges Rows, tid string) Rows {
	by := map[string]Row{}
	for _, t := range tasks {
		by[S(t, "id")] = t
	}
	out := Rows{}
	for _, e := range dependsOnAdjacency(edges)[tid] {
		if dep := by[S(e, "from_task_id")]; dep != nil {
			out = append(out, dep)
		}
	}
	return out
}

// ancestorProfileIsResearch and ancestorProfileIsDirectiveSource are the ONLY two
// profile-acceptance forms the ancestry walks use, mirroring the role-identity
// single-helper discipline: a completed research Task is a research constraint
// source, and a completed critic/plan_review/advise Task is a directive source.
// The TaskComplete status half of both predicates is shared in the walk core.
func ancestorProfileIsResearch(profile string) bool { return profile == "research" }

func ancestorProfileIsDirectiveSource(profile string) bool { return directiveSourceProfiles[profile] }

// materialFingerprintFromRows is the sibling core of Scheduler.materialFingerprint:
// it consumes already-loaded rows instead of issuing its own ListEdges read, so a
// caller holding a snapshot (the acceptance-readiness sweep) adds no read. The
// shared pure MaterialPlanFingerprint input derivation is untouched, so every
// other caller stays byte-identical.
func materialFingerprintFromRows(objective string, tasks, edges Rows, legacy bool) string {
	return MaterialPlanFingerprint(objective, tasks, edges, legacy)
}

// ---------------------------------------------------------------------------
// Batched snapshot loader
// ---------------------------------------------------------------------------

// loadCollectionRows loads every row set the status-path cores and display need
// for a bounded set of collections in ONE `dolt sql -r json -q` multi-SELECT via
// queryManyLocked, then buckets them back per collection in Go. Each statement
// reuses its standalone loader's deterministic ORDER BY so the cores observe the
// identical row sequence the per-query path would:
//   - tasks / edges: ORDER BY collection_id,created_at — for a fixed collection
//     this is exactly ListTasks' / ListEdges' `ORDER BY created_at`; the
//     fingerprint's created_at,id order is deliberately NOT used here (the two
//     loaders stay separate — planner_directive:3, research C-4).
//   - revisions / latest acceptance / latest PR: their own loaders' orders.
//   - runnable / running-session: per-collection existence booleans grouped by
//     collection_id with WHERE predicates identical to RunnableTasks /
//     HasRunningSession (planner_directive:5).
//   - CRITIC_PLAN_BASELINE events: keyed by collection_id; the core re-derives
//     the latest critic task id and selects its baseline (planner_directive:4).
//
// It must be called while the caller holds no store lock (it uses QueryMany).
func (s *Store) loadCollectionRows(ids []string) (map[string]*collectionSnapshot, error) {
	return s.loadCollectionRowsFrom(collectionSnapshotStatements(ids), ids)
}

// loadCollectionRowsWithAcceptance is the acceptance-readiness variant of the
// SAME batched loader: the identical statements 0..9 plus, APPENDED AT THE TAIL,
// one per-collection decisions read and one per-collection events window read.
// Nothing else may change: the positional document-to-statement mapping of
// statements 0..9 is what the status cores rely on, so the extras are never
// inserted before or between them.
//
// The decisions statement is not literally byte-identical to Store.ListDecisions
// because the batch cannot know the project id before it reads the collections
// row; it resolves project_id from the collections table by the same id instead of
// embedding a Go-side project id. The per-collection membership that predicate
// selects is identical (a decision row is attributed to a collection only when its
// own project_id equals that collection's project_id and its collection_id is that
// collection or NULL), and it can only ever be NARROWER than a project-wide
// IN-list widening, so no decision that acceptance would honor is dropped and no
// foreign one is admitted. The events statement IS byte-identical to
// Store.EventsForCollection(cid, 200): same ORDER BY created_at DESC, same 200-row
// window, never widened into an event_type-filtered IN-list.
func (s *Store) loadCollectionRowsWithAcceptance(ids []string) (map[string]*collectionSnapshot, error) {
	if len(ids) == 0 {
		return map[string]*collectionSnapshot{}, nil
	}
	stmts := collectionSnapshotStatements(ids)
	for _, id := range ids {
		stmts = append(stmts, "SELECT * FROM decisions WHERE superseded_by IS NULL AND project_id IN (SELECT project_id FROM collections WHERE id="+SQLLiteral(id)+") AND (collection_id IS NULL OR collection_id="+SQLLiteral(id)+") ORDER BY created_at")
	}
	for _, id := range ids {
		stmts = append(stmts, "SELECT * FROM events WHERE collection_id="+SQLLiteral(id)+" ORDER BY created_at DESC LIMIT 200")
	}
	snaps, err := s.loadCollectionRowsFrom(stmts, ids)
	if err != nil {
		return nil, err
	}
	return snaps, nil
}

// collectionSnapshotStatements is the single source of the batched status-path
// statement list (statements 0..9). Both loadCollectionRows and
// loadCollectionRowsWithAcceptance build from it so the two can never disagree on
// what a snapshot read is.
func collectionSnapshotStatements(ids []string) []string {
	in := sqlIDList(ids)
	runningWhere := "s.status='RUNNING'"
	return []string{
		collectionSelect + "IN " + in,
		"SELECT * FROM tasks WHERE collection_id IN " + in + " ORDER BY collection_id,created_at",
		"SELECT * FROM task_edges WHERE collection_id IN " + in + " ORDER BY collection_id,created_at",
		"SELECT * FROM collection_revisions WHERE collection_id IN " + in + " ORDER BY collection_id,created_at",
		"SELECT * FROM collection_revisions WHERE status='OPEN' AND collection_id IN " + in + " ORDER BY collection_id,created_at",
		"SELECT * FROM collection_acceptances WHERE collection_id IN " + in + " ORDER BY collection_id,created_at DESC",
		"SELECT * FROM collection_pull_requests WHERE provider='github' AND collection_id IN " + in + " ORDER BY collection_id,created_at DESC",
		"SELECT DISTINCT t.collection_id FROM tasks t WHERE t.status IN ('READY','PENDING') AND NOT EXISTS (SELECT 1 FROM task_edges e JOIN tasks dep ON dep.id=e.from_task_id WHERE e.to_task_id=t.id AND e.relation='depends_on' AND dep.status!='COMPLETE') AND NOT EXISTS (SELECT 1 FROM task_edges eb JOIN attempts pa ON pa.task_id=eb.to_task_id JOIN sessions ps ON ps.attempt_id=pa.id WHERE eb.from_task_id=t.id AND eb.to_task_id=t.parent_task_id AND eb.relation='depends_on' AND ps.status='RUNNING')",
		"SELECT DISTINCT t.collection_id FROM sessions s JOIN attempts a ON a.id=s.attempt_id JOIN tasks t ON t.id=a.task_id WHERE " + runningWhere,
		"SELECT collection_id,task_id,payload_json,created_at FROM events WHERE event_type='CRITIC_PLAN_BASELINE' AND collection_id IN " + in + " ORDER BY collection_id,created_at",
	}
}

// loadCollectionRowsFrom decodes a QueryMany batch produced by
// collectionSnapshotStatements (optionally extended at the tail by the acceptance
// variant) back into per-collection snapshots. Statements 10..10+len(ids)-1 are
// the decisions reads and the following len(ids) statements the events windows;
// both are optional and only decoded when present.
func (s *Store) loadCollectionRowsFrom(stmts []string, ids []string) (map[string]*collectionSnapshot, error) {
	snap := map[string]*collectionSnapshot{}
	if len(ids) == 0 {
		return snap, nil
	}
	for _, id := range ids {
		snap[id] = &collectionSnapshot{}
	}
	out, err := s.QueryMany(stmts...)
	if err != nil {
		return nil, err
	}
	if len(out) < len(stmts) {
		return nil, fmt.Errorf("snapshot batch returned %d result document(s) for %d statement(s)", len(out), len(stmts))
	}
	// collections (statement 0), keyed by id.
	for _, r := range out[0] {
		if sn, ok := snap[S(r, "id")]; ok {
			sn.collection = r
		}
	}
	// tasks (statement 1): parse result_json into result exactly as ListTasks does.
	for _, r := range out[1] {
		r["result"] = JSONMap(S(r, "result_json"))
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.tasks = append(sn.tasks, r)
		}
	}
	for _, r := range out[2] { // edges
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.edges = append(sn.edges, r)
		}
	}
	for _, r := range out[3] { // all revisions
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.allRevisions = append(sn.allRevisions, r)
		}
	}
	for _, r := range out[4] { // OPEN revisions
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.openRevisions = append(sn.openRevisions, r)
		}
	}
	for _, r := range out[5] { // latest acceptance: first per collection under DESC
		if sn, ok := snap[S(r, "collection_id")]; ok && sn.acceptance == nil {
			sn.acceptance = r
		}
	}
	for _, r := range out[6] { // latest PR: first per collection under DESC
		if sn, ok := snap[S(r, "collection_id")]; ok && sn.pr == nil {
			sn.pr = r
		}
	}
	for _, r := range out[7] { // runnable existence
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.runnable = true
		}
	}
	for _, r := range out[8] { // running-session existence
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.runningSession = true
		}
	}
	for _, r := range out[9] { // critic baseline events
		if sn, ok := snap[S(r, "collection_id")]; ok {
			sn.baselineEvents = append(sn.baselineEvents, r)
		}
	}
	// Acceptance-variant tail statements: one decisions read per collection, then
	// one events window per collection, in the ids order they were appended in.
	if len(out) > 10+len(ids) {
		for i, id := range ids {
			sn, ok := snap[id]
			if !ok {
				continue
			}
			sn.decisions = out[10+i]
			sn.events = out[10+len(ids)+i]
		}
	}
	return snap, nil
}

// sqlIDList renders an internal id slice as a parenthesized, SQLLiteral-quoted IN
// list. Ids are Praector-issued (COL-*/T-*/...) and embedded via SQLLiteral plus
// fixed relation literals only, so no statement carries a `;` inside a string
// literal (research C-1/C-3).
func sqlIDList(ids []string) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = SQLLiteral(id)
	}
	return "(" + strings.Join(parts, ",") + ")"
}

// reconcileCollectionSnapshot applies the status-side writes to one snapshot in
// the exact order the reference UpdateCollectionTerminalState performs them
// (superseded-review-lineage repair, revision reconcile, terminal decide +
// SetCollectionStatus) and refreshes the affected in-memory buckets afterward so
// the terminal core observes the post-write row set. It emits exactly the same
// events and performs exactly the same writes as the per-query path.
//
// The terminal SetCollectionStatus error is returned (Phase 3.6): the batched
// `status` renderers deliberately ignore it, exactly as they ignored it while this
// function returned nothing, while a caller that reconciles a durable graph (the
// daemon tick through reconcileCollectionBatched) propagates it like the per-query
// wrapper does. The decision logic itself is untouched — this is error plumbing on
// the shared core, not a second decide implementation.
func (s *Store) reconcileCollectionSnapshot(sn *collectionSnapshot) error {
	cid := S(sn.collection, "id")
	_, _ = s.repairSupersededReviewLineageFromRows(cid, sn.tasks, &sn.edges)
	_, flipped, _ := s.reconcileRevisionsFromRows(cid, &sn.openRevisions, sn.tasks, sn.edges)
	for _, fid := range flipped {
		for _, r := range sn.allRevisions {
			if S(r, "id") == fid {
				r["status"] = "SATISFIED"
			}
		}
	}
	sn.flipped = flipped
	var criticRow Row
	allTerm, hasComplete, _ := collectionTerminalFlags(sn.tasks)
	if len(sn.tasks) > 0 && len(sn.openRevisions) == 0 && allTerm && hasComplete {
		criticRow = criticRevalidationFromRows(sn.collection, sn.tasks, sn.edges, sn.baselineEvents)
	}
	desired := terminalStateForCollection(sn.collection, sn.tasks, sn.edges, sn.openRevisions, sn.runnable, sn.runningSession, criticRow)
	if S(sn.collection, "status") != desired {
		if err := s.SetCollectionStatus(cid, desired, desired == "COMPLETE" || desired == "BLOCKED"); err != nil {
			return err
		}
		sn.collection["status"] = desired
	}
	return nil
}

// reconcileCollectionBatched is the batched sibling of
// Store.UpdateCollectionTerminalState for the daemon's reconcile tick: it loads the
// collection's rows through ONE loadCollectionRows process and hands them to the very
// same reconcileCollectionSnapshot the batched `status` path uses, instead of the
// wrapper's per-query fan-out (RepairSupersededReviewLineage,
// ReconcileCollectionRevisions, ListTasks, ListCollectionRevisions, RunnableTasks, the
// conditional HasRunningSession, and — on the COMPLETE-eligible branch only — ListEdges
// and CriticRevalidationState, which loads its own collection/tasks/edges again).
//
// It is the ONLY batched form of that wrapper: the CLI callers (cli.go's acceptance
// prologue and service.go's `collection show`) keep calling the unchanged per-query
// wrapper, so no non-scheduler surface can observe a difference. Decisions come from the
// shared cores, never a fork.
//
// Freshness: the caller is expected to load this at the tick tail, after every mid-pass
// mutation (staging writes and the RefreshWaitingTasks release points), so the snapshot is
// no staler toward same-tick writes than the per-query reads it replaces. What changes is
// only the direction the docs sanction: a commit racing the single batched read is
// observed on the NEXT tick instead of partway through the pass.
func (s *Store) reconcileCollectionBatched(cid string, stage ...func(*collectionSnapshot) error) (string, error) {
	snaps, err := s.loadCollectionRows([]string{cid})
	if err != nil {
		return "", err
	}
	sn := snaps[cid]
	if sn == nil || sn.collection == nil {
		// The collection row vanished between the caller's read and this batch. Route
		// through the per-query wrapper so the "collection not found" error text and the
		// reference path's behavior stay exactly as they were.
		return s.UpdateCollectionTerminalState(cid)
	}
	if err = s.reconcileCollectionSnapshot(sn); err != nil {
		return "", err
	}
	if len(stage) > 0 && S(sn.collection, "status") == "RUNNING" && S(sn.collection, "verification_level") != "" && len(sn.openRevisions) == 0 {
		if settled, _, _ := collectionTerminalFlags(sn.tasks); settled {
			if err = stage[0](sn); err != nil {
				return "", err
			}
		}
	}
	return S(sn.collection, "status"), nil
}
