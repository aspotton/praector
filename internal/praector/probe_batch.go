package praector

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Indices in the original proposal. A batch shares one checkout reset, process
// and immutable log. Every member still needs its own positive runner signal.
type probeBatch []int

func batchKey(p Probe) string {
	file, name, _ := strings.Cut(p.Target, "::")
	switch p.Runner {
	case "go":
		// Only union leaves of the same parent. Combining unrelated
		// parents and leaves in -run would execute a Cartesian product.
		return "go:" + file + "::" + name[:strings.LastIndex(name, "/")+1]
	case "pytest":
		return "pytest:" + file
	}
	return "" // operator adapters have a single-target protocol
}

func needsIsolation(p Probe, plan VerificationPlan) bool {
	switch p.Check {
	case "invariant", "atomicity", "overlap", "cache_freshness", "recovery", "shutdown", "mode_isolation":
		return true
	}
	if i := strings.LastIndex(p.Check, ":"); i > 0 {
		if f, ok := plan.Revisions[p.Check[:i]]; ok {
			return f.FailedProbe != nil || variationRisk.MatchString(f.Finding) || criticalChange.MatchString(f.Finding)
		}
	}
	return false
}

func probeBatches(plan VerificationPlan, r Row, probes []Probe) ([]probeBatch, error) {
	var separate []string
	if raw, ok := r["isolate"]; ok && plan.Contract == verificationContract {
		if err := json.Unmarshal([]byte(JSONDumps(raw)), &separate); err != nil {
			return nil, fmt.Errorf("isolate requires check IDs")
		}
	}
	isolated := map[string]bool{}
	for _, k := range separate {
		isolated[k] = true
	}
	failed := failedSelections(plan)
	var batches []probeBatch
	open := map[string]int{}
	sizes := map[string]int{}
	for i, p := range probes {
		key := batchKey(p)
		target, _ := p.selection()
		alone := plan.Contract != verificationContract || key == "" || isolated[p.Check] || failed[target] || needsIsolation(p, plan)
		delete(isolated, p.Check)
		if alone {
			batches = append(batches, probeBatch{i})
			continue
		}
		// Leave room for quoting and the executable path on Windows.
		cost := 2*len(p.Target) + 4
		idx, ok := open[key]
		if !ok || sizes[key]+cost > 8192 || len(batches[idx]) >= 128 {
			idx = len(batches)
			open[key] = idx
			sizes[key] = 0
			batches = append(batches, nil)
		}
		batches[idx] = append(batches[idx], i)
		sizes[key] += cost
	}
	for k := range isolated {
		return nil, fmt.Errorf("cannot isolate unselected check %q", k)
	}
	return batches, nil
}

func (b probeBatch) command(probes []Probe, cfg GlobalConfig, pid string) ([]string, error) {
	first := probes[b[0]]
	cmd, err := first.command(cfg, pid)
	if err != nil || len(b) == 1 {
		return cmd, err
	}
	var leaves []string
	for _, i := range b {
		p := probes[i]
		if !p.valid() || batchKey(p) != batchKey(first) || p.Runner == "project" {
			return nil, fmt.Errorf("incompatible test batch")
		}
		if p.Runner == "pytest" {
			if i != b[0] {
				cmd = append(cmd, p.Target)
			}
		} else {
			_, name, _ := strings.Cut(p.Target, "::")
			leaves = append(leaves, regexp.QuoteMeta(name[strings.LastIndex(name, "/")+1:]))
		}
	}
	if len(leaves) > 0 {
		// Replace only the final component of the anchored -run expression.
		filter := &cmd[len(cmd)-2]
		*filter = (*filter)[:strings.LastIndex(*filter, "/")+1] + "^(" + strings.Join(leaves, "|") + ")$"
	}
	return cmd, nil
}

// The index identifies a confirmed failure or a missing individual pass.
// No selector owns a process, collection or build error (index -1).
func (b probeBatch) outcome(probes []Probe, out []byte, code int) (string, int) {
	first := probes[b[0]]
	if first.Runner == "project" {
		signal := strings.TrimSpace(string(out))
		switch {
		case code == 0 && signal == "PASS "+first.Target:
			return "passed", -1
		case code == 1 && signal == "FAIL "+first.Target:
			return "failed", b[0]
		case code == 0:
			return "unconfirmed", b[0]
		default:
			return "unavailable", -1
		}
	}
	if first.Runner == "pytest" {
		// Usage / no tests collected: pytest may abort the entire batch
		// before running the first (perfectly valid) node.
		if code == 4 || code == 5 {
			return "unconfirmed", -1
		}
		// Ignore captured test output that looks like another node's result.
		if i := bytes.LastIndex(out, []byte("= short test summary info =")); i >= 0 {
			out = out[i:]
		} else {
			return "unavailable", -1
		}
	}
	if code != 0 && code != 1 {
		return "unavailable", -1
	}
	byName := map[string]int{}
	for _, i := range b {
		name := probes[i].Target
		if first.Runner == "go" {
			_, name, _ = strings.Cut(name, "::")
		}
		byName[name] = i
	}
	passed := map[int]bool{}
	incomplete := -1
	blocked := false
	for _, line := range bytes.Split(out, []byte("\n")) {
		var name, action string
		if first.Runner == "go" {
			var event struct{ Action, Test string }
			if json.Unmarshal(line, &event) != nil || event.Test == "" {
				continue
			}
			name, action = event.Test, event.Action
		} else {
			action, name, _ = strings.Cut(string(line), " ")
			name, _, _ = strings.Cut(name, " - ")
			switch action {
			case "PASSED":
				action = "pass"
			case "FAILED":
				action = "fail"
			case "ERROR", "SKIPPED", "XFAIL", "XPASS":
				action = "skip"
			default:
				continue
			}
			if _, exact := byName[name]; !exact {
				name, _, _ = strings.Cut(name, "[")
			}
		}
		i, selected := byName[name]
		if action == "pass" && selected {
			passed[i] = true
		}
		if action != "fail" && action != "skip" {
			continue
		}
		blocked = true
		// A failed Go descendant fails the selected parent. A package
		// failure or an unrelated test cannot implicate a named leaf.
		for !selected && first.Runner == "go" {
			j := strings.LastIndexByte(name, '/')
			if j < 0 {
				break
			}
			name = name[:j]
			i, selected = byName[name]
		}
		if selected {
			if action == "fail" && code == 1 {
				return "failed", i
			}
			incomplete = i
		}
	}
	// Exit 1 alone can mean a missing package, build or fixture error.
	if code != 0 {
		return "unavailable", -1
	}
	if incomplete >= 0 {
		return "unconfirmed", incomplete
	}
	// Pytest can summarize a skip by file and line instead of node ID.
	for _, i := range b {
		if !passed[i] {
			return "unconfirmed", i
		}
	}
	if blocked {
		return "unconfirmed", -1
	}
	return "passed", -1
}
