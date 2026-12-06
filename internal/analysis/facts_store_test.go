package analysis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

const (
	storedWorkflow = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: sample, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
	summaryCaller  = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      steps:\n        - - name: call\n            templateRef: {name: library, template: run}\n"
	summaryLibrary = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: library, namespace: argo}\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
)

func amust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func assertT(tb testing.TB, ok bool, format string, args ...any) {
	tb.Helper()
	doIf(!ok, func() { tb.Fatalf(format, args...) })
}
func storedInput(tb testing.TB, uri, text, ver string, rev source.Revision) workspace.Document {
	tb.Helper()
	return workspace.Document{Snapshot: amust(source.New(source.URI(uri), rev, text)), Target: workspace.Target{ID: "scope", Scope: "root", Version: ver}}
}
func captureStoredInput(t *testing.T, doc workspace.Document) *Facts {
	t.Helper()
	ctx := WithInvocation(context.Background())
	for _, d := range amust(parseView(ctx, doc.Snapshot)).Documents() {
		amust(project(ctx, doc.Snapshot, d, doc.Target.Version))
	}
	facts := CaptureDocumentFacts(ctx, doc)
	assertT(t, facts != nil, "completed document did not produce bounded facts")
	return facts
}
func assertStoredDefinition(t *testing.T, ctx context.Context, doc workspace.Document) {
	t.Helper()
	text := doc.Snapshot.Text()
	use, decl := strings.Index(text, "entrypoint: main")+len("entrypoint: "), strings.Index(text, "name: main")+len("name: ")
	got := Definitions(ctx, doc.Snapshot, doc.Target.Version, amust(doc.Snapshot.Position(use)))
	assertT(t, len(got) == 1 && got[0] == spanLocation(doc.Snapshot, source.Span{Start: decl, End: decl + 4}), "definition mismatch: %+v", got)
}
func summaryInput(t *testing.T, uri, text string, rev source.Revision) (workspace.Workspace, workspace.Document, FileSummary) {
	t.Helper()
	doc := storedInput(t, uri, text, "3.6.0", rev)
	hdr := workspace.Workspace{Config: workspace.Config{ReferencePolicy: "closed"}, Targets: []workspace.Target{doc.Target}}
	return hdr, doc, amust(Summarize(WithInvocation(context.Background()), hdr, doc))
}
func TestFactStoreRestoresOnlyFreshIdentityAndRelease(t *testing.T) {
	doc, store := storedInput(t, "file:///stored.yaml", storedWorkflow, "3.6.0", 1), &FactStore{}
	store.Store(captureStoredInput(t, doc))
	for _, tc := range []struct {
		name               string
		doc                workspace.Document
		views, projections int
	}{{"same", doc, 1, 1}, {"uri", storedInput(t, "file:///other.yaml", storedWorkflow, "3.6.0", 1), 0, 0}, {"revision", storedInput(t, "file:///stored.yaml", storedWorkflow, "3.6.0", 2), 0, 0}, {"text", storedInput(t, "file:///stored.yaml", "# moved\n"+storedWorkflow, "3.6.0", 1), 0, 0}, {"release", storedInput(t, "file:///stored.yaml", storedWorkflow, "4.0.0", 1), 1, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithInvocation(context.Background())
			store.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{tc.doc}})
			st := ctx.Value(invocationKey{}).(*invocation)
			assertT(t, len(st.views) == tc.views && len(st.projections) == tc.projections, "views=%d projections=%d", len(st.views), len(st.projections))
			assertStoredDefinition(t, ctx, tc.doc)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	ctx = WithInvocation(ctx)
	cancel()
	store.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
	st := ctx.Value(invocationKey{}).(*invocation)
	assertT(t, len(st.views) == 0 && len(st.projections) == 0, "canceled request imported facts")
}
func TestFactStorePreservesCurrentConfiguration(t *testing.T) {
	doc, store := storedInput(t, "file:///policy.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  workflowTemplateRef: {name: missing}\n", "3.6.0", 1), &FactStore{}
	store.Store(captureStoredInput(t, doc))
	for _, p := range []struct{ name, sev string }{{"closed", "Error"}, {"open", "Information"}} {
		t.Run(p.name, func(t *testing.T) {
			ctx, w := WithInvocation(context.Background()), workspace.Workspace{Documents: []workspace.Document{doc}, Config: workspace.Config{ReferencePolicy: p.name}}
			store.Restore(ctx, w)
			ds, _ := ExternalDiagnostics(ctx, w)
			assertT(t, len(ds) == 1 && ds[0].Code == "WF_TEMPLATE_REF_UNRESOLVED" && ds[0].Severity == p.sev, "retained parse facts replaced policy: %+v", ds)
		})
	}
}
func TestFactStoreCanonicalizesRereadTextAfterReleaseChange(t *testing.T) {
	old, store, fresh, ctx := storedInput(t, "file:///release.yaml", storedWorkflow, "3.6.0", 1), &FactStore{}, storedInput(t, "file:///release.yaml", strings.Clone(storedWorkflow), "4.0.0", 1), WithInvocation(context.Background())
	store.Store(captureStoredInput(t, old))
	assertT(t, unsafe.StringData(old.Snapshot.Text()) != unsafe.StringData(fresh.Snapshot.Text()), "fixture did not allocate independent reread bytes")
	store.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{fresh}})
	assertStoredDefinition(t, ctx, fresh)
	store.Store(CaptureDocumentFacts(ctx, fresh))
	entry := store.entries[fresh.Snapshot.URI()].Value.(*storedDocumentFacts)
	assertT(t, len(entry.projections) == 1, "fresh release projection was not retained")
	for key := range entry.projections {
		assertT(t, key.version == fresh.Target.Version && unsafe.StringData(key.text) == unsafe.StringData(entry.identity.text), "projection retained second copy of reread bytes")
	}
}
func TestFactStoreAggregateRetentionAndEvictionFallback(t *testing.T) {
	for _, dim := range []string{"text", "nodes"} {
		t.Run(dim, func(t *testing.T) {
			store, text := &FactStore{}, pick(dim == "text", "# "+strings.Repeat("x", 2*1024*1024)+"\n"+storedWorkflow, storedWorkflow+"padding: ["+strings.Repeat("value,", 4000)+"value]\n")
			first := storedInput(t, "file:///cache-000.yaml", text, "3.6.0", 1)
			firstFacts := captureStoredInput(t, first)
			cost := firstFacts.costs[snapshotKey(first.Snapshot)]
			count := pick(dim == "text", maxFactText/cost.text+2, maxFactNodes/cost.nodes+2)
			for i := range count {
				store.Store(captureStoredInput(t, storedInput(t, fmt.Sprintf("file:///cache-%03d.yaml", i), text, "3.6.0", 1)))
				assertT(t, store.cost.text <= maxFactText && store.cost.nodes <= maxFactNodes, "aggregate %s budget exceeded: %+v", dim, store.cost)
			}
			assertT(t, store.entries[first.Snapshot.URI()] == nil && len(store.entries) < count, "oldest document was not evicted")
			ctx := WithInvocation(context.Background())
			store.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{first}})
			assertT(t, len(ctx.Value(invocationKey{}).(*invocation).views) == 0, "evicted document remained reachable")
			assertStoredDefinition(t, ctx, first)
			store.Store(firstFacts)
			before := store.cost
			store.Store(firstFacts)
			assertT(t, store.cost == before, "replacing same URI leaked retention")
			store.Delete(first.Snapshot.URI())
			assertT(t, store.cost.text == before.text-cost.text && store.cost.nodes == before.nodes-cost.nodes, "deleted document retention not released")
			store.Clear()
			assertT(t, len(store.entries) == 0 && store.order.Len() == 0 && store.cost == (factBudget{}), "clearing store retained entries")
		})
	}
}
func TestRepairCandidatesFilterBeforeTheirBudget(t *testing.T) {
	idx := amust(index.New(index.Limits{Files: 4, Symbols: 3000, References: 4, Bytes: 1024 * 1024}))
	add := func(uri source.URI, ns string, count int) {
		var facts index.Facts
		for n := range count {
			name := fmt.Sprintf("library-%04d", n)
			facts.Symbols = append(facts.Symbols, index.Symbol{ID: index.SymbolID(name), Key: resourceIndexKey("WorkflowTemplate", ns, name), Name: name, Span: source.Span{End: 1}, Selection: source.Span{End: 1}})
		}
		amust(idx.Commit(amust(idx.Begin(uri, "scope", 1)), facts))
	}
	add("file:///a-unrelated.yaml", "other", 1001)
	add("file:///z-selected.yaml", "argo", 1)
	got := amust(ResourceAlternatives(context.Background(), idx, "scope", resourceIndexKey("WorkflowTemplate", "argo", "typo")))
	assertT(t, len(got) == 1 && got[0].URI == "file:///z-selected.yaml", "unrelated namespaces consumed budget: %v", got)
	add("file:///z-selected.yaml", "argo", 1001)
	got, err := ResourceAlternatives(context.Background(), idx, "scope", resourceIndexKey("WorkflowTemplate", "argo", "typo"))
	assertT(t, err != nil && len(got) == 0, "truncated matching set accepted")
}
func TestSummaryTracksMissingSignatureAndRealLocations(t *testing.T) {
	_, caller, use := summaryInput(t, "file:///caller.yaml", summaryCaller, 1)
	_, library, def := summaryInput(t, "file:///library.yaml", summaryLibrary, 1)
	idx := amust(index.New(index.Limits{Files: 8, Symbols: 16, References: 16, Bytes: 8192}))
	commit := func(d workspace.Document, f index.Facts) index.Change {
		return amust(idx.Commit(amust(idx.Begin(d.Snapshot.URI(), "scope", d.Snapshot.Revision())), f))
	}
	commit(caller, use.Facts)
	added, sp := commit(library, def.Facts), use.Facts.References[0].Span
	assertT(t, len(added.Affected) == 2 && added.Affected[0] == caller.Snapshot.URI() && summaryCaller[sp.Start:sp.End] == "library", "missing/span mismatch: %+v %+v", added, sp)
	_, moved, movedSum := summaryInput(t, "file:///library.yaml", "# moved\n\n"+summaryLibrary, 2)
	ch := commit(moved, movedSum.Facts)
	locs, _ := idx.Definitions("scope", use.Facts.References[0].Target)
	assertT(t, movedSum.Facts.SemanticDigest == def.Facts.SemanticDigest && !ch.SemanticChanged && len(ch.Affected) == 1 && len(locs) == 1 && moved.Snapshot.Text()[locs[0].Symbol.Selection.Start:locs[0].Symbol.Selection.End] == "library", "moved mismatch")
	_, req, sig := summaryInput(t, "file:///library.yaml", strings.Replace(summaryLibrary, "      container:", "      inputs: {parameters: [{name: required}]}\n      container:", 1), 3)
	ch = commit(req, sig.Facts)
	assertT(t, ch.SemanticChanged && len(ch.Affected) == 2, "input signature did not invalidate caller: %+v", ch)
}
func TestSummaryKeepsInexactDependencyWithoutInventingSpan(t *testing.T) {
	_, _, sum := summaryInput(t, "file:///alias.yaml", strings.Replace(strings.Replace(summaryCaller, "namespace: argo}", "namespace: argo, annotations: {identity: &identity library}}", 1), "name: library, template:", "name: *identity, template:", 1), 1)
	assertT(t, len(sum.Facts.References) == 0 && len(sum.Facts.Dependencies) == 1 && sum.Facts.Dependencies[0] == resourceIndexKey("WorkflowTemplate", "argo", "library"), "alias dependency mismatch: %+v", sum.Facts)
	_, _, sum = summaryInput(t, "file:///cluster.yaml", strings.Replace(summaryCaller, "name: library,", "clusterScope: true, name: library,", 1), 1)
	assertT(t, sum.Facts.References[0].Target == resourceIndexKey("ClusterWorkflowTemplate", "", "library"), "cluster identity collided")
}
func TestDomainSummaryAdmissionAndCancellation(t *testing.T) {
	text := strings.Replace(strings.Replace(summaryLibrary, "name: run", "name: "+strings.Repeat("x", 2048), 1), "      container:", "      inputs: {parameters: [{name: one}, {name: two}, {name: three}]}\n      container:", 1)
	_, err := boundedDomainSymbols(WithInvocation(context.Background()), amust(source.New("file:///bounded.yaml", 1, text)), "3.6.0", 4096)
	assertT(t, err != nil, "long repeated owner names exceeded summary budget")
	hdr, doc, _ := summaryInput(t, "file:///cancel.yaml", summaryLibrary, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = Summarize(WithInvocation(ctx), hdr, doc)
	assertT(t, errors.Is(err, context.Canceled), "cancelled summary committed partial facts: %v", err)
}
func TestSharedProjectionAdmitsEverySnapshotIndependently(t *testing.T) {
	text := strings.Replace(strings.Replace(storedWorkflow, "spec:\n", "defaults: &container {image: alpine}\nspec:\n", 1), "container: {image: alpine}", "container: *container", 1)
	first, second, ctx := storedInput(t, "file:///first.yaml", text, "3.6.0", 1), storedInput(t, "file:///second.yaml", text, "3.6.0", 1), WithInvocation(context.Background())
	doc := amust(parseView(ctx, first.Snapshot)).Documents()[0]
	amust(project(ctx, first.Snapshot, doc, first.Target.Version))
	budget := ctx.Value(expansionKey{}).(*expansionBudget)
	cost := budget.nodes
	assertT(t, cost != 0, "fixture did not exercise alias expansion")
	budget.nodes = 100000 - cost + 1
	amust(project(ctx, first.Snapshot, doc, first.Target.Version))
	_, err := project(ctx, second.Snapshot, amust(parseView(ctx, second.Snapshot)).Documents()[0], second.Target.Version)
	assertT(t, err != nil && ExpansionError(ctx) != nil, "shared content bypassed second URI admission")
	fresh := WithLogicalResult(ctx)
	assertStoredDefinition(t, fresh, second)
	assertT(t, fresh.Value(expansionKey{}).(*expansionBudget).nodes == cost, "fresh result inherited prior admission")
}
func BenchmarkWorkflowElements(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			snap, ctx := amust(source.New("file:///sequence.yaml", 1, "items: ["+strings.Repeat("item,", count-1)+"item]\n")), WithInvocation(context.Background())
			doc := amust(parseView(ctx, snap)).Documents()[0]
			items := workflowMember(workflowRoot(amust(project(ctx, snap, doc, "3.6.0")), doc.Root()), "items")
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				assertT(b, len(items.Elements()) == count, "semantic sequence lost elements")
			}
		})
	}
}
func TestSymbolQueryBudgetBelongsToWholeRequest(t *testing.T) {
	known, key, ctx := amust(index.New(index.Limits{Files: 2, Symbols: 2, References: 2, Bytes: 4096})), resourceIndexKey("WorkflowTemplate", "argo", "library"), WithInvocation(context.Background())
	amust(known.Commit(amust(known.Begin("file:///a.yaml", "scope", 1)), index.Facts{Symbols: []index.Symbol{{ID: "resource", Key: key, Name: "library", Span: source.Span{End: 1}, Selection: source.Span{End: 1}}}}))
	ctx.Value(symbolQueryKey{}).(*symbolQueryBudget).remaining = 4
	for range 2 {
		rows := amust(queryIndexedSymbols(ctx, known, "scope", "", "absent", 1))
		assertT(t, rows.Complete && len(rows.Items) == 0, "nonmatching bounded scan failed: %+v", rows)
	}
	rows, err := ResourceAlternatives(WithInvocation(context.WithValue(ctx, invocationKey{}, (*invocation)(nil))), known, "scope", key)
	assertT(t, errors.Is(err, index.ErrQueryBudget) && rows == nil && len(amust(ResourceAlternatives(WithInvocation(context.Background()), known, "scope", key))) == 1, "budget mismatch")
}
