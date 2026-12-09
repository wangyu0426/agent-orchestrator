// Package dagmanifest defines the versioned, strictly parsed dependency DAG
// manifest embedded in a configured root issue body.
//
// The manifest is the sole authoritative scheduling graph: membership (the
// keys of Nodes) and prerequisite edges (the values). GitHub's native
// sub-issue and blocked-by relationships are never consulted. Root issue text
// is untrusted input, so the accepted syntax is a deliberately tiny YAML
// subset parsed by hand: no anchors, aliases, tags, merge keys, multi-document
// streams, nested structures or unknown keys can exist by construction.
//
//	<!-- ao-dag:begin -->
//	```yaml
//	schema: ao-dag/v1
//	nodes:
//	  395: []
//	  396: [395]
//	external: [350]
//	```
//	<!-- ao-dag:end -->
//
// All issue references are bare numbers in the root's own repository.
package dagmanifest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	// SchemaV1 is the only supported schema identifier.
	SchemaV1 = "ao-dag/v1"
	// BeginMarker opens the manifest block in a root body.
	BeginMarker = "<!-- ao-dag:begin -->"
	// EndMarker closes the manifest block in a root body.
	EndMarker = "<!-- ao-dag:end -->"

	// MaxBlockBytes bounds the manifest block (markers excluded).
	MaxBlockBytes = 48 << 10
	// MaxNodes bounds the members of one manifest (the resolver's per-root limit).
	MaxNodes = 500
	// MaxEdges bounds the prerequisite edges of one manifest.
	MaxEdges = 5000
	// MaxExternal bounds the declared external prerequisites of one manifest.
	MaxExternal = 100
	// MaxIssueNumber guards against absurd references.
	MaxIssueNumber = 1 << 31
)

// ErrNoManifest reports that a body contains no manifest block.
var ErrNoManifest = errors.New("root issue body has no ao-dag manifest")

// Manifest is one root's validated dependency graph.
type Manifest struct {
	// Nodes maps each member issue to its sorted, unique prerequisites.
	Nodes map[int][]int
	// External lists declared prerequisite-only issues of the same repository
	// that are not members of this root. They are completion evidence only.
	External []int
}

// Error is a manifest syntax or validation failure with a stable, safe text.
type Error struct{ Msg string }

func (e *Error) Error() string { return "ao-dag manifest: " + e.Msg }

func fail(format string, args ...any) error { return &Error{Msg: fmt.Sprintf(format, args...)} }

// Extract finds the single manifest block in body, parses and validates it for
// the given root, and returns the manifest. Marker lines inside unrelated
// fenced code blocks are prose, not metadata.
func Extract(body string, root int) (Manifest, error) {
	block, _, _, err := locate(body)
	if err != nil {
		return Manifest{}, err
	}
	m, err := Parse(block)
	if err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(root); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// locate returns the YAML text and the byte offsets [start,end) of the whole
// marker-delimited block (begin marker line through end marker line).
func locate(body string) (yamlText string, start, end int, err error) {
	var (
		fenced             bool
		fenceChar          byte
		fenceLen           int
		begins, ends       int
		beginAt, beginLine = -1, -1
		endAt, endLine     = -1, -1
		lines              = splitLines(body)
	)
	for i, l := range lines {
		trimmed := strings.TrimSpace(l.text)
		if ch, n, ok := fenceOpen(trimmed); ok {
			switch {
			case !fenced:
				fenced, fenceChar, fenceLen = true, ch, n
			case ch == fenceChar && n >= fenceLen && strings.Trim(trimmed, string(ch)) == "":
				fenced = false
			}
			continue
		}
		if fenced {
			continue
		}
		switch trimmed {
		case BeginMarker:
			begins++
			beginAt, beginLine = l.start, i
		case EndMarker:
			ends++
			endAt, endLine = l.end, i
		}
	}
	switch {
	case begins == 0 && ends == 0:
		return "", 0, 0, ErrNoManifest
	case begins != 1 || ends != 1:
		return "", 0, 0, fail("expected exactly one begin and one end marker, found %d and %d", begins, ends)
	case endLine < beginLine:
		return "", 0, 0, fail("end marker precedes begin marker")
	}
	inner := lines[beginLine+1 : endLine]
	// Trim blank lines around the fenced block.
	for len(inner) > 0 && strings.TrimSpace(inner[0].text) == "" {
		inner = inner[1:]
	}
	for len(inner) > 0 && strings.TrimSpace(inner[len(inner)-1].text) == "" {
		inner = inner[:len(inner)-1]
	}
	if len(inner) < 2 || strings.TrimSpace(inner[0].text) != "```yaml" || strings.TrimSpace(inner[len(inner)-1].text) != "```" {
		return "", 0, 0, fail("manifest block must be one ```yaml fenced block")
	}
	var sb strings.Builder
	for _, l := range inner[1 : len(inner)-1] {
		sb.WriteString(l.text)
		sb.WriteByte('\n')
	}
	if sb.Len() > MaxBlockBytes {
		return "", 0, 0, fail("manifest block exceeds %d bytes", MaxBlockBytes)
	}
	return sb.String(), beginAt, endAt, nil
}

type bodyLine struct {
	text       string
	start, end int // end includes the trailing newline when present
}

func splitLines(body string) []bodyLine {
	var out []bodyLine
	pos := 0
	for pos < len(body) {
		nl := strings.IndexByte(body[pos:], '\n')
		next := len(body)
		text := body[pos:]
		if nl >= 0 {
			next = pos + nl + 1
			text = body[pos : pos+nl]
		}
		out = append(out, bodyLine{text: strings.TrimSuffix(text, "\r"), start: pos, end: next})
		pos = next
	}
	return out
}

// fenceOpen recognizes a code-fence line (``` or ~~~, at least three).
func fenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

// Parse reads the restricted YAML subset. It enforces syntax only; call
// Validate for graph rules.
func Parse(text string) (Manifest, error) {
	m := Manifest{Nodes: map[int][]int{}}
	var schema string
	seenSchema, seenNodes, seenExternal, inNodes := false, false, false, false
	for n, raw := range strings.Split(text, "\n") {
		lineNo := n + 1
		line := strings.TrimRight(raw, " \t\r")
		if strings.ContainsRune(line, '\t') {
			return Manifest{}, fail("line %d: tabs are not allowed", lineNo)
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if i := strings.Index(line, " #"); i >= 0 {
			line = strings.TrimRight(line[:i], " ")
		}
		indented := strings.HasPrefix(line, " ")
		if !indented {
			inNodes = false
			key, value, ok := strings.Cut(line, ":")
			if !ok {
				return Manifest{}, fail("line %d: expected key: value", lineNo)
			}
			value = strings.TrimSpace(value)
			switch key {
			case "schema":
				if seenSchema {
					return Manifest{}, fail("line %d: duplicate key schema", lineNo)
				}
				seenSchema, schema = true, value
			case "nodes":
				if seenNodes {
					return Manifest{}, fail("line %d: duplicate key nodes", lineNo)
				}
				if value != "" {
					return Manifest{}, fail("line %d: nodes must be a block of `<issue>: [<prerequisites>]` lines", lineNo)
				}
				seenNodes, inNodes = true, true
			case "external":
				if seenExternal {
					return Manifest{}, fail("line %d: duplicate key external", lineNo)
				}
				list, err := parseList(value)
				if err != nil {
					return Manifest{}, fail("line %d: external: %v", lineNo, err)
				}
				seenExternal = true
				m.External = list
			default:
				return Manifest{}, fail("line %d: unknown key %q", lineNo, key)
			}
			continue
		}
		if !inNodes {
			return Manifest{}, fail("line %d: unexpected indentation", lineNo)
		}
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			return Manifest{}, fail("line %d: expected `<issue>: [<prerequisites>]`", lineNo)
		}
		issue, err := parseIssue(key)
		if err != nil {
			return Manifest{}, fail("line %d: %v", lineNo, err)
		}
		if _, dup := m.Nodes[issue]; dup {
			return Manifest{}, fail("line %d: duplicate node #%d", lineNo, issue)
		}
		deps, err := parseList(strings.TrimSpace(value))
		if err != nil {
			return Manifest{}, fail("line %d: node #%d: %v", lineNo, issue, err)
		}
		if len(m.Nodes) >= MaxNodes {
			return Manifest{}, fail("manifest exceeds %d nodes", MaxNodes)
		}
		m.Nodes[issue] = deps
	}
	if !seenSchema {
		return Manifest{}, fail("missing schema")
	}
	if schema != SchemaV1 {
		return Manifest{}, fail("unsupported schema %q (supported: %s)", schema, SchemaV1)
	}
	if !seenNodes {
		return Manifest{}, fail("missing nodes")
	}
	return m, nil
}

func parseIssue(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "0") && len(s) > 1 {
		return 0, fmt.Errorf("invalid issue number %q", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n >= MaxIssueNumber {
		return 0, fmt.Errorf("invalid issue number %q (bare same-repository numbers only)", s)
	}
	return n, nil
}

// parseList parses a flow list of issue numbers: [] or [1, 2]. Duplicates are
// rejected; order is normalized so the semantic hash ignores formatting.
func parseList(s string) ([]int, error) {
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("expected a flow list like [1, 2]")
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	out := []int{}
	if inner == "" {
		return out, nil
	}
	seen := map[int]bool{}
	for _, part := range strings.Split(inner, ",") {
		n, err := parseIssue(part)
		if err != nil {
			return nil, err
		}
		if seen[n] {
			return nil, fmt.Errorf("duplicate reference #%d", n)
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

// Validate enforces graph rules for a manifest owned by root.
func (m Manifest) Validate(root int) error {
	if len(m.Nodes) > MaxNodes {
		return fail("manifest exceeds %d nodes", MaxNodes)
	}
	if len(m.External) > MaxExternal {
		return fail("manifest exceeds %d external references", MaxExternal)
	}
	external := make(map[int]bool, len(m.External))
	for _, e := range m.External {
		if e == root {
			return fail("external reference #%d is the root itself", e)
		}
		if _, member := m.Nodes[e]; member {
			return fail("#%d is both a member and an external prerequisite", e)
		}
		if external[e] {
			return fail("duplicate external reference #%d", e)
		}
		external[e] = true
	}
	edges := 0
	for issue, deps := range m.Nodes {
		if issue == root {
			return fail("the root #%d cannot be a member of its own manifest", root)
		}
		seen := map[int]bool{}
		for _, d := range deps {
			switch {
			case d == issue:
				return fail("#%d depends on itself", issue)
			case d == root:
				return fail("#%d depends on the root #%d", issue, root)
			case seen[d]:
				return fail("#%d lists prerequisite #%d twice", issue, d)
			}
			seen[d] = true
			if _, member := m.Nodes[d]; !member && !external[d] {
				return fail("#%d depends on #%d, which is neither a member nor a declared external prerequisite", issue, d)
			}
			edges++
		}
	}
	if edges > MaxEdges {
		return fail("manifest exceeds %d edges", MaxEdges)
	}
	if cycle := m.findCycle(); cycle != 0 {
		return fail("dependency cycle includes #%d", cycle)
	}
	return nil
}

// findCycle returns a member on a cycle, or 0.
func (m Manifest) findCycle() int {
	const (
		unseen = iota
		visiting
		done
	)
	state := make(map[int]int, len(m.Nodes))
	issues := m.Members()
	var visit func(int) int
	visit = func(n int) int {
		switch state[n] {
		case visiting:
			return n
		case done:
			return 0
		}
		state[n] = visiting
		for _, d := range m.Nodes[n] {
			if _, member := m.Nodes[d]; !member {
				continue
			}
			if c := visit(d); c != 0 {
				return c
			}
		}
		state[n] = done
		return 0
	}
	for _, n := range issues {
		if c := visit(n); c != 0 {
			return c
		}
	}
	return 0
}

// Members returns the sorted member issue numbers.
func (m Manifest) Members() []int {
	out := make([]int, 0, len(m.Nodes))
	for n := range m.Nodes {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// EdgeCount returns the number of prerequisite edges.
func (m Manifest) EdgeCount() int {
	n := 0
	for _, d := range m.Nodes {
		n += len(d)
	}
	return n
}

// Canonical renders the deterministic YAML text (no fence, no markers).
func (m Manifest) Canonical() string {
	var sb strings.Builder
	sb.WriteString("schema: " + SchemaV1 + "\nnodes:\n")
	for _, n := range m.Members() {
		deps := append([]int(nil), m.Nodes[n]...)
		sort.Ints(deps)
		sb.WriteString("  " + strconv.Itoa(n) + ": " + formatList(deps) + "\n")
	}
	if len(m.External) > 0 {
		ext := append([]int(nil), m.External...)
		sort.Ints(ext)
		sb.WriteString("external: " + formatList(ext) + "\n")
	}
	return sb.String()
}

func formatList(values []int) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(v)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Hash is the SHA-256 of the canonical text: the manifest's semantic identity,
// independent of surrounding prose and formatting.
func (m Manifest) Hash() string {
	sum := sha256.Sum256([]byte(m.Canonical()))
	return hex.EncodeToString(sum[:])
}

// Block renders the complete marker-delimited block.
func (m Manifest) Block() string {
	return BeginMarker + "\n```yaml\n" + m.Canonical() + "```\n" + EndMarker
}

// Embed returns body with the manifest block replaced by m, or appended after
// the existing prose when none exists. All other bytes are preserved verbatim.
func Embed(body string, m Manifest) (string, error) {
	_, start, end, err := locate(body)
	if errors.Is(err, ErrNoManifest) {
		sep := ""
		switch {
		case body == "":
		case strings.HasSuffix(body, "\n\n"):
		case strings.HasSuffix(body, "\n"):
			sep = "\n"
		default:
			sep = "\n\n"
		}
		return body + sep + m.Block() + "\n", nil
	}
	if err != nil {
		return "", err
	}
	trailing := ""
	if end > start && strings.HasSuffix(body[start:end], "\n") {
		trailing = "\n"
	}
	return body[:start] + m.Block() + trailing + body[end:], nil
}

// Diff is the semantic difference between two manifests.
type Diff struct {
	AddedNodes      []int
	RemovedNodes    []int
	AddedEdges      [][2]int // {dependent, prerequisite}
	RemovedEdges    [][2]int
	AddedExternal   []int
	RemovedExternal []int
}

// Empty reports whether the manifests are semantically identical.
func (d Diff) Empty() bool {
	return len(d.AddedNodes)+len(d.RemovedNodes)+len(d.AddedEdges)+len(d.RemovedEdges)+len(d.AddedExternal)+len(d.RemovedExternal) == 0
}

// Compare computes the semantic node/edge diff from old to next.
func Compare(old, next Manifest) Diff {
	var d Diff
	for _, n := range next.Members() {
		if _, ok := old.Nodes[n]; !ok {
			d.AddedNodes = append(d.AddedNodes, n)
		}
	}
	for _, n := range old.Members() {
		if _, ok := next.Nodes[n]; !ok {
			d.RemovedNodes = append(d.RemovedNodes, n)
		}
	}
	oldEdges, newEdges := edgeSet(old), edgeSet(next)
	for _, e := range sortedEdges(newEdges) {
		if !oldEdges[e] {
			d.AddedEdges = append(d.AddedEdges, e)
		}
	}
	for _, e := range sortedEdges(oldEdges) {
		if !newEdges[e] {
			d.RemovedEdges = append(d.RemovedEdges, e)
		}
	}
	d.AddedExternal, d.RemovedExternal = setDiff(old.External, next.External)
	return d
}

func edgeSet(m Manifest) map[[2]int]bool {
	out := map[[2]int]bool{}
	for n, deps := range m.Nodes {
		for _, dep := range deps {
			out[[2]int{n, dep}] = true
		}
	}
	return out
}

func sortedEdges(set map[[2]int]bool) [][2]int {
	out := make([][2]int, 0, len(set))
	for e := range set {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

func setDiff(old, next []int) (added, removed []int) {
	o, n := map[int]bool{}, map[int]bool{}
	for _, v := range old {
		o[v] = true
	}
	for _, v := range next {
		n[v] = true
	}
	for v := range n {
		if !o[v] {
			added = append(added, v)
		}
	}
	for v := range o {
		if !n[v] {
			removed = append(removed, v)
		}
	}
	sort.Ints(added)
	sort.Ints(removed)
	return added, removed
}

// Remove returns body without the manifest block (and the line break that
// terminated it). A body with no block is returned unchanged. It is the
// inverse of Embed's append case up to the separator Embed added.
func Remove(body string) (string, error) {
	_, start, end, err := locate(body)
	if errors.Is(err, ErrNoManifest) {
		return body, nil
	}
	if err != nil {
		return "", err
	}
	return body[:start] + body[end:], nil
}
