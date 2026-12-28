package praector

import (
	"strings"
	"testing"
)

func fixtureHypotheses(probes []Probe) []Hypothesis {
	var claims []Hypothesis
	for _, p := range probes {
		claims = append(claims, Hypothesis{Check: p.Check, Invariant: "all results retained", Trigger: p.Scenario, Path: "lookup via " + p.Target, Observable: p.Expected, Before: "original reproducer described by operator"})
	}
	return claims
}

func TestVerificationHypothesisCoverage(t *testing.T) {
	p := VerificationPlan{Contract: verificationContract, Level: "strict", Generation: "g", Head: "h", Checks: map[string]string{"a": "order", "b": "capacity"}}
	task := Row{"profile": "challenge", "base_commit": p.Head, "reason": JSONDumps(p)}
	probes := []Probe{{"a", "go", ".::TestLookup/order", "unordered input", "sorted"}, {"b", "go", ".::TestLookup/limit", "extra row", "complete"}}
	claims := fixtureHypotheses(probes)
	r := Row{"verdict": "pass", "probes": probes, "hypotheses": claims}
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []any{nil, []string{"I checked everything"}, claims[:1], []Hypothesis{claims[0], claims[0]}} {
		r["hypotheses"] = bad
		if _, err := proposedChecks(task, r); err == nil {
			t.Fatal(bad)
		}
	}
	for _, change := range []func(*Hypothesis){
		func(h *Hypothesis) { h.Check = "unknown" }, func(h *Hypothesis) { h.Invariant = "" }, func(h *Hypothesis) { h.Path = " " }, func(h *Hypothesis) { h.Trigger = "" }, func(h *Hypothesis) { h.Observable = strings.Repeat("a", 4097) }, func(h *Hypothesis) { *h = claims[0]; h.Check = "b" },
	} {
		bad := claims[1]
		change(&bad)
		r["hypotheses"] = []Hypothesis{claims[0], bad}
		if _, err := proposedChecks(task, r); err == nil {
			t.Fatal(bad)
		}
	}
	r["hypotheses"] = []string{"old claim"}
	p.Contract = 0
	task["reason"] = JSONDumps(p)
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal("frozen legacy plan", err)
	}
	p.Contract = 99
	task["reason"] = JSONDumps(p)
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("unknown contract")
	}
}

func TestVerificationDistinctCases(t *testing.T) {
	p := VerificationPlan{Contract: verificationContract, Checks: map[string]string{"a": "order", "b": "capacity"}}
	for _, tc := range []struct {
		runner, first, second string
		valid                 bool
	}{
		{"project", "same", "same", false},
		{"go", "./a::TestX", "./a/./::TestX", false},
		{"go", ".::TestX", ".::TestX/sub/one", false},
		{"go", ".::TestX/sub/one", ".::TestX/sub", false},
		{"go", ".::TestX/one", ".::TestX/two", true},
		{"go", ".::TestX/.*", ".::TestY", false},
		{"pytest", "test_x.py::test_a[one]", "./test_x.py::test_a", false},
		{"pytest", "test_x.py::test_a[one]", "test_x.py::test_a[two]", true},
	} {
		probes := []Probe{{"a", tc.runner, tc.first, "trigger", "result"}, {"b", tc.runner, tc.second, "trigger", "result"}}
		if err := validateChecks(p, probes); (err == nil) != tc.valid {
			t.Fatal(tc, err)
		}
	}
}
