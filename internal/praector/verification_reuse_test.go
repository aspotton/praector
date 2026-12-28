package praector

import (
	"strings"
	"testing"
)

func TestVerificationSelectiveReplay(t *testing.T) {
	checks := []string{"behavior", "invariant", "overlap", "T-example:qa_directive:0", "boundary:200", "preserve_equivalence", "reject_change"}
	p := VerificationPlan{Contract: 3, Generation: "g", Head: "h", Level: "critical", Checks: map[string]string{}}
	var probes []Probe
	var receipts []Receipt
	for _, k := range checks {
		p.Checks[k] = "required"
		probe := Probe{k, "project", k, "exercise " + k, "expected"}
		probes = append(probes, probe)
		receipts = append(receipts, Receipt{Probe: probe, Commit: "h", Attempt: "A", Digest: strings.Repeat("f", 64)})
	}
	source := Row{"id": "T", "profile": "challenge", "base_commit": "h", "reason": JSONDumps(p), "result": Row{"attempt_id": "A", "receipts": receipts}}
	v, err := verifierPlan(source)
	if err != nil || v.Reuse == nil || len(v.Reuse.Eligible) != 3 {
		t.Fatal(v, err)
	}
	task := Row{"profile": "verify", "base_commit": "h", "reason": JSONDumps(v)}
	fresh := append([]Probe{}, probes[:4]...)
	r := Row{"verdict": "pass", "probes": fresh}
	for _, ack := range []string{"", "T-elsewhere"} {
		r["reviewed_challenge"] = ack
		if _, e := proposedChecks(task, r); e == nil {
			t.Fatal("unacknowledged reuse", ack)
		}
	}
	r["reviewed_challenge"] = "T"
	for i := range fresh {
		r["probes"] = append(append([]Probe{}, fresh[:i]...), fresh[i+1:]...)
		if _, e := proposedChecks(task, r); e == nil {
			t.Fatal("omitted mandatory run", fresh[i].Check)
		}
	}
	r["probes"] = fresh
	if q, e := proposedChecks(task, r); e != nil || len(q.probes) != 4 {
		t.Fatal(q, e)
	}
	fresh[0].Target = probes[4].Target
	if _, e := proposedChecks(task, r); e == nil {
		t.Fatal("counted one target twice")
	}
	r["probes"] = probes
	delete(r, "reviewed_challenge")
	if q, e := proposedChecks(task, r); e != nil || len(q.probes) != 7 {
		t.Fatal("full rerun must remain available", e)
	}
	r["probes"] = probes[:5]
	r["reviewed_challenge"] = "T"
	if q, e := proposedChecks(task, r); e != nil || len(q.probes) != 5 {
		t.Fatal("extra independent check", e)
	}
	v.Reuse.Attempt = "new"
	if matchingChallenge(source, v) {
		t.Fatal("substituted source attempt")
	}
	v.Reuse.Attempt = "A"
	v.Reuse.Eligible["invariant"] = probes[1]
	task["reason"] = JSONDumps(v)
	if _, e := proposedChecks(task, r); e == nil || matchingChallenge(source, v) {
		t.Fatal("invariant cannot be reused")
	}
	if !mustRepeat(Probe{Check: "revision:T:1:variation"}) {
		t.Fatal("skipped variation")
	}
}
