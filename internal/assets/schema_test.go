package assets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func assertA(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func compileDoc(t *testing.T, doc M) *jsonschema.Schema {
	t.Helper()
	c, u := jsonschema.NewCompiler(), "https://local.invalid/argo-schema.json"
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(offlineLoader{})
	assertA(t, c.AddResource(u, doc) == nil, "AddResource failed")
	return must(c.Compile(u))
}
func TestColdCompileWaitCancelsAndWarmCacheBypassesGate(t *testing.T) {
	const api = "argoproj.io/v1alpha1"
	warm := must(Compile(context.Background(), "3.6.0", api, "Workflow"))
	compiledSchemas.Delete(must(compat.SchemaFile("3.6.0", api, "WorkflowTemplate")))
	func() {
		schemaCompilation <- struct{}{}
		defer func() { <-schemaCompilation }()
		type reply struct {
			kind   string
			schema *jsonschema.Schema
			err    error
		}
		ch := make(chan reply, 2)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		for _, q := range []struct {
			kind string
			ctx  context.Context
		}{{"Workflow", context.Background()}, {"WorkflowTemplate", ctx}} {
			go func() { s, err := Compile(q.ctx, "3.6.0", api, q.kind); ch <- reply{q.kind, s, err} }()
		}
		for range 2 {
			select {
			case r := <-ch:
				assertA(t, (r.kind != "Workflow" || r.err == nil && r.schema == warm) && (r.kind != "WorkflowTemplate" || errors.Is(r.err, context.DeadlineExceeded)), "gate failed: %+v", r)
			case <-time.After(time.Second):
				t.Fatal("compile wait did not terminate on cancellation")
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	must(Compile(ctx, "3.6.0", api, "WorkflowTemplate"))
}
func TestCompactedReleasePreservesValidationAndFieldMetadata(t *testing.T) {
	const api = "argoproj.io/v1alpha1"
	original, compacted := compileDoc(t, must(readDocument(must(compat.SchemaFile("4.0.0", api, "Workflow"))))), must(Compile(context.Background(), "4.0.0", api, "Workflow"))
	type violation struct{ Path, Kind, Message string }
	violations := func(err error) (out []violation) {
		var collect func(*jsonschema.ValidationError)
		collect = func(e *jsonschema.ValidationError) {
			if len(e.Causes) == 0 {
				out = append(out, violation{strings.Join(e.InstanceLocation, "/"), fmt.Sprintf("%T", e.ErrorKind), e.Error()})
			}
			for _, c := range e.Causes {
				collect(c)
			}
		}
		if err != nil {
			ve, ok := err.(*jsonschema.ValidationError)
			assertA(t, ok, "unexpected validation error: %v", err)
			collect(ve)
		}
		slices.SortFunc(out, func(a, b violation) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		return out
	}
	for _, tc := range []struct{ name, spec, path, kind string }{
		{"valid", `{"templates":[{"name":"main","container":{"image":"alpine"}}]}`, "", ""},
		{"required", `{"templates":[{"name":"main","container":{"ports":[{"protocol":"TCP"}]}}]}`, "spec/templates/0/container/ports/0", "*kind.Required"},
		{"type", `{"parallelism":"many"}`, "spec/parallelism", "*kind.Type"},
		{"enum", `{"artifactGC":{"strategy":"Sometimes"}}`, "spec/artifactGC/strategy", "*kind.Enum"},
		{"minimum", `{"parallelism":0}`, "spec/parallelism", "*kind.Minimum"},
		{"exclusive-template-kinds", `{"templates":[{"name":"main","container":{},"suspend":{}}]}`, "spec/templates/0", "*kind.Not"},
		{"open-additional-properties", `{"futureField":true}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var v any
			assertA(t, json.Unmarshal([]byte(`{"apiVersion":"argoproj.io/v1alpha1","kind":"Workflow","metadata":{"name":"case"},"spec":`+tc.spec+`}`), &v) == nil, "unmarshal")
			want, got := violations(original.Validate(v)), violations(compacted.Validate(v))
			assertA(t, reflect.DeepEqual(got, want) && (tc.kind == "" && len(got) == 0 || tc.kind != "" && len(got) == 1 && got[0].Path == tc.path && got[0].Kind == tc.kind), "mismatch got=%#v want=%#v", got, want)
		})
	}
	original, compacted = compileDoc(t, must(readDocument(must(compat.SchemaFile("3.6.0", api, "Workflow"))))), must(Compile(context.Background(), "3.6.0", api, "Workflow"))
	var v any
	assertA(t, json.Unmarshal([]byte(`{"spec":{"templates":[{"name":"main","container":{"ports":[{"containerPort":80,"protocol":"TCP"}]}}]}}`), &v) == nil, "unmarshal")
	for _, s := range []*jsonschema.Schema{original, compacted} {
		res := must(schemaquery.Lookup(context.Background(), s, []string{"spec", "templates", "0", "container", "ports", "0", "protocol"}, v, schemaquery.Limits{}))
		assertA(t, res.Complete && slices.ContainsFunc(res.Nodes, func(n *jsonschema.Schema) bool { return n.Default != nil && *n.Default == "TCP" }), "compiled field lost its default")
	}
}
func TestSchemaCompactionPreservesLiteralObjects(t *testing.T) {
	lit := M{"properties": M{"payload": M{"type": "string", "description": strings.Repeat("literal data ", 20)}}, "items": M{"type": "string"}}
	mkNode := func() M {
		return M{"type": "object", "description": "schema annotations survive sharing", "const": lit, "enum": []any{lit}, "default": lit, "examples": []any{lit}, "x-example": lit}
	}
	comp := must(compactSchema(context.Background(), M{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "properties": M{"a": mkNode(), "b": mkNode()}}))
	props, s := comp["properties"].(M), compileDoc(t, comp)
	a, b := props["a"].(M)["$ref"], props["b"].(M)["$ref"]
	assertA(t, a != nil && a == b && reflect.DeepEqual(comp["$defs"].(M)[strings.TrimPrefix(a.(string), "#/$defs/")].(M), mkNode()) && s.Validate(M{"a": lit, "b": lit}) == nil && s.Validate(M{"a": M{"wrong": true}}) != nil, "literal object compaction failed")
}
func TestSchemaCompactionLeavesScopedDocumentsIntact(t *testing.T) {
	for _, kw := range []string{"$id", "$ref", "$defs", "$anchor", "$dynamicAnchor", "$dynamicRef", "$recursiveAnchor", "$recursiveRef", "$schema", "$vocabulary"} {
		t.Run(kw, func(t *testing.T) {
			doc := M{"$schema": "https://json-schema.org/draft/2020-12/schema", "properties": M{"nested": M{kw: "scope-sensitive", "description": strings.Repeat("long description ", 20)}}}
			assertA(t, string(must(json.Marshal(must(compactSchema(context.Background(), doc))))) == string(must(json.Marshal(doc))), "scope-sensitive schema changed")
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := compactSchema(ctx, M{"$schema": "https://json-schema.org/draft/2020-12/schema"})
	assertA(t, errors.Is(err, context.Canceled), "schema factoring ignored cancellation: %v", err)
}
