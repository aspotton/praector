package praector

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Pytest exits before executing either case if a node is missing. No order
// of the two selectors may turn that usage error into a failed regression.
func TestManagedProbeFailureAttribution(t *testing.T) {
	if exec.Command("python3", "-c", "import pytest").Run() != nil {
		t.Skip("pytest unavailable")
	}
	s, project, head := managedProbeFixture(t)
	plan := VerificationPlan{Contract: 3, Level: "standard", Head: head, Generation: "g", Checks: map[string]string{"a": "one", "b": "two"}}
	task := Row{"id": "T-py", "base_commit": head, "profile": "verify", "reason": JSONDumps(plan)}
	for i, tc := range []struct{ first, second, status, failed string }{
		{"yes", "missing", "unconfirmed", ""},
		{"missing", "yes", "unconfirmed", ""},
		{"yes", "setup", "unavailable", ""},
		{"yes", "fail", "failed", "b"},
		{"no", "fail", "failed", "b"},
	} {
		ps := []Probe{{"a", "pytest", "test_case.py::test_" + tc.first, "first", "ok"}, {"b", "pytest", "test_case.py::test_" + tc.second, "second", "ok"}}
		rs, err := s.runProbes(project, task, Row{"id": "A", "attempt_no": i + 1}, ps, nil)
		if err == nil {
			t.Fatalf("%+v unexpectedly passed", tc)
		}
		raw, e := os.ReadFile(filepath.Join(s.Cfg.ArtifactsDir("T-py", i+1), "probe-001.json"))
		if e != nil || S(JSONMap(string(raw)), "status") != tc.status {
			t.Errorf("%+v: log status %s, %v", tc, S(JSONMap(string(raw)), "status"), e)
		}
		if tc.failed == "" {
			if len(rs) != 0 {
				t.Errorf("%+v: falsely attributed an aborted run: %+v", tc, rs)
			}
		} else if len(rs) != 1 || rs[0].Check != tc.failed || rs[0].Status != "failed" {
			t.Errorf("%+v: lost failure: %+v", tc, rs)
		}
	}
}

// Persist the actual scheduler verdict. Only a named failure can become
// mandatory on subsequent repairs. A retry must preserve the pinned plan.
func TestVerificationFailureAndRetry(t *testing.T) {
	s, fixture, head := managedProbeFixture(t)
	store, cfg := newFakeStore(t)
	s.Store, s.Cfg = store, cfg
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	project, err := store.RegisterProject(testProjectConfig(S(fixture, "root_path")))
	check(err)
	pid := S(project, "id")
	c, _, err := store.createWithVerification(pid, "Verify", "Exercise the tool", "Plan", "auto")
	check(err)
	plan := VerificationPlan{Contract: 3, Head: head, Level: "standard", Generation: "g", Checks: map[string]string{"behavior": "one", "compatibility": "two"}}
	task, _, err := store.CreateTask(CreateTaskOptions{ProjectID: pid, CollectionID: S(c, "id"), Profile: "verify", Title: "Gate", Objective: "Verify", BaseCommit: head, Reason: JSONDumps(plan), WorkspaceMode: "collection"})
	check(err)
	for _, target := range []string{"./missing::TestOther", ".::TestMissing", ".::TestSkip", ".::TestFail"} {
		tid := S(task, "id")
		check(store.SetTaskWorkspace(tid, nil, nil, nil, &head))
		check(store.SetTaskStatus(tid, TaskRunning, "test"))
		ps := []Probe{{"behavior", "go", ".::TestPass", "first", "ok"}, {"compatibility", "go", target, "second", "ok"}}
		current, err := store.SubmitResult(tid, Row{"status": "complete", "verdict": "pass", "probes": ps})
		check(err)
		runErr := s.finishVerification(project, current, Row{"id": "A", "attempt_no": 1}, true)
		got, err := store.GetTask(tid)
		check(err)
		r := M(got, "result")
		findings := revisionFindings(Rows{got})
		if target == ".::TestFail" {
			check(runErr)
			f := findings["revision:"+tid+":1"]
			if S(got, "status") != TaskComplete || S(r, "verdict") != "fail" || f.FailedProbe == nil || f.FailedProbe.Target != target {
				t.Fatalf("lost real failure: %+v", r)
			}
			continue
		}
		if runErr == nil || S(got, "status") != TaskFailed || S(r, "verdict") != "" || len(findings) > 0 || !strings.Contains(S(r, "summary"), "probe-") {
			t.Fatalf("%s triggered a repair or lost diagnostics: %+v", target, r)
		}
		task, err = store.RetryFailedTask(tid, "correct test selection")
		check(err)
		if S(task, "reason") != JSONDumps(plan) || S(task, "base_commit") != head {
			t.Fatal("retry changed the candidate or verification contract")
		}
	}
}

func TestVerificationFailureSignals(t *testing.T) {
	const summary = "==== short test summary info ====\n"
	for _, tc := range []struct {
		runner, target, output string
		exit                   int
		status                 string
	}{
		{"go", ".::TestOne", `{"Action":"fail","Package":"pkg"}`, 1, "unavailable"},
		{"go", ".::TestOne", `{"Action":"fail","Test":"TestOne/sub"}`, 1, "failed"},
		{"go", ".::TestOne/sub", `{"Action":"fail","Test":"TestOne"}`, 1, "unavailable"},
		{"go", ".::TestOne", `{"Action":"fail","Test":"TestOne"}`, 0, "unconfirmed"},
		{"pytest", "a.py::test_f", summary + "FAILED a.py::test_f[1] - assert False", 1, "failed"},
		{"pytest", "a.py::test_f", "FAILED a.py::test_f\n" + summary + "ERROR a.py::test_g", 1, "unavailable"},
		{"pytest", "a.py::test_f", summary + "FAILED a.py::test_f", 2, "unavailable"},
		{"pytest", "a.py::test_f", "no tests ran", 5, "unconfirmed"},
		{"project", "check", "PASS check", 0, "passed"},
		{"project", "check", "FAIL check", 1, "failed"},
		{"project", "check", "FAIL other", 1, "unavailable"},
		{"project", "check", "unknown check", 1, "unavailable"},
	} {
		status, i := probeBatch{0}.outcome([]Probe{{Runner: tc.runner, Target: tc.target}}, []byte(tc.output), tc.exit)
		if status != tc.status || (status == "failed" && i != 0) {
			t.Errorf("%+v: got %s, index %d", tc, status, i)
		}
	}
}
