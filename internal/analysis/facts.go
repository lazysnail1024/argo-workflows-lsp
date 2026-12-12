package analysis

import (
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

func ExpansionError(ctx context.Context) error {
	if b, _ := ctx.Value(expansionKey{}).(*expansionBudget); b != nil {
		return b.err
	}
	return nil
}
func WithInvocation(ctx context.Context) context.Context {
	setIf(&ctx, ctx.Value(symbolQueryKey{}) == nil, context.WithValue(ctx, symbolQueryKey{}, &symbolQueryBudget{symbolQueryWorkLimit}))
	setIf(&ctx, ctx.Value(expansionKey{}) == nil, WithLogicalResult(ctx))
	if st, ok := ctx.Value(invocationKey{}).(*invocation); ok && st != nil {
		return ctx
	}
	return context.WithValue(ctx, invocationKey{}, &invocation{views: map[snapshotIdentity]yamlview.View{}, projections: map[projectionIdentity]projectedDocument{}})
}
func NewWorkerInvocation(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, symbolQueryKey{}, &symbolQueryBudget{symbolQueryWorkLimit})
	ctx = WithLogicalResult(ctx)
	return context.WithValue(ctx, invocationKey{}, &invocation{views: map[snapshotIdentity]yamlview.View{}, projections: map[projectionIdentity]projectedDocument{}})
}
func MergeInvocation(dst, src context.Context) {
	d, _ := dst.Value(invocationKey{}).(*invocation)
	s, _ := src.Value(invocationKey{}).(*invocation)
	if d == nil || s == nil || d == s {
		return
	}
	for k, v := range s.views {
		if _, ok := d.views[k]; !ok && d.bytes+len(k.text) <= 50*1024*1024 {
			d.views[k] = v
			d.bytes += len(k.text)
		}
	}
	for k, v := range s.projections {
		if _, hasView := d.views[k.snapshotIdentity]; hasView {
			if _, ok := d.projections[k]; !ok {
				d.projections[k] = v
			}
		}
	}
}
func queryIndexedSymbols(ctx context.Context, known *index.Index, scope index.Scope, prefix index.Key, query string, limit int) (index.SymbolQueryResult, error) {
	ctx = WithInvocation(ctx)
	if err := ctx.Err(); err != nil {
		return index.SymbolQueryResult{}, err
	}
	b := ctx.Value(symbolQueryKey{}).(*symbolQueryBudget)
	if b.remaining <= 0 {
		return index.SymbolQueryResult{}, index.ErrQueryBudget
	}
	rows, err := known.SymbolsWithPrefixContext(ctx, scope, prefix, query, limit, b.remaining)
	b.remaining -= rows.Work
	return rows, err
}
func admitProjection(ctx context.Context, key projectionIdentity, cost int) error {
	b, _ := ctx.Value(expansionKey{}).(*expansionBudget)
	if b == nil || cost == 0 || b.admitted[key] {
		return nil
	}
	if cost > 100000-b.nodes {
		b.err = fmt.Errorf("aggregate alias/merge expansion exceeds 100000 logical nodes")
		return b.err
	}
	b.nodes, b.admitted[key] = b.nodes+cost, true
	return nil
}
func parseView(ctx context.Context, s source.Snapshot) (yamlview.View, error) {
	if err := ctx.Err(); err != nil {
		return yamlview.View{}, err
	}
	worktrace.Inc(ctx, worktrace.ViewLookups)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	key := snapshotKey(s)
	if st != nil {
		if v, ok := st.views[key]; ok {
			worktrace.Inc(ctx, worktrace.ViewHits)
			return v, nil
		}
	}
	worktrace.Parse(ctx, worktrace.ParseSourceCalls, len(s.Text()))
	v, err := yamlview.Parse(ctx, s)
	if err != nil {
		return yamlview.View{}, err
	}
	if ctx.Err() == nil && st != nil && st.bytes+len(s.Text()) <= 50*1024*1024 {
		st.views[key], st.bytes = v, st.bytes+len(s.Text())
	}
	return v, nil
}
func projectRaw(ctx context.Context, s source.Snapshot, doc yamlview.Document) (yamlvalue.Result, error) {
	worktrace.Inc(ctx, worktrace.ProjectionCalls)
	return yamlvalue.Project(ctx, s, doc, yamlvalue.Options{MaxNodes: 100000, MaxVisits: 100000, RejectExplicitTags: true})
}
func sharedOrigins(ctx context.Context, s source.Snapshot, doc yamlview.Document, ver string) map[source.Span]bool {
	if st, _ := ctx.Value(invocationKey{}).(*invocation); st != nil {
		if v, ok := st.projections[projectionIdentity{snapshotKey(s), ver, doc.Span()}]; ok {
			return v.shared
		}
	}
	p, _ := projectRaw(ctx, s, doc)
	return p.Shared
}
func locationKey(node yamlview.Node, part string) (yamlview.Node, string) {
	switch node.Kind() {
	case yamlview.Alias:
		return node, "derived"
	case yamlview.Mapping:
		if next := member(node, part); next.Kind() != yamlview.Empty {
			if next.Kind() == yamlview.Alias {
				return next, "derived"
			}
			return next, "exact"
		}
		return node, "derived"
	case yamlview.Sequence:
		cnt := node.ElementCount()
		if idx, err := strconv.Atoi(part); err != nil || idx < 0 || idx >= cnt {
			return node, "ambiguous"
		} else {
			elem := node.ElementAt(idx)
			if elem.Span() == node.Span() {
				return node, "ambiguous"
			}
			if elem.Kind() == yamlview.Alias {
				return elem, "derived"
			}
			return elem, "exact"
		}
	default:
		return node, "ambiguous"
	}
}
func location(node yamlview.Node, path []string) (yamlview.Node, string) {
	for _, part := range path {
		switch node.Kind() {
		case yamlview.Alias:
			return node, "derived"
		case yamlview.Mapping:
			if next := member(node, part); next.Kind() != yamlview.Empty {
				node = next
			} else {
				return node, "derived"
			}
		case yamlview.Sequence:
			cnt := node.ElementCount()
			if idx, err := strconv.Atoi(part); err != nil || idx < 0 || idx >= cnt {
				return node, "ambiguous"
			} else {
				elem := node.ElementAt(idx)
				if elem.Span() == node.Span() {
					return node, "ambiguous"
				}
				node = elem
			}
		default:
			return node, "ambiguous"
		}
	}
	return node, pick(node.Kind() == yamlview.Alias, "derived", "exact")
}
func project(ctx context.Context, snapshot source.Snapshot, doc yamlview.Document, version string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	worktrace.Inc(ctx, worktrace.ProjectionLookups)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	key := projectionIdentity{snapshotKey(snapshot), version, doc.Span()}
	if st != nil {
		if v, ok := st.projections[key]; ok {
			worktrace.Inc(ctx, worktrace.ProjectionHits)
			return v.value, admitProjection(ctx, key, v.graphNodes)
		}
	}
	projected, pErr := projectRaw(ctx, snapshot, doc)
	if pErr != nil {
		var failure *yamlvalue.Error
		if b, ok := ctx.Value(expansionKey{}).(*expansionBudget); ok && errors.As(pErr, &failure) && failure.Code == "INPUT_BUDGET_EXCEEDED" {
			b.err = pErr
		}
		return nil, pErr
	}
	if api, k, ok := ownedMeta(projected.Value); ok {
		if _, sErr := compat.SchemaFile(version, api, k); sErr != nil && !(schemaOnly(k) && errors.Is(sErr, compat.ErrSchemaUnavailable)) {
			return nil, sErr
		}
	}
	if err := admitProjection(ctx, key, projected.LogicalNodes); err != nil {
		return nil, err
	}
	if st != nil && ctx.Err() == nil {
		if _, ok := st.views[key.snapshotIdentity]; ok {
			st.projections[key] = projectedDocument{projected.Value, projected.LogicalNodes, projected.Shared}
		}
	}
	return projected.Value, nil
}
func OwnsSnapshot(ctx context.Context, snapshot source.Snapshot) (bool, error) {
	view, err := parseView(ctx, snapshot)
	if err != nil {
		return false, err
	}
	var unresolved error
	for _, doc := range view.Documents() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		root := doc.Root()
		if owned(mstr(root, "apiVersion"), mstr(root, "kind")) {
			return true, nil
		}
		if !doc.Complete() {
			unresolved = fmt.Errorf("incomplete YAML resource identity")
		} else if !walkNode(root, func(n yamlview.Node) bool {
			if n.Kind() == yamlview.Alias {
				return false
			}
			for i := range n.MemberCount() {
				if n.MemberAt(i).Key.Raw() == "<<" {
					return false
				}
			}
			return true
		}) {
			value, pErr := project(ctx, snapshot, doc, compat.DefaultVersion)
			if pErr != nil {
				unresolved = pErr
			} else if _, _, yes := ownedMeta(value); yes {
				return true, nil
			}
		}
	}
	return false, unresolved
}
func (n workflowValue) Kind() yamlview.NodeKind {
	switch n.value.(type) {
	case M:
		return pick(n.present, yamlview.Mapping, yamlview.Empty)
	case []any:
		return pick(n.present, yamlview.Sequence, yamlview.Empty)
	}
	return pick(n.present, yamlview.Scalar, yamlview.Empty)
}
func workflowMember(n workflowValue, key string) workflowValue {
	values, _ := n.value.(M)
	value, exists := values[key]
	node, origin := locationKey(n.node, key)
	if n.origin != "exact" {
		origin = n.origin
	}
	return workflowValue{value, node, exOrDer(n.shared, node.Span(), origin), exists, n.shared}
}
func (n workflowValue) Elements() []workflowValue {
	values, _ := n.value.([]any)
	if len(values) == 0 {
		return nil
	}
	result := make([]workflowValue, len(values))
	seq := n.node.Kind() == yamlview.Sequence
	elemCnt := 0
	if seq {
		elemCnt = n.node.ElementCount()
	}
	parentSpan := n.node.Span()
	for i, value := range values {
		node, origin := n.node, "ambiguous"
		if seq && i < elemCnt {
			elem := n.node.ElementAt(i)
			if elem.Span() != parentSpan {
				node = elem
				if node.Kind() == yamlview.Alias {
					origin = "derived"
				} else {
					origin = "exact"
				}
			}
		} else if !seq {
			node, origin = locationKey(n.node, strconv.Itoa(i))
		}
		if n.origin != "exact" {
			origin = n.origin
		}
		result[i] = workflowValue{value, node, exOrDer(n.shared, node.Span(), origin), true, n.shared}
	}
	return result
}
func (n workflowValue) Members() []workflowMemberValue {
	values, _ := n.value.(M)
	if len(values) == 0 {
		return nil
	}
	out := make([]workflowMemberValue, 0, len(values))
	if n.origin == "exact" && n.node.Kind() == yamlview.Mapping && len(n.shared) == 0 {
		mc := n.node.MemberCount()
		if mc == len(values) {
			okFast := true
			for i := range mc {
				m := n.node.MemberAt(i)
				k := stringValue(m.Key)
				v, exists := values[k]
				if !exists {
					okFast = false
					break
				}
				valNode, origin := m.Value, "exact"
				if valNode.Kind() == yamlview.Empty {
					valNode, origin = n.node, "derived"
				} else if valNode.Kind() == yamlview.Alias {
					origin = "derived"
				}
				out = append(out, workflowMemberValue{k, workflowValue{v, valNode, origin, true, nil}})
			}
			if okFast {
				slices.SortFunc(out, func(a, b workflowMemberValue) int { return cmp.Compare(a.Name, b.Name) })
				return out
			}
			out = out[:0]
		}
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		out = append(out, workflowMemberValue{k, workflowMember(n, k)})
	}
	return out
}
func (v visSet) has(k renameKey) bool {
	if v.extra.kind != "" && k == v.extra {
		return true
	}
	if v.dag != nil {
		if k.owner != v.dag.owner || k.kind != v.dag.kind {
			return false
		}
		if id, ok := v.dag.nameID[k.name]; ok {
			return v.bits[id/64]&(uint64(1)<<uint(id%64)) != 0
		}
		return false
	}
	return v.m[k]
}
func (v visSet) withExtra(k renameKey) visSet {
	v.extra = k
	return v
}
func (n workflowValue) forEachElement(fn func(workflowValue)) {
	values, ok := n.value.([]any)
	if !ok || len(values) == 0 {
		return
	}
	seq := n.node.Kind() == yamlview.Sequence
	elemCnt := 0
	if seq {
		elemCnt = n.node.ElementCount()
	}
	parentSpan := n.node.Span()
	for i, value := range values {
		node, origin := n.node, "ambiguous"
		if seq && i < elemCnt {
			elem := n.node.ElementAt(i)
			if elem.Span() != parentSpan {
				node = elem
				if node.Kind() == yamlview.Alias {
					origin = "derived"
				} else {
					origin = "exact"
				}
			}
		} else if !seq {
			node, origin = locationKey(n.node, strconv.Itoa(i))
		}
		if n.origin != "exact" {
			origin = n.origin
		}
		fn(workflowValue{value, node, exOrDer(n.shared, node.Span(), origin), true, n.shared})
	}
}
func (n workflowValue) forEachMember(fn func(name string, keyNode yamlview.Node, hasKey bool, val workflowValue)) {
	values, ok := n.value.(M)
	if !ok || len(values) == 0 {
		return
	}
	if n.origin == "exact" && n.node.Kind() == yamlview.Mapping && len(n.shared) == 0 {
		mc := n.node.MemberCount()
		if mc == len(values) {
			var kbuf [16]string
			ks := kbuf[:0]
			if mc > len(kbuf) {
				ks = make([]string, 0, mc)
			}
			allFast := true
			for i := range mc {
				k := stringValue(n.node.MemberAt(i).Key)
				if _, exists := values[k]; !exists {
					allFast = false
					break
				}
				ks = append(ks, k)
			}
			if allFast {
				for i := range mc {
					m := n.node.MemberAt(i)
					k := ks[i]
					valNode, origin := m.Value, "exact"
					if valNode.Kind() == yamlview.Empty {
						valNode, origin = n.node, "derived"
					} else if valNode.Kind() == yamlview.Alias {
						origin = "derived"
					}
					fn(k, m.Key, true, workflowValue{values[k], valNode, origin, true, nil})
				}
				return
			}
		}
	}
	var keyNodes map[string]yamlview.Node
	if n.origin == "exact" {
		mc := n.node.MemberCount()
		keyNodes = make(map[string]yamlview.Node, mc)
		for i := range mc {
			m := n.node.MemberAt(i)
			keyNodes[stringValue(m.Key)] = m.Key
		}
	}
	for _, m := range n.Members() {
		kn, has := keyNodes[m.Name]
		fn(m.Name, kn, has, m.Value)
	}
}
func FactBoundary(w workspace.Workspace) string {
	if len(w.Documents) == 0 || len(w.NotEvaluated) != 0 || slices.Contains(slices.Collect(maps.Values(w.IncompleteScopes)), true) || slices.ContainsFunc(w.Documents, func(d workspace.Document) bool { return d.Target.ID != w.Documents[0].Target.ID }) {
		return ""
	}
	data, _ := json.Marshal([]any{w.Root, w.Config, w.Targets, w.Documents[0].Target.ID, w.IncompleteScopes})
	return string(data)
}
func (b *factBudget) add(text, nodes int) bool {
	ok := text <= maxFactText-b.text && nodes <= maxFactNodes-b.nodes
	doIf(ok, func() { b.text, b.nodes = b.text+text, b.nodes+nodes })
	return ok
}
func (b *factBudget) node(ctx context.Context, n yamlview.Node, depth int) bool {
	if depth > 256 || ctx.Err() != nil || !b.add(0, 1) {
		return false
	}
	for i := range n.MemberCount() {
		m := n.MemberAt(i)
		if !b.node(ctx, m.Key, depth+1) || !b.node(ctx, m.Value, depth+1) {
			return false
		}
	}
	for i := range n.ElementCount() {
		if !b.node(ctx, n.ElementAt(i), depth+1) {
			return false
		}
	}
	return true
}
func (b *factBudget) value(ctx context.Context, value any, depth int) bool {
	if depth > 256 || ctx.Err() != nil || !b.add(0, 1) {
		return false
	}
	switch v := value.(type) {
	case M:
		for k, val := range v {
			if !b.add(len(k), 1) || !b.value(ctx, val, depth+1) {
				return false
			}
		}
		return true
	case []any:
		for _, item := range v {
			if !b.value(ctx, item, depth+1) {
				return false
			}
		}
		return true
	case string:
		return b.add(len(v), 0)
	case json.Number:
		return b.add(len(v), 0)
	case nil, bool, float64:
		return true
	}
	return false
}
func CaptureFacts(ctx context.Context, w workspace.Workspace) *Facts {
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	boundary, budget := FactBoundary(w), factBudget{}
	if st == nil || boundary == "" || ctx.Err() != nil || !budget.add(len(boundary), 1) {
		return nil
	}
	inputs := make(map[snapshotIdentity]string, len(w.Documents))
	facts := &Facts{boundary, map[snapshotIdentity]yamlview.View{}, map[projectionIdentity]projectedDocument{}, map[snapshotIdentity]factBudget{}}
	for _, d := range w.Documents {
		inputs[snapshotKey(d.Snapshot)] = d.Target.Version
	}
	for key, view := range st.views {
		if _, ok := inputs[key]; ok {
			before := budget
			if !budget.add(len(key.text)+len(key.uri), 1) || slices.ContainsFunc(view.Documents(), func(doc yamlview.Document) bool {
				return !doc.Complete() || !budget.add(0, 1) || !budget.node(ctx, doc.Root(), 0)
			}) {
				return nil
			}
			facts.views[key], facts.costs[key] = view, factBudget{budget.text - before.text, budget.nodes - before.nodes}
		}
	}
	if len(facts.views) == 0 {
		return nil
	}
	for key, value := range st.projections {
		if inputs[key.snapshotIdentity] == key.version {
			before := budget
			if !budget.add(len(key.version), len(value.shared)+1) || !budget.value(ctx, value.value, 0) {
				return nil
			}
			c := facts.costs[key.snapshotIdentity]
			facts.projections[key], facts.costs[key.snapshotIdentity] = value, factBudget{c.text + budget.text - before.text, c.nodes + budget.nodes - before.nodes}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return facts
}
func (s *FactStore) Store(facts *Facts) {
	if facts == nil {
		return
	}
	docs := make(map[snapshotIdentity]*storedDocumentFacts, len(facts.views))
	for k, v := range facts.views {
		c := facts.costs[k]
		if c.nodes > 0 && c.text <= maxFactText && c.nodes <= maxFactNodes {
			docs[k] = &storedDocumentFacts{k, v, map[projectionIdentity]projectedDocument{}, c}
		}
	}
	for k, v := range facts.projections {
		if d := docs[k.snapshotIdentity]; d != nil {
			k.snapshotIdentity = d.identity
			d.projections[k] = v
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = map[source.URI]*list.Element{}
	}
	for key, doc := range docs {
		s.remove(key.uri)
		for o := s.order.Front(); o != nil && (doc.cost.text > maxFactText-s.cost.text || doc.cost.nodes > maxFactNodes-s.cost.nodes); o = s.order.Front() {
			s.remove(o.Value.(*storedDocumentFacts).identity.uri)
		}
		s.entries[key.uri], s.cost = s.order.PushBack(doc), factBudget{s.cost.text + doc.cost.text, s.cost.nodes + doc.cost.nodes}
	}
}
func (s *FactStore) Restore(ctx context.Context, w workspace.Workspace) {
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	if st == nil || ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range w.Documents {
		if ctx.Err() != nil {
			return
		}
		worktrace.Inc(ctx, worktrace.FactLookups)
		if entry := s.entries[doc.Snapshot.URI()]; entry != nil && entry.Value.(*storedDocumentFacts).identity == snapshotKey(doc.Snapshot) {
			stored := entry.Value.(*storedDocumentFacts)
			s.order.MoveToBack(entry)
			key := stored.identity
			if _, exists := st.views[key]; !exists {
				if st.bytes+len(key.text) > 50*1024*1024 {
					continue
				}
				worktrace.Inc(ctx, worktrace.FactsRestored)
				st.views[key], st.bytes = stored.view, st.bytes+len(key.text)
			}
			for p, v := range stored.projections {
				if p.version == doc.Target.Version {
					if _, ex := st.projections[p]; !ex {
						worktrace.Inc(ctx, worktrace.ProjectionsRestored)
					}
					st.projections[p] = v
				}
			}
		}
	}
}
func (s *FactStore) remove(uri source.URI) {
	if e := s.entries[uri]; e != nil {
		st := e.Value.(*storedDocumentFacts)
		s.cost = factBudget{s.cost.text - st.cost.text, s.cost.nodes - st.cost.nodes}
		delete(s.entries, uri)
		s.order.Remove(e)
	}
}
func (s *FactStore) Delete(u source.URI) { s.mu.Lock(); defer s.mu.Unlock(); s.remove(u) }
func (s *FactStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries, s.cost = nil, factBudget{}
	s.order.Init()
}
func ResourceAlternatives(ctx context.Context, known *index.Index, scope index.Scope, missing index.Key) ([]index.Definition, error) {
	var wanted [3]string
	if json.Unmarshal([]byte(missing), &wanted) != nil {
		return nil, nil
	}
	prefix, _ := json.Marshal(wanted[:2])
	prefix[len(prefix)-1] = ','
	cands, err := queryIndexedSymbols(ctx, known, scope, index.Key(prefix), "", 1000)
	if err != nil {
		return nil, err
	}
	if cands.Truncated {
		return nil, fmt.Errorf("resource repair candidates exceed 1000 matching entries")
	}
	return cands.Items, nil
}
func Summarize(ctx context.Context, header workspace.Workspace, document workspace.Document) (FileSummary, error) {
	var result FileSummary
	header.Documents, header.IncompleteScopes = []workspace.Document{document}, map[string]bool{}
	resources, complete, progress, _ := externalResources(ctx, header, false)
	if err := ctx.Err(); err != nil {
		return FileSummary{}, err
	}
	if !complete[document.Target.ID] {
		return FileSummary{}, fmt.Errorf("resource recognition or projection is incomplete")
	}
	result.Owned = len(resources) != 0 || len(progress[document.Snapshot.URI()].Resources) != 0
	meaning := []any{document.Target.Version, header.Config.DefaultNamespace, header.Config.ReferencePolicy}
	for n, r := range resources {
		ns := pick(r.kind == "ClusterWorkflowTemplate", "", r.namespace)
		meaning = append(meaning, []any{r.kind, ns, r.name, r.semanticSpec.value})
		if r.name != "" {
			sel := mn(r.root, "metadata", "name").Span()
			if sel.Start < r.root.Span().Start || sel.End > r.root.Span().End || sel.Start == sel.End {
				sel = r.root.Span()
			}
			result.Facts.Symbols = append(result.Facts.Symbols, index.Symbol{ID: index.SymbolID("resource:" + strconv.Itoa(n)), Key: resourceIndexKey(r.kind, ns, r.name), Name: strings.Clone(r.name), Kind: strings.Clone(r.kind), Span: r.root.Span(), Selection: sel})
		}
		externalCalls(r, func(ref, _ workflowValue, _ bool) {
			if id, ok := candidateIdentity(r, ref); ok && id.name != "" && !strings.Contains(id.name, "{{") {
				key, name := resourceIndexKey(id.kind, id.namespace, id.name), wm(ref, "name")
				if _, span, exact := exactName(name.node); name.origin == "exact" && exact && !sharedAt(r.shared, span) {
					result.Facts.References = append(result.Facts.References, index.Reference{Target: key, Span: span})
				} else {
					result.Facts.Dependencies = append(result.Facts.Dependencies, key)
				}
			}
		})
	}
	encoded, err := json.Marshal(meaning)
	if err != nil {
		return FileSummary{}, err
	}
	result.Facts.SemanticDigest = sha256.Sum256(encoded)
	if len(resources) > 0 {
		syms, err := boundedDomainSymbols(ctx, document.Snapshot, document.Target.Version, 8*1024*1024)
		if err != nil {
			return FileSummary{}, err
		}
		result.Symbols = syms
		for n := range result.Symbols {
			s := &result.Symbols[n]
			s.Name, s.Container, s.Location.URI = strings.Clone(s.Name), strings.Clone(s.Container), strings.Clone(s.Location.URI)
		}
	}
	if err := cmp.Or(ctx.Err(), ExpansionError(ctx)); err != nil {
		return FileSummary{}, err
	}
	return result, nil
}
