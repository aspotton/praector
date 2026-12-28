package praector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Workers propose exact selectors, never arbitrary shell strings or outcomes.
// A single parameterized test may exercise an entire boundary matrix.
type Probe struct {
	Check    string `json:"check"`
	Runner   string `json:"runner"`
	Target   string `json:"target"`
	Scenario string `json:"scenario"`
	Expected string `json:"expected"`
}
type Receipt struct {
	Probe
	Hypothesis *Hypothesis `json:"hypothesis,omitempty"`
	Commit     string      `json:"commit"`
	Attempt    string      `json:"attempt"`
	Exit       *int        `json:"exit_code"`
	Status     string      `json:"status"`
	Artifact   string      `json:"artifact"`
	Digest     string      `json:"sha256"`
}

var (
	goTarget      = regexp.MustCompile(`^(\.|\./[a-zA-Z0-9_./-]+)::(Test[A-Za-z0-9_]+(?:/[A-Za-z0-9_][A-Za-z0-9_.-]*)*)$`)
	pyTarget      = regexp.MustCompile(`^[a-zA-Z0-9_./][a-zA-Z0-9_./-]*\.py::(?:[a-zA-Z0-9_]+::)?test_[a-zA-Z0-9_]+(?:\[[a-zA-Z0-9_.-]+\])?$`)
	projectTarget = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
)

func (p Probe) valid() bool {
	if len(p.Scenario) > 4096 || len(p.Expected) > 4096 || strings.TrimSpace(p.Scenario) == "" || strings.TrimSpace(p.Expected) == "" || len(p.Target) > 512 || strings.HasPrefix(p.Target, "/") || strings.Contains(p.Target, "..") {
		return false
	}
	switch p.Runner {
	case "go":
		return goTarget.MatchString(p.Target)
	case "pytest":
		return pyTarget.MatchString(p.Target)
	case "project":
		return projectTarget.MatchString(p.Target)
	}
	return false
}
func verificationNotes(raw any) bool {
	var notes []string
	if json.Unmarshal([]byte(JSONDumps(raw)), &notes) != nil || len(notes) == 0 {
		return false
	}
	for _, n := range notes {
		if strings.TrimSpace(n) == "" {
			return false
		}
	}
	return true
}

type proposal struct {
	probes     []Probe
	hypotheses map[string]*Hypothesis
}

func proposedChecks(t, r Row) (*proposal, error) {
	plan, err := taskVerificationPlan(t)
	if err != nil {
		return nil, err
	}
	if _, ok := r["receipts"]; ok || r["attempt_id"] != nil || r["scheduler_only"] != nil {
		return nil, errors.New("only scheduler may write receipts")
	}
	if S(r, "verdict") == "fail" {
		if !verificationNotes(r["findings"]) {
			return nil, errors.New("failed verification requires reproducible findings")
		}
		return nil, nil
	}
	if S(r, "verdict") != "pass" {
		return nil, errors.New("verification requires verdict pass or fail")
	}
	if plan.Level == "basic" {
		return nil, errors.New("basic documentation check is scheduler-only")
	}
	return passingProposal(t, plan, r)
}

func passingProposal(t Row, plan VerificationPlan, r Row) (*proposal, error) {
	hypotheses, err := challengeEvidence(t, plan, r)
	if err != nil {
		return nil, err
	}
	var probes []Probe
	d := json.NewDecoder(strings.NewReader(JSONDumps(r["probes"])))
	d.DisallowUnknownFields()
	if err := d.Decode(&probes); err != nil {
		return nil, fmt.Errorf("verification probes: %w", err)
	}
	all, err := reviewedCoverage(plan, S(t, "profile"), r, probes)
	if err != nil {
		return nil, err
	}
	if len(probes) == 0 {
		return nil, errors.New("verification requires a fresh execution")
	}
	if err := validateChecks(plan, all); err != nil {
		return nil, err
	}
	q := &proposal{probes: all, hypotheses: hypotheses}
	if err := q.validateRevisions(S(t, "profile"), plan); err != nil {
		return nil, err
	}
	q.probes = probes
	if _, err := probeBatches(plan, r, probes); err != nil {
		return nil, err
	}
	return q, nil
}

func validateChecks(plan VerificationPlan, probes []Probe) error {
	seen := map[string]bool{}
	targets := map[string]string{}
	claims := map[string]string{}
	parents := map[string]string{}
	for _, p := range probes {
		if plan.Checks[p.Check] == "" || seen[p.Check] || !p.valid() {
			return fmt.Errorf("unknown, duplicate or invalid verification probe %q", p.Check)
		}
		if plan.Contract >= distinctContract {
			key, ancestors := p.selection()
			if prev := firstNonEmpty(claims[key], parents[key]); prev != "" {
				return fmt.Errorf("overlapping selectors for %s and %s: choose distinct named cases", prev, p.Check)
			}
			for _, parent := range ancestors {
				if prev := claims[parent]; prev != "" {
					return fmt.Errorf("overlapping selectors for %s and %s: choose distinct named cases", prev, p.Check)
				}
				parents[parent] = p.Check
			}
			claims[key] = p.Check
		}
		seen[p.Check] = true
		targets[p.Check] = p.Runner + ":" + p.Target
	}
	for name := range plan.Checks {
		if !seen[name] {
			return fmt.Errorf("missing verification probe for %s", name)
		}
	}
	if seen["reject_change"] && targets["reject_change"] == targets["preserve_equivalence"] {
		return errors.New("use separate tests for corruption and equivalence controls")
	}
	return nil
}

// A whole test includes all its subcases. Never count an ancestor and a
// descendant as independent executions, regardless of their proposal order.
func (p Probe) selection() (string, []string) {
	if p.Runner == "project" {
		return "project:" + p.Target, nil
	}
	file, name, _ := strings.Cut(p.Target, "::")
	file = path.Clean(file)
	if IsWindows() {
		file = strings.ToLower(file)
	}
	base := p.Runner + ":" + file + "::"
	var ancestors []string
	for i, c := range name {
		if c == '/' || c == '[' {
			ancestors = append(ancestors, base+name[:i])
		}
	}
	return base + name, ancestors
}

// Test protocols require a positive selection signal. Zero exits alone
// (including 'no tests to run') can never produce successful receipts.
func probePassed(p Probe, output []byte) bool {
	ok, _ := probeBatch{0}.outcome([]Probe{p}, output)
	return ok
}

func (p Probe) command(cfg GlobalConfig, pid string) ([]string, error) {
	if !p.valid() {
		return nil, errors.New("invalid probe")
	}
	switch p.Runner {
	case "go":
		m := goTarget.FindStringSubmatch(p.Target)
		parts := strings.Split(m[2], "/")
		for i, part := range parts {
			parts[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		return []string{"go", "test", "-json", "-count=1", "-run", strings.Join(parts, "/"), m[1]}, nil
	case "pytest":
		return []string{"python3", "-m", "pytest", "-o", "addopts=", "-p", "no:cacheprovider", "--color=no", "-rA", "-q", p.Target}, nil
	default:
		if !projectTarget.MatchString(pid) {
			return nil, errors.New("invalid project id")
		}
		bin := "run"
		if IsWindows() {
			bin += ".exe"
		}
		return []string{filepath.Join(cfg.Home, "verification", pid, bin), p.Target}, nil
	}
}

// Keep evidence private and bounded. stdout alone is parsed as the runner
// protocol. No environment dump or raw test output is copied into Dolt or PRs.
type probeBuffer struct {
	bytes.Buffer
	overflow bool
}

func (b *probeBuffer) Write(p []byte) (int, error) {
	const limit = 2 << 20
	n := min(len(p), limit-b.Len())
	if n < len(p) {
		b.overflow = true
	}
	_, _ = b.Buffer.Write(p[:n])
	return len(p), nil
}

// Avoid io.Copy dispatch to bytes.Buffer.ReadFrom, which would bypass Write.
func (b *probeBuffer) ReadFrom(r io.Reader) (int64, error) { return io.Copy(struct{ io.Writer }{b}, r) }

func executeProbe(ctx context.Context, argv []string, cwd string) (int, []byte, []byte, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	for _, k := range []string{"PATH", "HOME", "USERPROFILE", "SystemRoot", "TMP", "TEMP", "TMPDIR", "GOCACHE", "GOMODCACHE", "GOROOT", "GOPATH", "LANG", "LC_ALL", "SSL_CERT_FILE", "USER", "VIRTUAL_ENV"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "PYTHONDONTWRITEBYTECODE=1", "PYTHONPATH=src", "GIT_TERMINAL_PROMPT=0")
	var out, stderr probeBuffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	configureChildProcess(cmd)
	cmd.WaitDelay = 2 * time.Second
	if ctx.Err() != nil {
		return -1, nil, nil, ctx.Err()
	}
	if err := cmd.Start(); err != nil {
		return -1, nil, nil, err
	}
	tree, err := attachProcessTree(cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return -1, nil, nil, err
	}
	defer closeProcessTree(tree)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		terminateProcessTree(cmd, tree)
		<-done
		err = ctx.Err()
	}
	if out.overflow || stderr.overflow {
		err = errors.New("verification output limit exceeded")
	}
	return cmd.ProcessState.ExitCode(), out.Bytes(), stderr.Bytes(), err
}

func (s *Scheduler) runProbes(project, task, attempt Row, probes []Probe, hypotheses map[string]*Hypothesis) ([]Receipt, error) {
	pid, tid, aid, head := S(project, "id"), S(task, "id"), S(attempt, "id"), S(task, "base_commit")
	dest := s.Cfg.ArtifactsDir(tid, I(attempt, "attempt_no"))
	if err := os.MkdirAll(dest, 0700); err != nil {
		return nil, err
	}
	// A fresh disposable checkout prevents reviewer edits, ignored files or
	// generated test artifacts in its worktree from supplying the named test.
	tmp, err := os.MkdirTemp("", "praector-verify-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	budget := time.Duration(ProjectConfigFromRow(project).Limits.TaskTimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cwd := filepath.Join(tmp, "candidate")
	repo := s.Workspace.RepoRoot(project)
	git := s.Workspace.Git
	if _, err = Run(ctx, []string{git, "clone", "--quiet", "--local", "--shared", "--no-checkout", "--", repo, cwd}, tmp, nil, "", true); err != nil {
		return nil, err
	}
	var plan VerificationPlan
	if S(task, "reason") != "" {
		plan, err = taskVerificationPlan(task)
		if err != nil {
			return nil, err
		}
	}
	batches, err := probeBatches(plan, M(task, "result"), probes)
	if err != nil {
		return nil, err
	}
	// Partial failures return only executed evidence, with the failed
	// selector last. Successful results retain original proposal order.
	var receipts []Receipt
	ordered := make([]Receipt, len(probes))
	for _, batch := range batches {
		if ctx.Err() != nil {
			return receipts, ctx.Err()
		}
		if _, err = Run(ctx, []string{git, "checkout", "--quiet", "--detach", "--force", head}, cwd, nil, "", true); err != nil {
			return receipts, err
		}
		if _, err = Run(ctx, []string{git, "clean", "-ffdxq"}, cwd, nil, "", true); err != nil {
			return receipts, err
		}
		cmd, e := batch.command(probes, s.Cfg, pid)
		if e != nil {
			return receipts, e
		}
		code, out, stderr, runErr := executeProbe(ctx, cmd, cwd)
		selected, failed := batch.outcome(probes, out)
		first := probes[batch[0]]
		status := "failed"
		switch {
		case ctx.Err() != nil:
			status = "timeout"
		case code < 0 || (runErr != nil && code == 0):
			status = "unavailable"
		case first.Runner == "pytest" && (code == 2 || code == 3 || bytes.Contains(stderr, []byte("No module named pytest"))):
			status = "unavailable"
		case code == 0 && selected:
			status = "passed"
		case code == 0:
			status = "unconfirmed"
		}
		log := fmt.Sprintf("probe-%03d.json", batch[0]+1)
		record := Row{"command": cmd, "exit_code": code, "status": status, "stdout": string(out), "stderr": string(stderr), "commit": head, "attempt": aid}
		if len(batch) == 1 {
			record["probe"] = first
			if h := hypotheses[first.Check]; h != nil {
				record["hypothesis"] = h
			}
		} else {
			var members []Probe
			var claims []*Hypothesis
			for _, idx := range batch {
				p := probes[idx]
				members = append(members, p)
				if h := hypotheses[p.Check]; h != nil {
					claims = append(claims, h)
				}
			}
			record["probes"], record["hypotheses"] = members, claims
		}
		if runErr != nil {
			record["error"] = runErr.Error()
		}
		raw := []byte(JSONDumps(record))
		if e = os.WriteFile(filepath.Join(dest, log), raw, 0600); e != nil {
			return receipts, e
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(raw))
		if status != "passed" {
			if failed < 0 || status == "timeout" || status == "unavailable" {
				return receipts, fmt.Errorf("verification batch %s (exit %d), inspect %s", status, code, filepath.Join(dest, log))
			}
			batch = probeBatch{failed}
		}
		for _, idx := range batch {
			p := probes[idx]
			x := Receipt{Probe: p, Hypothesis: hypotheses[p.Check], Commit: head, Attempt: aid, Exit: &code, Status: status, Artifact: log, Digest: digest}
			receipts = append(receipts, x)
			ordered[idx] = x
			if status != "passed" {
				return receipts, fmt.Errorf("%s: %s %s %s (exit %d), inspect %s", p.Check, p.Runner, p.Target, status, code, filepath.Join(dest, log))
			}
		}
	}
	return ordered, nil
}
