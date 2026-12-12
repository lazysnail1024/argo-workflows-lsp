package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

const (
	testLibYAML   = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: library, namespace: argo}\nspec:\n  templates:\n    - name: work\n      container: {image: alpine}\n"
	testCfgClosed = "schemaVersion: 1\ntargetVersion: '3.6.0'\nreferencePolicy: closed\n"
)

func lmust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func pick[T any](c bool, a, b T) T {
	if c {
		return a
	}
	return b
}
func setIf[T any](p *T, ok bool, v T) {
	if ok {
		*p = v
	}
}
func okL(t *testing.T, err error)        { t.Helper(); assertL(t, err == nil, "%v", err) }
func uriL(t *testing.T, p string) string { t.Helper(); return lmust(fileuri.FromPath(p)) }
func assertL(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	doIf(!ok, func() { t.Fatalf(format, args...) })
}
func writeL(t *testing.T, p, text string) {
	t.Helper()
	okL(t, os.MkdirAll(filepath.Dir(p), 0o700))
	okL(t, os.WriteFile(p, []byte(text), 0o600))
}
func withCatalogL(t *testing.T, fn func(*catalog)) {
	t.Helper()
	c := lmust(newCatalog())
	defer c.cancel()
	c.locked(func() { fn(c) })
}
func writeURIL(t *testing.T, root, rel, text string) (string, string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	writeL(t, p, text)
	return p, uriL(t, p)
}
func acceptL(t *testing.T, s *session, method string, params any) {
	t.Helper()
	_, _, err := s.accept(message{Method: method, Params: lmust(json.Marshal(params))})
	okL(t, err)
}
func openDocL(t *testing.T, s *session, uri, text string) {
	t.Helper()
	acceptL(t, s, "textDocument/didOpen", M{"textDocument": M{"uri": uri, "version": 1, "text": text}})
}
func canceledCtxL() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}
func timeoutL(t *testing.T, d ...time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), pick(len(d) > 0, append(d, 0)[0], 5*time.Second))
	t.Cleanup(cancel)
	return ctx
}
func testCatalogNoWorkers(t *testing.T) *catalog {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &catalog{ctx: ctx, cancel: cancel, documents: lmust(shared.NewDocuments(shared.DocumentLimits{Entries: 10010, FileBytes: 5 * 1024 * 1024, OpenBytes: catalogTextLimit})), index: lmust(index.New(index.Limits{Files: 10010, Symbols: 20020, References: 20020, Bytes: catalogTextLimit})), queue: lmust(shared.NewWorkQueue(512, 10010)), roots: map[string]*catalogRoot{}, files: map[source.URI]*catalogFile{}, events: make(chan struct{}, 1), publications: map[string]bool{}, logs: map[string]string{}}
}
func newReadyCatalog(t *testing.T, cfg string) (*catalog, string, session) {
	t.Helper()
	c, root := testCatalogNoWorkers(t), t.TempDir()
	writeL(t, filepath.Join(root, ".argo-workflows-ls.yaml"), cfg)
	header := lmust(workspace.Describe(context.Background(), root, "", nil))
	c.roots[root] = &catalogRoot{header: header, identity: catalogIdentity(header, ""), done: true, epoch: 1, scanEpoch: 1, priority: map[string]bool{}}
	return c, root, session{catalog: c, roots: []string{root}, initialized: true, versionedEdits: true, buffers: map[string]buffer{}, pending: map[string]bool{}, actions: map[string]pendingAction{}, out: io.Discard, log: io.Discard}
}
func popJob(t *testing.T, c *catalog) shared.WorkTicket {
	t.Helper()
	job, ok := c.queue.Pop()
	assertL(t, ok, "expected queued catalog worker")
	return job
}
func drainCatalog(t *testing.T, c *catalog) {
	t.Helper()
	for range 8 {
		job, ok := c.queue.Pop()
		if !ok {
			return
		}
		c.process(job)
	}
	t.Fatal("fixture jobs did not settle")
}
func closedQueryFixture(t *testing.T) (*catalog, string, source.URI, string) {
	t.Helper()
	c, root, _ := newReadyCatalog(t, testCfgClosed+"defaultNamespace: argo\n")
	p, u := writeURIL(t, root, "library.yaml", testLibYAML)
	uri := source.URI(u)
	c.locked(func() { c.diskEvent(uri, false) })
	c.process(popJob(t, c))
	f := c.files[uri]
	assertL(t, !f.opened && !f.invalidated && c.scopeReady(root, f.target.ID), "fixture did not index closed file")
	return c, p, uri, testLibYAML
}
func queryClosedSymbols(t *testing.T, c *catalog, uri source.URI, text string) (workspace.Document, []catalogProof) {
	t.Helper()
	s := &session{catalog: c, roots: []string{c.files[uri].root}, method: "textDocument/documentSymbol", ctx: context.Background()}
	doc := lmust(s.queryDocument(string(uri)))
	assertL(t, doc.Snapshot.Text() == text && c.valid(s.proofs), "closed query failed or rejected fresh source")
	return doc, s.proofs
}
func symbolCatalog() *catalog {
	return &catalog{roots: map[string]*catalogRoot{"root": {epoch: 7}}, files: map[source.URI]*catalogFile{}}
}
func admitSymbols(c *catalog, uri source.URI, names ...string) {
	file := &catalogFile{root: "root", stamp: 1}
	for i, name := range names {
		file.symbols = append(file.symbols, analysis.DomainSymbol{Name: name, Kind: 13, Container: "template \u00b7 parameter", Location: analysis.Location{URI: string(uri), Range: analysis.Range{Start: analysis.Position{Line: uint32(i)}}}})
	}
	c.addFile(uri, file)
}

type (
	hookCtx struct {
		context.Context
		onDone, onErr func()
	}
	closedReadResult struct {
		text string
		err  error
	}
	memoryObserver struct{ limit int64 }
)

func (h *hookCtx) Done() <-chan struct{} { doIf(h.onDone != nil, h.onDone); return h.Context.Done() }
func (h *hookCtx) Err() error            { doIf(h.onErr != nil, h.onErr); return h.Context.Err() }
func (r *memoryObserver) Read([]byte) (int, error) {
	r.limit = debug.SetMemoryLimit(-1)
	return 0, io.EOF
}
func TestCatalogClosedDocumentWaitsOnlyForMetadata(t *testing.T) {
	root, text := t.TempDir(), "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: sample}\nspec: {templates: []}\n"
	writeL(t, filepath.Join(root, ".argo-workflows-ls.yaml"), "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
	_, uri := writeURIL(t, root, "template.yaml", text)
	r := &catalogRoot{header: workspace.Workspace{Root: root}, epoch: 1, problem: "configuration pending"}
	c := &catalog{documents: lmust(shared.NewDocuments(shared.DocumentLimits{Entries: 4, FileBytes: 1024, OpenBytes: 1024})), roots: map[string]*catalogRoot{root: r}, files: map[source.URI]*catalogFile{source.URI(uri): {root: root, stamp: 1, hash: sha256.Sum256([]byte(text))}}}
	_, _, err := c.document(timeoutL(t, 20*time.Millisecond), uri)
	assertL(t, errors.Is(err, context.DeadlineExceeded), "pending metadata ignored cancellation: %v", err)
	r.header, r.problem = lmust(workspace.Describe(context.Background(), root, "", nil)), ""
	doc, proof, err := c.document(context.Background(), uri)
	assertL(t, err == nil && doc.Target.Version == "3.6.0" && doc.Snapshot.Text() == text && !r.done && c.valid([]catalogProof{proof}), "local doc failed: %v", err)
	r.epoch++
	assertL(t, !c.valid([]catalogProof{proof}), "survived config change")
	r.epoch, c.files[source.URI(uri)].stamp = r.epoch-1, c.files[source.URI(uri)].stamp+1
	assertL(t, !c.valid([]catalogProof{proof}), "survived input change")
	full, exact := workspace.WithSnapshotBudget(context.Background(), workspace.MaxSnapshotBytes), workspace.WithSnapshotBudget(context.Background(), workspace.MaxSnapshotBytes-len(text))
	lmust(c.documents.Open(source.URI(uri), text))
	lmust(c.readSnapshot(full, source.URI(uri)))
	c.documents.Close(source.URI(uri))
	_, err = c.readSnapshot(full, source.URI(uri))
	assertL(t, err != nil && strings.Contains(err.Error(), "128 MiB"), "bypassed open-buffer reservation")
	lmust(c.readSnapshot(exact, source.URI(uri)))
	_, err = c.readSnapshot(exact, source.URI(uri))
	assertL(t, err != nil && strings.Contains(err.Error(), "128 MiB"), "sequential reads did not share allowance")
}
func TestCatalogPropagatesTransitiveAndMissingDependencies(t *testing.T) {
	withCatalogL(t, func(c *catalog) {
		commit := func(uri source.URI, key, dep index.Key) index.Change {
			c.files[uri] = &catalogFile{opened: uri == "file:///a.yaml"}
			facts := index.Facts{Symbols: []index.Symbol{{ID: "resource", Key: key, Name: string(key), Span: source.Span{End: 1}, Selection: source.Span{End: 1}}}}
			setIf(&facts.Dependencies, dep != "", []index.Key{dep})
			return lmust(c.index.Commit(lmust(c.index.Begin(uri, "scope", 1)), facts))
		}
		commit("file:///a.yaml", "A", "B")
		commit("file:///b.yaml", "B", "C")
		c.affected(commit("file:///c.yaml", "C", "").Affected)
		assertL(t, c.publications["file:///a.yaml"], "missing C did not reach A")
		c.publications = map[string]bool{}
		c.remove("file:///c.yaml")
		assertL(t, c.publications["file:///a.yaml"], "C removal did not reach A")
	})
}
func TestCatalogIncompleteScanDoesNotProveDeletion(t *testing.T) {
	withCatalogL(t, func(c *catalog) {
		root, uri := &catalogRoot{header: workspace.Workspace{Root: "/test"}, done: true, pass: 2, scanProblem: "directory permission denied"}, source.URI("file:///test/template.yaml")
		c.roots["/test"], root.scanPass = root, root.membership.Start()
		c.files[uri], root.scanPass = &catalogFile{root: "/test", seen: root.membership.Observe(), target: workspace.Target{ID: "scope"}}, root.membership.Start()
		c.finishPass(root)
		assertL(t, c.files[uri] != nil && !root.complete, "partial enumeration deleted member or completed")
	})
}
func TestCatalogCompletenessIsPerScopeAfterDiscovery(t *testing.T) {
	withCatalogL(t, func(c *catalog) {
		root := &catalogRoot{header: workspace.Workspace{Root: "/test"}, done: true}
		c.roots["/test"], c.files["file:///test/a.yaml"], c.files["file:///test/b.yaml"] = root, &catalogFile{root: "/test", target: workspace.Target{ID: "A"}, problem: "projection failed"}, &catalogFile{root: "/test", target: workspace.Target{ID: "B"}}
		c.refreshReadiness("file:///test/a.yaml")
		c.refreshReadiness("file:///test/b.yaml")
		assertL(t, !c.scopeReadyLocked(root, "A") && c.scopeReadyLocked(root, "B"), "failure in A contaminated B")
		c.files["file:///test/unknown.yaml"] = &catalogFile{root: "/test", problem: "target not determined"}
		c.refreshReadiness("file:///test/unknown.yaml")
		assertL(t, !c.scopeReadyLocked(root, "B"), "unknown scope treated as complete B")
	})
}
func TestCatalogRejectsOutdatedProof(t *testing.T) {
	withCatalogL(t, func(c *catalog) {
		c.roots["/test"] = &catalogRoot{header: workspace.Workspace{Root: "/test"}, epoch: 2, problem: "configuration pending"}
		assertL(t, !c.validLocked([]catalogProof{{root: "/test", epoch: 1}}), "old config proof survived")
	})
}
func TestAcceptedDocumentsShareAuthorityAcrossRootsAndRefusal(t *testing.T) {
	c, root, cfg := lmust(newCatalog()), t.TempDir(), "schemaVersion: 1\ntargetVersion: '3.6.0'\n"
	c.cancel()
	inside, outside, cfgURI, s := uriL(t, filepath.Join(root, "inside.yaml")), uriL(t, filepath.Join(t.TempDir(), "outside.yaml")), uriL(t, filepath.Join(root, ".argo-workflows-ls.yaml")), session{catalog: c, roots: []string{root}, initialized: true, buffers: map[string]buffer{}, pending: map[string]bool{}, log: io.Discard, out: io.Discard}
	check := func(uri, text string) source.Snapshot {
		t.Helper()
		snap, ok := c.documents.Snapshot(source.URI(uri))
		assertL(t, ok && snap.Text() == text && snap.Revision() == s.buffers[uri].snapshot.Revision(), "authority mismatch for %s", uri)
		return snap
	}
	change := func(uri string, ver int, ch any) {
		acceptL(t, &s, "textDocument/didChange", M{"textDocument": M{"uri": uri, "version": ver}, "contentChanges": ch})
	}
	span := func(line, a, b int) M {
		return M{"start": M{"line": line, "character": a}, "end": M{"line": line, "character": b}}
	}
	openDocL(t, &s, outside, "outside")
	openDocL(t, &s, cfgURI, cfg)
	openDocL(t, &s, inside, "ab\U0001f600\r\ncd\n")
	first := check(inside, "ab\U0001f600\r\ncd\n")
	change(inside, 2, []M{{"range": span(0, 2, 4), "text": "Z"}, {"range": span(1, 1, 2), "text": "!"}})
	changed := check(inside, "abZ\r\nc!\n")
	assertL(t, changed.Revision() > first.Revision() && c.documents.OpenBytes() == len("outside")+len(cfg)+len(changed.Text()), "UTF-16 edits failed")
	change(inside, 2, []M{{"text": "stale"}})
	change(inside, 3, []M{{"range": span(0, 0, 1), "text": "temporary"}, {"range": span(99, 0, 1), "text": "invalid"}})
	assertL(t, check(inside, changed.Text()).Revision() == changed.Revision(), "stale/invalid edit changed authority")
	file := c.files[source.URI(inside)]
	proof := catalogProof{root: root, epoch: c.roots[root].epoch, files: map[source.URI]catalogInput{source.URI(inside): {file.stamp, file.hash}}}
	change(inside, 4, []M{{"text": strings.Repeat("x", 5*1024*1024+1)}})
	assertL(t, s.buffers[inside].unavailable != "" && !c.valid([]catalogProof{proof}), "refused input did not revoke proof")
	check(inside, changed.Text())
	change(inside, 5, []M{{"text": changed.Text()}})
	assertL(t, s.buffers[inside].unavailable == "", "full replacement did not recover")
	change(cfgURI, 2, []M{{"text": strings.Repeat("x", 1024*1024+1)}})
	assertL(t, s.buffers[cfgURI].unavailable != "", "config 1 MiB limit lost")
	check(cfgURI, cfg)
	change(cfgURI, 3, []any{})
	assertL(t, s.buffers[cfgURI].unavailable != "", "empty change recovered unavailable")
	before := c.documents.OpenBytes()
	acceptL(t, &s, "workspace/didChangeWorkspaceFolders", M{"event": M{"removed": []M{{"uri": uriL(t, root)}}}})
	check(inside, changed.Text())
	check(outside, "outside")
	assertL(t, len(c.files) == 0 && c.documents.OpenBytes() == before, "removing root closed editor buffers")
	acceptL(t, &s, "textDocument/didClose", M{"textDocument": M{"uri": inside}})
	openDocL(t, &s, inside, "reopened")
	assertL(t, check(inside, "reopened").Revision() > changed.Revision(), "close/reopen reused revision")
}
func TestCatalogObsoletePassCannotSweepCurrentRoot(t *testing.T) {
	withCatalogL(t, func(c *catalog) {
		old, cur := &catalogRoot{header: workspace.Workspace{Root: "/test"}, done: true, epoch: 1, scanEpoch: 1}, &catalogRoot{header: workspace.Workspace{Root: "/test"}, epoch: 2, scanEpoch: 2}
		old.scanPass, cur.scanPass = old.membership.Start(), cur.membership.Start()
		uri, file := source.URI("file:///test/current.yaml"), &catalogFile{root: "/test", target: workspace.Target{ID: "/test#root"}, seen: cur.membership.Observe()}
		c.roots["/test"], c.files[uri] = cur, file
		c.finishPass(old)
		assertL(t, c.files[uri] == file && !old.reported, "superseded root deleted current input")
		cur.done, cur.epoch, file.seen = true, cur.epoch+1, shared.Observation{}
		c.finishPass(cur)
		assertL(t, c.files[uri] == file && !cur.reported, "superseded config scan established readiness")
	})
}
func TestCatalogObservesSavedBufferAfterScannedDirectory(t *testing.T) {
	c, root, _ := newReadyCatalog(t, "")
	c.locked(func() {
		r, p := c.roots[root], filepath.Join(root, "created.yaml")
		uri := uriL(t, p)
		r.scanPass = r.membership.Start()
		snap := lmust(c.documents.Open(source.URI(uri), "created: true\n"))
		s := session{catalog: c, roots: []string{root}, buffers: map[string]buffer{uri: {snapshot: snap, version: 1}}}
		c.syncInputs(&s, message{Method: "textDocument/didOpen"})
		file := c.files[source.URI(uri)]
		assertL(t, file != nil && r.membership.Seen(file.seen), "new buffer not observed")
		r.scanPass = r.membership.Start()
		writeL(t, p, snap.Text())
		c.documents.Close(source.URI(uri))
		delete(s.buffers, uri)
		c.syncInputs(&s, message{Method: "textDocument/didClose"})
		c.finishPass(r)
		assertL(t, c.files[source.URI(uri)] == file && c.queue.Pending(source.URI(uri)) && !r.complete, "scan deleted closed input")
		job := popJob(t, c)
		assertL(t, job.URI == source.URI(uri), "closed input not queued")
		c.queue.Complete(job)
		c.refreshReadiness(job.URI)
		c.finishPass(r)
		assertL(t, c.files[source.URI(uri)] == file, "reconciliation deleted saved file")
	})
}
func TestDocumentCapacityRefusalRecoversAfterClose(t *testing.T) {
	c := lmust(newCatalog())
	c.cancel()
	c.documents = lmust(shared.NewDocuments(shared.DocumentLimits{Entries: 1, FileBytes: 4, OpenBytes: 8}))
	s := session{catalog: c, initialized: true, buffers: map[string]buffer{}, pending: map[string]bool{}, log: io.Discard, out: io.Discard}
	openDocL(t, &s, "file:///a.yaml", "one")
	openDocL(t, &s, "file:///b.yaml", "two")
	assertL(t, s.buffers["file:///b.yaml"].unavailable != "" && c.documents.OpenBytes() == 3, "capacity refusal lost")
	acceptL(t, &s, "textDocument/didClose", M{"textDocument": M{"uri": "file:///a.yaml"}})
	acceptL(t, &s, "textDocument/didChange", M{"textDocument": M{"uri": "file:///b.yaml", "version": 2}, "contentChanges": []M{{"text": "two"}}})
	acc, opened := c.documents.Snapshot("file:///b.yaml")
	assertL(t, opened && acc.Text() == "two" && s.buffers["file:///b.yaml"].unavailable == "" && c.documents.OpenBytes() == 3, "did not claim slot")
	acceptL(t, &s, "textDocument/didOpen", M{"textDocument": M{"uri": "file:///b.yaml", "version": 3, "text": "oversized"}})
	cur, ok := c.documents.Snapshot("file:///b.yaml")
	assertL(t, ok && cur.Revision() == acc.Revision() && s.buffers["file:///b.yaml"].unavailable != "" && c.documents.OpenBytes() == 3, "refused replacement lost budget")
}
func TestCatalogCanceledExhaustedScanDoesNotProveDeletion(t *testing.T) {
	sc := lmust(shared.NewScanner(nil, shared.ScanOptions{MaxDirectories: 2}))
	defer sc.Close()
	root, uri, file := &catalogRoot{header: workspace.Workspace{Root: "/test"}, epoch: 1, scanEpoch: 1, scanner: sc, checked: time.Now()}, source.URI("file:///test/known.yaml"), &catalogFile{root: "/test", target: workspace.Target{ID: "/test#root"}}
	root.scanPass = root.membership.Start()
	c := &catalog{ctx: canceledCtxL(), documents: lmust(shared.NewDocuments(shared.DocumentLimits{Entries: 2, FileBytes: 1024, OpenBytes: 1024})), queue: lmust(shared.NewWorkQueue(1, 2)), index: lmust(index.New(index.Limits{Files: 2, Symbols: 2, References: 2, Bytes: 1024})), roots: map[string]*catalogRoot{"/test": root}, files: map[source.URI]*catalogFile{uri: file}, events: make(chan struct{}, 1), logs: map[string]string{}}
	c.discoverRoot(root)
	assertL(t, root.done && root.scanProblem != "" && !root.complete && c.files[uri] == file, "canceled exhausted scan proved deletion")
}
func TestReadinessTracksPendingFailureRetargetAndRemoval(t *testing.T) {
	c, name := testCatalogNoWorkers(t), t.TempDir()
	r := &catalogRoot{header: lmust(workspace.Describe(context.Background(), name, "3.6.0", nil)), done: true, epoch: 1, scanEpoch: 1}
	_, u := writeURIL(t, name, "current.yaml", "ordinary: true\n")
	uri := source.URI(u)
	c.roots[name] = r
	job, file, target, stamp := shared.WorkTicket{}, (*catalogFile)(nil), "", uint64(0)
	c.locked(func() {
		c.diskEvent(uri, false)
		assertL(t, r.known == 1 && r.unknown == 1 && r.pending == 1 && !c.scopeReadyLocked(r, "unrelated"), "unclassified completed")
		job = popJob(t, c)
	})
	c.process(job)
	c.locked(func() {
		file, target = c.files[uri], c.files[uri].target.ID
		assertL(t, target != "" && r.known == 1 && r.unknown == 0 && r.pending == 0 && c.scopeReadyLocked(r, target), "parse did not ready scope")
		c.mark(uri, shared.Related, true)
		job, stamp = popJob(t, c), file.stamp
		assertL(t, !c.scopeReadyLocked(r, target) && c.scopeReadyLocked(r, "unrelated"), "pending affected wrong scope")
	})
	c.finishFile(uri, file, stamp, r.epoch, fmt.Errorf("failed projection"))
	c.complete(job)
	c.locked(func() {
		assertL(t, !c.scopeReadyLocked(r, target) && r.pending == 0 && r.unready[target] == 1, "failed worker complete")
		file.target = workspace.Target{ID: "new-target"}
		c.mark(uri, shared.Related, true)
		assertL(t, r.unready[target] == 0 && r.unready["new-target"] == 1 && r.known == 1, "retarget double-counted")
		c.remove(uri)
		assertL(t, r.known == 0 && r.unknown == 0 && r.pending == 0 && len(r.unready) == 0, "removal retained readiness")
	})
}
func TestReadinessKeepsSupersededWorkerReservation(t *testing.T) {
	c, r, uri, job := testCatalogNoWorkers(t), &catalogRoot{header: workspace.Workspace{Root: "/test"}, done: true}, source.URI("file:///test/one.yaml"), shared.WorkTicket{}
	c.locked(func() {
		c.roots["/test"], c.files[uri] = r, &catalogFile{root: "/test", target: workspace.Target{ID: "A"}}
		c.mark(uri, shared.Current, false)
		job = popJob(t, c)
		c.mark(uri, shared.Current, false)
	})
	c.complete(job)
	c.locked(func() {
		assertL(t, r.known == 1 && r.pending == 1 && !c.scopeReadyLocked(r, "A"), "old completion erased notification")
		job = popJob(t, c)
	})
	c.complete(job)
	c.locked(func() { assertL(t, r.pending == 0 && c.scopeReadyLocked(r, "A"), "final reservation not released") })
}
func TestFolderReplacementRevokesSamePathProof(t *testing.T) {
	c, root, s := newReadyCatalog(t, "")
	r := c.roots[root]
	r.epoch, r.inputEpoch = 9, 7
	proof, uri := catalogProof{root: root, epoch: r.epoch}, uriL(t, root)
	acceptL(t, &s, "workspace/didChangeWorkspaceFolders", M{"event": M{"added": []M{{"uri": uri}}, "removed": []M{{"uri": uri}}}})
	assertL(t, !c.valid([]catalogProof{proof}) && r.epoch > 9 && r.inputEpoch > 7, "same-path replacement retained proof")
}
func TestSymbolQueryCountsFilesAndNonmatchingSymbols(t *testing.T) {
	c := symbolCatalog()
	admitSymbols(c, "file:///a.yaml", "template", "parameter")
	items, proofs, err := c.workspaceSymbols(context.Background(), "absent", 2)
	assertL(t, errors.Is(err, index.ErrQueryBudget) && items == nil && proofs == nil, "exhausted work became empty")
	items, _, err = c.workspaceSymbols(context.Background(), "absent", 3)
	assertL(t, err == nil && items != nil && len(items) == 0, "exact budget failed")
	ctx := canceledCtxL()
	items, _, err = c.workspaceSymbols(ctx, "", 3)
	assertL(t, errors.Is(err, context.Canceled) && items == nil, "cancellation returned candidates")
	items, proofs, err = symbolResult(ctx, nil)
	assertL(t, errors.Is(err, context.Canceled) && items == nil && proofs == nil, "empty result skipped cancel")
}
func TestSymbolQueryKeepsDisplayKindsOrderAndCap(t *testing.T) {
	c, names := symbolCatalog(), make([]string, workspaceSymbolLimit)
	admitSymbols(c, "file:///z.yaml", "last-template", "last-parameter")
	for n := range names {
		names[n] = fmt.Sprintf("parameter-%05d", n)
	}
	admitSymbols(c, "file:///a.yaml", names...)
	items, proofs, err := c.workspaceSymbols(context.Background(), "", workspaceSymbolWorkLimit)
	assertL(t, err == nil && len(items) == workspaceSymbolLimit && c.valid(proofs), "bounded query failed")
	for n, it := range items {
		assertL(t, it.Name == names[n] && it.Kind == 13 && it.ContainerName == "template \u00b7 parameter", "order/kind drift at %d", n)
	}
	items, _, err = c.workspaceSymbols(context.Background(), "last-parameter", workspaceSymbolWorkLimit)
	assertL(t, err == nil && len(items) == 1 && items[0].Name == "last-parameter", "late match hidden")
}
func TestSymbolQueryCursorDoesNotRetainRemovedIdentity(t *testing.T) {
	c := symbolCatalog()
	for n := range workspaceSymbolPageSize + 1 {
		admitSymbols(c, source.URI(fmt.Sprintf("file:///%03d.yaml", n)), "symbol")
	}
	cursor, removed := symbolCursor{end: len(c.queryFiles), epoch: c.queryEpoch}, source.URI("file:///000.yaml")
	page, work, err := c.symbolPage(context.Background(), &cursor, workspaceSymbolWorkLimit)
	assertL(t, err == nil && len(page) == workspaceSymbolPageSize && work == workspaceSymbolPageSize, "page not bounded")
	c.removeQueryFile(removed, c.files[removed])
	delete(c.files, removed)
	_, _, err = c.symbolPage(context.Background(), &cursor, workspaceSymbolWorkLimit)
	assertL(t, errors.Is(err, index.ErrQueryChanged), "swap removal skipped member")
	for slot, uri := range c.queryFiles {
		assertL(t, uri != removed && c.files[uri].querySlot == slot, "bad slot for %q", uri)
	}
	cursor = symbolCursor{end: len(c.queryFiles), epoch: c.queryEpoch}
	admitSymbols(c, "file:///new.yaml", "new")
	_, _, err = c.symbolPage(context.Background(), &cursor, workspaceSymbolWorkLimit)
	assertL(t, errors.Is(err, index.ErrQueryChanged), "adding file during pagination must invalidate cursor")
}
func TestSymbolQueryCancelsWhileWaitingForCatalogLock(t *testing.T) {
	c := symbolCatalog()
	admitSymbols(c, "file:///a.yaml", "symbol")
	c.mu.Lock()
	defer c.mu.Unlock()
	start := time.Now()
	items, _, err := c.workspaceSymbols(timeoutL(t, 10*time.Millisecond), "symbol", workspaceSymbolWorkLimit)
	assertL(t, errors.Is(err, context.DeadlineExceeded) && items == nil && time.Since(start) <= time.Second, "query waited")
}
func TestSymbolQueryRetainsPositionProofForDelivery(t *testing.T) {
	c := symbolCatalog()
	admitSymbols(c, "file:///a.yaml", "symbol")
	file := c.files["file:///a.yaml"]
	matches := []symbolMatch{{symbol: file.symbols[0], uri: "file:///a.yaml", root: "root", epoch: 7, input: catalogInput{stamp: 1}}}
	file.stamp++
	items, proofs, err := symbolResult(context.Background(), matches)
	assertL(t, err == nil && len(items) == 1 && !c.valid(proofs), "stale positions lost fence")
}
func TestSymbolQueryCancelsInsideNonmatchingScan(t *testing.T) {
	c, names := symbolCatalog(), slices.Repeat([]string{"known"}, 100)
	admitSymbols(c, "file:///a.yaml", names...)
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	checks := 0
	ctx := &hookCtx{Context: base, onErr: func() { checks++; doIf(checks == 8, cancel) }}
	items, proofs, err := c.workspaceSymbols(ctx, "absent", workspaceSymbolWorkLimit)
	assertL(t, errors.Is(err, context.Canceled) && items == nil && proofs == nil && checks == 8, "ignored cancel")
}
func TestSymbolQueryBorrowedPagesRaceWithReplacementAndRemoval(t *testing.T) {
	c, ctx, done := symbolCatalog(), timeoutL(t), make(chan struct{})
	for n := range 128 {
		admitSymbols(c, source.URI(fmt.Sprintf("file:///%03d.yaml", n)), "template", "parameter")
	}
	go func() {
		defer close(done)
		for n := range 400 {
			uri := source.URI(fmt.Sprintf("file:///%03d.yaml", n%128))
			c.locked(func() {
				file := c.files[uri]
				if n%2 == 0 {
					c.removeQueryFile(uri, file)
					delete(c.files, uri)
					admitSymbols(c, uri, "new-template", "new-parameter")
				} else {
					file.stamp, file.symbols = file.stamp+1, append([]analysis.DomainSymbol(nil), file.symbols...)
					file.symbols[0].Name = fmt.Sprintf("template-%d", n)
				}
			})
			runtime.Gosched()
		}
	}()
	for range 200 {
		items, _, err := c.workspaceSymbols(ctx, "", workspaceSymbolWorkLimit)
		assertL(t, (err == nil && len(items) == 256) || errors.Is(err, index.ErrQueryChanged), "concurrent query failed: %v", err)
		runtime.Gosched()
	}
	<-done
	items, proofs, err := c.workspaceSymbols(ctx, "", workspaceSymbolWorkLimit)
	assertL(t, err == nil && len(items) == 256 && c.valid(proofs), "query failed to recover")
}
func TestServeMemoryLimitPreservesLowerPolicyAndRestoresCaller(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(orig)
	for _, limit := range []int64{1<<63 - 1, 128 * 1024 * 1024} {
		debug.SetMemoryLimit(limit)
		r := &memoryObserver{}
		assertL(t, Serve(r, io.Discard, io.Discard) == 2 && r.limit == min(limit, 288*1024*1024) && debug.SetMemoryLimit(-1) == limit, "memory limit policy failed")
	}
}
func TestClosedReadRetryPreservesWinningProof(t *testing.T) {
	c, p, uri, orig := closedQueryFixture(t)
	moved := "# first missed watch\n" + orig
	writeL(t, p, moved)
	_, first := queryClosedSymbols(t, c, uri, moved)
	job, file := popJob(t, c), c.files[uri]
	root, stamp, older, olderText := c.roots[file.root], file.stamp, lmust(c.documents.BeginRead(uri)), lmust(workspace.ReadText(context.Background(), p))
	_, winning := queryClosedSymbols(t, c, uri, moved)
	_, err := c.documents.PublishRead(older, olderText)
	assertL(t, errors.Is(err, shared.ErrStale), "did not supersede older read")
	c.finishFile(uri, file, stamp, root.epoch, err)
	c.complete(job)
	assertL(t, c.valid(first) && c.valid(winning) && c.queue.Pending(uri), "superseded retry revoked proof")
	c.process(popJob(t, c))
	assertL(t, c.valid(first) && c.valid(winning) && file.hash == sha256.Sum256([]byte(moved)) && !file.invalidated, "catch-up failed")
}
func TestClosedReadSupersedesPendingParse(t *testing.T) {
	c, p, uri, orig := closedQueryFixture(t)
	first := "# first missed watch\n" + orig
	writeL(t, p, first)
	older, olderProof := queryClosedSymbols(t, c, uri, first)
	job, file, second := popJob(t, c), c.files[uri], "# second missed watch\n"+first
	stamp, ticket, sum := file.stamp, lmust(c.index.Begin(uri, index.Scope(older.Target.ID), older.Snapshot.Revision())), lmust(analysis.Summarize(analysis.WithInvocation(context.Background()), c.roots[file.root].header, older))
	writeL(t, p, second)
	_, winning := queryClosedSymbols(t, c, uri, second)
	_, err := c.index.Commit(ticket, sum.Facts)
	assertL(t, errors.Is(err, index.ErrStaleTicket) && file.stamp != stamp && !c.valid(olderProof) && c.queue.Waiting(uri), "pending parse superseded check failed")
	c.complete(job)
	c.process(popJob(t, c))
	assertL(t, c.valid(winning) && file.hash == sha256.Sum256([]byte(second)) && !file.invalidated, "catch-up failed")
}
func TestClosedReadProofRejectsLaterWatchAfterCatchUp(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(pick(changed, "changed-bytes", "same-bytes"), func(t *testing.T) {
			c, p, uri, text := closedQueryFixture(t)
			_, proof := queryClosedSymbols(t, c, uri, text)
			doIf(changed, func() { writeL(t, p, "# later real change\n"+text) })
			c.locked(func() { c.diskEvent(uri, false) })
			assertL(t, !c.valid(proof), "watch did not revoke proof")
			c.process(popJob(t, c))
			assertL(t, !c.valid(proof), "catch-up resurrected proof")
		})
	}
}
func startClosedRead(c *catalog, ctx context.Context, uri source.URI) <-chan closedReadResult {
	ch := make(chan closedReadResult, 1)
	go func() { s, err := c.readSnapshot(ctx, uri); ch <- closedReadResult{s.Text(), err} }()
	return ch
}
func awaitRead(t *testing.T, ctx context.Context, ch <-chan closedReadResult) closedReadResult {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatal("disk reader or waiter stranded")
		return closedReadResult{}
	}
}
func pauseRead(t *testing.T, c *catalog, ctx context.Context, uri source.URI) (<-chan closedReadResult, func()) {
	t.Helper()
	entered, resumeCh, enterOnce, resOnce := make(chan struct{}), make(chan struct{}), sync.Once{}, sync.Once{}
	resume := func() { resOnce.Do(func() { close(resumeCh) }) }
	t.Cleanup(resume)
	ch := startClosedRead(c, &hookCtx{Context: ctx, onErr: func() { enterOnce.Do(func() { close(entered); <-resumeCh }) }}, uri)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("reader did not acquire disk ticket")
	}
	return ch, resume
}
func newObservedCtx(ctx context.Context) (*hookCtx, chan struct{}, chan struct{}) {
	w, r, wo, ro := make(chan struct{}), make(chan struct{}), sync.Once{}, sync.Once{}
	return &hookCtx{Context: ctx, onDone: func() { wo.Do(func() { close(w) }) }, onErr: func() { ro.Do(func() { close(r) }) }}, w, r
}
func startObservedWait(t *testing.T, c *catalog, outer, inner context.Context, uri source.URI) <-chan closedReadResult {
	t.Helper()
	obs, waiting, reading := newObservedCtx(inner)
	ch := startClosedRead(c, obs, uri)
	select {
	case <-waiting:
	case <-reading:
		t.Fatal("same-URI reader bypassed reservation")
	case <-outer.Done():
		t.Fatal("waiter stranded")
	}
	return ch
}
func TestClosedReadAcquisitionDoesNotSupersedeActiveRead(t *testing.T) {
	c, p, uri, orig := closedQueryFixture(t)
	text, ctx := "# completed write\n"+orig, timeoutL(t)
	writeL(t, p, text)
	fg, resume := pauseRead(t, c, ctx, uri)
	obs, waiting, reading := newObservedCtx(ctx)
	bg, bgRes := startClosedRead(c, obs, uri), closedReadResult{}
	select {
	case <-waiting:
		resume()
		bgRes = awaitRead(t, ctx, bg)
	case <-reading:
		bgRes = awaitRead(t, ctx, bg)
		resume()
	case <-ctx.Done():
		t.Fatal("second read neither waited nor reached I/O")
	}
	fgRes := awaitRead(t, ctx, fg)
	assertL(t, fgRes.err == nil && bgRes.err == nil && fgRes.text == text && bgRes.text == text, "independent read revoked foreground")
}
func TestClosedReadWaitIsCancelableAndPerURI(t *testing.T) {
	c, p, uri, text := closedQueryFixture(t)
	ctx := timeoutL(t)
	active, resume := pauseRead(t, c, ctx, uri)
	wCtx, wCancel := context.WithCancel(ctx)
	waiter := startObservedWait(t, c, ctx, wCtx, uri)
	wCancel()
	assertL(t, errors.Is(awaitRead(t, ctx, waiter).err, context.Canceled), "queued read ignored cancel")
	_, otherURI := writeURIL(t, filepath.Dir(p), "other.yaml", "ordinary: true\n")
	r := awaitRead(t, ctx, startClosedRead(c, ctx, source.URI(otherURI)))
	assertL(t, r.err == nil && r.text == "ordinary: true\n", "one URI blocked another")
	sWait := startObservedWait(t, c, ctx, c.ctx, uri)
	c.cancel()
	assertL(t, errors.Is(awaitRead(t, ctx, sWait).err, context.Canceled), "shutdown stranded waiter")
	resume()
	r = awaitRead(t, ctx, active)
	assertL(t, r.err == nil && r.text == text, "canceling waiters revoked active read")
	okL(t, awaitRead(t, ctx, startClosedRead(c, ctx, uri)).err)
}
func TestClosedReadRemovalRetiresOnlyItsReservation(t *testing.T) {
	c, _, uri, text := closedQueryFixture(t)
	ctx := timeoutL(t)
	older, resumeOlder := pauseRead(t, c, ctx, uri)
	c.locked(func() { c.remove(uri); c.diskEvent(uri, false) })
	newer, resumeNewer := pauseRead(t, c, ctx, uri)
	resumeOlder()
	assertL(t, errors.Is(awaitRead(t, ctx, older).err, shared.ErrStale), "removal failed to revoke old ticket")
	queued := startObservedWait(t, c, ctx, ctx, uri)
	resumeNewer()
	for _, ch := range []<-chan closedReadResult{newer, queued} {
		r := awaitRead(t, ctx, ch)
		assertL(t, r.err == nil && r.text == text, "recreated URI failed to release readers")
	}
}
func TestClosedReadReservationDoesNotHideAuthorityChanges(t *testing.T) {
	for _, notif := range []string{"watch", "open"} {
		t.Run(notif, func(t *testing.T) {
			c, _, uri, text := closedQueryFixture(t)
			ctx := timeoutL(t)
			active, resume := pauseRead(t, c, ctx, uri)
			if notif == "watch" {
				c.locked(func() { c.diskEvent(uri, false) })
			} else {
				text = "# authoritative unsaved buffer\n" + text
				owner := session{catalog: c, roots: []string{c.files[uri].root}, initialized: true, buffers: map[string]buffer{}, pending: map[string]bool{}, actions: map[string]pendingAction{}, out: io.Discard, log: io.Discard}
				openDocL(t, &owner, string(uri), text)
				snap := lmust(c.readSnapshot(ctx, uri))
				assertL(t, snap.Revision() == owner.buffers[string(uri)].snapshot.Revision() && snap.Text() == text, "reservation blocked buffer")
			}
			resume()
			assertL(t, errors.Is(awaitRead(t, ctx, active).err, shared.ErrStale), "%s failed to revoke ticket", notif)
			r := awaitRead(t, ctx, startClosedRead(c, ctx, uri))
			assertL(t, r.err == nil && r.text == text, "reader failed to recover after %s", notif)
		})
	}
}
func TestCompletedEditRechecksConfigurationAtDelivery(t *testing.T) {
	c, root, owner := newReadyCatalog(t, testCfgClosed)
	p, req, worker, out := filepath.Join(root, ".argo-workflows-ls.yaml"), owner.queueRequest(message{ID: json.RawMessage("1"), Method: "textDocument/rename"}), owner, bytes.Buffer{}
	c.roots[root].epoch, worker.out, worker.proofs = 7, &out, []catalogProof{{root: root, epoch: 7}}
	okL(t, worker.replyEdit(req.message.ID, c.roots[root].header, M{"documentChanges": []any{}}))
	assertL(t, out.Len() > 0 && worker.editConfiguration != nil, "did not capture edit config")
	writeL(t, p, strings.Replace(testCfgClosed, "referencePolicy: closed", "referencePolicy: open", 1))
	assertL(t, owner.requestCurrent(req) && c.valid(worker.proofs), "disk config change invalidated proof")
	assertStale := func() {
		t.Helper()
		ref, ok := owner.checkEditConfiguration(context.Background(), worker.editConfiguration).(*analysis.Refusal)
		assertL(t, ok && ref.ReasonCode == "STALE_INPUT", "expected STALE_INPUT")
	}
	assertStale()
	writeL(t, p, testCfgClosed)
	okL(t, owner.checkEditConfiguration(context.Background(), worker.editConfiguration))
	uri := uriL(t, p)
	snap := lmust(source.New(source.URI(uri), 1, testCfgClosed))
	owner.buffers[uri] = buffer{snapshot: snap, version: 9}
	writeL(t, p, testCfgClosed+"unsupportedFixtureSetting: true\n")
	okL(t, owner.checkEditConfiguration(context.Background(), worker.editConfiguration))
	owner.buffers[uri] = buffer{snapshot: snap, version: 10, unavailable: "exceeds limit"}
	assertStale()
}
func TestReadOnlyClosureKeepsSnapshotsWithTheirProofs(t *testing.T) {
	c, root, owner := newReadyCatalog(t, testCfgClosed)
	callerText, moved, caller, library := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      steps:\n        - - name: call\n            templateRef: {name: library, template: work}\n", "# new dependency location\n"+testLibYAML, uriL(t, filepath.Join(root, "caller.yaml")), uriL(t, filepath.Join(root, "library.yaml"))
	openDocL(t, &owner, caller, callerText)
	openDocL(t, &owner, library, testLibYAML)
	drainCatalog(t, c)
	req, worker := owner.queueRequest(message{Method: "textDocument/definition", Params: lmust(json.Marshal(M{"textDocument": M{"uri": caller}}))}), owner
	worker.buffers, worker.method, worker.focus, worker.ctx, worker.workspaces = maps.Clone(owner.buffers), "textDocument/definition", caller, analysis.WithInvocation(context.Background()), map[workspaceKey]workspace.Workspace{}
	acceptL(t, &owner, "textDocument/didChange", M{"textDocument": M{"uri": library, "version": 2}, "contentChanges": []M{{"text": moved}}})
	drainCatalog(t, c)
	assertL(t, owner.requestCurrent(req) && worker.buffers[library].snapshot.Text() == testLibYAML, "fixture setup mismatch")
	w := lmust(worker.workspace(root, ""))
	assertL(t, c.valid(worker.proofs) && slices.ContainsFunc(w.Documents, func(d workspace.Document) bool {
		return string(d.Snapshot.URI()) == library && d.Snapshot.Text() == moved && d.Snapshot.Revision() == owner.buffers[library].snapshot.Revision()
	}), "closure proof/snapshot mismatch")
	locs := analysis.ExternalDefinitions(worker.ctx, w, caller, lmust(owner.buffers[caller].snapshot.Position(strings.Index(callerText, "template: work")+len("template: "))))
	assertL(t, len(locs) == 1 && locs[0].URI == library && locs[0].Range.Start.Line == 6, "obsolete location")
}
func TestExplanationRetainsScopeProofUntilPublication(t *testing.T) {
	for _, withPos := range []bool{false, true} {
		t.Run(pick(withPos, "closed-file-refusal-with-positive-references", "readiness-without-position"), func(t *testing.T) {
			c, root, owner := newReadyCatalog(t, testCfgClosed)
			callerText := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  workflowTemplateRef: {name: library}\n"
			_, callerURI := writeURIL(t, root, "caller.yaml", callerText)
			libURI := uriL(t, filepath.Join(root, "library.yaml"))
			openDocL(t, &owner, libURI, testLibYAML)
			acceptL(t, &owner, "workspace/didChangeWatchedFiles", M{"changes": []M{{"uri": callerURI, "type": 1}}})
			drainCatalog(t, c)
			req, worker := owner.queueRequest(message{Method: "argo-workflows/explainAnalysis", Params: lmust(json.Marshal(M{"textDocument": M{"uri": libURI}}))}), owner
			worker.ctx, worker.method, worker.focus, worker.proofs = analysis.WithInvocation(context.Background()), "argo-workflows/explainAnalysis", libURI, nil
			status := lmust(worker.explainAnalysis(libURI, pick(withPos, &analysis.Position{Line: 2, Character: 19}, nil)))
			assertL(t, status.Completeness.Workspace && c.valid(worker.proofs) && (!withPos || status.References != nil && status.References.Count == 1 && status.Operations["rename"].ReasonCode == "AFFECTED_FILE_NOT_OPEN"), "explain mismatch")
			openDocL(t, &owner, callerURI, callerText+"# newer input\n")
			assertL(t, owner.requestCurrent(req) && !c.valid(worker.proofs), "retained authority after scope change")
		})
	}
}
func TestClosedReadRepairsOnlyItsScopeProof(t *testing.T) {
	c, root, _ := newReadyCatalog(t, testCfgClosed+"defaultNamespace: argo\nscopes:\n  - name: selected\n    include: ['a/**']\n  - name: other\n    include: ['b/**']\n")
	texts, addrs := map[string]string{"a/caller.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  workflowTemplateRef: {name: library}\n", "a/library.yaml": "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: library, namespace: argo}\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n", "b/other.yaml": "ordinary: true\n"}, map[string]string{}
	for rel, text := range texts {
		_, uri := writeURIL(t, root, rel, text)
		addrs[rel], c.files[source.URI(uri)] = uri, &catalogFile{root: root}
		var job shared.WorkTicket
		c.locked(func() { c.mark(source.URI(uri), shared.Related, true); job = popJob(t, c) })
		c.process(job)
	}
	sel, oth := c.files[source.URI(addrs["a/caller.yaml"])].target.ID, c.files[source.URI(addrs["b/other.yaml"])].target.ID
	assertL(t, c.scopeReady(root, sel) && c.scopeReady(root, oth), "scopes not ready")
	before, proof, err := c.workspace(context.Background(), root, "", addrs["a/caller.yaml"], false, false, false)
	assertL(t, err == nil && len(before.Documents) == 2 && c.valid([]catalogProof{proof}) && len(proof.states) >= 2, "initial closure failed")
	moved := "# moved without watch\n" + texts["a/library.yaml"]
	writeL(t, filepath.Join(root, "a/library.yaml"), moved)
	after, proof, err := c.workspace(context.Background(), root, "", addrs["a/caller.yaml"], false, false, false)
	_, hasSel := proof.states[index.Scope(sel)]
	_, hasOth := proof.states[index.Scope(oth)]
	assertL(t, err == nil && c.valid([]catalogProof{proof}) && after.IncompleteScopes[sel] && !after.IncompleteScopes[oth] && !hasSel && hasOth && slices.ContainsFunc(after.Documents, func(d workspace.Document) bool {
		return string(d.Snapshot.URI()) == addrs["a/library.yaml"] && d.Snapshot.Text() == moved
	}), "repair scope proof/snapshot mismatch")
	c.locked(func() { c.diskEvent(source.URI(addrs["a/library.yaml"]), false) })
	assertL(t, !c.valid([]catalogProof{proof}), "later watch masked by self-repair")
}
func TestCatalogFactsRejectStaleProducerAndReleaseInvalidatedInput(t *testing.T) {
	assertFacts := func(c *catalog, doc workspace.Document, want bool) {
		t.Helper()
		ctx := analysis.WithInvocation(context.Background())
		c.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
		assertL(t, (analysis.CaptureDocumentFacts(ctx, doc) != nil) == want, "facts mismatch")
	}
	c, p, uri, orig := closedQueryFixture(t)
	oldDoc, oldProofs := queryClosedSymbols(t, c, uri, orig)
	ctx := analysis.WithInvocation(context.Background())
	c.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{oldDoc}})
	oldFacts := analysis.CaptureDocumentFacts(ctx, oldDoc)
	assertL(t, oldFacts != nil, "worker did not retain facts")
	changed := "# moved\n" + orig
	writeL(t, p, changed)
	queryClosedSymbols(t, c, uri, changed)
	assertFacts(c, oldDoc, false)
	c.process(popJob(t, c))
	curDoc, curProofs := queryClosedSymbols(t, c, uri, changed)
	assertL(t, c.valid(curProofs), "current input lost proof")
	assertFacts(c, curDoc, true)
	c.retainFacts(oldFacts, oldProofs)
	assertFacts(c, curDoc, true)
	assertFacts(c, oldDoc, false)
	c.locked(func() { c.remove(uri) })
	assertFacts(c, curDoc, false)
}
