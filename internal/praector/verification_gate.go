package praector

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

const verificationRepairs = 2

// The same decision drives reconciliation, status, direct acceptance and PRs.
// It consumes the existing batched rows and never consults a live worktree.
type verificationDecision struct {
	generation                  string
	challenge, verified, failed Row
	blocked                     string
}

func (d verificationDecision) pending() bool {
	return d.generation != "" && d.verified == nil && d.blocked == ""
}
func verifiedResult(t Row, p VerificationPlan) bool {
	r := M(t, "result")
	if S(t, "current_head") != p.Head || S(r, "attempt_id") == "" || S(r, "verdict") != "pass" {
		return false
	}
	if p.Level == "basic" {
		return S(t, "profile") == "verify" && B(r, "scheduler_only") && len(p.Checks) == 0
	}
	proposal, err := passingProposal(t, p, r)
	if err != nil {
		return false
	}
	var receipts []Receipt
	if json.Unmarshal([]byte(JSONDumps(r["receipts"])), &receipts) != nil || len(receipts) != len(proposal.probes) {
		return false
	}
	batches, err := probeBatches(p, r, proposal.probes)
	if err != nil {
		return false
	}
	for _, b := range batches {
		for _, i := range b {
			if receipts[i].Artifact != fmt.Sprintf("probe-%03d.json", b[0]+1) || receipts[i].Digest != receipts[b[0]].Digest {
				return false
			}
		}
	}
	for i, x := range receipts {
		digest, e := hex.DecodeString(x.Digest)
		if e != nil || len(digest) != 32 || x.Commit != p.Head || x.Attempt != S(r, "attempt_id") {
			return false
		}
		if x.Status != "passed" || x.Exit == nil || *x.Exit != 0 {
			return false
		}
		if x.Probe != proposal.probes[i] || !reflect.DeepEqual(x.Hypothesis, proposal.hypotheses[x.Check]) {
			return false
		}
	}
	return true
}

func decideVerification(c Row, tasks Rows) (d verificationDecision) {
	if S(c, "verification_level") == "" {
		return
	}
	d.generation = verificationGeneration(tasks)
	if d.generation == "" {
		return
	}
	failures := 0
	for _, t := range tasks {
		role := S(t, "profile")
		if !verificationRole(role) || S(t, "status") != TaskComplete {
			continue
		}
		p, err := taskVerificationPlan(t)
		if err != nil {
			d.blocked = err.Error()
			return
		}
		fail := S(M(t, "result"), "verdict") == "fail"
		if fail {
			failures++
		}
		if p.Generation != d.generation {
			continue
		}
		if fail {
			d.failed = t
			continue
		}
		if !verifiedResult(t, p) {
			d.blocked = "invalid verification evidence on " + S(t, "id")
			return
		}
		if role == "challenge" {
			d.challenge = t
		} else {
			d.verified = t
		}
	}
	if d.failed != nil {
		d.verified = nil
		if failures > verificationRepairs {
			d.blocked = "repair limit reached at " + S(d.failed, "id")
		}
	} else if d.verified != nil {
		p, _ := taskVerificationPlan(d.verified)
		if p.needsChallenge() && !matchingChallenge(d.challenge, p) {
			d.blocked = "missing matching independent challenge"
		}
	}
	return
}
func matchingChallenge(challenge Row, verify VerificationPlan) bool {
	plan, err := verifierPlan(challenge)
	return err == nil && reflect.DeepEqual(plan, verify)
}

func requireVerifiedHead(c Row, tasks Rows, head string) error {
	d := decideVerification(c, tasks)
	if d.blocked != "" {
		return errors.New(d.blocked)
	}
	if d.generation != "" && (d.pending() || head == "" || S(d.verified, "current_head") != head) {
		return fmt.Errorf("collection verification missing or stale for %s", head)
	}
	return nil
}

func (s *Scheduler) stageVerification(sn *collectionSnapshot) error {
	c, tasks := sn.collection, sn.tasks
	d := decideVerification(c, tasks)
	if !d.pending() {
		return nil
	}
	pid, cid := S(c, "project_id"), S(c, "id")
	project, err := s.Store.GetProject(pid)
	if err != nil {
		return err
	}
	if d.failed != nil {
		failed := S(d.failed, "id")
		r := M(d.failed, "result")
		obj := fmt.Sprintf("Repair integrated verification failure %s. Add a regression that reproduces the failure before fixing it. Keep existing assertions. Provide a named regression per finding. Preserve failed selectors. Add independent variations, valid controls and alternate callers as the risk warrants. %s%s", failed, S(r, "summary"), repairFindingsDigest(r))
		_, _, err = s.Store.RequestTask(failed, RequestTaskOptions{verificationRepair: true, Profile: "implement", Title: "Repair verification failure " + failed, Objective: obj, Reason: "Integrated candidate failed verification", DependsOn: []string{failed}, WorkspaceMode: "collection", Limits: s.limits(project)})
		return err
	}
	head, err := s.Workspace.RefCommit(project, S(c, "integration_branch"))
	if err != nil {
		return err
	}
	var deps []string
	for _, t := range tasks {
		if S(t, "status") == TaskComplete && (S(t, "profile") == "implement" || S(t, "profile") == "review") {
			deps = append(deps, S(t, "id"))
		}
	}
	role := "verify"
	var plan VerificationPlan
	if d.challenge != nil {
		plan, err = verifierPlan(d.challenge)
		if err != nil {
			return err
		}
		if plan.Head != head {
			return errors.New("integration head moved after challenge, request a collection revision")
		}
		deps = append(deps, S(d.challenge, "id"))
	} else {
		repo := s.Workspace.RepoRoot(project)
		span := S(project, "base_branch") + "..." + head
		paths, e := s.Workspace.git(repo, true, "diff", "--no-renames", "--name-only", "-z", span, "--")
		if e != nil {
			return e
		}
		patch, e := s.Workspace.git(repo, true, "diff", "--no-renames", "--no-ext-diff", "--unified=0", span, "--")
		if e != nil {
			return e
		}
		plan = verificationPlan(S(c, "objective"), S(c, "verification_level"), strings.Split(strings.TrimSuffix(paths.Stdout, "\x00"), "\x00"), patch.Stdout, tasks)
		plan.Generation = d.generation
		plan.Head = head
		if plan.needsChallenge() {
			role = "challenge"
		}
	}
	_, _, err = s.Store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: role, Title: ProfileTitles[role] + " (" + plan.Level + ")", Objective: fmt.Sprintf("%s for the original collection objective. Account for every verification_plan check on %s (generation %s).", ProfileTitles[role], head, d.generation), Reason: JSONDumps(plan), WorkspaceMode: "collection", BaseCommit: head, DependsOn: deps, AllowDedupe: true})
	return err
}

// Only the scheduler can upgrade a worker's proposal to a verified result.
// A failed check is a completed negative verdict. Infrastructure errors remain
// FAILED tasks for operator retry rather than instructing an agent to edit code.
func (s *Scheduler) finishVerification(project, task, attempt Row, cleanExit bool) error {
	plan, err := taskVerificationPlan(task)
	r := M(task, "result")
	state := TaskComplete
	from := TaskVerifying
	if plan.Level == "basic" {
		from = TaskRunning
	}
	if err == nil && (!cleanExit || S(task, "current_head") != plan.Head) {
		err = errors.New("verification harness failed or candidate changed")
	}
	if err == nil && plan.Level == "basic" {
		r = Row{"status": "complete", "verdict": "pass", "scheduler_only": true, "summary": "Basic policy retained independent implementation review. No additional tests executed."}
	} else if err == nil {
		var proposal *proposal
		proposal, err = proposedChecks(task, r)
		if err == nil && proposal != nil {
			var rs []Receipt
			rs, err = s.runProbes(project, task, attempt, proposal.probes, proposal.hypotheses)
			if err != nil && len(rs) > 0 {
				last := rs[len(rs)-1]
				if last.Status == "failed" || last.Status == "unconfirmed" {
					r["verdict"] = "fail"
					r["summary"] = err.Error()
					r["findings"] = []string{fmt.Sprintf("%s. Scenario: %s. Expected: %s", err, last.Scenario, last.Expected)}
					err = nil
				}
			}
			r["receipts"] = rs
		}
	}
	if err != nil {
		state = TaskFailed
		r = Row{"status": "failed", "summary": err.Error(), "receipts": r["receipts"]}
	}
	aid, tid, cid, pid := S(attempt, "id"), S(task, "id"), S(task, "collection_id"), S(project, "id")
	r["attempt_id"] = aid
	q := "UPDATE tasks SET status=" + SQLLiteral(state) + ",result_json=" + SQLLiteral(JSONDumps(r)) + ",updated_at=" + SQLLiteral(UTCNow()) + " WHERE id=" + SQLLiteral(tid) + " AND status=" + SQLLiteral(from)
	if e := s.Store.Mutate(q, "task "+tid+": integrated verification"); e != nil {
		return e
	}
	_ = s.Store.Event(pid, cid, tid, aid, "COLLECTION_VERIFICATION", Row{"level": plan.Level, "head": plan.Head, "verdict": r["verdict"], "status": state})
	if S(r, "verdict") == "fail" {
		s.Store.recordVerificationLesson(pid, cid, tid, plan)
	}
	return err
}

// Never promote arbitrary worker text or raw output into project instructions.
func (s *Store) recordVerificationLesson(pid, cid, tid string, plan VerificationPlan) {
	lesson := "A prior candidate needed follow-up. Exercise cross-task interactions through the public entry point."
	if plan.Checks["reject_change"] != "" {
		lesson = "A previous change required follow-up. For comparison tools, require both single-field mutation and equivalent representation tests."
	}
	for k := range plan.Checks {
		if strings.HasPrefix(k, "boundary:") {
			lesson = "A previous change involved limits. Test adjacent sizes with optional inputs and forced fallback, including downstream limits."
			if plan.Checks["reject_change"] != "" {
				lesson += " For comparisons, check corruption and legitimate equivalence separately."
			}
			break
		}
	}
	existing, e := s.ListMemories(pid, "", "")
	if e != nil {
		return
	}
	for _, m := range existing {
		if S(m, "kind") == "verification_pattern" && S(m, "text") == lesson {
			return
		}
	}
	_, _ = s.AddMemory(pid, cid, tid, "project", "accepted", "verification_pattern", lesson, Row{"task_id": tid, "head": plan.Head})
}

// verificationSummary is a projection for collection show and the informational
// PR plan. Actual delivery re-evaluates evidence against the current commit.
func verificationSummary(c Row, tasks Rows) Row {
	d := decideVerification(c, tasks)
	if d.generation == "" {
		return nil
	}
	r := Row{"generation": d.generation, "state": "pending"}
	var gate Row
	for _, t := range tasks {
		if !verificationRole(S(t, "profile")) {
			continue
		}
		p, e := taskVerificationPlan(t)
		if e != nil || p.Generation != d.generation || S(t, "status") == TaskSuperseded || S(t, "status") == TaskCancelled {
			continue
		}
		gate = t
		r["level"] = p.Level
		r["head"] = p.Head
		r["required_checks"] = p.Checks
	}
	switch {
	case d.blocked != "":
		r["state"] = "blocked"
		r["reason"] = d.blocked
	case d.failed != nil:
		r["state"] = "repair"
		gate = d.failed
	case d.verified != nil:
		r["state"] = "passed"
		gate = d.verified
		verifiedPlan, _ := taskVerificationPlan(gate)
		n := len(Slice(M(gate, "result"), "receipts"))
		if rs, ok := M(gate, "result")["receipts"].([]Receipt); ok {
			n = len(rs)
		}
		r["verifier_executions"] = n
		r["reviewed_from_challenge"] = len(verifiedPlan.Checks) - n
	case S(gate, "status") == TaskFailed:
		r["state"] = "failed"
	}
	if gate != nil {
		r["task_id"] = S(gate, "id")
		r["profile"] = S(gate, "profile")
	}
	return r
}
