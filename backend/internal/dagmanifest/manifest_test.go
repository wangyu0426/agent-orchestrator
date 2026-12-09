package dagmanifest

import (
	"strings"
	"testing"
)

const goodBlock = "<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n  395: []\n  396: [395]\n  397: [396, 395]\nexternal: [350]\n```\n<!-- ao-dag:end -->"

func TestExtractValid(t *testing.T) {
	body := "# Pipeline\n\nSome prose.\n\n" + goodBlock + "\n\nTrailing prose.\n"
	m, err := Extract(body, 394)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Nodes[397]; len(got) != 2 || got[0] != 395 || got[1] != 396 {
		t.Fatalf("deps not normalized: %v", got)
	}
	if len(m.External) != 1 || m.External[0] != 350 {
		t.Fatalf("external = %v", m.External)
	}
	if first, second := m.Hash(), m.Hash(); first != second || len(first) != 64 {
		t.Fatal("hash unstable")
	}
}

func TestExtractRejects(t *testing.T) {
	wrap := func(yaml string) string {
		return "<!-- ao-dag:begin -->\n```yaml\n" + yaml + "```\n<!-- ao-dag:end -->\n"
	}
	cases := map[string]struct{ body, want string }{
		"missing":         {"no manifest here", "no ao-dag manifest"},
		"duplicate":       {goodBlock + "\n" + goodBlock, "exactly one"},
		"unterminated":    {"<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\n", "exactly one"},
		"no fence":        {"<!-- ao-dag:begin -->\nschema: ao-dag/v1\n<!-- ao-dag:end -->", "fenced"},
		"bad schema":      {wrap("schema: ao-dag/v2\nnodes:\n  1: []\n"), "unsupported schema"},
		"missing schema":  {wrap("nodes:\n  1: []\n"), "missing schema"},
		"unknown key":     {wrap("schema: ao-dag/v1\nowner: x\nnodes:\n  1: []\n"), "unknown key"},
		"anchor":          {wrap("schema: ao-dag/v1\nnodes: &a\n  1: []\n"), "block of"},
		"alias value":     {wrap("schema: ao-dag/v1\nnodes:\n  1: *a\n"), "flow list"},
		"tag":             {wrap("schema: ao-dag/v1\nnodes:\n  1: !!seq []\n"), "flow list"},
		"nested":          {wrap("schema: ao-dag/v1\nnodes:\n  1:\n    - 2\n"), "flow list"},
		"duplicate node":  {wrap("schema: ao-dag/v1\nnodes:\n  1: []\n  1: []\n"), "duplicate node"},
		"duplicate key":   {wrap("schema: ao-dag/v1\nschema: ao-dag/v1\nnodes:\n  1: []\n"), "duplicate key"},
		"cross repo ref":  {wrap("schema: ao-dag/v1\nnodes:\n  1: [o/r#2]\n"), "invalid issue number"},
		"zero":            {wrap("schema: ao-dag/v1\nnodes:\n  0: []\n"), "invalid issue number"},
		"leading zero":    {wrap("schema: ao-dag/v1\nnodes:\n  01: []\n"), "invalid issue number"},
		"missing nodes":   {wrap("schema: ao-dag/v1\n"), "missing nodes"},
		"self":            {wrap("schema: ao-dag/v1\nnodes:\n  1: [1]\n"), "depends on itself"},
		"cycle":           {wrap("schema: ao-dag/v1\nnodes:\n  1: [2]\n  2: [1]\n"), "cycle"},
		"undeclared ref":  {wrap("schema: ao-dag/v1\nnodes:\n  1: [9]\n"), "neither a member"},
		"root member":     {wrap("schema: ao-dag/v1\nnodes:\n  394: []\n"), "root"},
		"root dependency": {wrap("schema: ao-dag/v1\nnodes:\n  1: [394]\nexternal: [394]\n"), "root"},
		"external member": {wrap("schema: ao-dag/v1\nnodes:\n  1: []\nexternal: [1]\n"), "both a member"},
		"duplicate dep":   {wrap("schema: ao-dag/v1\nnodes:\n  1: []\n  2: [1, 1]\n"), "duplicate reference"},
		"tab":             {wrap("schema: ao-dag/v1\nnodes:\n\t1: []\n"), "tabs"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Extract(tc.body, 394)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestMarkersInsideOtherFencesAreProse(t *testing.T) {
	body := "Docs:\n```\n<!-- ao-dag:begin -->\n<!-- ao-dag:begin -->\n```\n\n" + goodBlock + "\n"
	if _, err := Extract(body, 394); err != nil {
		t.Fatal(err)
	}
}

func TestBounds(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("schema: ao-dag/v1\nnodes:\n")
	for i := 1; i <= MaxNodes+1; i++ {
		sb.WriteString("  " + itoa(i) + ": []\n")
	}
	if _, err := Parse(sb.String()); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
	huge := "<!-- ao-dag:begin -->\n```yaml\n" + strings.Repeat("# pad\n", MaxBlockBytes) + "```\n<!-- ao-dag:end -->"
	if _, err := Extract(huge, 1); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %v", err)
	}
}

func itoa(n int) string {
	return strings.TrimSpace(strings.ReplaceAll(fmtInt(n), " ", ""))
}

func fmtInt(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

func TestEmbedPreservesProseAndIsIdempotent(t *testing.T) {
	prose := "# Title\n\nHuman *Markdown* with `code` and a list:\n- a\n- b\n"
	m := Manifest{Nodes: map[int][]int{2: {1}, 1: {}}}
	once, err := Embed(prose, m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(once, prose) {
		t.Fatalf("prose changed:\n%s", once)
	}
	got, err := Extract(once, 99)
	if err != nil || got.Hash() != m.Hash() {
		t.Fatalf("round trip: %v", err)
	}
	m2 := Manifest{Nodes: map[int][]int{1: {}, 2: {1}, 3: {2}}}
	updated, err := Embed(once+"\nAfter.\n", m2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(updated, prose) || !strings.HasSuffix(updated, "\nAfter.\n") {
		t.Fatalf("surrounding text changed:\n%s", updated)
	}
	if strings.Count(updated, BeginMarker) != 1 {
		t.Fatal("block duplicated")
	}
	again, _ := Embed(updated, m2)
	if again != updated {
		t.Fatal("embed not idempotent")
	}
}

func TestCompare(t *testing.T) {
	old := Manifest{Nodes: map[int][]int{1: {}, 2: {1}}, External: []int{9}}
	next := Manifest{Nodes: map[int][]int{1: {}, 2: {}, 3: {1, 2}}}
	d := Compare(old, next)
	if len(d.AddedNodes) != 1 || d.AddedNodes[0] != 3 || len(d.RemovedNodes) != 0 {
		t.Fatalf("nodes: %+v", d)
	}
	if len(d.AddedEdges) != 2 || len(d.RemovedEdges) != 1 || d.RemovedEdges[0] != [2]int{2, 1} {
		t.Fatalf("edges: %+v", d)
	}
	if len(d.RemovedExternal) != 1 || d.RemovedExternal[0] != 9 {
		t.Fatalf("external: %+v", d)
	}
	if !Compare(old, old).Empty() {
		t.Fatal("identical manifests must have an empty diff")
	}
}

func TestEmptyNodesIsAValidEmptyRoot(t *testing.T) {
	m, err := Extract("<!-- ao-dag:begin -->\n```yaml\nschema: ao-dag/v1\nnodes:\n```\n<!-- ao-dag:end -->\n", 7)
	if err != nil || len(m.Nodes) != 0 {
		t.Fatalf("empty root manifest: %v %v", m, err)
	}
	if again, err := Extract(Manifest{Nodes: map[int][]int{}}.Block(), 7); err != nil || again.Hash() != m.Hash() {
		t.Fatalf("canonical empty manifest must round trip: %v", err)
	}
}
