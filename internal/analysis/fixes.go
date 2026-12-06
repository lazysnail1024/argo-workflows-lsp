package analysis

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

func noNewErrors(before, after []Diagnostic, withURI bool, msg string) error {
	key, counts := func(d Diagnostic) string { return pick(withURI, d.URI+"\n", "") + d.Code + "\n" + d.Message }, map[string]int{}
	each(before, func(d Diagnostic) { doIf(d.Severity == "Error", func() { counts[key(d)]++ }) })
	return pick(slices.ContainsFunc(after, func(d Diagnostic) bool {
		if d.Severity != "Error" {
			return false
		}
		k := key(d)
		counts[k]--
		return counts[k] < 0
	}), errors.New(msg), nil)
}
func safePlan(ctx context.Context, s source.Snapshot, version string, plan edit.Plan) error {
	applied, err := edit.Apply(s, s.Revision()+1, plan)
	if err != nil {
		return err
	}
	before, after := AnalyzeSchema(WithLogicalResult(ctx), s, version), AnalyzeSchema(WithLogicalResult(ctx), applied, version)
	if len(before.NotEvaluated) != 0 || len(after.NotEvaluated) != 0 {
		return Refuse("INDEX_INCOMPLETE", "analysis is incomplete")
	}
	return noNewErrors(before.Diagnostics, after.Diagnostics, false, "edit introduces an error")
}
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := range len(a) {
		cur := make([]int, len(b)+1)
		cur[0] = i + 1
		for j := range len(b) {
			cur[j+1] = min(cur[j]+1, prev[j+1]+1, prev[j]+pick(a[i] == b[j], 0, 1))
		}
		prev = cur
	}
	return prev[len(b)]
}
func FieldFixes(ctx context.Context, s source.Snapshot, version string, requested Range) (fixes []Fix) {
	fixes = []Fix{}
	for _, d := range AnalyzeSchema(ctx, s, version).Diagnostics {
		if d.Code != "SCHEMA_UNKNOWN_FIELD" || d.PositionKind != "exact" || d.Range.Start.Line < requested.Start.Line || d.Range.Start.Line > requested.End.Line {
			continue
		}
		field, err := queryField(ctx, s, version, srcPos(d.Range.Start))
		if err != nil || !field.key || field.name == "" || field.schema == nil || s.Text()[field.span.Start:field.span.End] != field.name {
			continue
		}
		query, err := sqLookup(ctx, field.schema, field.path, field.value)
		if err != nil {
			continue
		}
		cands := map[string]bool{}
		each(query.Nodes, func(sch *jsonschema.Schema) {
			eachKey(sch.Properties, func(name string) { putIf(cands, name, true, !field.existing[name] && distance(name, field.name) == 1) })
		})
		for _, name := range slices.Sorted(maps.Keys(cands)) {
			if k, err := sqType(ctx, field.schema, cpath(field.path, name), field.value); err == nil && slices.Contains(strings.Fields("string integer number boolean"), k) {
				plan := edit.Plan{BaseRevision: s.Revision(), Replacements: []edit.Replacement{{Span: field.span, ExpectedText: field.name, NewText: name}}}
				addIf(&fixes, safePlan(ctx, s, version, plan) == nil, Fix{"Replace field with " + name, "FIX_FIELD_NAME", plan})
			}
		}
	}
	return fixes
}
func PlanEdits(s source.Snapshot, plan edit.Plan) []M {
	res := make([]M, 0, len(plan.Replacements))
	for _, r := range plan.Replacements {
		res = append(res, M{"range": spanLocation(s, r.Span).Range, "newText": r.NewText})
	}
	return res
}
func SafeScopePlan(ctx context.Context, w workspace.Workspace, doc workspace.Document, plan edit.Plan) error {
	if w.IncompleteScopes[doc.Target.ID] {
		return Refuse("INDEX_INCOMPLETE", "scope input is incomplete")
	}
	before := scopeWS(w, doc.Target.ID)
	applied, err := edit.Apply(doc.Snapshot, doc.Snapshot.Revision()+1, plan)
	if err != nil {
		return err
	}
	return safeScopeChange(ctx, before, replaceSnapshot(before, applied), doc.Target.ID)
}
func safeScopeChange(ctx context.Context, before, after workspace.Workspace, target string) error {
	collect := func(input workspace.Workspace) (diags []Diagnostic, err error) {
		ctx := WithLogicalResult(ctx)
		for _, d := range input.Documents {
			res := AnalyzeSchema(ctx, d.Snapshot, d.Target.Version)
			if len(res.NotEvaluated) != 0 {
				return nil, Refuse("INDEX_INCOMPLETE", "scope analysis is incomplete")
			}
			diags = append(diags, res.Diagnostics...)
		}
		extDiags, _, complete, _ := external(ctx, input, nil)
		if !complete[target] {
			return nil, Refuse("INDEX_INCOMPLETE", "external scope analysis is incomplete")
		}
		return append(diags, extDiags...), nil
	}
	beforeDiags, err := collect(before)
	if err != nil {
		return err
	}
	afterDiags, err := collect(after)
	if err != nil {
		return err
	}
	return noNewErrors(beforeDiags, afterDiags, true, "edit introduces a scope error")
}
func SafeLocalPlan(ctx context.Context, w workspace.Workspace, d workspace.Document, plan edit.Plan) error {
	after := d
	applied, err := edit.Apply(d.Snapshot, d.Snapshot.Revision()+1, plan)
	if err != nil {
		return err
	}
	after.Snapshot = applied
	if err := safePlan(ctx, d.Snapshot, d.Target.Version, plan); err != nil {
		return err
	}
	beforeBoundary, err := localEditBoundary(WithLogicalResult(ctx), w, d)
	if err != nil {
		return err
	}
	afterBoundary, err := localEditBoundary(WithLogicalResult(ctx), w, after)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(beforeBoundary, afterBoundary) {
		return errors.New("edit changes a resource identity, exported template or external call")
	}
	return ctx.Err()
}
func localEditBoundary(ctx context.Context, w workspace.Workspace, d workspace.Document) (result []string, err error) {
	result = []string{}
	view, err := parseView(ctx, d.Snapshot)
	if err != nil {
		return nil, err
	}
	for _, doc := range view.Documents() {
		value, pErr := project(ctx, d.Snapshot, doc, d.Target.Version)
		if pErr != nil {
			return nil, pErr
		}
		api, k, ok := ownedMeta(value)
		if !ok {
			continue
		}
		meta := qm(value, "metadata")
		boundary := []any{[]any{api, k, qm(meta, "name"), qm(meta, "generateName"), qm(meta, "namespace"), w.Config.DefaultNamespace}}
		addIf(&boundary, isTmpl(k), qm(value, "spec"))
		var calls func(any)
		calls = func(v any) {
			if n, ok := v.(M); ok {
				addIf(&boundary, n["templateRef"] != nil || n["workflowTemplateRef"] != nil, any(n))
				each(slices.Sorted(maps.Keys(n)), func(key string) { calls(n[key]) })
			} else if n, ok := v.([]any); ok {
				each(n, calls)
			}
		}
		calls(value)
		encoded, mErr := json.Marshal(boundary)
		if mErr != nil {
			return nil, mErr
		}
		result = append(result, string(encoded))
	}
	return result, ctx.Err()
}
func singleLiteral(n yamlview.Node) bool {
	raw := n.Raw()
	return n.Kind() == yamlview.Scalar && raw != "" && !strings.ContainsAny(raw, "\r\n") && !strings.ContainsAny(raw[:1], "|>&*!") && func() bool { _, e := decode(raw); return e == nil }()
}
func scalarPlan(s source.Snapshot, n yamlview.Node, value any) (edit.Plan, bool) {
	encoded, err := json.Marshal(value)
	ok := singleLiteral(n) && err == nil && !strings.ContainsAny(string(encoded), "\r\n")
	return pick(ok, edit.Plan{BaseRevision: s.Revision(), Replacements: []edit.Replacement{{Span: n.Span(), ExpectedText: n.Raw(), NewText: string(encoded)}}}, edit.Plan{}), ok
}
func replaceSnapshot(w workspace.Workspace, next source.Snapshot) workspace.Workspace {
	w.Documents = slices.Clone(w.Documents)
	for i := range w.Documents {
		setIf(&w.Documents[i].Snapshot, w.Documents[i].Snapshot.URI() == next.URI(), next)
	}
	return w
}
func ValueFixes(ctx context.Context, w workspace.Workspace, d workspace.Document, requested Range) (fixes []Fix) {
	fixes, s := []Fix{}, d.Snapshot
	extDiags, _ := ExternalDiagnostics(ctx, w)
	diags := append(AnalyzeSchema(ctx, s, d.Target.Version).Diagnostics, extDiags...)
	view, err := parseView(ctx, s)
	if err != nil || ExpansionError(ctx) != nil {
		return fixes
	}
	for _, diag := range diags {
		if diag.URI != string(s.URI()) || diag.PositionKind != "exact" || cmpPos(diag.Range.Start, requested.End) > 0 || cmpPos(diag.Range.End, requested.Start) < 0 || !slices.Contains(strings.Fields("SCHEMA_VALIDATION WF_LOCAL_TEMPLATE_MISSING WF_TEMPLATE_REF_UNRESOLVED"), diag.Code) {
			continue
		}
		pos := srcPos(diag.Range.Start)
		offset, err := s.Offset(pos)
		if err != nil {
			continue
		}
		node, docSpan := yamlview.Node{}, source.Span{}
		each(view.Documents(), func(doc yamlview.Document) {
			doIf(spanIn(doc.Span(), offset), func() {
				docSpan = doc.Span()
				walkNode(doc.Root(), func(n yamlview.Node) bool {
					setIf(&node, n.Kind() == yamlview.Scalar && n.Span().Start == offset, n)
					return true
				})
			})
		})
		if !singleLiteral(node) {
			continue
		}
		values, code := []any{}, "FIX_REFERENCE_CANDIDATE"
		if diag.Code == "SCHEMA_VALIDATION" {
			field, err := queryField(ctx, s, d.Target.Version, pos)
			if err != nil || field.key || field.schema == nil || field.span != node.Span() {
				continue
			}
			if values, err = sqValues(ctx, field.schema, field.path, field.value); err != nil {
				continue
			}
			code = "FIX_ENUM_VALUE"
		} else if diag.Code == "WF_LOCAL_TEMPLATE_MISSING" {
			names, syms := map[string]int{}, []DomainSymbol(nil)
			syms, _ = boundedDomainSymbols(ctx, s, d.Target.Version, 0)
			each(syms, func(sym DomainSymbol) {
				at, err := s.Offset(srcPos(sym.Location.Range.Start))
				doIf(err == nil && sym.Container == "template" && spanIn(docSpan, at), func() { names[sym.Name]++ })
			})
			eachMap(names, func(n string, c int) { addIf(&values, c == 1, any(n)) })
		} else {
			names := map[string]bool{}
			res, _, _, _ := externalResources(ctx, scopeWS(w, d.Target.ID), false)
			each(res, func(r resource) {
				doIf(isTmpl(r.kind), func() {
					names[r.name] = true
					each(mn(r.root, "spec", "templates").Elements(), func(t yamlview.Node) { names[mstr(t, "name")] = true })
				})
			})
			eachMap(names, func(n string, _ bool) { addIf(&values, n != "", any(n)) })
		}
		slices.SortFunc(values, func(a, b any) int {
			aj, _ := json.Marshal(a)
			bj, _ := json.Marshal(b)
			return cmp.Compare(string(aj), string(bj))
		})
		for _, value := range values {
			if plan, ok := scalarPlan(s, node, value); ok && (SafeLocalPlan(ctx, w, d, plan) == nil || SafeScopePlan(ctx, w, d, plan) == nil) {
				if next, err := edit.Apply(s, s.Revision()+1, plan); err == nil {
					checkCtx, afterW := WithLogicalResult(ctx), replaceSnapshot(w, next)
					extAfter, _ := ExternalDiagnostics(checkCtx, afterW)
					addIf(&fixes, ExpansionError(checkCtx) == nil && !slices.ContainsFunc(append(AnalyzeSchema(checkCtx, next, d.Target.Version).Diagnostics, extAfter...), func(v Diagnostic) bool {
						return v.URI == diag.URI && v.Code == diag.Code && v.Range.Start == diag.Range.Start
					}) && (diag.Code != "WF_TEMPLATE_REF_UNRESOLVED" || len(ExternalDefinitions(ctx, afterW, string(s.URI()), pos)) == 1), Fix{code + ": " + plan.Replacements[0].NewText, code, plan})
				}
			}
		}
	}
	return fixes
}
func ConfigPin(ctx context.Context, s source.Snapshot, w workspace.Workspace, override string, requested Range) (fix Fix, err error) {
	view, err := parseView(ctx, s)
	if err != nil {
		return Fix{}, err
	}
	docs := view.Documents()
	if len(docs) != 1 || !docs[0].Complete() {
		return Fix{}, errors.New("configuration is not exact")
	}
	root := docs[0].Root()
	safe := walkNode(root, func(n yamlview.Node) bool {
		return n.Kind() != yamlview.Alias && !n.Damaged() && !strings.HasPrefix(n.Raw(), "&") && !strings.HasPrefix(n.Raw(), "!") && !slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool { return stringValue(m.Key) == "<<" || !singleLiteral(m.Key) })
	})
	if root.Kind() != yamlview.Mapping || !safe {
		return Fix{}, errors.New("configuration is not exact")
	}
	offset, err := s.Offset(srcPos(requested.Start))
	if err != nil {
		return Fix{}, err
	}
	target, version, scope := root, w.Config.TargetVersion, "root"
	for _, item := range member(root, "scopes").Elements() {
		if offset >= item.Span().Start && offset <= item.Span().End {
			target, scope, version = item, mstr(item, "name"), cmp.Or(mstr(item, "targetVersion"), version)
			break
		}
	}
	version = cmp.Or(override, version)
	if !(version != compat.DefaultVersion && compat.Accepted(version) && compat.Resolve(version) == nil && target.Kind() == yamlview.Mapping && !strings.HasPrefix(target.Raw(), "{")) {
		return Fix{}, errors.New("no resolved exact pin")
	}
	old := member(target, "targetVersion")
	if stringValue(old) == version {
		return Fix{}, errors.New("already pinned")
	}
	plan := edit.Plan{BaseRevision: s.Revision()}
	if old.Kind() != yamlview.Empty {
		var ok bool
		plan, ok = scalarPlan(s, old, version)
		if !ok {
			return Fix{}, errors.New("pin location is not a literal")
		}
	} else {
		text := s.Text()
		ending, at, indent := pick(strings.Contains(text, "\r\n"), "\r\n", "\n"), len(text), ""
		if target.Span() == root.Span() {
			for start := strings.LastIndex(text[:root.Span().End], "\n") + 1; start < len(text); {
				end := strings.IndexByte(text[start:], '\n')
				setIf(&end, end < 0, len(text)-start)
				if line := strings.TrimSuffix(text[start:start+end], "\r"); strings.HasPrefix(line, "...") && (len(line) == 3 || line[3] == ' ' || line[3] == '\t') {
					at = start
					break
				}
				start += end + 1
			}
		} else {
			members := target.Members()
			if len(members) == 0 {
				return Fix{}, errors.New("empty scope")
			}
			first, _ := s.Position(members[0].Key.Span().Start)
			indent, at = strings.Repeat(" ", int(first.UTF16Column)), target.Span().End
			if at > 0 && text[at-1] != '\n' {
				next := strings.IndexByte(text[at:], '\n')
				at = pick(next >= 0, at+next+1, len(text))
			}
		}
		plan.Replacements = []edit.Replacement{{Span: source.Span{Start: at, End: at}, NewText: pick(at > 0 && text[at-1] != '\n', ending, "") + indent + `targetVersion: "` + version + `"` + ending}}
	}
	applied, err := edit.Apply(s, s.Revision()+1, plan)
	if err != nil {
		return Fix{}, err
	}
	changed, cErr := parseView(ctx, applied)
	if cErr != nil || len(changed.Documents()) != 1 || !changed.Documents()[0].Complete() {
		return Fix{}, errors.New("pin must preserve one complete configuration document")
	}
	persisted := changed.Documents()[0].Root()
	if target.Span() != root.Span() {
		items := member(persisted, "scopes").Elements()
		idx := slices.IndexFunc(items, func(item yamlview.Node) bool { return mstr(item, "name") == scope })
		if idx < 0 {
			return Fix{}, errors.New("pin lost its target scope")
		}
		persisted = items[idx]
	}
	if mstr(persisted, "targetVersion") != version {
		return Fix{}, errors.New("pin was not persisted in the target mapping")
	}
	return Fix{"FIX_PIN_VERSION: " + scope + " = " + version, "FIX_PIN_VERSION", plan}, nil
}
