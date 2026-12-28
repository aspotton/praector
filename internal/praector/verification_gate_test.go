package praector

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegratedVerificationLifecycle(t *testing.T) {
	store, cfg := newFakeStore(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo := t.TempDir()
	gitTest(t, repo, "init", "-b", "main")
	gitTest(t, repo, "config", "user.email", "praector@test")
	gitTest(t, repo, "config", "user.name", "Praector Test")
	gitTest(t, repo, "commit", "--allow-empty", "-m", "initial")
	p, e := store.RegisterProject(testProjectConfig(repo))
	check(e)
	pid := S(p, "id")
	c, coord, e := store.createWithVerification(pid, "Exercise", "Exercise the tool", "Plan", "auto")
	check(e)
	cid := S(c, "id")
	if S(c, "verification_level") != "auto" {
		t.Fatal(c)
	}
	s, e := NewScheduler(store, cfg, 1)
	check(e)
	root, e := s.Workspace.EnsureCollection(p, c)
	check(e)
	check(os.WriteFile(filepath.Join(root, "compare.go"), []byte("package demo\nconst ScanLimit = 50000\n"), 0600))
	gitTest(t, root, "add", ".")
	gitTest(t, root, "commit", "-m", "comparison")
	head := gitTest(t, root, "rev-parse", "HEAD")
	impl, _, e := store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: "implement", Title: "Change", Objective: "Change the tool"})
	check(e)
	review, _, e := store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: "review", Title: "Review", Objective: "Check", DependsOn: []string{S(impl, "id")}, AttachReviewVerifies: true})
	check(e)
	check(store.Mutate("UPDATE tasks SET status='COMPLETE', result_json='{\"verdict\":\"pass\"}' WHERE collection_id="+SQLLiteral(cid), "fixture"))
	if _, _, e = store.RequestTask(S(coord, "id"), RequestTaskOptions{Profile: "verify", Limits: DefaultLimits()}); e == nil {
		t.Fatal("worker staged its own gate")
	}
	bin := filepath.Join(cfg.Home, "verification", pid)
	check(os.MkdirAll(bin, 0700))
	check(os.WriteFile(filepath.Join(bin, "run"), []byte("#!/bin/sh\ntest -f compare.go || exit 2\necho PASS \"$1\"\n"), 0700))
	list := func() Rows { ts, e := store.ListTasks(cid); check(e); return ts }
	stage := func(role string) Row {
		t.Helper()
		state, e := store.reconcileCollectionBatched(cid, s.stageVerification)
		check(e)
		if state != "RUNNING" {
			t.Fatalf("expected pending %s, got %s", role, state)
		}
		for _, task := range list() {
			if S(task, "profile") == role && S(task, "status") == TaskReady {
				return task
			}
		}
		t.Fatalf("missing %s", role)
		return nil
	}
	complete := func(task Row, fail bool) {
		t.Helper()
		tid := S(task, "id")
		task, a, e := store.ClaimTask(tid, 3)
		check(e)
		if a == nil {
			t.Fatal("claim refused")
		}
		_, e = s.Workspace.PrepareTask(p, c, task)
		check(e)
		task, e = store.GetTask(tid)
		check(e)
		plan, e := taskVerificationPlan(task)
		check(e)
		if plan.Head != head || plan.Level != "strict" || plan.Checks["boundary:50000"] == "" || plan.Checks["reject_change"] == "" {
			t.Fatal(plan)
		}
		if plan.Reuse != nil {
			envelope, e := BuildTaskEnvelope(store, p, c, task, a)
			check(e)
			if !strings.Contains(envelope, `"eligible": [`) || !strings.Contains(envelope, `"hypothesis": {`) || strings.Contains(envelope, `"hypotheses": [`) || strings.Contains(envelope, `"probes": [`) || strings.Contains(envelope, `\"generation\"`) {
				t.Fatal("expected the plan and source claims once in the verifier envelope")
			}
		}
		if _, e = store.SubmitResult(tid, Row{"status": "complete", "verdict": "pass", "receipts": []any{}}); e == nil {
			t.Fatal("injected receipts accepted")
		}
		var probes []Probe
		for k, v := range plan.Checks {
			if plan.Reuse != nil && plan.Reuse.Eligible[k].Check != "" {
				continue
			}
			probes = append(probes, Probe{k, "project", k, v, "matches the independent oracle"})
		}
		proposal := Row{"status": "complete", "verdict": "pass", "probes": probes}
		if S(task, "profile") == "challenge" {
			proposal["hypotheses"] = fixtureHypotheses(probes)
		}
		if plan.Reuse != nil {
			proposal["reviewed_challenge"] = plan.Reuse.Task
		}
		if fail {
			proposal = Row{"status": "complete", "verdict": "fail", "summary": "optional context omitted", "findings": []string{"fixture exceeded parameter budget"}}
		}
		current, e := store.SubmitResult(tid, proposal)
		check(e)
		check(s.finishVerification(p, current, a, true))
		if _, e = store.SubmitResult(tid, proposal); e == nil {
			t.Fatal("overwrote completed receipt")
		}
		check(store.FinishAttempt(S(a, "id"), AttemptSucceeded, nil, nil, "", ""))
	}
	challenge := stage("challenge")
	complete(challenge, false)
	if requireVerifiedHead(c, list(), head) == nil {
		t.Fatal("challenge alone was sufficient")
	}
	verify := stage("verify")
	complete(verify, false)
	state, e := store.reconcileCollectionBatched(cid, s.stageVerification)
	check(e)
	tasks := list()
	if state != "COMPLETE" {
		t.Fatalf("got %s: %+v", state, decideVerification(c, tasks))
	}
	check(requireVerifiedHead(c, tasks, head))
	summary := verificationSummary(c, tasks)
	if I(summary, "verifier_executions") != 1 || I(summary, "reviewed_from_challenge") != 3 {
		t.Fatal(summary)
	}
	for _, field := range []string{"reviewed_challenge", "sha256"} {
		changed := list()
		for _, row := range changed {
			r := M(row, "result")
			if field == "reviewed_challenge" && S(row, "id") == S(verify, "id") {
				delete(r, field)
			}
			if field == "sha256" && S(row, "id") == S(challenge, "id") {
				r["receipts"].([]any)[0].(map[string]any)[field] = strings.Repeat("a", 64)
			}
		}
		if requireVerifiedHead(c, changed, head) == nil {
			t.Fatal("accepted substituted challenge evidence", field)
		}
	}
	tampered := list()
	for _, row := range tampered {
		if S(row, "id") == S(challenge, "id") {
			r := M(row, "result")
			r["hypotheses"].([]any)[0].(map[string]any)["trigger"] = "changed after execution"
		}
	}
	if requireVerifiedHead(c, tampered, head) == nil {
		t.Fatal("changed challenge accepted")
	}
	if requireVerifiedHead(c, tasks, "other") == nil {
		t.Fatal("reused evidence on another commit")
	}
	if !strings.Contains(BuildPullRequestBody(c, tasks, head), "Integrated verification passed") {
		t.Fatal("missing PR proof")
	}
	// Exercise the real plan consumer with an in-process provider and no network.
	svc := &Service{store: store, cfg: cfg}
	fixture := &deliverFixture{store: store, project: p, collection: c, integrationName: S(c, "integration_branch")}
	push := ""
	installDeliverSeams(t, &deliverProvider{order: &[]string{}}, func(_ context.Context, _, _, refspec string) error { push = refspec; return nil })
	_, e = svc.CollectionPRDeliver(context.Background(), CollectionPRDeliverInput{PlanID: planForFixture(t, fixture, head), Reason: "test"})
	check(e)
	if push != head+":refs/heads/"+fixture.integrationName {
		t.Fatal(push)
	}
	if S(verificationSummary(c, tasks), "state") != "passed" {
		t.Fatal("missing verification summary")
	}
	for _, task := range tasks {
		if S(task, "id") == S(verify, "id") {
			delete(M(task, "result"), "receipts")
		}
	}
	if requireVerifiedHead(c, tasks, head) == nil {
		t.Fatal("missing receipts allowed")
	}
	// A real operator revision survives the OPEN -> SATISFIED transition.
	// Keep the same Git head to isolate generation and evidence invalidation.
	_, rc, e := store.RequestCollectionRevision(cid, "Finding: Duplicate records from competing writers")
	check(e)
	fix, _, e := store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: "implement", Title: "Correct duplicate writes", Objective: "Apply revision"})
	check(e)
	_, _, e = store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: "review", Title: "Review duplicate fix", Objective: "Check revision", DependsOn: []string{S(fix, "id")}, AttachReviewVerifies: true})
	check(e)
	check(store.Mutate("UPDATE tasks SET status='COMPLETE', result_json='{\"verdict\":\"pass\"}' WHERE status!='COMPLETE' AND collection_id="+SQLLiteral(cid), "revision fixture"))
	if requireVerifiedHead(c, list(), head) == nil {
		t.Fatal("reused pre-revision proof")
	}
	challenge = stage("challenge")
	revised, e := taskVerificationPlan(challenge)
	check(e)
	group := "revision:" + S(rc, "id") + ":1"
	if len(revised.Revisions) != 1 || revised.Revisions[group].Source != S(rc, "id") || len(revised.Variations) != 0 {
		t.Fatal(revised)
	}
	complete(challenge, false)
	verify = stage("verify")
	replay, e := taskVerificationPlan(verify)
	check(e)
	if replay.Variations[group+":variation"].Target == "" {
		t.Fatal("missing pinned variation", replay)
	}
	complete(verify, false)
	if got := verificationSummary(c, list()); I(got, "verifier_executions") != 2 || I(got, "reviewed_from_challenge") < 1 {
		t.Fatal(got)
	}
	check(requireVerifiedHead(c, list(), head))
	state, e = store.reconcileCollectionBatched(cid, s.stageVerification)
	check(e)
	if state != "COMPLETE" {
		t.Fatal(state)
	}
	// Different review result, same commit. Never reuse evidence after a revision.
	check(store.Mutate("UPDATE tasks SET result_json='{\"verdict\":\"pass\",\"summary\":\"revised\"}' WHERE id="+SQLLiteral(S(review, "id")), "revision"))
	challenge = stage("challenge")
	complete(challenge, true)
	repair := stage("implement")
	if !strings.Contains(S(repair, "objective"), "optional context omitted") {
		t.Fatal(repair)
	}
	// Only this disposable Git fixture is modified. A later commit cannot
	// be accepted, even if a caller still has the previous successful plan.
	gitTest(t, root, "commit", "--allow-empty", "-m", "unverified change")
	before := gitTest(t, repo, "rev-parse", "main")
	if _, e = s.Workspace.AcceptCollection(p, c, "main", false); e == nil || !strings.Contains(e.Error(), "verification") {
		t.Fatalf("accepted unverified commit: %v", e)
	}
	if gitTest(t, repo, "rev-parse", "main") != before {
		t.Fatal("moved base after refusal")
	}
	memories, e := store.ListMemories(pid, "", "")
	check(e)
	// The operator's duplicate report and the later failed boundary probe
	// teach distinct patterns. Neither should copy the raw report.
	sources := map[string]bool{}
	for _, memory := range memories {
		if S(memory, "kind") != "verification_pattern" || strings.Contains(S(memory, "text"), "Duplicate records from competing writers") {
			t.Fatal(memory)
		}
		sources[S(memory, "task_id")] = true
	}
	if len(memories) != 2 || !sources[S(rc, "id")] || !sources[S(challenge, "id")] {
		t.Fatal(memories)
	}
}

func TestVerificationRepairBudgetAndLegacy(t *testing.T) {
	c := Row{"verification_level": "auto"}
	tasks := Rows{{"id": "T-first", "profile": "implement", "status": TaskComplete}}
	for i := 0; i <= verificationRepairs; i++ {
		p := VerificationPlan{Generation: verificationGeneration(tasks), Head: "pinned", Level: "standard", Checks: map[string]string{"behavior": "check"}}
		tasks = append(tasks, Row{"id": "T-gate", "profile": "verify", "status": TaskComplete, "base_commit": "pinned", "reason": JSONDumps(p), "result": Row{"verdict": "fail"}})
		d := decideVerification(c, tasks)
		if (i < verificationRepairs) != d.pending() {
			t.Fatalf("%d: %+v", i, d)
		}
		if i < verificationRepairs {
			tasks = append(tasks, Row{"id": MakeID("T"), "profile": "implement", "status": TaskComplete})
		}
	}
	if !strings.Contains(decideVerification(c, tasks).blocked, "repair limit") {
		t.Fatal("unbounded repairs")
	}
	if err := requireVerifiedHead(Row{}, tasks, "legacy"); err != nil {
		t.Fatal(err)
	}
}

func TestBasicVerificationExecutesWithoutHarness(t *testing.T) {
	store, w, p, c, _, _, head := prepareWorkspaceTask(t, "implement")
	pid, cid := S(p, "id"), S(c, "id")
	plan := verificationPlan("fix typo", "auto", []string{"README.md"}, "", nil)
	plan.Generation = "docs"
	plan.Head = head
	gate, _, e := store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: cid, Profile: "verify", Title: "Basic verification", Objective: "Check docs", Reason: JSONDumps(plan), BaseCommit: head})
	if e != nil {
		t.Fatal(e)
	}
	s := Scheduler{Cfg: w.Cfg, Store: store, Workspace: w}
	s.ExecuteTask(S(gate, "id"))
	result, e := store.GetTask(S(gate, "id"))
	if e != nil || S(result, "status") != TaskComplete || !verifiedResult(result, plan) {
		t.Fatal(result, e)
	}
	if _, _, e = store.RequestTask(S(gate, "id"), RequestTaskOptions{Profile: "implement", Limits: DefaultLimits()}); e == nil {
		t.Fatal("worker delegated from scheduler role")
	}
}
