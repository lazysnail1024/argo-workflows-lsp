package analysis

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/assets"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

func wordBounds(text string, off int) (a, z int) {
	for a = off; a > 0 && idByte(text[a-1]); a-- {
	}
	return a, scanWhile(text, off, idByte)
}
func sqLookup(ctx context.Context, s *jsonschema.Schema, p []string, v any) (schemaquery.Result, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaLookups)
	if prep := assets.Prepared(s); prep != nil {
		return prep.Lookup(ctx, p, v, schemaquery.Limits{})
	}
	return schemaquery.Lookup(ctx, s, p, v, schemaquery.Limits{})
}
func sqType(ctx context.Context, s *jsonschema.Schema, p []string, v any) (string, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaTypes)
	return schemaquery.Type(ctx, s, p, v, schemaquery.Limits{})
}
func sqValues(ctx context.Context, s *jsonschema.Schema, p []string, v any) ([]any, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaValues)
	return schemaquery.Values(ctx, s, p, v, schemaquery.Limits{})
}
func sqSelectShapes(ctx context.Context, branches []*jsonschema.Schema, v any, active []string) ([]*jsonschema.Schema, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaSelectShapes)
	return schemaquery.SelectShapes(ctx, branches, v, active, schemaquery.Limits{})
}
func CompleteFields(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []M, err error) {
	result = []M{}
	field, err := queryField(ctx, snapshot, version, pos)
	if err != nil {
		return result, err
	}
	if field.schema == nil || field.shared {
		return result, nil
	}
	if !field.key {
		if _, err := sqLookup(ctx, field.schema, field.path, field.value); err != nil {
			return result, err
		}
		vals, err := sqValues(ctx, field.schema, field.path, field.value)
		if err != nil {
			return result, err
		}
		for _, v := range vals {
			rawVal, err := json.Marshal(v)
			if err != nil {
				return result, err
			}
			n := string(rawVal)
			result = append(result, compItem(n, 12, "Argo Workflows "+version, snapshot, field.span, field.before+n+field.after))
		}
		return result, ctx.Err()
	}
	worktrace.SchemaQuery(ctx, worktrace.SchemaLookups)
	var props []schemaquery.PropertyInfo
	var amb bool
	var pErr error
	if prep := assets.Prepared(field.schema); prep != nil {
		props, amb, pErr = prep.Properties(ctx, field.path, field.value, schemaquery.Limits{})
	} else {
		props, amb, pErr = schemaquery.Properties(ctx, field.schema, field.path, field.value, schemaquery.Limits{})
	}
	if pErr != nil {
		return result, pErr
	}
	raw := snapshot.Text()[field.span.Start:field.span.End]
	q := ""
	doIf(len(raw) >= 2 && (raw[0] == '\'' || raw[0] == '"'), func() { q = raw[:1] })
	suffix := pick(amb, " \u00b7 candidate (branch unresolved)", "")
	verSuffix := " \u00b7 Argo Workflows " + version + suffix
	for _, p := range props {
		if !field.existing[p.Name] && strings.HasPrefix(p.Name, field.prefix) {
			result = append(result, compItem(p.Name, 10, p.Type+verSuffix, snapshot, field.span, q+p.Name+q+field.after))
		}
	}
	return result, ctx.Err()
}
func HoverField(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (res any, err error) {
	offset, err := snapshot.Offset(pos)
	if err != nil {
		return nil, err
	}
	if offset < len(snapshot.Text()) && snapshot.Text()[offset] == '#' {
		return nil, nil
	}
	field, err := queryFieldOpts(ctx, snapshot, version, pos, true)
	if err != nil {
		return nil, err
	}
	if field.schema == nil || field.key && field.name == "" {
		return nil, nil
	}
	path := pick(field.key, cpath(field.path, field.name), field.path)
	var nodes []*jsonschema.Schema
	var amb bool
	var typeStr string
	if prep := assets.Prepared(field.schema); prep != nil {
		worktrace.SchemaQuery(ctx, worktrace.SchemaLookups)
		cur, qErr := prep.At(ctx, path, field.value, schemaquery.Limits{})
		if errors.Is(qErr, schemaquery.ErrUnsupported) {
			if node := templateNameDocumentation(field.schema, path); node != nil {
				query, lErr := sqLookup(ctx, node, nil, nil)
				if lErr != nil {
					return nil, lErr
				}
				nodes, amb = query.Nodes, query.Ambiguous
				if len(nodes) == 0 {
					return nil, nil
				}
				typeStr, lErr = sqType(ctx, node, nil, nil)
				if lErr != nil {
					return nil, lErr
				}
			} else {
				return nil, qErr
			}
		} else {
			if qErr != nil {
				return nil, qErr
			}
			nodes, amb = cur.Nodes(), cur.Ambiguous()
			if len(nodes) == 0 {
				return nil, nil
			}
			worktrace.SchemaQuery(ctx, worktrace.SchemaTypes)
			typeStr, qErr = cur.Type(ctx, schemaquery.Limits{})
			if qErr != nil {
				return nil, qErr
			}
		}
	} else {
		query, qErr := sqLookup(ctx, field.schema, path, field.value)
		if errors.Is(qErr, schemaquery.ErrUnsupported) {
			if node := templateNameDocumentation(field.schema, path); node != nil {
				query, qErr = sqLookup(ctx, node, nil, nil)
				field.schema, path, field.value = node, nil, nil
			}
		}
		if qErr != nil {
			return nil, qErr
		}
		nodes, amb = query.Nodes, query.Ambiguous
		if len(nodes) == 0 {
			return nil, nil
		}
		typeStr, qErr = sqType(ctx, field.schema, path, field.value)
		if qErr != nil {
			return nil, qErr
		}
	}
	text, seen := fmt.Sprintf("**%s**\n\nType: `%s`\n\nArgo Workflows target: `%s`", field.name, typeStr, version), map[string]bool{}
	add := func(s string) { doIf(s != "" && !seen[s], func() { seen[s], text = true, text+"\n\n"+s }) }
	for _, s := range nodes {
		add(s.Description)
		doIf(s.Default != nil, func() { raw, _ := json.Marshal(*s.Default); add("Default (not inserted): `" + string(raw) + "`") })
	}
	text += pick(amb, "\n\nCandidate: branch selection is unresolved.", "")
	origin, oErr := compat.SchemaSource(version, field.api, field.kind)
	setIf(&text, oErr == nil, text+"\n\nSource: "+origin)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, _ := spanRange(snapshot, field.span)
	return M{"contents": M{"kind": "markdown", "value": text}, "range": r}, nil
}
func templateNameDocumentation(root *jsonschema.Schema, path []string) *jsonschema.Schema {
	p := path
	setIf(&p, len(p) > 1 && p[0] == "spec" && p[1] == "workflowSpec", append([]string{"spec"}, p[min(2, len(p)):]...))
	if len(p) != 4 || p[0] != "spec" || p[1] != "templates" || p[3] != "name" {
		return nil
	}
	var nodes []*jsonschema.Schema
	var visit func(*jsonschema.Schema, []string, int)
	visit = func(s *jsonschema.Schema, p []string, depth int) {
		if s == nil || depth > 256 || len(p) == 0 {
			addIf(&nodes, s != nil && depth <= 256, s)
			return
		}
		visit(s.Ref, p, depth+1)
		each(append(slices.Clone(s.AnyOf), s.AllOf...), func(c *jsonschema.Schema) { visit(c, p, depth+1) })
		if child := s.Properties[p[0]]; child != nil {
			visit(child, p[1:], depth+1)
		} else if _, err := strconv.Atoi(p[0]); err == nil {
			visit(sqItems(s), p[1:], depth+1)
		}
	}
	visit(root, path, 0)
	return pick(len(nodes) == 0, nil, &jsonschema.Schema{AllOf: nodes})
}
func queryField(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (fieldContext, error) {
	return queryFieldOpts(ctx, snapshot, version, pos, false)
}
func queryFieldOpts(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position, directKeyOK bool) (res fieldContext, err error) {
	offset, err := snapshot.Offset(pos)
	if err != nil {
		return fieldContext{}, err
	}
	view, err := parseView(ctx, snapshot)
	if err != nil {
		return fieldContext{}, err
	}
	text := snapshot.Text()
	lineStart, flowDepth := strings.LastIndexByte(text[:offset], '\n')+1, 0
	var depthOf func(yamlview.Node) int
	depthOf = func(node yamlview.Node) int {
		if sp := node.Span(); sp.Start >= lineStart || sp.End < lineStart {
			return 0
		}
		d := pick((node.Kind() == yamlview.Mapping || node.Kind() == yamlview.Sequence) && len(node.Raw()) > 0 && (node.Raw()[0] == '{' || node.Raw()[0] == '['), 1, 0)
		for i := range node.MemberCount() {
			d += depthOf(node.MemberAt(i).Value)
		}
		for i := range node.ElementCount() {
			d += depthOf(node.ElementAt(i))
		}
		return d
	}
	for _, doc := range view.Documents() {
		flowDepth += depthOf(doc.Root())
	}
	span, key, prefix, before, after, ok := queryToken(text, offset, flowDepth)
	if !ok {
		return fieldContext{}, nil
	}

	// Direct fast path: when the document is complete with no anchors or explicit
	// tags and the token already exists in the CST (hover on any key/value, or
	// query on an existing scalar value), locate its path directly without
	// splicing a marker, re-parsing, and re-projecting.
	if (directKeyOK || !key) && after != ": " {
		for _, doc := range view.Documents() {
			if doc.Complete() && span.Start >= doc.Span().Start && span.End <= doc.Span().End && !strings.ContainsAny(text[doc.Span().Start:doc.Span().End], "&!") {
				if path, name, found := locateSpanPath(doc.Root(), span, key); found {
					val, pErr := project(ctx, snapshot, doc, version)
					if pErr != nil {
						return fieldContext{}, pErr
					}
					api, k, isOwned := ownedMeta(val)
					if !isOwned {
						continue
					}
					schema, sErr := assets.Compile(ctx, version, api, k)
					if errors.Is(sErr, compat.ErrSchemaUnavailable) {
						return fieldContext{}, nil
					}
					if sErr != nil {
						return fieldContext{}, sErr
					}
					actualName := pick(key, strings.Trim(text[span.Start:span.End], "\"'"), name)
					if version == compat.DefaultVersion {
						actP := pick(key, cpath(path, actualName), path)
						poss, qErr := sqSelectShapes(ctx, schema.AnyOf, val, actP)
						doIf(errors.Is(qErr, schemaquery.ErrUnsupported) && templateNameDocumentation(schema, actP) != nil, func() { poss, qErr = nil, nil })
						if qErr != nil {
							return fieldContext{}, qErr
						}
						if len(poss) > 0 && len(poss) < len(schema.AnyOf) {
							sel := *schema
							sel.AnyOf, schema = poss, &sel
						}
					}
					field, parentPath := fieldContext{schema, path, val, span, key, false, name, prefix, before, after, api, k, map[string]bool{}}, path
					if !key && len(parentPath) > 0 {
						parentPath = parentPath[:len(parentPath)-1]
					}
					if props, _ := qm(val, parentPath...).(M); props != nil {
						for pk := range props {
							field.existing[pk] = true
						}
					}
					if key {
						field.name = actualName
						putIf(field.existing, field.name, true, field.name != "")
					}
					return field, nil
				}
			}
		}
	}

	shared, keyMarker := false, "__argo_query_key__"
	for _, doc := range view.Documents() {
		if span.Start >= doc.Span().Start && span.End <= doc.Span().End {
			if key && after == ": " && !doc.Complete() {
				orig, sErr := source.New(snapshot.URI(), snapshot.Revision(), text[:span.End]+": null"+text[span.End:])
				if sErr != nil {
					return fieldContext{}, sErr
				}
				worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(orig.Text()))
				cand := doc
				recView, vErr := yamlview.Parse(ctx, orig)
				if vErr != nil {
					return fieldContext{}, vErr
				}
				rds := recView.Documents()
				if i := slices.IndexFunc(rds, func(rd yamlview.Document) bool { return span.Start >= rd.Span().Start && span.End <= rd.Span().End }); i >= 0 {
					cand = rds[i]
				}
				rawProj, pErr := projectRaw(ctx, orig, cand)
				if pErr != nil {
					return fieldContext{}, pErr
				}
				shared = sharedAt(rawProj.Shared, span)
			} else if !strings.ContainsAny(text[doc.Span().Start:doc.Span().End], "&!") {
				shared = false
			} else {
				shared = sharedAt(sharedOrigins(ctx, snapshot, doc, version), span)
			}
			if key {
				for suffix := 1; strings.Contains(text, keyMarker); suffix++ {
					keyMarker = "__argo_query_key__" + strconv.Itoa(suffix)
				}
			}
		}
	}
	for attempt := range 2 {
		marker, repl := pick(key, keyMarker, "__argo_query_value__"), pick(key, keyMarker+pick(after == ": ", ": null", ""), before+strconv.Quote("__argo_query_value__")+after)
		temp, sErr := source.New(snapshot.URI(), snapshot.Revision(), text[:span.Start]+repl+text[span.End:])
		if sErr != nil {
			return fieldContext{}, sErr
		}
		qCtx, retryVal := resetInv(ctx), false
		worktrace.Parse(qCtx, worktrace.ParseSyntheticCalls, len(temp.Text()))
		tempView, vErr := yamlview.Parse(qCtx, temp)
		if vErr != nil {
			return fieldContext{}, vErr
		}
		for _, doc := range tempView.Documents() {
			if path, name, found := markerPath(qCtx, doc.Root(), marker, span.Start+len(before), nil); found {
				val, pErr := project(qCtx, temp, doc, version)
				if pErr != nil {
					return fieldContext{}, pErr
				}
				api, k, _ := ownedMeta(val)
				actualName := pick(key, strings.Trim(text[span.Start:span.End], "\"'"), name)
				if actualName == "apiVersion" || actualName == "kind" {
					origView, ovErr := parseView(ctx, snapshot)
					if ovErr != nil {
						return fieldContext{}, ovErr
					}
					for _, pr := range origView.Documents() {
						if offset >= pr.Span().Start && offset <= pr.Span().End {
							prVal, prErr := project(WithLogicalResult(ctx), snapshot, pr, version)
							if prErr != nil {
								return fieldContext{}, prErr
							}
							api, k, _ = ownedMeta(prVal)
						}
					}
				}
				if !owned(api, k) {
					continue
				}
				schema, sErr := assets.Compile(ctx, version, api, k)
				if errors.Is(sErr, compat.ErrSchemaUnavailable) {
					return fieldContext{}, nil
				}
				if sErr != nil {
					return fieldContext{}, sErr
				}
				if version == compat.DefaultVersion {
					actP, docP := pick(key, cpath(path, marker), path), pick(key, cpath(path, actualName), path)
					poss, qErr := sqSelectShapes(ctx, schema.AnyOf, val, actP)
					doIf(errors.Is(qErr, schemaquery.ErrUnsupported) && templateNameDocumentation(schema, docP) != nil, func() { poss, qErr = nil, nil })
					if qErr != nil {
						return fieldContext{}, qErr
					}
					if len(poss) > 0 && len(poss) < len(schema.AnyOf) {
						sel := *schema
						sel.AnyOf, schema = poss, &sel
					}
				}
				field, parentPath := fieldContext{schema, path, val, span, key, shared, name, prefix, before, after, api, k, map[string]bool{}}, path
				setIf(&parentPath, !key && len(parentPath) > 0, parentPath[:max(0, len(parentPath)-1)])
				props, _ := qm(val, parentPath...).(M)
				eachKey(props, func(pk string) { putIf(field.existing, pk, true, pk != marker) })
				if key {
					field.name = actualName
					putIf(field.existing, field.name, true, field.name != "")
					q, lErr := sqLookup(ctx, schema, path, val)
					setIf(&lErr, errors.Is(lErr, schemaquery.ErrUnsupported) && templateNameDocumentation(schema, cpath(path, field.name)) != nil, nil)
					if lErr != nil {
						return fieldContext{}, lErr
					}
					if len(path) > 0 && !slices.ContainsFunc(q.Nodes, func(n *jsonschema.Schema) bool { return len(n.Properties) > 0 }) && attempt == 0 && after == ": " {
						if _, e := strconv.Atoi(path[len(path)-1]); e == nil {
							key, retryVal, before, after = false, true, "", ""
							break
						}
					}
				}
				return field, nil
			}
		}
		if !retryVal {
			break
		}
	}
	return fieldContext{}, ctx.Err()
}
func locateSpanPath(root yamlview.Node, target source.Span, wantKey bool) ([]string, string, bool) {
	pathBuf := make([]string, 0, 16)
	var walk func(yamlview.Node) ([]string, string, bool)
	walk = func(node yamlview.Node) ([]string, string, bool) {
		sp := node.Span()
		if target.Start < sp.Start || target.End > sp.End {
			return nil, "", false
		}
		if mc := node.MemberCount(); mc > 0 {
			for i := range mc {
				m := node.MemberAt(i)
				if m.Key.Raw() == "<<" {
					return nil, "", false
				}
				ksp := m.Key.Span()
				if wantKey && ksp == target {
					out := make([]string, len(pathBuf))
					copy(out, pathBuf)
					return out, stringValue(m.Key), true
				}
				vsp := m.Value.Span()
				if target.Start < vsp.Start || target.End > vsp.End {
					continue
				}
				kname := stringValue(m.Key)
				pathBuf = append(pathBuf, kname)
				if !wantKey && m.Value.Kind() == yamlview.Scalar && vsp == target {
					out := make([]string, len(pathBuf))
					copy(out, pathBuf)
					return out, kname, true
				}
				if p, k, ok := walk(m.Value); ok {
					return p, k, true
				}
				pathBuf = pathBuf[:len(pathBuf)-1]
			}
			return nil, "", false
		}
		if ec := node.ElementCount(); ec > 0 {
			for i := range ec {
				e := node.ElementAt(i)
				esp := e.Span()
				if target.Start < esp.Start || target.End > esp.End {
					continue
				}
				pathBuf = append(pathBuf, strconv.Itoa(i))
				if !wantKey && e.Kind() == yamlview.Scalar && esp == target {
					out := make([]string, len(pathBuf))
					copy(out, pathBuf)
					return out, "", true
				}
				if p, k, ok := walk(e); ok {
					return p, k, true
				}
				pathBuf = pathBuf[:len(pathBuf)-1]
			}
		}
		return nil, "", false
	}
	return walk(root)
}
func markerPath(ctx context.Context, node yamlview.Node, marker string, markerStart int, path []string) ([]string, string, bool) {
	if ctx.Err() != nil {
		return nil, "", false
	}
	pathBuf := append(make([]string, 0, 16), path...)
	var walk func(yamlview.Node) ([]string, string, bool)
	walk = func(cur yamlview.Node) ([]string, string, bool) {
		sp := cur.Span()
		if sp.End > sp.Start && (markerStart < sp.Start || markerStart > sp.End) {
			return nil, "", false
		}
		for i := range cur.MemberCount() {
			m := cur.MemberAt(i)
			ksp := m.Key.Span()
			if ksp.Start == markerStart && stringValue(m.Key) == marker {
				out := make([]string, len(pathBuf))
				copy(out, pathBuf)
				return out, marker, true
			}
			vsp := m.Value.Span()
			if vsp.End > vsp.Start && (markerStart < vsp.Start || markerStart > vsp.End) {
				continue
			}
			name := stringValue(m.Key)
			pathBuf = append(pathBuf, name)
			if m.Value.Kind() == yamlview.Scalar && vsp.Start == markerStart && stringValue(m.Value) == marker {
				out := make([]string, len(pathBuf))
				copy(out, pathBuf)
				return out, name, true
			}
			if p, k, ok := walk(m.Value); ok {
				return p, k, true
			}
			pathBuf = pathBuf[:len(pathBuf)-1]
		}
		for i := range cur.ElementCount() {
			n := cur.ElementAt(i)
			esp := n.Span()
			if esp.End > esp.Start && (markerStart < esp.Start || markerStart > esp.End) {
				continue
			}
			pathBuf = append(pathBuf, strconv.Itoa(i))
			if n.Kind() == yamlview.Scalar && esp.Start == markerStart && stringValue(n) == marker {
				out := make([]string, len(pathBuf))
				copy(out, pathBuf)
				return out, "", true
			}
			if p, k, ok := walk(n); ok {
				return p, k, true
			}
			pathBuf = pathBuf[:len(pathBuf)-1]
		}
		return nil, "", false
	}
	return walk(node)
}
func stepQuote(s string, i int, q *byte) int {
	if *q == '"' && s[i] == '\\' || s[i] == *q && *q == '\'' && i+1 < len(s) && s[i+1] == '\'' {
		return i + 2
	}
	setIf(q, s[i] == *q, 0)
	return i + 1
}
func queryToken(text string, offset, depth int) (span source.Span, key bool, prefix, before, after string, ok bool) {
	start, n := strings.LastIndexByte(text[:offset], '\n')+1, strings.IndexByte(text[offset:], '\n')
	end := pick(n >= 0, offset+n, len(text))
	line, cursor, quote, colon, segment, comment := text[start:end], offset-start, byte(0), -1, 0, end-start
	for i := 0; i < len(line); {
		if quote != 0 {
			i = stepQuote(line, i, &quote)
		} else if c := line[i]; c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t' || line[i-1] == ':') {
			comment = i
			break
		} else if c == '\'' || c == '"' {
			quote, i = c, i+1
		} else {
			if i < cursor {
				switch c {
				case '{', '[':
					depth, segment, colon = depth+1, i+1, -1
				case '}', ']':
					depth, segment, colon = depth-1, i+1, -1
				case ',':
					doIf(depth > 0, func() { segment, colon = i+1, -1 })
				case ':':
					colon = pick(colon < 0, i, colon)
				}
			}
			i++
		}
	}
	key = colon < 0
	if cursor > comment || cursor == comment && comment < len(line) && key {
		return source.Span{}, false, "", "", "", false
	}
	skipWS := func(i, limit int) int {
		return scanWhile(line[:limit], i, func(c byte) bool { return c == ' ' || c == '\t' })
	}
	a := min(skipWS(colon+1, comment), cursor)
	if key {
		a = skipWS(segment, cursor)
		doIf(a+1 < cursor && line[a] == '-' && (line[a+1] == ' ' || line[a+1] == '\t'), func() { a = skipWS(a+2, cursor) })
	}
	b := a
	for quote = 0; b < comment; {
		if quote != 0 {
			b = stepQuote(line, b, &quote)
		} else if c := line[b]; c == '\'' || c == '"' {
			quote, b = c, b+1
		} else if c == '\r' || key && (c == ':' || c == ',' || c == '}' || c == ']') || !key && depth > 0 && (c == ',' || c == '}' || c == ']') {
			break
		} else {
			b++
		}
	}
	for ; b > a && (line[b-1] == ' ' || line[b-1] == '\t'); b-- {
	}
	b = min(b, len(line))
	if a > b || key && cursor < a || cursor > b && b > a {
		return source.Span{}, false, "", "", "", false
	}
	if key {
		next := skipWS(b, len(line))
		return source.Span{Start: start + a, End: start + b}, true, pick(cursor >= a && cursor <= b, strings.TrimLeft(line[a:cursor], "\"'"), ""), "", pick(next == len(line) || line[next] != ':', ": ", ""), true
	}
	return source.Span{Start: start + a, End: start + b}, false, "", pick(a > 0 && line[a-1] == ':', " ", ""), pick(b < len(line) && line[b] == '#', " ", ""), true
}
func semanticDeclarations(value any, kind string) map[renameKey]int {
	counts := map[renameKey]int{}
	count := func(owner int, k string, val any) {
		items, _ := val.([]any)
		each(items, func(item any) { n := qstr(item, "name"); doIf(n != "", func() { counts[renameKey{owner, k, n}]++ }) })
	}
	spec := pick(kind == "CronWorkflow", qm(value, "spec", "workflowSpec"), qm(value, "spec"))
	count(-1, "workflow.parameters", qm(spec, "arguments", "parameters"))
	templates, _ := qm(spec, "templates").([]any)
	count(-1, "template", templates)
	for i, t := range templates {
		each(ioKinds[:], func(p [2]string) { count(i, p[0]+"."+p[1], qm(t, p[0], p[1])) })
		count(i, "task", qm(t, "dag", "tasks"))
		groups, _ := qm(t, "steps").([]any)
		each(groups, func(g any) { count(i, "step", g) })
	}
	return counts
}
func domainBindings(ctx context.Context, snapshot source.Snapshot, version string) (result []*localRenameBindings) {
	if view, err := parseView(ctx, snapshot); err == nil {
		for _, doc := range view.Documents() {
			if ctx.Err() != nil {
				return nil
			}
			b, err := collectLocalBindings(ctx, snapshot, version, doc.Span().Start, true)
			addIf(&result, err == nil, b)
		}
	}
	return result
}
func selectedDomain(b *localRenameBindings, offset int) (result []renameKey) {
	for span, keys := range b.queryPositions {
		if len(b.queryAmbiguous[span]) == 0 && spanIn(span, offset) {
			visible, constrained := b.visibility[span]
			for k := range keys {
				addIf(&result, len(b.declarations[k]) > 0 && b.declarationCount[k] == len(b.declarations[k]) && (!constrained || visible.has(k)), k)
			}
		}
	}
	return result
}
func boundedDomainSymbols(ctx context.Context, snapshot source.Snapshot, version string, limit int) (result []DomainSymbol, err error) {
	result, bytes := []DomainSymbol{}, 0
	view, vErr := parseView(ctx, snapshot)
	if vErr != nil {
		return result, nil
	}
	uriLen := len(snapshot.URI())
	for _, doc := range view.Documents() {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !doc.Complete() {
			continue
		}
		projected, pErr := project(ctx, snapshot, doc, version)
		if pErr != nil {
			continue
		}
		_, k, ok := ownedMeta(projected)
		if !ok || schemaOnly(k) {
			continue
		}
		shared := sharedOrigins(ctx, snapshot, doc, version)
		effRoot := workflowValue{projected, doc.Root(), "exact", true, shared}
		spec, _ := specOf(effRoot, k)
		var addErr error
		addDecl := func(ownerName, declKind string, n yamlview.Node) {
			if addErr != nil {
				return
			}
			if cErr := ctx.Err(); cErr != nil {
				addErr = cErr
				return
			}
			name, span, exact := exactName(n)
			if !exact || sharedAt(shared, span) {
				return
			}
			symKind := 13
			if isNamedKind(declKind) {
				symKind = 12
			}
			container := declKind
			if ownerName != "" {
				container = ownerName + " \u00b7 " + declKind
			}
			size := len(name) + len(container) + uriLen + 64
			if !(limit <= 0 || len(result) < 100000 && size <= limit-bytes) {
				addErr = errors.New("document symbols exceed summary budget")
				return
			}
			bytes += size
			result = append(result, DomainSymbol{name, container, symKind, spanLocation(snapshot, span)})
		}
		wm(spec, "arguments", "parameters").forEachElement(func(p workflowValue) {
			addDecl("", "workflow.parameters", qNode(wm(p, "name")))
		})
		if addErr != nil {
			return result, addErr
		}
		wm(spec, "templates").forEachElement(func(t workflowValue) {
			if addErr != nil {
				return
			}
			ownerName := mstr(t.node, "name")
			addDecl("", "template", qNode(wm(t, "name")))
			for _, p := range ioKinds {
				dk := p[0] + "." + p[1]
				wm(t, p[0], p[1]).forEachElement(func(v workflowValue) {
					addDecl(ownerName, dk, qNode(wm(v, "name")))
				})
			}
			wm(t, "dag", "tasks").forEachElement(func(task workflowValue) {
				addDecl(ownerName, "task", qNode(wm(task, "name")))
			})
			wm(t, "steps").forEachElement(func(g workflowValue) {
				g.forEachElement(func(step workflowValue) {
					addDecl(ownerName, "step", qNode(wm(step, "name")))
				})
			})
		})
		if addErr != nil {
			return result, addErr
		}
	}
	slices.SortFunc(result, func(a, b DomainSymbol) int { return cmpPos(a.Location.Range.Start, b.Location.Range.Start) })
	return result, nil
}
func domainDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []Location, blocked bool) {
	result = []Location{}
	offset, err := snapshot.Offset(pos)
	if err != nil {
		return result, blocked
	}
	for _, b := range domainBindings(ctx, snapshot, version) {
		for span, keys := range b.queryPositions {
			if spanIn(span, offset) {
				blocked = blocked || len(b.queryAmbiguous[span]) > 0
				visible, constrained := b.visibility[span]
				for key := range keys {
					if !constrained || visible.has(key) {
						blocked = blocked || b.declarationCount[key] != len(b.declarations[key])
						each(b.declarations[key], func(d renameOccurrence) { result = append(result, spanLocation(snapshot, d.span)) })
					}
				}
			}
		}
	}
	return result, blocked
}
func References(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position, includeDecl bool) (result []Location) {
	result = []Location{}
	offset, err := snapshot.Offset(pos)
	if err != nil {
		return result
	}
	for _, b := range domainBindings(ctx, snapshot, version) {
		if keys := selectedDomain(b, offset); len(keys) == 1 && len(b.declarations[keys[0]]) == 1 {
			key, decl := keys[0], b.declarations[keys[0]][0].span
			for span, bound := range b.queryPositions {
				visible, constrained := b.visibility[span]
				addIf(&result, !b.queryAmbiguous[span][key] && bound[key] && (includeDecl || span != decl) && (!constrained || visible.has(key)), spanLocation(snapshot, span))
			}
		}
	}
	slices.SortFunc(result, func(a, b Location) int { return cmpPos(a.Range.Start, b.Range.Start) })
	return result
}
func CompleteNames(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []M, err error) {
	result, text := []M{}, snapshot.Text()
	offset, err := snapshot.Offset(pos)
	if err != nil {
		return result, err
	}
	a, z := wordBounds(text, offset)
	prefix, marker := text[a:offset], "__argo_domain_query__"
	synSnap, err := source.New(snapshot.URI(), snapshot.Revision(), text[:a]+marker+text[z:])
	if err != nil {
		return result, err
	}
	b, bErr := collectLocalBindings(resetInv(ctx), synSnap, version, a, true)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if bErr != nil {
		return result, nil
	}
	span := source.Span{Start: a, End: a + len(marker)}
	keys, contexts, wfDecl := b.queryPositions[span], b.argumentContexts[span], false
	isDecl := func(k renameKey) bool {
		return slices.ContainsFunc(b.declarations[k], func(d renameOccurrence) bool { return d.span == span })
	}
	for k := range keys {
		if version == "3.6.0" && k.kind == "workflow.parameters" && isDecl(k) {
			wfDecl = true
			break
		}
	}
	callContext := len(contexts) > 0 && (len(keys) == 0 || wfDecl)
	setIf(&keys, callContext, contexts)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	hasDeclKey := false
	for k := range keys {
		if isDecl(k) {
			hasDeclKey = true
			break
		}
	}
	if len(keys) == 0 || (!callContext || version != "3.6.0") && len(keys) != 1 || hasDeclKey {
		return result, nil
	}
	visible, constrained := b.visibility[span]
	details := map[string]string{}
	for cand, decls := range b.declarations {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if len(decls) != 1 || b.declarationCount[cand] != 1 || !strings.HasPrefix(cand.name, prefix) || (constrained && !visible.has(cand)) {
			continue
		}
		matchKey := false
		for k := range keys {
			if cand.owner == k.owner && cand.kind == k.kind {
				matchKey = true
				break
			}
		}
		if !matchKey {
			continue
		}
		validName := pick(isNamedKind(cand.kind), workflowFieldName.MatchString(cand.name) && (cand.kind != "task" || cand.name == "" || cand.name[0] < '0' || cand.name[0] > '9'), parameterName.MatchString(cand.name))
		if validName {
			details[cand.name] = cand.kind + " \u00b7 " + b.queryOrigin + " \u00b7 Argo Workflows " + version
		}
	}
	for _, name := range slices.Sorted(maps.Keys(details)) {
		sp := source.Span{Start: a, End: z}
		result = append(result, compItem(name, 6, details[name], snapshot, sp, domainNameText(ctx, snapshot, version, pos, sp, name)))
	}
	return result, ctx.Err()
}
func domainNameText(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position, span source.Span, name string) string {
	if isSimplePlainYAMLString(name) {
		return name
	}
	if value, err := decode(name); err == nil && value == name {
		return name
	}
	field, err := queryField(ctx, snapshot, version, pos)
	return pick(err == nil && !field.key && field.span == span, strconv.Quote(name), name)
}
func ExternalNamePosition(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) bool {
	if field, err := queryField(ctx, snapshot, version, pos); err == nil && !field.key && !field.shared {
		if n := len(field.path); n >= 2 && (field.path[n-2] == "templateRef" || field.path[n-2] == "workflowTemplateRef") && (field.path[n-1] == "name" || field.path[n-1] == "template") || n > 0 && field.path[n-1] == "name" && slices.Contains(field.path, "arguments") {
			return true
		}
	}
	if offset, err := snapshot.Offset(pos); err == nil {
		b, bErr := collectLocalBindings(ctx, snapshot, version, offset, true)
		return bErr == nil && slices.ContainsFunc(b.externalOutputs, func(ref queryOutputReference) bool { return offset >= ref.span.Start && offset <= ref.span.End })
	}
	return false
}
func CompleteExternalNames(ctx context.Context, w workspace.Workspace, uri string, pos source.Position, known *index.Index) (result []M, used []index.Definition, err error) {
	ctx, result = WithInvocation(ctx), []M{}
	resources, _, _, _ := externalResources(ctx, w, true)
	for _, caller := range resources {
		snapshot := caller.document.Snapshot
		if string(snapshot.URI()) != uri {
			continue
		}
		offset, err := snapshot.Offset(pos)
		if err != nil {
			return result, used, err
		}
		if offset < caller.root.Span().Start || offset > caller.root.Span().End {
			continue
		}
		field, err := queryField(ctx, snapshot, caller.document.Target.Version, pos)
		if err != nil {
			return result, used, err
		}
		n := len(field.path)
		if field.key || n < 2 || field.path[n-2] != "templateRef" && field.path[n-2] != "workflowTemplateRef" {
			continue
		}
		leaf := field.path[n-1]
		ref, ok := qm(field.value, field.path[:n-1]...).(M)
		cluster, cOk := false, true
		if v, exists := ref["clusterScope"]; ok && exists {
			cluster, cOk = v.(bool)
		}
		wanted, end := pick(cluster, "ClusterWorkflowTemplate", "WorkflowTemplate"), min(offset, field.span.End)
		if leaf != "name" && leaf != "template" || !ok || !cOk || end < field.span.Start {
			continue
		}
		prefix := strings.Trim(snapshot.Text()[field.span.Start:end], "\"'")
		if strings.Contains(prefix, "{{") {
			continue
		}
		if leaf == "name" {
			scope, ns := index.Scope(caller.document.Target.ID), pick(cluster, "", caller.namespace)
			if known == nil || !cluster && ns == "" {
				return result, []index.Definition{}, nil
			}
			keyPrefix, _ := json.Marshal([2]string{wanted, ns})
			keyPrefix[len(keyPrefix)-1] = ','
			rows, err := queryIndexedSymbols(ctx, known, scope, index.Key(keyPrefix), prefix, 1000)
			if err != nil {
				return result, used, err
			}
			if rows.Truncated {
				return result, used, errors.New("resource completion candidates exceed 1000 matching entries")
			}
			seen := map[index.Key]bool{}
			for _, row := range rows.Items {
				if err := ctx.Err(); err != nil {
					return result, used, err
				}
				var id [3]string
				if !seen[row.Symbol.Key] && json.Unmarshal([]byte(row.Symbol.Key), &id) == nil {
					seen[row.Symbol.Key] = true
					if k, rns, name := id[0], id[1], id[2]; k == wanted && name != "" && strings.HasPrefix(name, prefix) && (cluster || caller.namespace != "" && rns == caller.namespace) {
						if defs, _ := known.Definitions(scope, row.Symbol.Key); len(defs) == 1 {
							row = defs[0]
							detail := k + " \u00b7 namespace: " + pick(cluster, "cluster", rns) + " \u00b7 source: " + string(row.URI) + " \u00b7 Argo Workflows " + caller.document.Target.Version
							result, used = append(result, compItem(name, 6, detail, snapshot, field.span, field.before+strconv.Quote(name)+field.after)), append(used, row)
						}
					}
				}
			}
			slices.SortFunc(result, func(a, b M) int { return cmp.Compare(a["label"].(string), b["label"].(string)) })
			return result, used, nil
		}
		matches, refName := []resource{}, ""
		refName, _ = ref["name"].(string)
		each(resources, func(c resource) {
			addIf(&matches, c.document.Target.ID == caller.document.Target.ID && c.kind == wanted && c.name == refName && (cluster || caller.namespace != "" && c.namespace == caller.namespace), c)
		})
		if strings.Contains(refName, "{{") || len(matches) != 1 {
			continue
		}
		counts, inexact := map[string]int{}, map[string]bool{}
		eachMap(matches[0].declarations, func(key renameKey, cnt int) {
			doIf(key.owner == -1 && key.kind == "template", func() { counts[key.name], inexact[key.name] = cnt, true })
		})
		each(member(matches[0].semanticSpec.node, "templates").Elements(), func(t yamlview.Node) {
			s, _, exact := exactName(member(t, "name"))
			putIf(inexact, s, false, s != "" && exact)
		})
		for _, name := range slices.Sorted(maps.Keys(counts)) {
			addIf(&result, counts[name] == 1 && !inexact[name] && strings.HasPrefix(name, prefix), compItem(name, 6, extOrig(matches[0])+" \u00b7 Argo Workflows "+caller.document.Target.Version, snapshot, field.span, field.before+strconv.Quote(name)+field.after))
		}
	}
	if len(result) == 0 {
		for idx, d := range w.Documents {
			if string(d.Snapshot.URI()) == uri {
				offset, err := d.Snapshot.Offset(pos)
				if err != nil {
					return result, used, err
				}
				text := d.Snapshot.Text()
				a, z := wordBounds(text, offset)
				w.Documents = slices.Clone(w.Documents)
				synSnap, err := source.New(d.Snapshot.URI(), d.Snapshot.Revision(), text[:a]+"__argo_domain_query__"+text[z:])
				if err != nil {
					return result, used, err
				}
				w.Documents[idx].Snapshot = synSnap
				query := &externalQuery{uri: uri, offset: a, names: map[string]int{}, origins: map[string]string{}, inexact: map[string]bool{}}
				external(resetInv(ctx), w, query)
				for _, name := range slices.Sorted(maps.Keys(query.names)) {
					if query.names[name] == 1 && query.origins[name] != "" && !query.inexact[name] && parameterName.MatchString(name) && strings.HasPrefix(name, text[a:offset]) {
						sp := source.Span{Start: a, End: z}
						result = append(result, compItem(name, 6, "external template member \u00b7 "+query.origins[name]+" \u00b7 Argo Workflows "+d.Target.Version, d.Snapshot, sp, domainNameText(ctx, d.Snapshot, d.Target.Version, pos, sp, name)))
					}
				}
				break
			}
		}
	}
	return result, nil, ctx.Err()
}
func recoveryDocument(view yamlview.View, offset int) (yamlview.Document, bool) {
	if i := slices.IndexFunc(view.Documents(), func(d yamlview.Document) bool { return spanIn(d.Span(), offset) }); i >= 0 {
		return view.Documents()[i], true
	}
	return yamlview.Document{}, false
}
func RecoverLocalTemplateDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []Location, err error) {
	result = []Location{}
	offset, oErr := snapshot.Offset(pos)
	view, vErr := parseView(ctx, snapshot)
	if oErr != nil || vErr != nil {
		return result, pick(oErr != nil, nil, ctx.Err())
	}
	original, found := recoveryDocument(view, offset)
	text, padding, bounded := snapshot.Text(), "", true
	if last := text[strings.LastIndexByte(text, '\n')+1:]; strings.Trim(last, " ") == "" {
		content := strings.TrimRight(text, " \r\n")
		line := content[strings.LastIndexByte(content, '\n')+1:]
		indent := len(line) - len(strings.TrimLeft(line, " "))
		bounded, padding = indent <= 256, strings.Repeat(" ", max(0, min(indent, 256)-len(last)))
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if !found || original.Complete() || !bounded || len(text) > 5*1024*1024-len(padding)-2 {
		return result, nil
	}
	for _, suffix := range []string{"]", "}", "]]", "]}", "}]", "}}"} {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		cand, err := source.New(snapshot.URI(), snapshot.Revision(), text+padding+suffix)
		if err != nil {
			return result, err
		}
		if loc, ok := recoveredTemplateLocation(resetInv(ctx), snapshot, original, cand, version, offset, len(suffix)); ok {
			if len(result) > 0 && result[0] != loc {
				return result[:0], nil
			}
			addIf(&result, len(result) == 0, loc)
		}
	}
	return result, ctx.Err()
}
func recoveredTemplateLocation(ctx context.Context, original source.Snapshot, prior yamlview.Document, candidate source.Snapshot, version string, offset, closers int) (loc Location, ok bool) {
	worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(candidate.Text()))
	view, err := yamlview.Parse(ctx, candidate)
	if err != nil {
		return Location{}, false
	}
	doc, found := recoveryDocument(view, offset)
	visits := 0
	if !found || !doc.Complete() || doc.Span().Start != prior.Span().Start {
		return Location{}, false
	}
	flows, safe := recoverySyntax(ctx, doc.Root(), len(original.Text()), 0, &visits)
	if !safe || flows != closers {
		return Location{}, false
	}
	proj, err := project(ctx, candidate, doc, version)
	if err != nil || !recoveryScope(original, doc.Root(), proj, offset) {
		return Location{}, false
	}
	bindings, err := collectLocalBindings(ctx, candidate, version, offset, true)
	if err != nil {
		return Location{}, false
	}
	keys := selectedDomain(bindings, offset)
	if len(keys) != 1 || keys[0].owner != -1 || keys[0].kind != "template" || !workflowFieldName.MatchString(keys[0].name) {
		return Location{}, false
	}
	key, decls, selected := keys[0], bindings.declarations[keys[0]], false
	for sp, ks := range bindings.queryPositions {
		selected = selected || spanIn(sp, offset) && sp.End <= len(original.Text()) && ks[key] && !bindings.queryAmbiguous[sp][key]
	}
	if bindings.declarationCount[key] != 1 || len(decls) != 1 || !selected || decls[0].span.Start < prior.Span().Start || decls[0].span.End > len(original.Text()) {
		return Location{}, false
	}
	r, ok := spanRange(original, decls[0].span)
	return Location{string(original.URI()), r}, ok
}
func recoverySyntax(ctx context.Context, node yamlview.Node, originalEnd, depth int, visits *int) (int, bool) {
	*visits++
	if ctx.Err() != nil || *visits > 100000 || depth > 256 || node.Damaged() || node.Kind() == yamlview.Error || node.Kind() == yamlview.Alias || node.Span().End > originalEnd && node.Kind() == yamlview.Scalar {
		return 0, false
	}
	flows, kids := pick(node.Span().End > originalEnd && node.Span().Start < originalEnd && (strings.HasPrefix(node.Raw(), "[") || strings.HasPrefix(node.Raw(), "{")), 1, 0), []yamlview.Node(nil)
	for _, m := range node.Members() {
		if stringValue(m.Key) == "<<" {
			return 0, false
		}
		kids = append(kids, m.Key, m.Value)
	}
	for _, child := range append(kids, node.Elements()...) {
		c, safe := recoverySyntax(ctx, child, originalEnd, depth+1, visits)
		if !safe {
			return 0, false
		}
		flows += c
	}
	return flows, true
}
func recoveryScope(original source.Snapshot, root yamlview.Node, value any, offset int) bool {
	_, k, ok := ownedMeta(value)
	isBlock := func(n yamlview.Node) bool { return n.Kind() == yamlview.Mapping && !strings.HasPrefix(n.Raw(), "{") }
	isOrig := func(n yamlview.Node) bool {
		raw, err := original.Slice(n.Span())
		return n.Kind() != yamlview.Empty && !n.Damaged() && n.Span().End <= len(original.Text()) && err == nil && raw == n.Raw()
	}
	origMember := func(parent yamlview.Node, name string) (yamlview.Node, bool) {
		if i := slices.IndexFunc(parent.Members(), func(m yamlview.Member) bool { return stringValue(m.Key) == name }); i >= 0 {
			return parent.Members()[i].Value, isOrig(parent.Members()[i].Key)
		}
		return yamlview.Node{}, false
	}
	if !ok || schemaOnly(k) || !isBlock(root) || slices.ContainsFunc([]string{"apiVersion", "kind"}, func(f string) bool {
		n, ok := origMember(root, f)
		return !ok || n.Kind() != yamlview.Scalar || !isOrig(n)
	}) {
		return false
	}
	spec, ok := origMember(root, "spec")
	doIf(k == "CronWorkflow" && ok && isBlock(spec), func() { spec, ok = origMember(spec, "workflowSpec") })
	_, inherited := origMember(spec, "workflowTemplateRef")
	templates, hasT := origMember(spec, "templates")
	return ok && isBlock(spec) && !inherited && hasT && templates.Kind() == yamlview.Sequence && isOrig(templates) &&
		slices.ContainsFunc(spec.Members(), func(m yamlview.Member) bool {
			return spanIn(m.Value.Span(), offset) && isOrig(m.Key) && isOrig(m.Value)
		})
}
