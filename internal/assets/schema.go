package assets

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed schemas/*.json
var schemas embed.FS

type (
	M             = map[string]any
	offlineLoader struct{}
	compiledEntry struct {
		schema   *jsonschema.Schema
		preserve map[string]bool
	}
	scErr struct{ error }
)

var (
	compiledSchemas   sync.Map
	schemaCompilation = make(chan struct{}, 1)
)

func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func check(err error)            { doIf(err != nil, func() { panic(scErr{err}) }) }
func must[T any](v T, e error) T { check(e); return v }
func catch(errp *error) {
	if r := recover(); r != nil {
		e, ok := r.(scErr)
		doIf(!ok, func() { panic(r) })
		*errp = e.error
	}
}
func (offlineLoader) Load(u string) (any, error) {
	return nil, fmt.Errorf("external schema reference is forbidden: %s", u)
}
func readDocument(f string) (M, error) { return readDoc(context.Background(), f) }
func readDoc(ctx context.Context, file string) (doc M, err error) {
	defer catch(&err)
	dec := json.NewDecoder(bytes.NewReader(must(schemas.ReadFile("schemas/" + file))))
	dec.UseNumber()
	worktrace.Add(ctx, worktrace.SchemaLoads, 1)
	return doc, dec.Decode(&doc)
}
func collectPreservedUnknownFields(baseURL string, doc M) map[string]bool {
	preserved := map[string]bool{}
	var walk func(any, string)
	walk = func(v any, ptr string) {
		switch node := v.(type) {
		case M:
			ok, _ := node["x-kubernetes-preserve-unknown-fields"].(bool)
			doIf(ok, func() { preserved[baseURL+"#"+ptr] = true })
			for k, c := range node {
				walk(c, ptr+"/"+url.PathEscape(strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")))
			}
		case []any:
			for i, c := range node {
				walk(c, ptr+"/"+strconv.Itoa(i))
			}
		}
	}
	walk(doc, "")
	return map[bool]map[string]bool{true: preserved}[len(preserved) > 0]
}
func Compile(ctx context.Context, v, a, k string) (*jsonschema.Schema, error) {
	s, _, e := CompileWithFieldPolicy(ctx, v, a, k)
	return s, e
}
func CompileWithFieldPolicy(ctx context.Context, version, apiVersion, kind string) (s *jsonschema.Schema, preserve map[string]bool, err error) {
	defer catch(&err)
	worktrace.Add(ctx, worktrace.SchemaCompileCalls, 1)
	file, fe := compat.SchemaFile(version, apiVersion, kind)
	check(cmp.Or(fe, ctx.Err()))
	load := func() *compiledEntry {
		c, ok := compiledSchemas.Load(file)
		doIf(ok, func() { worktrace.Add(ctx, worktrace.SchemaCompileHits, 1) })
		e, _ := c.(*compiledEntry)
		return e
	}
	if e := load(); e != nil {
		return e.schema, e.preserve, nil
	}
	waiting := worktrace.Now(ctx)
	select {
	case schemaCompilation <- struct{}{}:
		defer func() { <-schemaCompilation }()
	case <-ctx.Done():
		worktrace.Elapsed(ctx, worktrace.SchemaCompileWaitNanoseconds, waiting)
		return nil, nil, ctx.Err()
	}
	worktrace.Elapsed(ctx, worktrace.SchemaCompileWaitNanoseconds, waiting)
	check(ctx.Err())
	if e := load(); e != nil {
		return e.schema, e.preserve, nil
	}
	const schemaURL = "https://local.invalid/argo-schema.json"
	doc, p, compiler := must(readDoc(ctx, file)), map[string]bool(nil), jsonschema.NewCompiler()
	doIf(version != compat.DefaultVersion, func() { doc = must(compactSchema(ctx, doc)); p = collectPreservedUnknownFields(schemaURL, doc) })
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(offlineLoader{})
	check(compiler.AddResource(schemaURL, doc))
	worktrace.Add(ctx, worktrace.SchemaCompiles, 1)
	actual, _ := compiledSchemas.LoadOrStore(file, &compiledEntry{must(compiler.Compile(schemaURL)), p})
	check(ctx.Err())
	e := actual.(*compiledEntry)
	return e.schema, e.preserve, nil
}
func compactSchema(ctx context.Context, doc M) (res M, err error) {
	if err = ctx.Err(); err != nil || doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		return doc, err
	}
	defer catch(&err)
	var scoped func(any, bool) bool
	scoped = func(v any, root bool) bool {
		check(ctx.Err())
		switch node := v.(type) {
		case M:
			for k, c := range node {
				if len(k) > 0 && k[0] == '$' && !(root && k == "$schema") || scoped(c, false) {
					return true
				}
			}
		case []any:
			return slices.ContainsFunc(node, func(c any) bool { return scoped(c, false) })
		}
		return false
	}
	if scoped(doc, true) {
		return doc, nil
	}
	defs := M{}
	var intern func(any, bool) any
	intern = func(v any, root bool) any {
		check(ctx.Err())
		node, ok := v.(M)
		if !ok {
			return v
		}
		for k, val := range node {
			switch k {
			case "properties", "patternProperties", "dependentSchemas":
				m, _ := val.(M)
				for mk, c := range m {
					m[mk] = intern(c, false)
				}
			case "items", "additionalProperties", "not", "contains", "propertyNames", "if", "then", "else", "unevaluatedItems", "unevaluatedProperties", "contentSchema":
				node[k] = intern(val, false)
			case "allOf", "anyOf", "oneOf", "prefixItems":
				list, _ := val.([]any)
				for i, c := range list {
					list[i] = intern(c, false)
				}
			}
		}
		if payload := must(json.Marshal(node)); !root && len(payload) >= 160 {
			sum := sha256.Sum256(payload)
			key := hex.EncodeToString(sum[:])
			defs[key] = node
			return M{"$ref": "#/$defs/" + key}
		}
		return node
	}
	intern(doc, true)
	doIf(len(defs) > 0, func() { doc["$defs"] = defs })
	return doc, nil
}
