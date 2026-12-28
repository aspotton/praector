package praector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The check is a one-to-one foreign key into the challenge's probes. The
// scheduler copies this claim beside the selected test in the receipt and log.
type Hypothesis struct {
	Check      string `json:"check"`
	Invariant  string `json:"invariant"`
	Trigger    string `json:"trigger"`
	Path       string `json:"path"`
	Observable string `json:"observable"`
	Before     string `json:"before,omitempty"`
}

func normalizedClaim(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func challengeEvidence(t Row, plan VerificationPlan, r Row) (map[string]*Hypothesis, error) {
	if S(t, "profile") != "challenge" {
		return nil, nil
	}
	if plan.Contract == 0 {
		if !verificationNotes(r["hypotheses"]) {
			return nil, errors.New("challenge requires independent hypotheses")
		}
		return nil, nil
	}
	var claims []Hypothesis
	d := json.NewDecoder(strings.NewReader(JSONDumps(r["hypotheses"])))
	d.DisallowUnknownFields()
	if err := d.Decode(&claims); err != nil || len(claims) != len(plan.Checks) {
		return nil, errors.New("challenge requires one structured hypothesis per check (check, invariant, trigger, path, observable)")
	}
	byCheck := make(map[string]*Hypothesis, len(claims))
	seen := make(map[[4]string]string)
	for _, h := range claims {
		if len(h.Before) > 4096 || plan.Checks[h.Check] == "" || byCheck[h.Check] != nil {
			return nil, fmt.Errorf("unknown or duplicate hypothesis for %q", h.Check)
		}
		fields := [4]string{h.Invariant, h.Trigger, h.Path, h.Observable}
		for i, v := range fields {
			if len(v) > 4096 || strings.TrimSpace(v) == "" {
				return nil, fmt.Errorf("incomplete or oversized hypothesis for %s", h.Check)
			}
			fields[i] = normalizedClaim(v)
		}
		if prev := seen[fields]; prev != "" {
			return nil, fmt.Errorf("identical hypotheses for %s and %s", prev, h.Check)
		}
		seen[fields] = h.Check
		byCheck[h.Check] = &h
	}
	return byCheck, nil
}
