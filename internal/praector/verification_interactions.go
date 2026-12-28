package praector

import "regexp"

// Keep broad words (such as "cache") as level cues. Require a dedicated
// falsification case for a more specific mechanism or interaction.
var interactionRisks = []struct {
	key          string
	cue, context *regexp.Regexp
	check        string
}{
	{"overlap", regexp.MustCompile(`(?i)\b(concurren\w*|overlap\w*|goroutines?|(?:rw)?mutex|in flight|race|competing workers|parallel workers)\b`), nil,
		"Synchronize two operations at the contested point. Prove overlap before release and assert the final state. Sequential calls alone cannot establish this."},
	{"atomicity", regexp.MustCompile(`(?i)\b(transactions?|rollback|beginTx|atomic writes?|all or nothing)\b`), nil,
		"Interrupt between writes. Inspect durable state, counters and side effects after rollback, then prove a retry succeeds once."},
	{"deduplication", regexp.MustCompile(`(?i)\b(duplicate[sd]?|dedup\w*|idempoten\w*)\b`), nil,
		"Check duplicate inputs within one batch and across deliveries, including different grouping keys. Preserve genuinely distinct inputs."},
	{"cache_freshness", regexp.MustCompile(`(?i)\b(cach(?:e[sd]?|ing)|memoiz\w*)\b`), regexp.MustCompile(`(?i)\b(stale|warm\w*|invalidat\w*|generations?|evict\w*|refresh\w*)\b`),
		"Pause an old reader, publish and warm a new generation, then release the old reader. Assert a fresh hit and no stale publication or eviction."},
	{"recovery", regexp.MustCompile(`(?i)\b(restart\w*|recover(?:y|ed|ing)?|stale leases?|crash\w*)\b`), regexp.MustCompile(`(?i)\b(queue\w*|leases?|jobs?|workers?|store|durable|persist\w*|database|sqlite\w*)\b`),
		"Restart with partially completed work. Assert correct ownership, retry behavior and durable side effects after replay."},
	{"provenance", regexp.MustCompile(`(?i)\b(provenance|source ids?|evidence links?|source attribution)\b`), nil,
		"Keep content valid and change each source identity or scope independently. Assert no unsupported result or persisted link."},
	{"mode_isolation", regexp.MustCompile(`(?i)\b(read only|readonly|disabled|opt in)\b`), regexp.MustCompile(`(?i)\b(enabl\w*|writ\w*|shared|optional|default)\b`),
		"Send the same edge input through enabled and disabled or read-only callers of shared logic. Assert each contract and absence of unintended writes."},
	{"shutdown", regexp.MustCompile(`(?i)\b(shutdown|shut down|cancellation|cancelled|canceled)\b`), regexp.MustCompile(`(?i)\b(workers?|in flight|blocked|h[au]ng|requests?|clients?|goroutines?)\b`),
		"Hold an in-flight operation, trigger cancellation and assert bounded exit, resource release and no late writes."},
}

func (p *VerificationPlan) addInteractionChecks(risk string) {
	for _, rule := range interactionRisks {
		if rule.cue.MatchString(risk) && (rule.context == nil || rule.context.MatchString(risk)) {
			p.Level = "strict"
			p.Checks[rule.key] = rule.check
		}
	}
}
