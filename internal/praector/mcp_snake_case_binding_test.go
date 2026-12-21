package praector

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// This file closes the class reported in issue #8: an MCP tool advertises a
// snake_case argument in its inputSchema while its handler bind struct leaves the
// matching field untagged. Go's encoding/json folds field-name CASE but never
// ignores the UNDERSCORE, so the advertised key is silently dropped (the value
// reaching the service is the zero value). Two bridge-level regression tests prove
// the value actually PROPAGATES through the real mcpBridge.CallTool, and a
// catalog-wide source sweep makes the whole class CI-red if it ever returns.

// newSnakeFixture builds a real (git-only) repo plus a COMPLETE collection whose
// coordinator is a valid task_request caller. It wires two implement tasks whose
// branch_name points at a PROVABLY MERGED branch and a PROVABLY NOT-MERGED branch
// so cleanup can exercise both the delete path and the honest skip report. It
// depends on no remote, no docker, and no dolt server.
type snakeFixture struct {
	svc        *Service
	store      *Store
	repo       string
	project    Row
	collection Row
	coord      Row
	merged     string
	diverged   string
}

func newSnakeFixture(t *testing.T) *snakeFixture {
	t.Helper()
	repo := t.TempDir()
	git, e := RequireBinary("git")
	if e != nil {
		t.Skip("git unavailable")
	}
	if _, e = Run(context.Background(), []string{git, "init", "-b", "main", repo}, "", nil, "", true); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "config", "user.email", "praector@test")
	gitTest(t, repo, "config", "user.name", "Praector Test")
	if e = os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "base commit A")
	// merged branch points at A, which stays an ancestor of main's later HEAD.
	merged := "task-merged"
	gitTest(t, repo, "branch", merged)
	// diverged branches off A with a commit main never gains, so it is NOT an
	// ancestor of main and the merged-branch guard must decline it.
	diverged := "task-diverged"
	gitTest(t, repo, "checkout", "-b", diverged)
	if e = os.WriteFile(filepath.Join(repo, "side.txt"), []byte("side\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "side commit C")
	gitTest(t, repo, "checkout", "main")
	if e = os.WriteFile(filepath.Join(repo, "next.txt"), []byte("next\n"), 0644); e != nil {
		t.Fatal(e)
	}
	gitTest(t, repo, "add", ".")
	gitTest(t, repo, "commit", "-m", "main commit B")

	s, cfg := newFakeStore(t)
	project, err := s.RegisterProject(testProjectConfig(repo))
	if err != nil {
		t.Fatal(err)
	}
	c, coord, err := s.CreateCollectionWithCoordinator(S(project, "id"), "Snake binding", floorObjective, "Plan")
	if err != nil {
		t.Fatal(err)
	}
	setTaskBranch(t, s, coord, "")
	addBranchTask(t, s, c, coord, merged)
	addBranchTask(t, s, c, coord, diverged)
	if err = s.SetCollectionStatus(S(c, "id"), "COMPLETE", true); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCollection(S(c, "id"))
	return &snakeFixture{svc: &Service{store: s, cfg: cfg}, store: s, repo: repo, project: project, collection: c, coord: coord, merged: merged, diverged: diverged}
}

func setTaskBranch(t *testing.T, s *Store, task Row, branch string) {
	t.Helper()
	if err := s.Mutate("UPDATE tasks SET branch_name="+SQLLiteral(branch)+" WHERE id="+SQLLiteral(S(task, "id")), "fixture task branch"); err != nil {
		t.Fatal(err)
	}
}

func addBranchTask(t *testing.T, s *Store, c, coord Row, branch string) {
	t.Helper()
	task, _, err := s.CreateTask(CreateTaskOptions{ProjectID: S(c, "project_id"), CollectionID: S(c, "id"), Profile: "implement", Title: "impl " + branch, Objective: "impl", Reason: "fixture", ParentTaskID: S(coord, "id"), RequestedByTaskID: S(coord, "id"), WorkspaceMode: "collection", Depth: 1, AllowDedupe: false})
	if err != nil {
		t.Fatal(err)
	}
	setTaskBranch(t, s, task, branch)
}

func gitListBranch(t *testing.T, repo, branch string) bool {
	t.Helper()
	out := gitTest(t, repo, "branch", "--list", branch)
	return strings.TrimSpace(out) != ""
}

func callToolText(t *testing.T, b *mcpBridge, tool string, args map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, e := b.CallTool(tool, raw)
	if e != nil {
		t.Fatalf("CallTool(%s) failed: %v", tool, e)
	}
	if len(res.Content) == 0 {
		t.Fatalf("CallTool(%s) returned no content", tool)
	}
	return res.Content[0].Text
}

// (a) The MCP tool praector_collection_cleanup must actually BIND its advertised
// delete_branches argument, proven THROUGH the real mcpBridge.CallTool: the merged
// fixture branch is deleted and counted, and the not-merged fixture branch is
// reported as a skipped deletion with the "not merged into target" reason. Without
// the json tag the untagged DeleteBranches binds false, the whole branch block is
// skipped, and BOTH the deletion and the skip report disappear (this is the probe
// that settles the empirical question in favor of explanation (a): zero-binding).
func TestCollectionCleanupToolBindsDeleteBranchesThroughBridge(t *testing.T) {
	f := newSnakeFixture(t)
	b := &mcpBridge{svc: f.svc, privileged: true}
	text := callToolText(t, b, "praector_collection_cleanup", map[string]any{"collection": S(f.collection, "id"), "delete_branches": true, "force": true})

	if !strings.HasPrefix(text, "Cleaned worktrees: 0, branches: 1") {
		t.Fatalf("existing byte-stable prefix + the merged branch must be counted, got %q", text)
	}
	if gitListBranch(t, f.repo, f.merged) {
		t.Fatalf("delete_branches=true must actually delete the merged branch (the argument reached the service only if the tag binds)")
	}
	if !strings.Contains(text, "Skipped branch deletions:") || !strings.Contains(text, f.diverged+" (not merged into target)") {
		t.Fatalf("cleanup must honestly report the declined branch with its reason, got %q", text)
	}
	if gitListBranch(t, f.repo, f.diverged) == false {
		t.Fatalf("the not-merged branch must NOT be deleted by the guard")
	}
}

// delete_branches=false through the same tool surface must delete nothing, print no
// skip line (the none-requested case renders as ABSENCE), and leave both branches.
func TestCollectionCleanupToolFalseDeleteBranchesPrintsNoSkip(t *testing.T) {
	f := newSnakeFixture(t)
	b := &mcpBridge{svc: f.svc, privileged: true}
	text := callToolText(t, b, "praector_collection_cleanup", map[string]any{"collection": S(f.collection, "id"), "delete_branches": false, "force": true})

	if text != "Cleaned worktrees: 0, branches: 0" {
		t.Fatalf("delete_branches=false must leave the byte-stable line with no appended skip report, got %q", text)
	}
	if !gitListBranch(t, f.repo, f.merged) || !gitListBranch(t, f.repo, f.diverged) {
		t.Fatalf("no branch may be deleted when deletion was not requested")
	}
}

// (b) The MCP tool praector_task_request must actually BIND its advertised
// depends_on argument THROUGH the real bridge: a depends_on edge to the named
// prerequisite is created in the store. Without the json tag the untagged
// DependsOn binds nil and no such edge appears (the red-on-untag signal).
func TestTaskRequestToolBindsDependsOnThroughBridge(t *testing.T) {
	f := newSnakeFixture(t)
	b := &mcpBridge{svc: f.svc, privileged: true}

	// Pick an existing non-coordinator task in the collection as the dependency.
	tasks, err := f.store.ListTasks(S(f.collection, "id"))
	if err != nil {
		t.Fatal(err)
	}
	var depID string
	for _, tk := range tasks {
		if S(tk, "profile") == "implement" {
			depID = S(tk, "id")
			break
		}
	}
	if depID == "" {
		t.Fatal("fixture must contain an implement task to depend on")
	}

	text := callToolText(t, b, "praector_task_request", map[string]any{
		"caller":     S(f.coord, "id"),
		"profile":    "advise",
		"title":      "Ask",
		"objective":  "Advise",
		"reason":     "bridge binding probe",
		"depends_on": []string{depID},
	})
	if !strings.Contains(strings.ToLower(text), "task") {
		t.Fatalf("task request must report the created task, got %q", text)
	}

	re, err := regexp.Compile(`T-[0-9a-f]+`)
	if err != nil {
		t.Fatal(err)
	}
	created := ""
	for _, cand := range re.FindAllString(text, -1) {
		if cand != depID && cand != S(f.coord, "id") {
			created = cand
		}
	}
	if created == "" {
		t.Fatalf("could not locate the new task id in %q", text)
	}
	prereqs, err := f.store.Dependencies(created)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range prereqs {
		if S(p, "id") == depID {
			found = true
		}
	}
	if !found {
		t.Fatalf("depends_on must create a real dependency edge to %s on the new task %s, got prereqs %#v", depID, created, prereqs)
	}
}

// ---------------------------------------------------------------------------
// Catalog-wide sweep guard
// ---------------------------------------------------------------------------

type bindingViolation struct{ Tool, Key string }

var underscoredKeyRE = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)

// checkUnderscoredKeys parses MCP tool-surface Go source and returns every
// underscored inputSchema key that its paired handler fails to bind via an
// EXPLICIT json tag. It accepts only a tag (not a Go field-name heuristic), so a
// future underscored Go field relying on exact-name match cannot silently satisfy
// the guard. Each violation names the tool and the key.
func checkUnderscoredKeys(src []byte, filename string) ([]bindingViolation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []bindingViolation
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, v := range vs.Values {
				out = append(out, sweepMapEntries(v)...)
			}
		}
	}
	return out, nil
}

// sweepMapEntries walks a map composite literal (the mcpSurface table) and checks
// each tool entry that has both a schema and a call handler.
func sweepMapEntries(expr ast.Expr) []bindingViolation {
	var out []bindingViolation
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return out
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		inner, ok := kv.Value.(*ast.CompositeLit)
		if !ok {
			continue
		}
		fields := map[string]ast.Expr{}
		for _, fe := range inner.Elts {
			if fkv, ok := fe.(*ast.KeyValueExpr); ok {
				if id, ok := fkv.Key.(*ast.Ident); ok {
					fields[id.Name] = fkv.Value
				}
			}
		}
		tool := stringLit(fields["toolName"])
		if tool == "" {
			continue
		}
		keys := schemaUnderscoredKeys(fields["schema"])
		if len(keys) == 0 {
			continue
		}
		tags := handlerTags(fields["call"])
		for _, k := range keys {
			if !tags[k] {
				out = append(out, bindingViolation{Tool: tool, Key: k})
			}
		}
	}
	return out
}

func stringLit(expr ast.Expr) string {
	bl, ok := expr.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return ""
	}
	s, err := strconv.Unquote(bl.Value)
	if err != nil {
		return ""
	}
	return s
}

// schemaUnderscoredKeys extracts underscored keys from an
// objectSchema(map[string]any{...}) call.
func schemaUnderscoredKeys(expr ast.Expr) []string {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil
	}
	lit, ok := call.Args[0].(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var keys []string
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if key := stringLit(kv.Key); key != "" && underscoredKeyRE.MatchString(key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// handlerTags collects every explicit json tag name declared on any struct field
// within a handler func literal.
func handlerTags(expr ast.Expr) map[string]bool {
	tags := map[string]bool{}
	fn, ok := expr.(*ast.FuncLit)
	if !ok {
		return tags
	}
	ast.Inspect(fn, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		for _, field := range st.Fields.List {
			if field.Tag == nil {
				continue
			}
			tag := reflect.StructTag(strings.Trim(field.Tag.Value, "`"))
			name, _, _ := strings.Cut(tag.Get("json"), ",")
			if name != "" && name != "-" {
				tags[name] = true
			}
		}
		return true
	})
	return tags
}

// The real MCP tool catalog must contain ZERO untagged underscored schema keys.
func TestMCPCatalogUnderscoredKeysAreExplicitlyTagged(t *testing.T) {
	src, err := os.ReadFile("mcp_server.go")
	if err != nil {
		t.Fatal(err)
	}
	violations, err := checkUnderscoredKeys(src, "mcp_server.go")
	if err != nil {
		t.Fatalf("sweep parse failed: %v", err)
	}
	if len(violations) != 0 {
		var b strings.Builder
		for _, v := range violations {
			fmt.Fprintf(&b, "\n  tool %s advertises underscored key %q with no explicit json tag", v.Tool, v.Key)
		}
		t.Fatalf("untagged underscored schema key(s) in the MCP catalog:%s", b.String())
	}
}

// The sweep genuinely can-fail: a synthetic tool that advertises an underscored
// key while its handler struct leaves the field untagged must be reported, naming
// both the tool and the key. This is the red-run demonstration for acceptance 3.
func TestMCPCatalogSweepFailsOnUntaggedUnderscoredKey(t *testing.T) {
	const synthetic = `package praector
var mcpSurface = map[string]mcpSurfaceEntry{
	"demo verb": {toolName: "praector_demo", privileged: true,
		schema: objectSchema(map[string]any{"collection": stringProp, "do_the_thing": boolProp}, "collection"),
		call: func(s *Service, raw json.RawMessage) (string, error) {
			var a struct {
				Collection  string
				DoTheThing  bool
			}
			_ = a
			return "", nil
		}},
}
`
	violations, err := checkUnderscoredKeys([]byte(synthetic), "synthetic.go")
	if err != nil {
		t.Fatalf("sweep parse of synthetic source failed: %v", err)
	}
	if len(violations) != 1 {
		t.Fatalf("expected exactly one violation from the untagged synthetic key, got %#v", violations)
	}
	if violations[0].Tool != "praector_demo" || violations[0].Key != "do_the_thing" {
		t.Fatalf("violation must name the tool and the offending key, got %#v", violations[0])
	}

	// The tagged counterpart must produce zero violations (so the guard is not
	// simply always-red).
	const tagged = `package praector
var mcpSurface = map[string]mcpSurfaceEntry{
	"demo verb": {toolName: "praector_demo",
		schema: objectSchema(map[string]any{"do_the_thing": boolProp}, "collection"),
		call: func(s *Service, raw json.RawMessage) (string, error) {
			var a struct {
				DoTheThing bool ` + "`json:\"do_the_thing\"`" + `
			}
			_ = a
			return "", nil
		}},
}
`
	ok, err := checkUnderscoredKeys([]byte(tagged), "synthetic.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(ok) != 0 {
		t.Fatalf("an explicitly tagged underscored key must pass the sweep, got %#v", ok)
	}
}
