package roadmap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	yaml "gopkg.in/yaml.v3"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/service/roadmap"
)

// This test keeps three things in lockstep: the generated OpenAPI spec, the
// published JSON Schema (contracts/roadmap/roadmap-v1.schema.json), and the
// synthetic example fixtures. Regenerate the schema and fixtures with
//
//	UPDATE_ROADMAP_CONTRACT=1 go test ./internal/service/roadmap -run Contract
const (
	specPath   = "../../httpd/apispec/openapi.yaml"
	contractDS = "../../../../contracts/roadmap"
)

func updating() bool { return os.Getenv("UPDATE_ROADMAP_CONTRACT") == "1" }

func compareOrWrite(t *testing.T, path string, got []byte) {
	t.Helper()
	got = append(bytes.TrimRight(got, "\n"), '\n')
	if updating() {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with UPDATE_ROADMAP_CONTRACT=1)", err)
	}
	if !bytes.Equal(want, got) {
		t.Fatalf("%s is out of date; run with UPDATE_ROADMAP_CONTRACT=1 and review the diff", path)
	}
}

func buildJSONSchema(t *testing.T) (map[string]any, []byte) {
	t.Helper()
	raw, err := os.ReadFile(specPath)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	defs := map[string]any{}
	var collect func(name string)
	collect = func(name string) {
		if _, done := defs[name]; done {
			return
		}
		s, ok := schemas[name]
		if !ok {
			t.Fatalf("schema %s missing from openapi.yaml", name)
		}
		defs[name] = s
		walkRefs(s, func(ref string) { collect(strings.TrimPrefix(ref, "#/components/schemas/")) })
	}
	collect("RoadmapSnapshot")
	collect("RoadmapIssueDetail")
	doc := map[string]any{
		"$schema":     "https://json-schema.org/draft/2020-12/schema",
		"$id":         "https://schemas.agent-orchestrator.invalid/roadmap/v1.json",
		"title":       "AO roadmap read model v1",
		"description": "Response bodies of GET /api/v1/projects/{id}/roadmap (RoadmapSnapshot) and GET /api/v1/projects/{id}/roadmap/issues/{number} (RoadmapIssueDetail). Generated from backend/internal/httpd/apispec/openapi.yaml; do not edit by hand.",
		"oneOf":       []any{map[string]any{"$ref": "#/$defs/RoadmapSnapshot"}, map[string]any{"$ref": "#/$defs/RoadmapIssueDetail"}},
		"$defs":       defs,
	}
	out, err := json.Marshal(rewriteRefs(doc))
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", "  "); err != nil {
		t.Fatal(err)
	}
	var back map[string]any
	_ = json.Unmarshal(out, &back)
	return back, pretty.Bytes()
}

func walkRefs(v any, fn func(string)) {
	switch x := v.(type) {
	case map[string]any:
		if ref, ok := x["$ref"].(string); ok {
			fn(ref)
		}
		for _, c := range x {
			walkRefs(c, fn)
		}
	case []any:
		for _, c := range x {
			walkRefs(c, fn)
		}
	}
}

func rewriteRefs(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, c := range x {
			if s, ok := c.(string); ok && k == "$ref" {
				c = strings.Replace(s, "#/components/schemas/", "#/$defs/", 1)
			} else {
				c = rewriteRefs(c)
			}
			out[k] = c
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, c := range x {
			out[i] = rewriteRefs(c)
		}
		return out
	}
	return v
}

// validate is a deliberately small JSON Schema checker covering what the
// generated schema uses: $ref, type, enum, required, properties, items,
// additionalProperties, minimum. Unknown properties are rejected so that a
// fixture or implementation field missing from the schema fails the test.
func validate(root map[string]any, schema map[string]any, v any, path string) []string {
	if ref, ok := schema["$ref"].(string); ok {
		name := strings.TrimPrefix(ref, "#/$defs/")
		return validate(root, root["$defs"].(map[string]any)[name].(map[string]any), v, path)
	}
	var errs []string
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if e == v {
				found = true
			}
		}
		if !found {
			errs = append(errs, fmt.Sprintf("%s: %v not in enum %v", path, v, enum))
		}
	}
	switch schema["type"] {
	case "object":
		obj, ok := v.(map[string]any)
		if !ok {
			return append(errs, path+": want object")
		}
		props, _ := schema["properties"].(map[string]any)
		if req, ok := schema["required"].([]any); ok {
			for _, r := range req {
				if _, has := obj[r.(string)]; !has {
					errs = append(errs, path+": missing required "+r.(string))
				}
			}
		}
		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch {
			case props[k] != nil:
				errs = append(errs, validate(root, props[k].(map[string]any), obj[k], path+"."+k)...)
			case schema["additionalProperties"] != nil:
				if ap, ok := schema["additionalProperties"].(map[string]any); ok {
					errs = append(errs, validate(root, ap, obj[k], path+"."+k)...)
				}
			default:
				errs = append(errs, path+": unknown property "+k)
			}
		}
	case "array":
		arr, ok := v.([]any)
		if !ok {
			return append(errs, path+": want array")
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, e := range arr {
				errs = append(errs, validate(root, items, e, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	case "string":
		if _, ok := v.(string); !ok {
			errs = append(errs, path+": want string")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			errs = append(errs, path+": want boolean")
		}
	case "integer", "number":
		n, ok := v.(float64)
		if !ok {
			return append(errs, path+": want number")
		}
		if min, ok := schema["minimum"].(float64); ok && n < min {
			errs = append(errs, fmt.Sprintf("%s: %v below minimum", path, n))
		}
	}
	return errs
}

func TestContractJSONSchemaMatchesOpenAPI(t *testing.T) {
	_, pretty := buildJSONSchema(t)
	compareOrWrite(t, filepath.Join(contractDS, "roadmap-v1.schema.json"), pretty)
}

func TestContractExamplesMatchImplementationAndSchema(t *testing.T) {
	schema, _ := buildJSONSchema(t)
	g, st := scenario()
	svc := roadmap.New(g, st)
	ctx := context.Background()

	snapshot, err := svc.Snapshot(ctx, "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	multi, err := svc.Issue(ctx, "demo", 102)
	if err != nil {
		t.Fatal(err)
	}
	undispatched, err := svc.Issue(ctx, "demo", 103)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := roadmap.New(fakeGraph{domain.TrackerDependencyGraphView{
		ProjectID: "demo", Freshness: domain.TrackerDependencyGraphAbsent,
		ConfiguredRoots: []domain.TrackerDependencyRoot{{Issue: 100, ReleaseAssignee: "alice"}},
	}}, &fakeStore{}).Snapshot(ctx, "demo", roadmap.SnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	examples := map[string]any{
		"snapshot-fan-in-out.json":        snapshot,
		"issue-multiple-attempts.json":    multi,
		"issue-blocked-undispatched.json": undispatched,
		"snapshot-graph-unavailable.json": empty,
	}
	for name, value := range examples {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		compareOrWrite(t, filepath.Join(contractDS, "examples", name), raw)

		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		def := "RoadmapSnapshot"
		if strings.HasPrefix(name, "issue-") {
			def = "RoadmapIssueDetail"
		}
		top := map[string]any{"$ref": "#/$defs/" + def}
		for _, e := range validate(schema, top, decoded, name) {
			t.Error(e)
		}
	}
}

func TestContractExamplesCarryNoSensitiveFields(t *testing.T) {
	dir := filepath.Join(contractDS, "examples")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	for _, e := range entries {
		raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		text := strings.ToLower(string(raw))
		for _, banned := range []string{"http://", "https://", "logtail", "prompt", "token", "password", "authorization", "body\""} {
			if strings.Contains(text, banned) {
				t.Errorf("%s contains %q", e.Name(), banned)
			}
		}
	}
}
