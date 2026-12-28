package praector

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The verifier may rely on a reviewed subset of this exact challenge. Keep
// the original receipts on their owning attempt, never mint synthetic passes.
type ChallengeProof struct {
	Task     string           `json:"task"`
	Attempt  string           `json:"attempt"`
	Digest   string           `json:"receipts_sha256"`
	Eligible map[string]Probe `json:"eligible"`
}

// Never reuse a previously failed selector, even if the challenger chose
// that selector for a different check on the repaired candidate.
func failedSelections(plan VerificationPlan) map[string]bool {
	failed := map[string]bool{}
	for _, f := range plan.Revisions {
		if f.FailedProbe != nil {
			key, _ := f.FailedProbe.selection()
			failed[key] = true
		}
	}
	return failed
}

func mustRepeat(p Probe) bool {
	switch p.Check {
	case "behavior", "invariant", "overlap", "shutdown", "cache_freshness", "atomicity", "recovery", "mode_isolation":
		return true
	}
	return strings.Contains(p.Check, ":qa_directive:") || strings.HasSuffix(p.Check, ":variation")
}

// Called with the successful, already validated challenge by staging and by
// every terminal decision. Binding the full receipt set also detects a change
// in the source attempt, test descriptions or recorded hypotheses.
func verifierPlan(t Row) (VerificationPlan, error) {
	p, err := taskVerificationPlan(t)
	if err != nil || S(t, "profile") != "challenge" || len(p.Variations) > 0 || p.Reuse != nil {
		return p, errors.New("invalid source challenge")
	}
	p.Variations, err = challengeVariations(t, p)
	if err != nil || p.Contract != verificationContract {
		return p, err
	}
	r := M(t, "result")
	var receipts []Receipt
	if err = json.Unmarshal([]byte(JSONDumps(r["receipts"])), &receipts); err != nil || len(receipts) != len(p.Checks) || S(t, "id") == "" || S(r, "attempt_id") == "" {
		return p, errors.New("missing challenge receipts")
	}
	proof := &ChallengeProof{Task: S(t, "id"), Attempt: S(r, "attempt_id"), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(JSONDumps(receipts)))), Eligible: map[string]Probe{}}
	failed := failedSelections(p)
	for _, x := range receipts {
		key, _ := x.Probe.selection()
		if !mustRepeat(x.Probe) && !failed[key] {
			proof.Eligible[x.Check] = x.Probe
		}
	}
	if len(proof.Eligible) > 0 {
		p.Reuse = proof
	}
	return p, nil
}

// The verifier names only the probes it wants to execute. Reconstruct the
// complete set for validation so reuse cannot bypass selector uniqueness,
// revision controls or failed-selector replay.
func reviewedCoverage(plan VerificationPlan, role string, r Row, probes []Probe) ([]Probe, error) {
	ref := plan.Reuse
	ack := S(r, "reviewed_challenge")
	if ref == nil {
		if ack != "" {
			return nil, errors.New("no challenge evidence available for reuse")
		}
		return probes, nil
	}
	if plan.Contract != verificationContract || role != "verify" || !plan.needsChallenge() || ref.Task == "" || ref.Attempt == "" || len(ref.Digest) != 64 {
		return nil, errors.New("invalid challenge evidence reference")
	}
	if ack != "" && ack != ref.Task {
		return nil, errors.New("incorrect reviewed_challenge task ID")
	}
	run := map[string]bool{}
	for _, p := range probes {
		run[p.Check] = true
	}
	all := probes
	failed := failedSelections(plan)
	for check, p := range ref.Eligible {
		key, _ := p.selection()
		if check != p.Check || plan.Checks[check] == "" || mustRepeat(p) || failed[key] {
			return nil, fmt.Errorf("invalid reuse for %s", check)
		}
		if run[check] {
			continue
		}
		if ack == "" {
			return nil, fmt.Errorf("run %s or acknowledge its evidence with reviewed_challenge %s", check, ref.Task)
		}
		all = append(all, p)
	}
	return all, nil
}
