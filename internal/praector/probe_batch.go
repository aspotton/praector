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
	failed := map[string]bool{}
	for _, f := range plan.Revisions {
		if f.FailedProbe != nil {
			k, _ := f.FailedProbe.selection()
			failed[k] = true
		}
	}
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

// A zero exit is insufficient. Attribute failures to the affected selector
// when possible, including a failing descendant of a selected Go parent.
func (b probeBatch) outcome(probes []Probe, out []byte) (passed bool, index int) {
	first := probes[b[0]]
	if first.Runner == "project" {
		return strings.TrimSpace(string(out)) == "PASS "+first.Target, b[0]
	}
	byName := map[string]int{}
	for _, i := range b {
		name := probes[i].Target
		if first.Runner == "go" {
			_, name, _ = strings.Cut(name, "::")
		}
		byName[name] = i
	}
	ok := map[int]bool{}
	bad := false
	for _, line := range bytes.Split(out, []byte("\n")) {
		if first.Runner == "go" {
			var event struct{ Action, Test string }
			if json.Unmarshal(line, &event) != nil {
				continue
			}
			if event.Action == "pass" {
				if i, selected := byName[event.Test]; selected {
					ok[i] = true
				}
			}
			if event.Action == "skip" || event.Action == "fail" {
				bad = true
				for name := event.Test; name != ""; {
					if i, selected := byName[name]; selected {
						return false, i
					}
					j := strings.LastIndexByte(name, '/')
					if j < 0 {
						break
					}
					name = name[:j]
				}
			}
			continue
		}
		action, name, _ := strings.Cut(string(line), " ")
		switch action {
		case "PASSED", "FAILED", "SKIPPED", "XFAIL", "XPASS", "ERROR":
		default:
			continue
		}
		name, _, _ = strings.Cut(name, " - ")
		i, selected := byName[name]
		if !selected {
			parent, _, param := strings.Cut(name, "[")
			if param {
				i, selected = byName[parent]
			}
		}
		if action != "PASSED" {
			bad = true
			if selected {
				return false, i
			}
		} else if selected {
			ok[i] = true
		}
	}
	for _, i := range b {
		if !ok[i] {
			return false, i
		}
	}
	if bad {
		return false, -1
	}
	return true, -1
}
