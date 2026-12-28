package praector

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Operator findings live in the revision coordinator's reason even after the
// OPEN revision has been reconciled. Keep the excerpts out of public check
// descriptions, automatic project memory and PR summaries.
type RevisionFinding struct {
	Source       string `json:"source"`
	Finding      string `json:"finding"`
	FailedProbe  *Probe `json:"failed_probe,omitempty"`
	FailedCommit string `json:"failed_commit,omitempty"`
}

var (
	findingHeading = regexp.MustCompile(`(?i)^#{1,6}\s+(?:finding\s*#?\s*)?[0-9]+[.): -]\s*`)
	findingLabel   = regexp.MustCompile(`(?i)^finding(?:\s*#?\s*[0-9]+)?\s*[:.-]\s*`)
	findingItem    = regexp.MustCompile(`^(?:[-*+] |[0-9]+[.)] )\s*`)
	boldFinding    = regexp.MustCompile(`^[-*+] \*\*[^*]+\*\*`)
)

// Prefer marked findings to ordinary list items (often reproduction steps).
// Unstructured prose remains a single obligation. Fenced examples cannot
// introduce further headings or bullets.
func splitRevisionFindings(reason string) []string {
	lines := strings.Split(strings.ReplaceAll(reason, "\r\n", "\n"), "\n")
	var marked, items, stops []int
	fence := ""
	for i, line := range lines {
		if fence != "" {
			if strings.HasPrefix(strings.TrimSpace(line), fence) {
				fence = ""
			}
			continue
		}
		if text := strings.TrimSpace(line); strings.HasPrefix(text, "```") || strings.HasPrefix(text, "~~~") {
			fence = text[:3]
			continue
		}
		if strings.HasPrefix(line, "#") {
			stops = append(stops, i)
		}
		if findingHeading.MatchString(line) || findingLabel.MatchString(line) || boldFinding.MatchString(line) {
			marked = append(marked, i)
		}
		if findingItem.MatchString(line) {
			items = append(items, i)
		}
	}
	if len(marked) == 0 {
		marked = items
	}
	if len(marked) == 0 {
		return []string{strings.TrimSpace(reason)}
	}
	var out []string
	for i, start := range marked {
		end := len(lines)
		if i+1 < len(marked) {
			end = marked[i+1]
		}
		for len(stops) > 0 && stops[0] <= start {
			stops = stops[1:]
		}
		if len(stops) > 0 {
			end = min(end, stops[0])
		}
		out = append(out, strings.TrimSpace(strings.Join(lines[start:end], "\n")))
	}
	return out
}

func acceptanceRevision(t Row) bool {
	return S(t, "profile") == "coordinator" && S(t, "title") == acceptanceRevisionTitle && S(t, "status") == TaskComplete
}

func revisionFindings(tasks Rows) map[string]RevisionFinding {
	findings := map[string]RevisionFinding{}
	for _, t := range tasks {
		id, role, r := S(t, "id"), S(t, "profile"), M(t, "result")
		var items []string
		var failed *Receipt
		switch {
		case acceptanceRevision(t):
			items = splitRevisionFindings(S(t, "reason"))
		case verificationRole(role) && S(t, "status") == TaskComplete && S(r, "verdict") == "fail":
			// The next plan is only staged after reviewed repair changes
			// the generation. A failed gate cannot invalidate itself.
			_ = json.Unmarshal([]byte(JSONDumps(r["findings"])), &items)
			var receipts []Receipt
			if json.Unmarshal([]byte(JSONDumps(r["receipts"])), &receipts) == nil && len(receipts) > 0 {
				last := receipts[len(receipts)-1]
				if last.Status == "failed" && last.Commit == S(t, "base_commit") {
					failed = &last
				}
			}
		default:
			continue
		}
		for i, item := range items {
			f := RevisionFinding{Source: id, Finding: item}
			if failed != nil {
				f.FailedCommit = failed.Commit
				f.FailedProbe = &failed.Probe
			}
			findings[fmt.Sprintf("revision:%s:%d", id, i+1)] = f
		}
	}
	return findings
}

var revisionCases = map[string]string{
	"regression": "Reproduce the reported input through the original path. Assert the corrected outcome and explain pre-fix evidence or why unavailable.",
	"variation":  "Independently choose a neighboring failure mode. Change a meaningful input, timing, identity or state beyond the supplied reproducer.",
	"control":    "Exercise a legitimate neighboring case. Assert intended behavior still succeeds without broad rejection or data loss.",
	"caller":     "Trace a different affected caller, operating mode or downstream consumer. Check its observable contract through that path.",
}

var (
	highSeverity  = regexp.MustCompile(`(?i)\b(blocker|critical|high(?:[- ]severity)?|p[01]|sev[- ]?[01])\b`)
	variationRisk = regexp.MustCompile(`(?i)\b(concurren\w*|competing|overlap\w*|race|stale|crash\w*|deadlock\w*|replay\w*|recover\w*|retries|shutdown|duplicate[sd]?|dedup\w*|rollback|rolled back|corrupt\w*|data loss|provenance)\b`)
	controlRisk   = regexp.MustCompile(`(?i)\b(validat\w*|invalid|malformed|reject\w*|den(y|ial|ied)|positive control|duplicate[sd]?|dedup\w*|false positive[s]?|provenance)\b`)
	callerRisk    = regexp.MustCompile(`(?i)\b(caller[s]?|shared|downstream|read only|readonly|disabled|cross mode|alternate (?:path|mode)|multiple (?:paths|modes)|compatibility)\b`)
)

// Classify each report independently. A critical Collection can also contain
// a minor wording correction. The frozen check IDs remain authoritative.
func (f RevisionFinding) cases() []string {
	text := strings.NewReplacer("_", " ", "-", " ").Replace(f.Finding)
	title, _, _ := strings.Cut(text, "\n")
	critical := criticalChange.MatchString(text)
	cases := []string{"regression"}
	if critical || f.FailedProbe != nil || highSeverity.MatchString(title) || variationRisk.MatchString(text) {
		cases = append(cases, "variation")
	}
	if critical || controlRisk.MatchString(text) {
		cases = append(cases, "control")
	}
	if callerRisk.MatchString(text) {
		cases = append(cases, "caller")
	}
	return cases
}

func (p *VerificationPlan) addRevisions(findings map[string]RevisionFinding) {
	if len(findings) == 0 {
		return
	}
	p.Revisions = findings
	for group, f := range findings {
		cases := f.cases()
		if len(cases) > 1 && p.Level != "critical" {
			p.Level = "strict"
		}
		for _, suffix := range cases {
			p.Checks[group+":"+suffix] = revisionCases[suffix]
		}
	}
}

func (p VerificationPlan) variationCount() int {
	n := 0
	for group := range p.Revisions {
		if p.Checks[group+":variation"] != "" {
			n++
		}
	}
	return n
}

// A verifier must replay the challenger's independently selected variation,
// even when it chooses different tests for the other checks.
func challengeVariations(challenge Row, plan VerificationPlan) (map[string]Probe, error) {
	if plan.variationCount() == 0 {
		return nil, nil
	}
	proposal, err := passingProposal(challenge, plan, M(challenge, "result"))
	if err != nil {
		return nil, err
	}
	cases := map[string]Probe{}
	for _, p := range proposal.probes {
		if group, ok := strings.CutSuffix(p.Check, ":variation"); ok && plan.Revisions[group].Source != "" {
			cases[p.Check] = p
		}
	}
	if len(cases) != plan.variationCount() {
		return nil, errors.New("missing challenge variation")
	}
	return cases, nil
}

func (q *proposal) validateRevisions(role string, plan VerificationPlan) error {
	if len(plan.Revisions) == 0 {
		return nil
	}
	if role == "challenge" && len(plan.Variations) > 0 || role == "verify" && len(plan.Variations) != plan.variationCount() {
		return errors.New("invalid revision challenge contract")
	}
	byCheck := map[string]Probe{}
	reruns := map[string]bool{}
	for _, p := range q.probes {
		byCheck[p.Check] = p
		key, _ := p.selection()
		reruns[key] = true
	}
	for group, f := range plan.Revisions {
		// The old selector may also be the main behavior check. Require it
		// somewhere in this run without crediting one probe twice.
		if f.FailedProbe != nil {
			key, _ := f.FailedProbe.selection()
			if !reruns[key] {
				return fmt.Errorf("%s must rerun previously failing selector %s", group, f.FailedProbe.Target)
			}
		}
		seen := map[string]bool{}
		cases := []string{"regression", "variation", "control", "caller"}
		if plan.Contract >= verificationContract {
			cases = f.cases()
		}
		if len(cases) > 1 && !plan.needsChallenge() {
			return errors.New("missing independent challenge for higher risk revision")
		}
		for _, suffix := range cases {
			key := group + ":" + suffix
			p := byCheck[key]
			scenario := normalizedClaim(p.Scenario)
			if scenario == "" || seen[scenario] {
				return fmt.Errorf("%s requires a distinct scenario", key)
			}
			seen[scenario] = true
		}
		variation := group + ":variation"
		if role == "verify" {
			if plan.Checks[variation] != "" && byCheck[variation] != plan.Variations[variation] {
				return fmt.Errorf("replay the challenge variation for %s", group)
			}
			continue
		}
		initial := q.hypotheses[group+":regression"]
		if initial == nil || strings.TrimSpace(initial.Before) == "" || len(initial.Before) > 4096 {
			return fmt.Errorf("%s requires before evidence or a reason it is unavailable", group)
		}
		if f.FailedProbe != nil && !strings.Contains(initial.Before, f.FailedCommit) {
			return fmt.Errorf("%s must address the recorded failure at %s", group, f.FailedCommit)
		}
		variant, caller := q.hypotheses[variation], q.hypotheses[group+":caller"]
		if variant != nil && normalizedClaim(initial.Trigger) == normalizedClaim(variant.Trigger) || caller != nil && normalizedClaim(initial.Path) == normalizedClaim(caller.Path) {
			return fmt.Errorf("%s needs an independent trigger and an alternate caller path", group)
		}
	}
	return nil
}
