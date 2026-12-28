package praector

import (
	"os/exec"
	"reflect"
	"testing"
)

func TestVerificationBatchRules(t *testing.T) {
	probes := []Probe{
		{"a", "go", "./pkg::TestA", "input", "ok"},
		{"other", "go", "./different::TestB", "input", "ok"},
		{"b", "go", "./pkg::TestB", "input", "ok"},
		{"invariant", "go", "./pkg::TestC", "input", "ok"},
		{"opt", "go", "./pkg::TestD", "input", "ok"},
		{"prior", "go", "./pkg::TestE", "input", "ok"},
		{"child1", "go", "./pkg::TestCase/one", "input", "ok"},
		{"child2", "go", "./pkg::TestCase/two", "input", "ok"},
		{"different", "go", "./pkg::TestCase2/three", "input", "ok"},
		{"p1", "project", "one", "input", "ok"},
		{"p2", "project", "two", "input", "ok"},
	}
	plan := VerificationPlan{Contract: 3, Revisions: map[string]RevisionFinding{"group": {FailedProbe: &probes[5]}}}
	b, err := probeBatches(plan, Row{"isolate": []string{"opt"}}, probes)
	if err != nil || !reflect.DeepEqual(b, []probeBatch{{0, 2}, {1}, {3}, {4}, {5}, {6, 7}, {8}, {9}, {10}}) {
		t.Fatal(b, err)
	}
	if _, err := probeBatches(plan, Row{"isolate": []string{"unknown"}}, probes); err == nil {
		t.Fatal("ignored isolation request")
	}
	plan.Contract = 2
	b, err = probeBatches(plan, Row{}, probes)
	if err != nil || len(b) != len(probes) {
		t.Fatal("legacy batching", err, b)
	}
}

func TestManagedProbeBatches(t *testing.T) {
	s, project, head := managedProbeFixture(t)
	plan := VerificationPlan{Contract: 3, Level: "standard", Head: head, Generation: "g", Checks: map[string]string{"a": "one", "b": "two"}}
	task := Row{"id": "T-batch", "base_commit": head, "current_head": head, "profile": "verify", "reason": JSONDumps(plan)}
	for i, tc := range []struct{ runner, a, b, want string }{
		{"go", ".::TestPass", ".::TestOther", "passed"},
		{"go", ".::TestPass/one.two", ".::TestPass/three", "passed"},
		{"go", ".::TestPass", ".::TestMissing", "unconfirmed"},
		{"go", ".::TestPass", ".::TestSkip", "unconfirmed"},
		{"go", ".::TestPass", ".::TestFail", "failed"},
		{"pytest", "test_case.py::test_parameter[1]", "test_case.py::test_parameter[2]", "passed"},
		{"pytest", "test_case.py::test_yes", "test_case.py::test_no", "unconfirmed"},
	} {
		if tc.runner == "pytest" && exec.Command("python3", "-c", "import pytest").Run() != nil {
			continue
		}
		probes := []Probe{{"a", tc.runner, tc.a, "input 1", "ok"}, {"b", tc.runner, tc.b, "input 2", "ok"}}
		r := Row{"probes": probes, "verdict": "pass"}
		task["result"] = r
		rs, err := s.runProbes(project, task, Row{"id": "A", "attempt_no": i + 1}, probes, nil)
		if tc.want != "passed" {
			if err == nil || len(rs) != 1 || rs[0].Check != "b" || rs[0].Status != tc.want {
				t.Fatal(tc, err, rs)
			}
			continue
		}
		if err != nil || len(rs) != 2 || rs[0].Artifact != rs[1].Artifact || rs[0].Digest != rs[1].Digest {
			t.Fatal(tc, err, rs)
		}
		r["attempt_id"], r["receipts"] = "A", rs
		if !verifiedResult(task, plan) {
			t.Fatal("rejected complete batch", tc)
		}
		r["isolate"] = []string{"b"}
		if verifiedResult(task, plan) {
			t.Fatal("reused batch despite isolation")
		}
		delete(r, "isolate")
		rs[1].Digest = "1111111111111111111111111111111111111111111111111111111111111111"
		if verifiedResult(task, plan) {
			t.Fatal("accepted conflicting batch receipts")
		}
	}
}
