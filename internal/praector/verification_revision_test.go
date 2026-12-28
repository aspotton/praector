package praector

import (
	"strings"
	"testing"
)

func TestVerificationRevisionInputs(t *testing.T) {
	reason := "# Review\r\n### 1. Competing writers\r\n1. enqueue\r\n2. release\r\n```text\r\n### 3. example\r\n```\r\n### 2. Wrong source\r\n## Smaller corrections\r\n- **Frozen clock.** Restore time\r\n- **Stale cache.** Race\r\n## Handoff\r\n- run all"
	findings := splitRevisionFindings(reason)
	if len(findings) != 4 || !strings.Contains(findings[0], "release") || strings.Contains(findings[3], "Handoff") {
		t.Fatal(findings)
	}
	for text, n := range map[string]int{"Recover jobs": 1, "1) One\n2) Two": 2, "- One\n- Two": 2, "Finding: A\nFinding 2: B": 2} {
		if len(splitRevisionFindings(text)) != n {
			t.Fatal(text)
		}
	}
	rc := Row{"profile": "coordinator", "title": acceptanceRevisionTitle, "status": TaskComplete, "id": "T-rev", "reason": reason}
	tasks := Rows{
		{"profile": "implement", "status": TaskComplete, "id": "T-impl"},
		{"profile": "coordinator", "title": coordinatorAttentionTitle, "status": TaskComplete, "reason": "ignore"},
		{"profile": "coordinator", "title": acceptanceRevisionTitle, "status": TaskSuperseded, "reason": "ignore"},
		rc,
	}
	p := verificationPlan("Amend", "auto", []string{"README.md"}, "", tasks)
	if len(p.Revisions) != 4 || len(p.Checks) != 7 || p.Level != "strict" {
		t.Fatal(p)
	}
	if b := verificationPlan("Amend", "basic", nil, "", tasks); len(b.Checks) != 0 || b.Level != "basic" {
		t.Fatal(b)
	}
	g := verificationGeneration(tasks)
	rc["reason"] = "A new operator concern"
	if g == verificationGeneration(tasks) || g == verificationGeneration(tasks[:3]) {
		t.Fatal("revision did not change proof")
	}
	if d := decideVerification(Row{}, tasks); d.generation != "" {
		t.Fatal("changed legacy rules")
	}
}

func TestVerificationRevisionVariation(t *testing.T) {
	fail := Row{"profile": "challenge", "status": TaskComplete, "id": "T-fail", "base_commit": "rejected", "result": Row{"verdict": "fail", "findings": []string{"a replay dropped an item in a downstream caller"}, "receipts": []Receipt{{Status: "failed", Commit: "rejected", Probe: Probe{Runner: "go", Target: ".::TestReplay"}}}}}
	p := verificationPlan("Amend", "standard", nil, "", Rows{fail})
	p.Generation, p.Head = "g", "fixed"
	group := "revision:T-fail:1"
	if p.Revisions[group].FailedCommit != "rejected" || p.Level != "strict" {
		t.Fatal(p)
	}
	var probes []Probe
	index := map[string]int{}
	for k, d := range p.Checks {
		index[k] = len(probes)
		probes = append(probes, Probe{k, "project", k, d, "restores state"})
	}
	probes[index["behavior"]].Runner = "go"
	probes[index["behavior"]].Target = ".::TestReplay"
	r := Row{"verdict": "pass", "probes": probes}
	task := Row{"profile": "challenge", "base_commit": p.Head, "reason": JSONDumps(p), "result": r}
	claims := fixtureHypotheses(probes)
	r["hypotheses"] = claims
	initial, variant, caller := index[group+":regression"], index[group+":variation"], index[group+":caller"]
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("omitted failed commit")
	}
	claims[initial].Before = "Prior TestReplay failed on rejected"
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal(err)
	}
	probes[index["behavior"]].Target = ".::TestDifferent"
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("dropped the failing test")
	}
	probes[index["behavior"]].Target = ".::TestReplay"
	for _, change := range []func([]Hypothesis){
		func(h []Hypothesis) { h[initial].Before = "" },
		func(h []Hypothesis) { h[variant].Trigger = h[initial].Trigger },
		func(h []Hypothesis) { h[caller].Path = h[initial].Path },
	} {
		bad := append([]Hypothesis(nil), claims...)
		change(bad)
		r["hypotheses"] = bad
		if _, err := proposedChecks(task, r); err == nil {
			t.Fatal("accepted weak coverage")
		}
	}
	r["hypotheses"] = claims
	task["id"] = "T-source"
	r["attempt_id"] = "A"
	var rs []Receipt
	for i, probe := range probes {
		rs = append(rs, Receipt{Probe: probe, Hypothesis: &claims[i], Commit: p.Head, Attempt: "A"})
	}
	r["receipts"] = rs
	v, err := verifierPlan(task)
	if err != nil {
		t.Fatal(err)
	}
	verify := Row{"profile": "verify", "base_commit": p.Head, "reason": JSONDumps(v)}
	other := append([]Probe(nil), probes...)
	proposal := Row{"verdict": "pass", "probes": other}
	if _, err = proposedChecks(verify, proposal); err != nil || !matchingChallenge(task, v) {
		t.Fatal(err)
	}
	other[variant].Target = "substitution"
	if _, err = proposedChecks(verify, proposal); err == nil {
		t.Fatal("substituted selector")
	}
	v.Variations[group+":variation"] = other[variant]
	if matchingChallenge(task, v) {
		t.Fatal("substituted plan")
	}
	other[variant] = probes[variant]
	other[caller].Scenario = other[initial].Scenario
	if _, err = proposedChecks(verify, proposal); err == nil {
		t.Fatal("repeated scenario")
	}
}

func TestVerificationAdaptiveFindings(t *testing.T) {
	for _, tc := range []struct{ text, suffixes string }{
		{"Fix label spelling", "regression"},
		{"High: stale cache entry", "regression,variation"},
		{"Malformed date rejected", "regression,control"},
		{"Shared parser", "regression,caller"},
		{"Authorization rejects shared clients", "regression,variation,control,caller"},
	} {
		f := RevisionFinding{Finding: tc.text}
		if got := strings.Join(f.cases(), ","); got != tc.suffixes {
			t.Errorf("%s: %s", tc.text, got)
		}
	}
	p := VerificationPlan{Contract: 3, Level: "standard", Generation: "g", Head: "h", Checks: map[string]string{"behavior": "run"}}
	p.addRevisions(map[string]RevisionFinding{"revision:T:1": {Source: "T", Finding: "Fix label spelling"}})
	if len(p.Checks) != 2 || p.Level != "standard" {
		t.Fatal(p)
	}
	r := Row{"verdict": "pass", "probes": []Probe{{"behavior", "go", ".::TestFeature", "normal", "ok"}, {"revision:T:1:regression", "go", ".::TestLabel", "typo", "correct"}}}
	task := Row{"profile": "verify", "base_commit": "h", "reason": JSONDumps(p)}
	if _, err := proposedChecks(task, r); err != nil {
		t.Fatal(err)
	}
	p.Contract = 2
	task["reason"] = JSONDumps(p)
	if _, err := proposedChecks(task, r); err == nil {
		t.Fatal("weakened frozen v2 revision")
	}
}
