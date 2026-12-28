package praector

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Unversioned plans were already frozen before per-check hypotheses.
const verificationContract = 2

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
	criticalChange   = regexp.MustCompile(`(?i)\b(authentication|authorization|credentials?|permissions?|access control|security|destructive|irreversible|data integrity|data migration|drop table|truncate table|payments?)\b`)
	databaseChange   = regexp.MustCompile(`(?i)\b(database|sqlite[0-9]*|sql|db)\b`)
	strictChange     = regexp.MustCompile(`(?i)\b(schema|storage|persistence|migration|concurren\w*|transaction\w*|race|mutex|api|http|endpoint|protocol|webhook|recovery|durable|queue|cache)\b`)
	comparisonChange = regexp.MustCompile(`(?i)\b(compar(e|ison|ator)|validat(e|or|ion)|parity|db diff|checker|audit|fingerprints?|canonicali[sz]\w*)\b`)
	numberChange     = regexp.MustCompile(`(?i)\b(?:[a-z0-9_]*(?:limit|ceiling|threshold|maximum|minimum|batch_?size|cap)|(?:max|min|limit|cap)_?[a-z0-9_]*)\b(?:[ \t]+(?:int[0-9]*|of|is|to))?[ \t:=]*([0-9][0-9_,]*)\b`)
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
	risk := strings.ToLower(objective + " " + strings.Join(paths, " "))
	var additions []string
	test := false
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ ") {
			file := strings.TrimPrefix(line, "+++ b/")
			test = documentationFile(file) || strings.HasSuffix(file, "_test.go") || strings.HasPrefix(filepath.Base(file), "test_") || strings.Contains("/"+file, "/tests/")
			continue
		}
		if !test && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			text := strings.TrimSpace(line[1:])
			if !strings.HasPrefix(text, "//") && !strings.HasPrefix(text, "#") {
				additions = append(additions, text)
			}
		}
	}
	added := strings.Join(additions, "\n")
	risk = strings.NewReplacer("_", " ", "-", " ", "/", " ").Replace(risk + " " + added)
	plan.Checks["behavior"] = "Exercise the integrated behavior through a real caller, including supported optional inputs. Assert the expected output."
	database := databaseChange.MatchString(risk)
	if level == "strict" || database || strictChange.MatchString(risk) {
		plan.Level = "strict"
	}
	if comparisonChange.MatchString(risk) {
		plan.Level = "strict"
		plan.Checks["reject_change"] = "Mutate one protected field at a time, including derived fields. Assert that the checker diagnoses the exact corruption before normalization."
		plan.Checks["preserve_equivalence"] = "Vary representation without changing meaning. Assert equivalence after legitimate normalization and consistent ID remapping."
	}
	// Prose may say "limit of 50000". Code must assign a named bound.
	// A SQL lookup ending in LIMIT 1 does not declare a public capacity.
	limits := numberChange.FindAllStringSubmatch(objective, -1)
	for _, m := range numberChange.FindAllStringSubmatch(added, -1) {
		if strings.ContainsAny(m[0], "=:") {
			limits = append(limits, m)
		}
	}
	for _, m := range limits {
		n, e := strconv.ParseInt(strings.NewReplacer(",", "", "_", "").Replace(m[1]), 10, 63)
		if e != nil || n < 1 {
			continue
		}
		plan.Level = "strict"
		plan.Checks["boundary:"+strconv.FormatInt(n, 10)] = fmt.Sprintf("Exercise %d, %d, %d. Include downstream limits, optional context and forced fallback through a public entry point. Use safe fixtures, never allocate unbounded input.", n-1, n, n+1)
	}
	if database {
		for k := range plan.Checks {
			if strings.HasPrefix(k, "boundary:") {
				plan.Checks["downstream_budget"] = "Derive the effective per-query capacity from the backend parameter limit, fixed and optional arguments, and per-item cost. Force the large-input path at capacity and one over it, with and without context. Assert complete ordered results."
				break
			}
		}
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
	if err != nil || (p.Contract != 0 && p.Contract != verificationContract) || (p.Level != "basic" && p.Level != "standard" && !p.needsChallenge()) || p.Generation == "" || p.Head == "" || p.Head != S(task, "base_commit") || (p.Level != "basic" && len(p.Checks) == 0) {
		return p, fmt.Errorf("invalid verification contract for %s", S(task, "id"))
	}
	return p, nil
}

func (p VerificationPlan) needsChallenge() bool { return p.Level == "strict" || p.Level == "critical" }
