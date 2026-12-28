package praector

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
)

var (
	boundAssignment = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\b(?:[ \t]+u?int(?:8|16|32|64)?)?[ \t]*(?::=|=|:)[ \t]*`)
	boundName       = regexp.MustCompile(`(?i:limit|ceiling|threshold|maximum|minimum|batch_?size|cap|capacity)$|^(?i:max|min|limit|cap)(?:$|[A-Z_])`)
	proseBound      = regexp.MustCompile(`(?i)\b(limit|ceiling|threshold|maximum|minimum|batch[ _-]?size|cap|max|min)\b(?:[ \t]+(?:of|is|to))?[ \t:=]+([0-9][0-9_]*(?:,[0-9]{3})*)\b`)
	hunkStart       = regexp.MustCompile(`^@@ -[0-9,]+ \+([0-9]+)`)
	testFile        = regexp.MustCompile(`(?i)(?:^|/)(?:test[s]?|testdata|__tests__|fixtures?|mocks?)/|(?:^|/)(?:test_|conftest\.py$)|(?:_test|\.test|\.spec)\.[^/]+$`)
)

func productionPath(file string) bool {
	return !documentationFile(file) && !testFile.MatchString(file) &&
		!(strings.HasPrefix(file, "parity/") && path.Ext(file) == ".py")
}

// Only fold a small, bounded subset of integer syntax. Dynamic inputs,
// fractional values, invalid shifts and partial expressions yield no cue.
func boundValue(expr string) (int64, bool) {
	if len(expr) > 128 {
		return 0, false
	}
	node, err := parser.ParseExpr(expr)
	if err != nil {
		return 0, false
	}
	v, ok := integerBound(node)
	return v, ok && v > 0 && v < math.MaxInt64
}

func integerBound(node ast.Expr) (int64, bool) {
	switch n := node.(type) {
	case *ast.ParenExpr:
		return integerBound(n.X)
	case *ast.BasicLit:
		if n.Kind == token.INT {
			v, err := strconv.ParseInt(n.Value, 0, 64)
			return v, err == nil
		}
	case *ast.BinaryExpr:
		a, ok := integerBound(n.X)
		if !ok {
			return 0, false
		}
		b, ok := integerBound(n.Y)
		if !ok {
			return 0, false
		}
		switch n.Op {
		case token.SHL:
			if b < 63 && a <= math.MaxInt64>>b {
				return a << b, true
			}
		case token.SHR:
			if b < 63 {
				return a >> b, true
			}
		case token.MUL:
			if b == 0 || a <= math.MaxInt64/b {
				return a * b, true
			}
		case token.ADD:
			if a <= math.MaxInt64-b {
				return a + b, true
			}
		case token.SUB:
			if a >= b {
				return a - b, true
			}
		case token.QUO:
			if b != 0 && a%b == 0 {
				return a / b, true
			}
		}
	}
	return 0, false
}

// Keep SQL detection separate from numeric bounds. A statement can supply
// both the database and write cues even when its caller is just "conn".
const (
	sqlTable    = `[\w$]+(?:\s*\.\s*[\w$]+)*`
	sqlConflict = `(?:\s+or\s+(?:rollback|abort|replace|fail|ignore))?`
)

var (
	sqlVerb  = regexp.MustCompile(`(?i)\b(insert|upsert|replace|update|delete|merge)\b`)
	sqlNoise = regexp.MustCompile("(?s)--[^\\n]*|/\\*.*?\\*/|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|`[^`]*`|\\[[^]]+\\]")
	sqlWrite = regexp.MustCompile(`(?i)(?:^|[;()])\s*(?:` +
		`(?:insert` + sqlConflict + `|insert\s+ignore|upsert|replace|merge)\s+into\s+` + sqlTable + `(?:\s*(?:$|\()|\s+(?:values?|default|select|set|with|as|using|on)\b)` +
		`|update` + sqlConflict + `\s+` + sqlTable + `(?:\s+(?:as\s+)?\w+)?\s+set\b` +
		`|delete\s+from\s+` + sqlTable + `(?:\s*(?:$|;)|\s+(?:as|where|using|returning|order|limit)\b))`)
)

// Discard SQL comments and data values. Keep a placeholder for quoted
// identifiers so that UPDATE "table" SET ... still matches.
func sqlCode(s string) string {
	return sqlNoise.ReplaceAllStringFunc(s, func(token string) string {
		switch token[0] {
		case '-', '/':
			return " "
		case '\'':
			return "?"
		default:
			return "identifier"
		}
	})
}

type literalMask struct {
	end     string
	literal strings.Builder
	writes  bool
}

func (m *literalMask) finish() {
	if !m.writes && sqlVerb.MatchString(m.literal.String()) {
		m.writes = sqlWrite.MatchString(sqlCode(m.literal.String()))
	}
	m.literal.Reset()
	m.end = ""
}

// Mask strings and comments before extracting assignments. Preserve a
// placeholder so expressions containing strings cannot become valid numbers.
func (m *literalMask) mask(line string, python bool) string {
	var b strings.Builder
	for len(line) > 0 {
		if m.end != "" {
			part, rest, closed := strings.Cut(line, m.end)
			if m.end != "*/" {
				m.literal.WriteString(part)
				m.literal.WriteByte('\n')
			}
			if !closed {
				break
			}
			line = rest
			m.finish()
			continue
		}
		switch {
		case strings.HasPrefix(line, "//") && !python || line[0] == '#':
			return b.String()
		case strings.HasPrefix(line, "/*"):
			m.finish()
			b.WriteByte(' ')
			m.end = "*/"
			line = line[2:]
		case strings.HasPrefix(line, "\"\"\"") || strings.HasPrefix(line, "'''") || line[0] == '`':
			size := 3
			if line[0] == '`' {
				size = 1
			}
			b.WriteByte('?')
			m.end = line[:size]
			line = line[size:]
		case line[0] == '"' || line[0] == '\'':
			b.WriteByte('?')
			end := line[0]
			line = line[1:]
			for len(line) > 0 {
				c := line[0]
				line = line[1:]
				if c == end {
					break
				}
				if c == '\\' && len(line) > 0 {
					c, line = line[0], line[1:]
					switch c {
					case 'n', 'r':
						c = '\n'
					case 't':
						c = ' '
					}
				}
				m.literal.WriteByte(c)
			}
		default:
			// Keep adjacent Python literals and Go string concatenations
			// together. A variable, argument separator or call ends the text.
			if m.literal.Len() > 0 && !strings.ContainsRune(" +\t", rune(line[0])) {
				m.finish()
			}
			b.WriteByte(line[0])
			line = line[1:]
		}
	}
	return b.String()
}

type limitCue struct {
	value        int64
	name, source string
}

func productionCues(diff string) (string, []limitCue, bool) {
	var risk strings.Builder
	var limits []limitCue
	var mask literalMask
	file := ""
	endHunk := func() {
		if strings.EqualFold(path.Ext(file), ".sql") {
			risk.WriteString(sqlCode(mask.literal.String()) + "\n")
		}
		mask.finish()
	}
	lineNo := 0
	production := true
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ ") {
			endHunk()
			file = strings.TrimPrefix(strings.TrimPrefix(line, "+++ "), "b/")
			production = productionPath(file)
			lineNo = 0
			continue
		}
		if !production {
			continue
		}
		if m := hunkStart.FindStringSubmatch(line); m != nil {
			lineNo, _ = strconv.Atoi(m[1])
			endHunk()
			continue
		}
		if strings.HasPrefix(line, " ") {
			lineNo++
			continue
		}
		if !strings.HasPrefix(line, "+") {
			continue
		}
		text := strings.TrimSpace(line[1:])
		if strings.EqualFold(path.Ext(file), ".sql") {
			mask.literal.WriteString(text + "\n")
			continue
		}
		code := mask.mask(text, path.Ext(file) == ".py")
		if strings.TrimSpace(code) != "" {
			// A zero-context hunk can begin inside an existing raw string.
			if !mask.writes && sqlVerb.MatchString(code) && sqlWrite.MatchString(code) {
				mask.writes = true
			}
			// Imports and SQL statements in strings still provide backend cues.
			risk.WriteString(code + "\n")
			if criticalChange.MatchString(text) {
				// Retain sensitive SQL and access-control string literals.
				risk.WriteString(" security ")
			}
			if databaseChange.MatchString(text) {
				risk.WriteString(" database ")
			}
		}
		for _, idx := range boundAssignment.FindAllStringSubmatchIndex(code, -1) {
			name := code[idx[2]:idx[3]]
			if !boundName.MatchString(name) || strings.Contains(code, "//") {
				continue
			}
			expr := code[idx[1]:]
			if i := strings.IndexAny(expr, ",;}"); i >= 0 {
				expr = expr[:i]
			}
			if n, ok := boundValue(strings.TrimSpace(expr)); ok {
				source := file
				if lineNo > 0 {
					source += ":" + strconv.Itoa(lineNo)
				}
				limits = append(limits, limitCue{n, name, source})
			}
		}
		if lineNo > 0 {
			lineNo++
		}
	}
	endHunk()
	return risk.String(), limits, mask.writes
}

func (c limitCue) kind() string {
	n := strings.ToLower(c.name)
	switch {
	case strings.Contains(n, "byte"), strings.Contains(n, "response"), strings.Contains(n, "payload"), strings.Contains(n, "body"):
		return "bytes"
	case strings.Contains(n, "token"):
		return "tokens"
	case strings.Contains(n, "time"), strings.Contains(n, "second"), strings.Contains(n, "duration"):
		return "duration"
	case strings.Contains(n, "worker"), strings.Contains(n, "retries"), strings.Contains(n, "attempt"), strings.Contains(n, "concurrent"):
		return "operations"
	}
	return "items"
}

func (p *VerificationPlan) addLimits(objective string, limits []limitCue, database bool) {
	for _, idx := range proseBound.FindAllStringSubmatchIndex(objective, -1) {
		tail := objective[idx[1]:]
		if strings.HasPrefix(tail, ".") && len(tail) > 1 && tail[1] >= '0' && tail[1] <= '9' {
			continue
		}
		if rest := strings.TrimSpace(tail); len(rest) > 0 && strings.ContainsRune("<>*/+", rune(rest[0])) {
			continue
		}
		v := strings.NewReplacer(",", "", "_", "").Replace(objective[idx[4]:idx[5]])
		if n, err := strconv.ParseInt(v, 10, 63); err == nil && n > 0 {
			name := objective[idx[2]:idx[3]]
			if words := strings.Fields(tail[:min(len(tail), 32)]); len(words) > 0 {
				unit := strings.ToLower(strings.Trim(words[0], ".,;:)"))
				switch unit {
				case "bytes", "tokens", "seconds", "workers", "attempts":
					name += " " + unit
				}
			}
			limits = append(limits, limitCue{n, name, "objective"})
		}
	}
	seen := map[string]bool{}
	counts := map[int64]int{}
	for _, c := range limits {
		// Prefer the more specific code location for a matching prose cue.
		id := fmt.Sprintf("%d:%s:%s", c.value, c.name, c.source)
		kindID := fmt.Sprintf("%d:%s", c.value, c.kind())
		if seen[id] || (c.source == "objective" && seen[kindID]) {
			continue
		}
		seen[id], seen[kindID] = true, true
		n := c.value
		counts[n]++
		key := "boundary:" + strconv.FormatInt(n, 10)
		if counts[n] > 1 {
			key += ":" + strconv.Itoa(counts[n])
		}
		p.Level = "strict"
		p.Checks[key] = fmt.Sprintf("%s at %s (%s). Exercise %d, %d, %d through a real caller, including relevant optional inputs and fallback. Use bounded fixtures.", c.name, c.source, c.kind(), n-1, n, n+1)
		if database && c.kind() == "items" {
			p.Checks["downstream_budget"] = "Derive the effective per-query capacity from the backend parameter limit, fixed and optional arguments, and per-item cost. Force the large-input path at capacity and one over it, with and without context. Assert complete ordered results."
		}
	}
}
