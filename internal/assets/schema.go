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
	"sync"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemacompile"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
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
		prepOnce sync.Once
		prep     *schemaquery.Prepared
	}
)

var (
	compiledSchemas   sync.Map
	preparedBySchema  sync.Map
	schemaCompilation = make(chan struct{}, 1)
)

func (offlineLoader) Load(u string) (any, error) {
	return nil, fmt.Errorf("external schema reference is forbidden: %s", u)
}

func readDocument(f string) (M, error) { return readDoc(context.Background(), f) }

func readDoc(ctx context.Context, file string) (M, error) {
	raw, err := schemas.ReadFile("schemas/" + file)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	worktrace.Add(ctx, worktrace.SchemaLoads, 1)
	var doc M
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func Prepared(s *jsonschema.Schema) *schemaquery.Prepared {
	if s == nil {
		return nil
	}
	c, ok := preparedBySchema.Load(s)
	if !ok {
		return nil
	}
	e := c.(*compiledEntry)
	e.prepOnce.Do(func() { e.prep = schemaquery.Prepare(e.schema) })
	return e.prep
}

func Compile(ctx context.Context, v, a, k string) (*jsonschema.Schema, error) {
	s, _, err := CompileWithFieldPolicy(ctx, v, a, k)
	return s, err
}

func CompileWithFieldPolicy(ctx context.Context, version, apiVersion, kind string) (*jsonschema.Schema, map[string]bool, error) {
	worktrace.Add(ctx, worktrace.SchemaCompileCalls, 1)
	file, fe := compat.SchemaFile(version, apiVersion, kind)
	if err := cmp.Or(fe, ctx.Err()); err != nil {
		return nil, nil, err
	}
	load := func() *compiledEntry {
		c, ok := compiledSchemas.Load(file)
		if ok {
			worktrace.Add(ctx, worktrace.SchemaCompileHits, 1)
		}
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
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if e := load(); e != nil {
		return e.schema, e.preserve, nil
	}
	worktrace.Add(ctx, worktrace.SchemaLoads, 1)
	worktrace.Add(ctx, worktrace.SchemaCompiles, 1)
	raw, err := schemas.ReadFile("schemas/" + file)
	if err != nil {
		return nil, nil, err
	}
	schemaURL := "https://local.invalid/argo-schema.json"
	if version == compat.DefaultVersion {
		schemaURL = "https://local.invalid/auto/" + file
	}
	compiled, err := schemacompile.CompileWithOptions(schemaURL, raw, schemacompile.Options{DeduplicateSubtrees: true})
	if err != nil {
		return nil, nil, err
	}
	var p map[string]bool
	actual, _ := compiledSchemas.LoadOrStore(file, &compiledEntry{schema: compiled, preserve: p})
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	e := actual.(*compiledEntry)
	preparedBySchema.Store(e.schema, e)
	return e.schema, e.preserve, nil
}

func walkSchemaChildren(node M, visit func(any) (any, error)) error {
	for k, val := range node {
		switch k {
		case "properties", "patternProperties", "dependentSchemas":
			m, _ := val.(M)
			for mk, c := range m {
				next, err := visit(c)
				if err != nil {
					return err
				}
				m[mk] = next
			}
		case "items", "additionalProperties", "not", "contains", "propertyNames", "if", "then", "else", "unevaluatedItems", "unevaluatedProperties", "contentSchema":
			next, err := visit(val)
			if err != nil {
				return err
			}
			node[k] = next
		case "allOf", "anyOf", "oneOf", "prefixItems":
			list, _ := val.([]any)
			for i, c := range list {
				next, err := visit(c)
				if err != nil {
					return err
				}
				list[i] = next
			}
		}
	}
	return nil
}

func compactSchema(ctx context.Context, doc M) (M, error) {
	if err := ctx.Err(); err != nil || doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		return doc, err
	}
	var scoped func(any, bool) (bool, error)
	scoped = func(v any, root bool) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		switch node := v.(type) {
		case M:
			for k, c := range node {
				if len(k) > 0 && k[0] == '$' && !(root && k == "$schema") {
					return true, nil
				}
				ok, err := scoped(c, false)
				if err != nil || ok {
					return ok, err
				}
			}
		case []any:
			for _, c := range node {
				ok, err := scoped(c, false)
				if err != nil || ok {
					return ok, err
				}
			}
		}
		return false, nil
	}
	isScoped, err := scoped(doc, true)
	if err != nil {
		return doc, err
	}
	if isScoped {
		return doc, nil
	}
	defs := M{}
	var intern func(any, bool) (any, error)
	intern = func(v any, root bool) (any, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node, ok := v.(M)
		if !ok {
			return v, nil
		}
		if err := walkSchemaChildren(node, func(c any) (any, error) { return intern(c, false) }); err != nil {
			return nil, err
		}
		payload, err := json.Marshal(node)
		if err != nil {
			return nil, err
		}
		if !root && len(payload) >= 160 {
			sum := sha256.Sum256(payload)
			key := hex.EncodeToString(sum[:])
			defs[key] = node
			return M{"$ref": "#/$defs/" + key}, nil
		}
		return node, nil
	}
	if _, err := intern(doc, true); err != nil {
		return doc, err
	}
	if len(defs) > 0 {
		doc["$defs"] = defs
	}
	return doc, nil
}
