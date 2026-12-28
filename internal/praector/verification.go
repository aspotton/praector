package praector

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Unversioned plans were already frozen before per-check hypotheses.
const (
	distinctContract     = 2 // frozen plans with four cases for every finding
	verificationContract = 3
)

// VerificationPlan is frozen in a scheduler-owned Task, independent of the
// proposed tests. A worker cannot drop a requirement by omitting it in a result.
type VerificationPlan struct {
	Contract   int                        `json:"contract,omitempty"`
	Generation string                     `json:"generation"`
	Head       string                     `json:"head"`
	Level      string                     `json:"level"`
	Checks     map[string]string          `json:"checks"`
	Revisions  map[string]RevisionFinding `json:"revisions,omitempty"`
	Variations map[string]Probe           `json:"variations,omitempty"`
	Reuse      *ChallengeProof            `json:"reuse,omitempty"`
}

func verificationRole(p string) bool { return p == "challenge" || p == "verify" }
func verificationLevel(level string) (string, error) {
	switch level {
	case "":
		return "auto", nil
	case "basic", "standard", "strict", "critical", "auto":
		return level, nil
	}
	return "", fmt.Errorf("unknown verification level %q", level)
}

var (
	featureChange    = regexp.MustCompile(`(?i)\b(new (?:option|feature|flag|parameter|setting|format)|add(?:ing)? (?:an? )?(?:optional |new )?(?:flag|option|feature|parameter|setting|command|support for))\b`)
	writeChange      = regexp.MustCompile(`(?i)\b(insert|upsert|delete|persist|update rows|writes?|writing)\b`)
	apiPath          = regexp.MustCompile(`(?i)\b(api|http|endpoint)\b`)
	localFix         = regexp.MustCompile(`(?i)\b(typos?|wording|spelling|capitalization|punctuation|error (?:text|message)|label text)\b`)
	criticalChange   = regexp.MustCompile(`(?i)\b(authentication|authorization|credentials?|permissions?|access control|security|destructive|irreversible|data integrity|data migration|drop table|truncate table|payments?)\b`)
	databaseChange   = regexp.MustCompile(`(?i)\b(database|sqlite[0-9]*|sql|db)\b`)
	strictChange     = regexp.MustCompile(`(?i)\b(schema|storage|persistence|migration|concurren\w*|transaction\w*|race|mutex|api|http|endpoint|protocol|webhook|recovery|durable|queue|cache)\b`)
	comparisonChange = regexp.MustCompile(`(?i)\b(compar(e|ison|ator)|validat(e|or|ion)|parity|db diff|checker|audit|fingerprints?|canonicali[sz]\w*)\b`)
)

func documentationFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".txt":
		return strings.HasPrefix(path, "docs/") || strings.EqualFold(filepath.Base(path), "README.txt")
	case ".md", ".rst", ".adoc":
		return true
	}
	return false
}

// Diff contains changed lines, never the full files. Limit cues are taken
// from executable additions, not tests, removed lines or surrounding context.
func verificationPlan(objective, level string, paths []string, diff string, tasks Rows) VerificationPlan {
	plan := VerificationPlan{Contract: verificationContract, Level: "standard", Checks: map[string]string{}}
	docs := len(paths) > 0
	for _, path := range paths {
		docs = docs && documentationFile(path)
	}
	for _, d := range InheritedDirectives(tasks) {
		if d.Kind == "qa_directive" && mustLevel(d.NormativeLevel) {
			docs = false
		}
	}
	findings := revisionFindings(tasks)
	if level == "basic" || (level == "auto" && docs && len(findings) == 0) {
		plan.Level = "basic"
		return plan
	}
	// Keep strong cues (including sensitive paths) even for a one-line edit.
	// A cosmetic edit in an API directory alone need not trigger two roles.
	normalize := strings.NewReplacer("_", " ", "-", " ", "/", " ")
	added, limits, sqlWriteDetected := productionCues(diff)
	var production []string
	for _, file := range paths {
		if productionPath(file) {
			production = append(production, file)
		}
	}
	content := normalize.Replace(objective + " " + added)
	risk := normalize.Replace(strings.Join(production, " ")) + " " + content
	narrow := level == "auto" && len(production) == 1 && localFix.MatchString(objective) &&
		strings.Contains(diff, "@@ ") && strings.Count(diff, "\n+") <= 5 && strings.Count(diff, "\n-") <= 5
	strictRisk := risk
	if narrow {
		strictRisk = apiPath.ReplaceAllString(normalize.Replace(production[0]), " ") + " " + content
	}
	plan.Checks["behavior"] = "Exercise the integrated behavior through a real caller, including supported optional inputs. Assert the expected output."
	database := sqlWriteDetected || databaseChange.MatchString(risk)
	if level == "strict" || database || strictChange.MatchString(strictRisk) {
		plan.Level = "strict"
	}
	if comparisonChange.MatchString(risk) {
		plan.Level = "strict"
		plan.Checks["reject_change"] = "Mutate one protected field at a time, including derived fields. Assert that the checker diagnoses the exact corruption before normalization."
		plan.Checks["preserve_equivalence"] = "Vary representation without changing meaning. Assert equivalence after legitimate normalization and consistent ID remapping."
	}
	plan.addLimits(objective, limits, database)
	plan.addInteractionChecks(risk)
	// Add a complementary assertion only for an uncovered behavior. Never
	// truncate concrete boundary, interaction or mandatory QA obligations.
	if database && (sqlWriteDetected || writeChange.MatchString(content)) && plan.Checks["atomicity"] == "" {
		plan.Checks["persistence"] = "Read the committed change through a fresh connection. Verify unrelated rows are intact and a rejected write leaves no partial state."
	}
	if len(plan.Checks) == 1 && featureChange.MatchString(objective) {
		plan.Checks["compatibility"] = "Exercise the existing caller without opting into the new behavior. Assert the previous defaults and results."
	}
	if level == "critical" || criticalChange.MatchString(risk) {
		plan.Level = "critical"
		plan.Checks["invariant"] = "Demonstrate fail-closed or recovery behavior at the critical boundary, including denial or interruption and unchanged protected state."
	}
	for _, d := range InheritedDirectives(tasks) {
		if d.Kind == "qa_directive" && mustLevel(d.NormativeLevel) {
			plan.Checks[d.ID] = d.Text
		}
	}
	plan.addRevisions(findings)
	return plan
}

// Bind proof to the completed implementation/review set, including new
// revision work even when the resulting Git tree did not change.
func verificationGeneration(tasks Rows) string {
	var ids, revisions []string
	impl := false
	for _, t := range tasks {
		p := S(t, "profile")
		if acceptanceRevision(t) {
			revisions = append(revisions, JSONDumps([]string{S(t, "id"), S(t, "reason")}))
		}
		if S(t, "status") != TaskComplete || (p != "implement" && p != "review") {
			continue
		}
		impl = impl || p == "implement"
		ids = append(ids, S(t, "id")+":"+S(t, "current_head")+":"+S(t, "result_json"))
	}
	if !impl {
		return ""
	}
	for _, d := range InheritedDirectives(tasks) {
		if d.Kind == "qa_directive" && mustLevel(d.NormativeLevel) {
			ids = append(ids, d.ID+":"+d.Text)
		}
	}
	digest := func(inputs []string) string {
		sort.Strings(inputs)
		return fmt.Sprintf("%x", sha256.Sum256([]byte(JSONDumps(inputs))))
	}
	if len(revisions) > 0 {
		// Honor an unversioned plan already frozen for this exact reviewed
		// work. A subsequent repair/revision must add reviewed work.
		old := digest(ids)
		for _, t := range tasks {
			if verificationRole(S(t, "profile")) && S(t, "status") != TaskCancelled && S(t, "status") != TaskSuperseded {
				if p, err := taskVerificationPlan(t); err == nil && p.Contract == 0 && p.Generation == old {
					return old
				}
			}
		}
	}
	return digest(append(ids, revisions...))
}

func taskVerificationPlan(task Row) (VerificationPlan, error) {
	var p VerificationPlan
	err := json.Unmarshal([]byte(S(task, "reason")), &p)
	if err != nil || (p.Contract != 0 && p.Contract != distinctContract && p.Contract != verificationContract) || (p.Level != "basic" && p.Level != "standard" && !p.needsChallenge()) || p.Generation == "" || p.Head == "" || p.Head != S(task, "base_commit") || (p.Level != "basic" && len(p.Checks) == 0) {
		return p, fmt.Errorf("invalid verification contract for %s", S(task, "id"))
	}
	return p, nil
}

func (p VerificationPlan) needsChallenge() bool { return p.Level == "strict" || p.Level == "critical" }
