package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

type cstMemberStatus uint8

const (
	cstAbsent cstMemberStatus = iota
	cstUnique
	cstDuplicate
)

type cstRecoveredDoc struct {
	orig     source.Snapshot
	snap     source.Snapshot
	doc      yamlview.Document
	docStart int
	origEnd  int
}

type cstResource struct {
	rec       cstRecoveredDoc
	root      yamlview.Node
	spec      yamlview.Node
	kind      string
	namespace string
	nsKnown   bool
	inherited bool
}

// ExternalRecoveryQuery describes a static external reference located from
// a read-only CST scan when full workspace/document projection is unavailable.
type ExternalRecoveryQuery struct {
	Key                 index.Key
	TargetID            string
	Kind                string
	Namespace           string
	Name                string
	Template            string
	HasCallerEntrypoint bool
	ExitTemplate        string
	HasCallerExit       bool
	ExternalExit        bool
	Select              string
	ArgKind             string
	ArgName             string
	Whole               bool
}

// HasIncompleteDocument reports whether snapshot contains at least one
// syntactically incomplete YAML document.
func HasIncompleteDocument(ctx context.Context, snapshot source.Snapshot) bool {
	view, err := parseView(ctx, snapshot)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(view.Documents(), func(d yamlview.Document) bool { return !d.Complete() })
}

func recoveryDocumentIndex(docs []yamlview.Document, offset int) int {
	if idx := slices.IndexFunc(docs, func(d yamlview.Document) bool { return spanIn(d.Span(), offset) }); idx >= 0 {
		return idx
	}
	return slices.IndexFunc(docs, func(d yamlview.Document) bool {
		sp := d.Span()
		return offset >= sp.Start && offset <= sp.End
	})
}

func cstMemberState(parent yamlview.Node, key string) (yamlview.Node, cstMemberStatus) {
	if parent.Kind() != yamlview.Mapping {
		return yamlview.Node{}, cstAbsent
	}
	var found yamlview.Node
	count := 0
	for i := range parent.MemberCount() {
		m := parent.MemberAt(i)
		if m.Key.Kind() != yamlview.Scalar {
			continue
		}
		if name, _, ok := exactName(m.Key); ok && name == key {
			if m.Key.Damaged() {
				return yamlview.Node{}, cstDuplicate
			}
			count++
			found = m.Value
		} else if stringValue(m.Key) == key {
			return yamlview.Node{}, cstDuplicate
		}
	}
	if count == 0 {
		return yamlview.Node{}, cstAbsent
	}
	if count > 1 {
		return yamlview.Node{}, cstDuplicate
	}
	return found, cstUnique
}

func cstExactScalar(n yamlview.Node) (string, source.Span, bool) {
	if n.Kind() != yamlview.Scalar || n.Damaged() {
		return "", source.Span{}, false
	}
	return exactName(n)
}

func cstTriviaHasTagOrAnchor(text string, from, to int) bool {
	if from < 0 {
		from = 0
	}
	if to > len(text) || from >= to {
		return false
	}
	for i := from; i < to; i++ {
		switch text[i] {
		case '#':
			if i == from || text[i-1] == ' ' || text[i-1] == '\t' || text[i-1] == '\n' || text[i-1] == '\r' || text[i-1] == ':' {
				for i < to && text[i] != '\n' {
					i++
				}
			}
		case '!', '&':
			return true
		}
	}
	return false
}

func cstErrorHasMergeKey(raw string) bool {
	quote := byte(0)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if quote == '\'' && c == '\'' && i+1 < len(raw) && raw[i+1] == '\'' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t' || raw[i-1] == '\n' || raw[i-1] == '\r') {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			continue
		}
		if c == '<' && i+1 < len(raw) && raw[i+1] == '<' {
			return true
		}
	}
	return false
}

func cstSafeForReadOnly(ctx context.Context, text string, docStart int, root yamlview.Node) bool {
	visits := 0
	var walk func(yamlview.Node, int, int) bool
	walk = func(n yamlview.Node, gapStart, depth int) bool {
		visits++
		if ctx.Err() != nil || visits > 100000 || depth > 256 || n.Kind() == yamlview.Alias {
			return false
		}
		if n.Kind() == yamlview.Empty {
			return true
		}
		if cstTriviaHasTagOrAnchor(text, gapStart, n.Span().Start) {
			return false
		}
		if n.Kind() == yamlview.Error {
			return !cstErrorHasMergeKey(n.Raw())
		}
		prev := n.Span().Start
		for i := range n.MemberCount() {
			m := n.MemberAt(i)
			if m.Key.Kind() == yamlview.Scalar && (m.Key.Raw() == "<<" || (strings.ContainsAny(m.Key.Raw(), "<\\") && stringValue(m.Key) == "<<")) {
				return false
			}
			if n.Damaged() && m.Key.Kind() != yamlview.Empty && prev < m.Key.Span().Start && cstErrorHasMergeKey(text[prev:min(m.Key.Span().Start, len(text))]) {
				return false
			}
			if !walk(m.Key, prev, depth+1) {
				return false
			}
			valGap := prev
			if m.Key.Kind() != yamlview.Empty {
				valGap = max(prev, m.Key.Span().End)
			}
			if !walk(m.Value, valGap, depth+1) {
				return false
			}
			prev = valGap
			if m.Value.Kind() != yamlview.Empty {
				prev = max(prev, m.Value.Span().End)
			}
		}
		for i := range n.ElementCount() {
			el := n.ElementAt(i)
			if !walk(el, prev, depth+1) {
				return false
			}
			if el.Kind() != yamlview.Empty {
				prev = max(prev, el.Span().End)
			}
		}
		if n.Damaged() && prev < n.Span().End {
			end := min(n.Span().End, len(text))
			if cstTriviaHasTagOrAnchor(text, prev, end) || cstErrorHasMergeKey(text[prev:end]) {
				return false
			}
		}
		return true
	}
	return walk(root, docStart, 0)
}

func (r cstRecoveredDoc) safeSpan(sp source.Span) bool {
	if sp.Start < r.docStart || sp.End > r.origEnd || sp.Start >= sp.End {
		return false
	}
	if r.orig.Text() == r.snap.Text() {
		return true
	}
	a, e1 := r.orig.Slice(sp)
	b, e2 := r.snap.Slice(sp)
	return e1 == nil && e2 == nil && a == b
}

func (r cstRecoveredDoc) exactScalar(n yamlview.Node) (string, source.Span, bool) {
	name, sp, ok := cstExactScalar(n)
	if !ok || !r.safeSpan(sp) {
		return "", source.Span{}, false
	}
	return name, sp, true
}

func (r cstRecoveredDoc) nodeHit(n yamlview.Node, offset int) bool {
	if n.Kind() != yamlview.Scalar || n.Damaged() {
		return false
	}
	sp := n.Span()
	return r.safeSpan(sp) && offset >= sp.Start && offset <= sp.End
}

func recoverDocForReadOnly(ctx context.Context, original source.Snapshot, prior yamlview.Document, isLast bool) (cstRecoveredDoc, bool) {
	text := original.Text()
	if prior.Root().Kind() == yamlview.Mapping {
		if !cstSafeForReadOnly(ctx, text, prior.Span().Start, prior.Root()) {
			return cstRecoveredDoc{}, false
		}
		return cstRecoveredDoc{
			orig:     original,
			snap:     original,
			doc:      prior,
			docStart: prior.Span().Start,
			origEnd:  len(text),
		}, true
	}
	if prior.Complete() || prior.Root().Kind() != yamlview.Error || !isLast {
		return cstRecoveredDoc{}, false
	}
	padding, bounded := "", true
	if last := text[strings.LastIndexByte(text, '\n')+1:]; strings.Trim(last, " ") == "" {
		content := strings.TrimRight(text, " \r\n")
		line := content[strings.LastIndexByte(content, '\n')+1:]
		indent := len(line) - len(strings.TrimLeft(line, " "))
		bounded, padding = indent <= 256, strings.Repeat(" ", max(0, min(indent, 256)-len(last)))
	}
	if bounded && len(text) <= 5*1024*1024-len(padding)-2 {
		for _, suffix := range []string{"]", "}", "]]", "]}", "}]", "}}"} {
			if ctx.Err() != nil {
				return cstRecoveredDoc{}, false
			}
			cand, err := source.New(original.URI(), original.Revision(), text+padding+suffix)
			if err != nil {
				return cstRecoveredDoc{}, false
			}
			worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(cand.Text()))
			view, err := yamlview.Parse(ctx, cand)
			if err != nil {
				continue
			}
			doc, found := recoveryDocument(view, prior.Span().Start)
			visits := 0
			if !found || !doc.Complete() || doc.Span().Start != prior.Span().Start || doc.Root().Kind() != yamlview.Mapping {
				continue
			}
			flows, safe := recoverySyntax(ctx, doc.Root(), len(text), 0, &visits)
			if safe && flows == len(suffix) && cstSafeForReadOnly(ctx, cand.Text(), prior.Span().Start, doc.Root()) {
				return cstRecoveredDoc{
					orig:     original,
					snap:     cand,
					doc:      doc,
					docStart: prior.Span().Start,
					origEnd:  len(text),
				}, true
			}
		}
	}
	// Trailing bare mapping key at EOF (e.g. user started typing a field name without ":").
	content := strings.TrimRight(text, " \r\n")
	trimEnd := len(content)
	lineStart := strings.LastIndexByte(content, '\n') + 1
	lastLine := content[lineStart:]
	trimmed := strings.TrimLeft(lastLine, " ")
	if trimmed != "" && isSimplePlainYAMLString(trimmed) && len(text)+6 <= 5*1024*1024 {
		cand, err := source.New(original.URI(), original.Revision(), text[:trimEnd]+": null"+text[trimEnd:])
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(cand.Text()))
		view, err := yamlview.Parse(ctx, cand)
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		doc, found := recoveryDocument(view, prior.Span().Start)
		if found && doc.Complete() && doc.Span().Start == prior.Span().Start && doc.Root().Kind() == yamlview.Mapping && cstSafeForReadOnly(ctx, cand.Text(), prior.Span().Start, doc.Root()) {
			return cstRecoveredDoc{
				orig:     original,
				snap:     cand,
				doc:      doc,
				docStart: prior.Span().Start,
				origEnd:  trimEnd - len(trimmed),
			}, true
		}
	}
	return cstRecoveredDoc{}, false
}

func parseCSTResource(rec cstRecoveredDoc, version string) (cstResource, bool) {
	root := rec.doc.Root()
	if root.Kind() != yamlview.Mapping {
		return cstResource{}, false
	}
	apiNode, apiSt := cstMemberState(root, "apiVersion")
	kindNode, kindSt := cstMemberState(root, "kind")
	if apiSt != cstUnique || kindSt != cstUnique {
		return cstResource{}, false
	}
	api, _, apiOK := rec.exactScalar(apiNode)
	kind, _, kindOK := rec.exactScalar(kindNode)
	if !apiOK || !kindOK || !owned(api, kind) || schemaOnly(kind) {
		return cstResource{}, false
	}
	if _, sErr := compat.SchemaFile(version, api, kind); sErr != nil {
		return cstResource{}, false
	}
	spec, specSt := cstMemberState(root, "spec")
	if specSt != cstUnique || spec.Kind() != yamlview.Mapping {
		return cstResource{}, false
	}
	if kind == "CronWorkflow" {
		spec, specSt = cstMemberState(spec, "workflowSpec")
		if specSt != cstUnique || spec.Kind() != yamlview.Mapping {
			return cstResource{}, false
		}
	}
	ns, nsKnown := "", false
	meta, metaSt := cstMemberState(root, "metadata")
	switch metaSt {
	case cstAbsent:
		// Only trust absent metadata when the document is complete; in a damaged
		// root mapping, yamlview drops ERROR children (which could be a damaged metadata block).
		nsKnown = rec.doc.Complete()
	case cstUnique:
		if meta.Kind() == yamlview.Mapping && !meta.Damaged() {
			nsNode, nsSt := cstMemberState(meta, "namespace")
			switch nsSt {
			case cstAbsent:
				nsKnown = true
			case cstUnique:
				if val, _, ok := rec.exactScalar(nsNode); ok && !strings.Contains(val, "{{") {
					ns, nsKnown = val, true
				}
			}
		}
	}
	_, wfRefSt := cstMemberState(spec, "workflowTemplateRef")
	return cstResource{
		rec:       rec,
		root:      root,
		spec:      spec,
		kind:      kind,
		namespace: ns,
		nsKnown:   nsKnown,
		inherited: wfRefSt != cstAbsent,
	}, true
}

func damagedDocumentSymbols(ctx context.Context, snapshot source.Snapshot, view yamlview.View, version string) []DomainSymbol {
	result := []DomainSymbol{}
	addDecl := func(rec cstRecoveredDoc, ownerName, declKind string, n yamlview.Node) bool {
		if ctx.Err() != nil || len(result) >= 100000 {
			return false
		}
		name, span, ok := rec.exactScalar(n)
		if !ok {
			return true
		}
		symKind := 13
		if isNamedKind(declKind) {
			symKind = 12
		}
		container := declKind
		if ownerName != "" {
			container = ownerName + " \u00b7 " + declKind
		}
		result = append(result, DomainSymbol{name, container, symKind, spanLocation(snapshot, span)})
		return true
	}
	docs := view.Documents()
	for idx, doc := range docs {
		if ctx.Err() != nil {
			break
		}
		if doc.Complete() {
			continue
		}
		rec, ok := recoverDocForReadOnly(ctx, snapshot, doc, idx == len(docs)-1)
		if !ok {
			continue
		}
		res, ok := parseCSTResource(rec, version)
		if !ok {
			continue
		}
		if args, st := cstMemberState(res.spec, "arguments"); st == cstUnique && args.Kind() == yamlview.Mapping {
			if params, pst := cstMemberState(args, "parameters"); pst == cstUnique && params.Kind() == yamlview.Sequence {
				for i := range params.ElementCount() {
					p := params.ElementAt(i)
					if n, nst := cstMemberState(p, "name"); nst == cstUnique {
						if !addDecl(rec, "", "workflow.parameters", n) {
							return result
						}
					}
				}
			}
		}
		tmpls, tst := cstMemberState(res.spec, "templates")
		if tst != cstUnique || tmpls.Kind() != yamlview.Sequence {
			continue
		}
		for i := range tmpls.ElementCount() {
			if ctx.Err() != nil {
				return result
			}
			t := tmpls.ElementAt(i)
			if t.Kind() != yamlview.Mapping {
				continue
			}
			ownerName := ""
			if n, nst := cstMemberState(t, "name"); nst == cstUnique {
				if v, _, ok := rec.exactScalar(n); ok {
					ownerName = v
				}
				if !addDecl(rec, "", "template", n) {
					return result
				}
			}
			for _, p := range ioKinds {
				sec, sst := cstMemberState(t, p[0])
				if sst != cstUnique || sec.Kind() != yamlview.Mapping {
					continue
				}
				items, ist := cstMemberState(sec, p[1])
				if ist != cstUnique || items.Kind() != yamlview.Sequence {
					continue
				}
				dk := p[0] + "." + p[1]
				for j := range items.ElementCount() {
					item := items.ElementAt(j)
					if n, nst := cstMemberState(item, "name"); nst == cstUnique {
						if !addDecl(rec, ownerName, dk, n) {
							return result
						}
					}
				}
			}
			if dag, dst := cstMemberState(t, "dag"); dst == cstUnique && dag.Kind() == yamlview.Mapping {
				if tasks, tkst := cstMemberState(dag, "tasks"); tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
					for j := range tasks.ElementCount() {
						task := tasks.ElementAt(j)
						if n, nst := cstMemberState(task, "name"); nst == cstUnique {
							if !addDecl(rec, ownerName, "task", n) {
								return result
							}
						}
					}
				}
			}
			if steps, sst := cstMemberState(t, "steps"); sst == cstUnique && steps.Kind() == yamlview.Sequence {
				for j := range steps.ElementCount() {
					group := steps.ElementAt(j)
					if group.Kind() != yamlview.Sequence {
						continue
					}
					for k := range group.ElementCount() {
						step := group.ElementAt(k)
						if n, nst := cstMemberState(step, "name"); nst == cstUnique {
							if !addDecl(rec, ownerName, "step", n) {
								return result
							}
						}
					}
				}
			}
		}
	}
	return result
}

// RecoverDefinition performs a single read-only CST recovery pass for
// textDocument/definition when the file contains syntax damage. It returns
// local definitions (when wantLocal is true and the cursor doc is incomplete)
// or an ExternalRecoveryQuery for cross-file lookup against the workspace index.
func RecoverDefinition(ctx context.Context, snapshot source.Snapshot, defaultNamespace, targetID, version string, pos source.Position, wantLocal, allowCompleteExternal bool) ([]Location, *ExternalRecoveryQuery, error) {
	offset, oErr := snapshot.Offset(pos)
	if oErr != nil {
		return []Location{}, nil, nil
	}
	view, vErr := parseView(ctx, snapshot)
	if vErr != nil {
		return []Location{}, nil, ctx.Err()
	}
	docs := view.Documents()
	priorIdx := recoveryDocumentIndex(docs, offset)
	if priorIdx < 0 {
		return []Location{}, nil, nil
	}
	prior := docs[priorIdx]
	if prior.Complete() {
		if !allowCompleteExternal {
			return []Location{}, nil, nil
		}
		// Never bypass strict projection on a complete document.
		if _, pErr := project(ctx, snapshot, prior, version); pErr != nil {
			return []Location{}, nil, nil
		}
	}
	rec, ok := recoverDocForReadOnly(ctx, snapshot, prior, priorIdx == len(docs)-1)
	if !ok {
		return []Location{}, nil, ctx.Err()
	}
	res, ok := parseCSTResource(rec, version)
	if !ok {
		return []Location{}, nil, ctx.Err()
	}
	if wantLocal && !prior.Complete() {
		locs := cstLocalDefinitions(ctx, snapshot, res, version, offset)
		if len(locs) > 0 {
			return locs, nil, ctx.Err()
		}
	}
	query := cstExternalQuery(ctx, res, defaultNamespace, targetID, version, offset)
	return []Location{}, query, ctx.Err()
}

// RecoverLocalDefinitions resolves read-only Go to Definition targets directly
// from intact CST subtrees when the containing YAML document is incomplete.
func RecoverLocalDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) ([]Location, error) {
	locs, _, err := RecoverDefinition(ctx, snapshot, "", "", version, pos, true, false)
	return locs, err
}

// RecoverExternalQuery extracts an exact static external reference target from
// the CST at pos so Go to Definition can still look up indexed target resources
// while the caller file contains syntax damage elsewhere.
func RecoverExternalQuery(ctx context.Context, snapshot source.Snapshot, defaultNamespace, targetID, version string, pos source.Position, allowComplete bool) (*ExternalRecoveryQuery, error) {
	_, q, err := RecoverDefinition(ctx, snapshot, defaultNamespace, targetID, version, pos, false, allowComplete)
	return q, err
}

func cstLocalDefinitions(ctx context.Context, snapshot source.Snapshot, res cstResource, version string, offset int) []Location {
	result := []Location{}
	rec := res.rec
	tmplTotal := map[string]int{}
	tmplDecls := map[string][]source.Span{}
	tmplNodes := map[string]yamlview.Node{}
	tmpls, hasTemplates := cstMemberState(res.spec, "templates")
	if hasTemplates == cstUnique && tmpls.Kind() == yamlview.Sequence {
		for i := range tmpls.ElementCount() {
			t := tmpls.ElementAt(i)
			if t.Kind() != yamlview.Mapping {
				continue
			}
			if n, st := cstMemberState(t, "name"); st == cstUnique {
				if v := stringValue(n); v != "" {
					tmplTotal[v]++
				}
				if name, sp, ok := rec.exactScalar(n); ok {
					tmplDecls[name] = append(tmplDecls[name], sp)
					tmplNodes[name] = t
				}
			}
		}
	}
	resolveTemplate := func(name string) []Location {
		if name == "" || strings.Contains(name, "{{") || tmplTotal[name] != 1 {
			return []Location{}
		}
		decls := tmplDecls[name]
		if len(decls) != 1 {
			return []Location{}
		}
		return []Location{spanLocation(snapshot, decls[0])}
	}
	resolveInputArg := func(callee yamlview.Node, argKind, argName string) []Location {
		if argName == "" || strings.Contains(argName, "{{") {
			return []Location{}
		}
		inputs, ist := cstMemberState(callee, "inputs")
		if ist != cstUnique || inputs.Kind() != yamlview.Mapping {
			return []Location{}
		}
		items, kst := cstMemberState(inputs, argKind)
		if kst != cstUnique || items.Kind() != yamlview.Sequence {
			return []Location{}
		}
		total := 0
		var matches []source.Span
		for i := range items.ElementCount() {
			item := items.ElementAt(i)
			if n, st := cstMemberState(item, "name"); st == cstUnique {
				if stringValue(n) == argName {
					total++
				}
				if name, sp, ok := rec.exactScalar(n); ok && name == argName {
					matches = append(matches, sp)
				}
			}
		}
		if total != 1 || len(matches) != 1 {
			return []Location{}
		}
		return []Location{spanLocation(snapshot, matches[0])}
	}
	checkLocalCall := func(tmplNode, argsNode yamlview.Node) ([]Location, bool) {
		tmplName, tmplSp, tmplOK := rec.exactScalar(tmplNode)
		if tmplOK && spanIn(tmplSp, offset) {
			return resolveTemplate(tmplName), true
		}
		if !tmplOK || strings.Contains(tmplName, "{{") || tmplTotal[tmplName] != 1 || len(tmplDecls[tmplName]) != 1 || argsNode.Kind() != yamlview.Mapping {
			return nil, false
		}
		if offset < argsNode.Span().Start || offset > argsNode.Span().End {
			return nil, false
		}
		callee := tmplNodes[tmplName]
		for _, k := range argKinds {
			items, kst := cstMemberState(argsNode, k)
			if kst != cstUnique || items.Kind() != yamlview.Sequence {
				continue
			}
			for i := range items.ElementCount() {
				item := items.ElementAt(i)
				if n, st := cstMemberState(item, "name"); st == cstUnique {
					if argName, sp, ok := rec.exactScalar(n); ok && spanIn(sp, offset) {
						return resolveInputArg(callee, k, argName), true
					}
				}
			}
		}
		return nil, false
	}
	checkLocalHooks := func(holder yamlview.Node) ([]Location, bool) {
		hooks, hst := cstMemberState(holder, "hooks")
		if hst != cstUnique || hooks.Kind() != yamlview.Mapping {
			return nil, false
		}
		for i := range hooks.MemberCount() {
			h := hooks.MemberAt(i).Value
			if h.Kind() != yamlview.Mapping {
				continue
			}
			if _, refSt := cstMemberState(h, "templateRef"); refSt != cstAbsent {
				continue
			}
			if tNode, tst := cstMemberState(h, "template"); tst == cstUnique {
				aNode, _ := cstMemberState(h, "arguments")
				if locs, hit := checkLocalCall(tNode, aNode); hit {
					return locs, true
				}
			}
		}
		return nil, false
	}
	specArgs, _ := cstMemberState(res.spec, "arguments")
	var specLocs []Location
	specHit := false
	seen := map[Location]bool{}
	addSpec := func(locs []Location) {
		for _, loc := range locs {
			if !seen[loc] {
				seen[loc] = true
				specLocs = append(specLocs, loc)
			}
		}
	}
	if !res.inherited {
		if ep, st := cstMemberState(res.spec, "entrypoint"); st == cstUnique {
			if locs, hit := checkLocalCall(ep, specArgs); hit {
				specHit = true
				addSpec(locs)
			}
		}
	}
	if !res.inherited || !wfFeat(version, externalExit) {
		if ex, st := cstMemberState(res.spec, "onExit"); st == cstUnique {
			if locs, hit := checkLocalCall(ex, specArgs); hit {
				specHit = true
				addSpec(locs)
			}
		}
	}
	if specHit {
		if specLocs == nil {
			specLocs = []Location{}
		}
		slices.SortFunc(specLocs, func(a, b Location) int { return cmpPos(a.Range.Start, b.Range.Start) })
		return specLocs
	}
	if locs, hit := checkLocalHooks(res.spec); hit {
		return locs
	}
	if hasTemplates != cstUnique || tmpls.Kind() != yamlview.Sequence {
		return result
	}
	for i := range tmpls.ElementCount() {
		if ctx.Err() != nil {
			return result
		}
		t := tmpls.ElementAt(i)
		if t.Kind() != yamlview.Mapping || offset < t.Span().Start || offset > t.Span().End {
			continue
		}
		if ex, st := cstMemberState(t, "onExit"); st == cstUnique {
			if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
				return locs
			}
		}
		if locs, hit := checkLocalHooks(t); hit {
			return locs
		}
		if steps, sst := cstMemberState(t, "steps"); sst == cstUnique && steps.Kind() == yamlview.Sequence {
			for j := range steps.ElementCount() {
				group := steps.ElementAt(j)
				if group.Kind() != yamlview.Sequence {
					continue
				}
				for k := range group.ElementCount() {
					step := group.ElementAt(k)
					if step.Kind() != yamlview.Mapping {
						continue
					}
					if _, refSt := cstMemberState(step, "templateRef"); refSt == cstAbsent {
						if tNode, tst := cstMemberState(step, "template"); tst == cstUnique {
							aNode, _ := cstMemberState(step, "arguments")
							if locs, hit := checkLocalCall(tNode, aNode); hit {
								return locs
							}
						}
					}
					if ex, st := cstMemberState(step, "onExit"); st == cstUnique {
						if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
							return locs
						}
					}
					if locs, hit := checkLocalHooks(step); hit {
						return locs
					}
				}
			}
		}
		if dag, dst := cstMemberState(t, "dag"); dst == cstUnique && dag.Kind() == yamlview.Mapping {
			taskTotal := map[string]int{}
			taskDecls := map[string][]source.Span{}
			tasks, tkst := cstMemberState(dag, "tasks")
			if tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping {
						continue
					}
					if n, st := cstMemberState(task, "name"); st == cstUnique {
						if v := stringValue(n); v != "" {
							taskTotal[v]++
						}
						if name, sp, ok := rec.exactScalar(n); ok {
							taskDecls[name] = append(taskDecls[name], sp)
						}
					}
				}
			}
			resolveTask := func(name string) []Location {
				if name == "" || strings.Contains(name, "{{") || taskTotal[name] != 1 {
					return []Location{}
				}
				decls := taskDecls[name]
				if len(decls) != 1 {
					return []Location{}
				}
				return []Location{spanLocation(snapshot, decls[0])}
			}
			if target, st := cstMemberState(dag, "target"); st == cstUnique && !target.Damaged() {
				if text, base, ok := renameText(target); ok && !strings.Contains(text, "{{") {
					for idx := 0; idx < len(text); {
						if !idByte(text[idx]) {
							idx++
							continue
						}
						start := idx
						idx = scanWhile(text, idx, idByte)
						if start == 0 || text[start-1] != '.' {
							sp := source.Span{Start: base + start, End: base + idx}
							if rec.safeSpan(sp) && spanIn(sp, offset) {
								return resolveTask(text[start:idx])
							}
						}
					}
				}
			}
			if tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping {
						continue
					}
					if _, refSt := cstMemberState(task, "templateRef"); refSt == cstAbsent {
						if tNode, tst := cstMemberState(task, "template"); tst == cstUnique {
							aNode, _ := cstMemberState(task, "arguments")
							if locs, hit := checkLocalCall(tNode, aNode); hit {
								return locs
							}
						}
					}
					if ex, st := cstMemberState(task, "onExit"); st == cstUnique {
						if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
							return locs
						}
					}
					if locs, hit := checkLocalHooks(task); hit {
						return locs
					}
					if deps, depSt := cstMemberState(task, "dependencies"); depSt == cstUnique && deps.Kind() == yamlview.Sequence {
						for k := range deps.ElementCount() {
							dep := deps.ElementAt(k)
							if name, sp, ok := rec.exactScalar(dep); ok && spanIn(sp, offset) {
								return resolveTask(name)
							}
						}
					}
					if dep, depSt := cstMemberState(task, "depends"); depSt == cstUnique && !dep.Damaged() {
						if text, base, ok := renameText(dep); ok && !strings.Contains(text, "{{") {
							if occs, err := parseDepends(text); err == nil {
								for _, occ := range occs {
									sp := source.Span{Start: base + occ.span.Start, End: base + occ.span.End}
									if rec.safeSpan(sp) && spanIn(sp, offset) {
										return resolveTask(occ.name)
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return result
}

func cstExternalQuery(ctx context.Context, res cstResource, defaultNamespace, targetID, version string, offset int) *ExternalRecoveryQuery {
	rec := res.rec
	argAtCursor := func(callNode yamlview.Node) (string, string, bool) {
		args, ast := cstMemberState(callNode, "arguments")
		if ast != cstUnique || args.Kind() != yamlview.Mapping {
			return "", "", false
		}
		if offset < args.Span().Start || offset > args.Span().End {
			return "", "", false
		}
		for _, k := range argKinds {
			items, kst := cstMemberState(args, k)
			if kst != cstUnique || items.Kind() != yamlview.Sequence {
				continue
			}
			for i := range items.ElementCount() {
				item := items.ElementAt(i)
				if n, nst := cstMemberState(item, "name"); nst == cstUnique && rec.nodeHit(n, offset) {
					if name, _, ok := rec.exactScalar(n); ok && !strings.Contains(name, "{{") {
						return k, name, true
					}
				}
			}
		}
		return "", "", false
	}
	buildQuery := func(refNode, callNode yamlview.Node, whole bool) *ExternalRecoveryQuery {
		if refNode.Kind() != yamlview.Mapping || refNode.Damaged() {
			return nil
		}
		nameNode, nst := cstMemberState(refNode, "name")
		if nst != cstUnique {
			return nil
		}
		refName, _, nameOK := rec.exactScalar(nameNode)
		if !nameOK || strings.Contains(refName, "{{") {
			return nil
		}
		cluster := false
		if clNode, cst := cstMemberState(refNode, "clusterScope"); cst == cstDuplicate {
			return nil
		} else if cst == cstUnique {
			if clNode.Kind() != yamlview.Scalar || clNode.Damaged() || !rec.safeSpan(clNode.Span()) {
				return nil
			}
			v, err := decode(clNode.Raw())
			b, isBool := v.(bool)
			if err != nil || !isBool {
				return nil
			}
			cluster = b
		}
		targetKind, targetNS := "WorkflowTemplate", ""
		if cluster {
			targetKind = "ClusterWorkflowTemplate"
		} else {
			if !res.nsKnown {
				return nil
			}
			targetNS = cmp.Or(res.namespace, defaultNamespace)
			if targetNS == "" {
				return nil
			}
		}
		base := ExternalRecoveryQuery{
			Key:       resourceIndexKey(targetKind, targetNS, refName),
			TargetID:  targetID,
			Kind:      targetKind,
			Namespace: targetNS,
			Name:      refName,
			Whole:     whole,
		}
		if rec.nodeHit(nameNode, offset) {
			base.Select = "resource"
			return &base
		}
		if !whole {
			tmplNode, tst := cstMemberState(refNode, "template")
			if tst != cstUnique {
				return nil
			}
			tmplName, _, tmplOK := rec.exactScalar(tmplNode)
			if !tmplOK || strings.Contains(tmplName, "{{") {
				return nil
			}
			base.Template = tmplName
			if rec.nodeHit(tmplNode, offset) {
				base.Select = "template"
				return &base
			}
			if argKind, argName, hit := argAtCursor(callNode); hit {
				base.Select = "argument"
				base.ArgKind = argKind
				base.ArgName = argName
				return &base
			}
			return nil
		}
		extExit := wfFeat(version, externalExit)
		epName, exName := "", ""
		epNode, epSt := cstMemberState(callNode, "entrypoint")
		if epSt == cstUnique {
			if v, _, ok := rec.exactScalar(epNode); ok && !strings.Contains(v, "{{") {
				epName = v
				if rec.nodeHit(epNode, offset) {
					base.Select = "template"
					base.Template = epName
					return &base
				}
			}
		}
		exNode, exSt := cstMemberState(callNode, "onExit")
		if extExit && exSt == cstUnique {
			if v, _, ok := rec.exactScalar(exNode); ok && !strings.Contains(v, "{{") {
				exName = v
				if rec.nodeHit(exNode, offset) {
					base.Select = "template"
					base.Template = exName
					return &base
				}
			}
		}
		if argKind, argName, hit := argAtCursor(callNode); hit {
			base.Select = "argument"
			base.Template = epName
			base.HasCallerEntrypoint = epSt != cstAbsent || callNode.Damaged()
			base.ExitTemplate = exName
			base.HasCallerExit = exSt != cstAbsent || callNode.Damaged()
			base.ExternalExit = extExit
			base.ArgKind = argKind
			base.ArgName = argName
			return &base
		}
		return nil
	}
	checkHooks := func(holder yamlview.Node) *ExternalRecoveryQuery {
		hooks, hst := cstMemberState(holder, "hooks")
		if hst != cstUnique || hooks.Kind() != yamlview.Mapping {
			return nil
		}
		for i := range hooks.MemberCount() {
			h := hooks.MemberAt(i).Value
			if h.Kind() != yamlview.Mapping || offset < h.Span().Start || offset > h.Span().End {
				continue
			}
			if ref, rst := cstMemberState(h, "templateRef"); rst == cstUnique {
				if q := buildQuery(ref, h, false); q != nil {
					return q
				}
			}
		}
		return nil
	}
	if wfRef, st := cstMemberState(res.spec, "workflowTemplateRef"); st == cstUnique {
		if q := buildQuery(wfRef, res.spec, true); q != nil {
			return q
		}
	}
	if q := checkHooks(res.spec); q != nil {
		return q
	}
	tmpls, tst := cstMemberState(res.spec, "templates")
	if tst != cstUnique || tmpls.Kind() != yamlview.Sequence {
		return nil
	}
	for i := range tmpls.ElementCount() {
		if ctx.Err() != nil {
			return nil
		}
		t := tmpls.ElementAt(i)
		if t.Kind() != yamlview.Mapping || offset < t.Span().Start || offset > t.Span().End {
			continue
		}
		if q := checkHooks(t); q != nil {
			return q
		}
		if steps, sst := cstMemberState(t, "steps"); sst == cstUnique && steps.Kind() == yamlview.Sequence {
			for j := range steps.ElementCount() {
				group := steps.ElementAt(j)
				if group.Kind() != yamlview.Sequence {
					continue
				}
				for k := range group.ElementCount() {
					step := group.ElementAt(k)
					if step.Kind() != yamlview.Mapping || offset < step.Span().Start || offset > step.Span().End {
						continue
					}
					if ref, rst := cstMemberState(step, "templateRef"); rst == cstUnique {
						if q := buildQuery(ref, step, false); q != nil {
							return q
						}
					}
					if q := checkHooks(step); q != nil {
						return q
					}
				}
			}
		}
		if dag, dst := cstMemberState(t, "dag"); dst == cstUnique && dag.Kind() == yamlview.Mapping {
			if tasks, tkst := cstMemberState(dag, "tasks"); tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping || offset < task.Span().Start || offset > task.Span().End {
						continue
					}
					if ref, rst := cstMemberState(task, "templateRef"); rst == cstUnique {
						if q := buildQuery(ref, task, false); q != nil {
							return q
						}
					}
					if q := checkHooks(task); q != nil {
						return q
					}
				}
			}
		}
	}
	return nil
}

// ResolveRecoveredExternalDefinitions resolves an ExternalRecoveryQuery against
// complete target resources in the caller's workspace scope.
func ResolveRecoveredExternalDefinitions(ctx context.Context, query *ExternalRecoveryQuery, w workspace.Workspace) []Location {
	result := []Location{}
	if query == nil {
		return result
	}
	ctx = WithInvocation(ctx)
	resources, _, _, _ := externalResources(ctx, w, true)
	seen := map[Location]bool{}
	addTarget := func(callee resource, node yamlview.Node) {
		_, sp, ok := exactName(node)
		if !ok || sharedAt(callee.shared, sp) {
			return
		}
		loc := spanLocation(callee.document.Snapshot, sp)
		if !seen[loc] {
			seen[loc] = true
			result = append(result, loc)
		}
	}
	addArgs := func(callee resource, tmplName string) {
		if tmplName == "" || strings.Contains(tmplName, "{{") {
			return
		}
		for _, ct := range matchingTemplates(callee, tmplName) {
			for _, in := range mn(ct.node, "inputs", query.ArgKind).Elements() {
				if mstr(in, "name") == query.ArgName {
					addTarget(callee, member(in, "name"))
				}
			}
		}
	}
	for _, callee := range resources {
		if ctx.Err() != nil {
			break
		}
		if query.TargetID != "" && callee.document.Target.ID != query.TargetID {
			continue
		}
		if callee.kind != query.Kind || callee.name != query.Name {
			continue
		}
		if query.Kind != "ClusterWorkflowTemplate" && callee.namespace != query.Namespace {
			continue
		}
		switch query.Select {
		case "resource":
			addTarget(callee, mn(callee.root, "metadata", "name"))
		case "template":
			for _, ct := range matchingTemplates(callee, query.Template) {
				addTarget(callee, member(ct.node, "name"))
			}
		case "argument":
			tmpl := query.Template
			if query.Whole && !query.HasCallerEntrypoint {
				tmpl = wstr(callee.semanticSpec, "entrypoint")
			}
			addArgs(callee, tmpl)
			if query.Whole && query.ExternalExit {
				exTmpl := query.ExitTemplate
				if !query.HasCallerExit {
					exTmpl = wstr(callee.semanticSpec, "onExit")
				}
				addArgs(callee, exTmpl)
			}
		}
	}
	slices.SortFunc(result, func(a, b Location) int {
		return cmp.Or(cmp.Compare(a.URI, b.URI), cmpPos(a.Range.Start, b.Range.Start), cmpPos(a.Range.End, b.Range.End))
	})
	return result
}
