package lsp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

func newCatalogUnstarted(tracer *worktrace.Tracer, logger *slog.Logger) (*catalog, error) {
	docs, err := shared.NewDocuments(shared.DocumentLimits{Entries: 100002, FileBytes: 5 * 1024 * 1024, OpenBytes: catalogTextLimit})
	if err != nil {
		return nil, err
	}
	idx, err := index.New(index.Limits{Files: 100000, Symbols: 1000000, References: 2000000, Bytes: catalogTextLimit})
	if err != nil {
		return nil, err
	}
	queue, err := shared.NewWorkQueue(512, 100002)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = applog.Discard()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &catalog{
		tracer:       tracer,
		logger:       logger,
		ctx:          ctx,
		cancel:       cancel,
		documents:    docs,
		index:        idx,
		queue:        queue,
		roots:        map[string]*catalogRoot{},
		files:        map[source.URI]*catalogFile{},
		events:       make(chan struct{}, 1),
		discoverWake: make(chan struct{}, 1),
		publications: map[string]bool{},
		logs:         map[string]string{},
	}, nil
}

func newCatalog(tracers ...*worktrace.Tracer) (*catalog, error) {
	var tracer *worktrace.Tracer
	if len(tracers) > 0 {
		tracer = tracers[0]
	}
	c, err := newCatalogUnstarted(tracer, nil)
	if err != nil {
		return nil, err
	}
	if err := c.Start(context.Background()); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *catalog) locked(fn func())            { c.mu.Lock(); defer c.mu.Unlock(); fn() }
func (c *catalog) rootNames() []string         { return slices.Collect(maps.Keys(c.roots)) }
func (c *catalog) rootFor(u source.URI) string { return bestRoot(c.rootNames(), string(u)) }
func (c *catalog) valid(p []catalogProof) bool {
	return lockVal(&c.mu, func() bool { return c.validLocked(p) })
}
func (c *catalog) scopeReady(r, t string) bool {
	return lockVal(&c.mu, func() bool { return c.scopeReadyLocked(c.roots[r], t) })
}
func (c *catalog) emitTraceLocked(op string, uri source.URI, worker string, r *catalogRoot) {
	c.emitTraceContentLocked(op, uri, worker, r, "")
}

func (c *catalog) emitTraceContentLocked(op string, uri source.URI, worker string, r *catalogRoot, text string) {
	if c.traceHook == nil || c.traceHook.onEvent == nil {
		return
	}
	ev := catalogTraceEvent{
		Op:            op,
		URI:           uri,
		Worker:        worker,
		Text:          text,
		QueryFilesLen: len(c.queryFiles),
	}
	if r == nil {
		for _, rr := range c.roots {
			r = rr
			break
		}
	}
	if r != nil {
		tid := c.traceHook.targetID
		ev.Known = r.known
		ev.Unknown = r.unknown
		ev.Pending = r.pending
		ev.Members = r.members[tid]
		ev.UnreadyTarget = r.unready[tid]
		ev.UnreadyNoTarget = r.unready[""]
		ev.ScopeReady = c.scopeReadyLocked(r, tid)
	}
	c.traceHook.onEvent(ev)
}

func (c *catalog) traceWorkerName(j shared.WorkTicket) string {
	if c.traceHook != nil && c.traceHook.workerName != nil {
		return c.traceHook.workerName(j)
	}
	return ""
}

func (c *catalog) complete(j shared.WorkTicket) {
	if c.traceHook != nil && c.traceHook.beforeComplete != nil {
		c.traceHook.beforeComplete(j)
	}
	c.locked(func() {
		c.queue.Complete(j)
		c.refreshReadiness(j.URI)
		c.emitTraceLocked("workerComplete", j.URI, c.traceWorkerName(j), nil)
	})
}
func (c *catalog) retainFacts(f *analysis.Facts, p []catalogProof) {
	c.locked(func() {
		if c.validLocked(p) {
			c.facts.Store(f)
		}
	})
}

func (r *catalogRoot) notifyHeader() {
	if r.headerReady != nil {
		close(r.headerReady)
		r.headerReady = nil
	}
}

func (c *catalog) scopeReadyLocked(r *catalogRoot, t string) bool {
	return r != nil && r.problem == "" && r.scanProblem == "" && r.done && r.unknown == 0 && r.unready[t] == 0
}

func (c *catalog) stale(u source.URI, f *catalogFile, r *catalogRoot, st, ep uint64) bool {
	return c.files[u] != f || f.stamp != st || c.roots[f.root] != r || r == nil || r.epoch != ep
}

func (c *catalog) addFile(u source.URI, f *catalogFile) {
	f.querySlot = len(c.queryFiles)
	c.queryFiles = append(c.queryFiles, u)
	c.files[u] = f
	c.queryEpoch++
}

func (st catalogReadiness) add(delta int) {
	if r := st.root; r != nil {
		bump := func(m *map[string]int, k string) {
			if *m == nil {
				*m = map[string]int{}
			}
			(*m)[k] += delta
			if (*m)[k] == 0 {
				delete(*m, k)
			}
		}
		r.known += delta
		if st.target == "" {
			r.unknown += delta
		} else {
			bump(&r.members, st.target)
		}
		if st.pending {
			r.pending += delta
		}
		if st.unready {
			bump(&r.unready, st.target)
		}
	}
}

func (c *catalog) refreshReadiness(uri source.URI) {
	if f := c.files[uri]; f != nil {
		pend := c.queue != nil && c.queue.Pending(uri)
		next := catalogReadiness{c.roots[f.root], f.target.ID, pend || f.blocked || f.problem != "" || f.invalidated, pend}
		if next != f.readiness {
			f.readiness.add(-1)
			next.add(1)
			f.readiness = next
		}
	}
}

func (c *catalog) scopeGeneration(r *catalogRoot, scope string) uint64 {
	if r.members[scope] == 0 {
		return 0
	}
	_, st := c.index.Definitions(index.Scope(scope), "")
	return st.Generation
}

func (c *catalog) resetRootFiles(root string, clearTarget, notifyOpen bool) {
	for uri, f := range c.files {
		if f.root == root {
			if clearTarget {
				f.target = workspace.Target{}
			}
			c.mark(uri, shared.Background, true)
			if notifyOpen && f.opened {
				c.publications[string(uri)] = true
			}
		}
	}
}

func (c *catalog) ensureFile(uri source.URI, root string, problem *string) (*catalogFile, bool) {
	if f := c.files[uri]; f != nil {
		return f, false
	}
	if len(c.files) >= 100000 {
		*problem = "file index exceeds 100000 entries"
		return nil, false
	}
	f := &catalogFile{root: root}
	c.addFile(uri, f)
	return f, true
}

func (c *catalog) syncInputs(s *session, m message) {
	cur := map[string]bool{}
	rootsChanged := m.Method == "workspace/didChangeWorkspaceFolders"
	type wpChange struct {
		URI  string
		Type int
	}
	wp, hasWP := unmarshal[struct {
		TextDocument struct{ URI string }
		Changes      []wpChange
	}](m.Params)
	hasWP = hasWP && (m.Method == "workspace/didChangeWatchedFiles" || m.Method == "textDocument/didSave")
	for _, root := range s.roots {
		cur[root] = true
		r := c.roots[root]
		if r == nil {
			rootsChanged = true
			r = &catalogRoot{header: workspace.Workspace{Root: root}, priority: map[string]bool{}, problem: "configuration pending"}
			c.roots[root] = r
		}
		cfgURI, overlay, unavail, _ := s.configOverlay(root)
		cfgEv := m.Method == "workspace/didChangeConfiguration" || (hasWP && (wp.TextDocument.URI == cfgURI || slices.ContainsFunc(wp.Changes, func(ch wpChange) bool { return ch.URI == cfgURI })))
		changed := r.override != s.override || !(r.overlay == overlay || (r.overlay != nil && overlay != nil && *r.overlay == *overlay)) || r.unavailable != unavail || cfgEv
		r.override, r.overlay, r.unavailable = s.override, overlay, unavail
		if changed {
			r.epoch++
			r.inputEpoch++
			r.reported = false
			r.checked = time.Time{}
			r.nextPass = time.Time{}
			r.problem = cmp.Or(unavail, "configuration pending")
			r.scanProblem = ""
			r.complete = false
			if unavail != "" {
				r.notifyHeader()
			}
			c.resetRootFiles(root, true, true)
			wakeChan(c.events)
			wakeChan(c.discoverWake)
		}
	}
	for root, st := range c.roots {
		if !cur[root] {
			rootsChanged = true
			st.notifyHeader()
			delete(c.roots, root)
		}
	}
	if rootsChanged {
		for _, r := range c.roots {
			r.epoch++
			r.inputEpoch++
			r.done = false
			r.complete = false
			r.reported = false
			r.nextPass = time.Time{}
		}
		wakeChan(c.discoverWake)
	}
	for uri, f := range c.files {
		if root := c.rootFor(uri); root == "" {
			c.remove(uri)
		} else {
			if rootsChanged || f.root != root {
				f.root, f.seen, f.target = root, c.roots[root].membership.Observe(), workspace.Target{}
				c.mark(uri, shared.Related, true)
			}
			if _, ok := s.buffers[string(uri)]; !ok && f.opened {
				f.opened, f.blocked, f.seen = false, false, c.roots[root].membership.Observe()
				c.mark(uri, shared.Related, true)
				c.emitTraceLocked("closeBuffer", uri, "", c.roots[root])
			}
		}
	}
	for addr, b := range s.buffers {
		uri, root := source.URI(addr), c.rootFor(source.URI(addr))
		if p, _ := filePath(addr); root != "" && filepath.Base(p) != ".argo-workflows-ls.yaml" {
			if f, _ := c.ensureFile(uri, root, &c.roots[root].problem); f != nil && !(f.opened && f.revision == b.snapshot.Revision() && f.blocked == (b.unavailable != "")) {
				wasOpened := f.opened
				f.opened = true
				f.revision = b.snapshot.Revision()
				f.blocked = b.unavailable != ""
				f.seen = c.roots[root].membership.Observe()
				if f.blocked {
					f.stamp++
					f.problem = b.unavailable
					c.queryEpoch++
					c.queue.Remove(uri)
					c.removeFacts(uri)
					c.refreshReadiness(uri)
				} else {
					c.mark(uri, shared.Current, true)
					if len(c.roots[root].priority) < 64 {
						c.roots[root].priority[filepath.Dir(p)] = true
					}
					if !wasOpened {
						c.emitTraceContentLocked("openBuffer", uri, "", c.roots[root], b.snapshot.Text())
					} else {
						c.emitTraceContentLocked("changeBuffer", uri, "", c.roots[root], b.snapshot.Text())
					}
				}
			}
		}
	}
	if hasWP && m.Method == "textDocument/didSave" {
		c.diskEvent(source.URI(wp.TextDocument.URI), false)
	} else if hasWP {
		for _, ch := range wp.Changes {
			c.diskEvent(source.URI(ch.URI), ch.Type == 3)
		}
	}
}

func (c *catalog) diskEvent(uri source.URI, deleted bool) {
	root := c.rootFor(uri)
	_, open := c.documents.Snapshot(uri)
	if open || root == "" {
		return
	}
	if deleted {
		c.remove(uri)
		c.emitTraceLocked("watcherDelete", uri, "", c.roots[root])
		return
	}
	p, err := filePath(string(uri))
	if err != nil {
		return
	}
	if ok, err := workspace.Candidate(c.roots[root].header, p, c.rootNames()); err != nil {
		c.roots[root].problem = err.Error()
	} else if ok {
		if f, _ := c.ensureFile(uri, root, &c.roots[root].problem); f != nil {
			f.seen = c.roots[root].membership.Observe()
			c.documents.Invalidate(uri)
			c.mark(uri, shared.Related, true)
			c.emitTraceLocked("watcherModify", uri, "", c.roots[root])
		}
	}
}

func (c *catalog) mark(uri source.URI, pri shared.Priority, inv bool) {
	defer c.refreshReadiness(uri)
	if f := c.files[uri]; f != nil && !f.blocked {
		r := c.roots[f.root]
		if inv {
			f.stamp++
			f.observed = false
			c.queryEpoch++
			c.invalidate(uri, f)
			if r != nil {
				r.complete, r.reported = false, false
			}
		}
		if r != nil && r.problem == "" {
			jobPri := pri
			if f.opened {
				jobPri = shared.Current
			}
			if err := c.queue.Put(shared.Job{URI: uri, Priority: jobPri}); err != nil {
				f.problem = err.Error()
				c.queryEpoch++
			}
		}
	}
}

func (c *catalog) invalidate(uri source.URI, f *catalogFile) {
	c.facts.Delete(uri)
	if _, err := c.index.Begin(uri, index.Scope(cmp.Or(f.target.ID, f.root+"#root")), f.revision); err != nil {
		c.removeFacts(uri)
		f.problem = err.Error()
	} else {
		f.invalidated = true
	}
}

func (c *catalog) removeFacts(uri source.URI) {
	c.facts.Delete(uri)
	if ch, err := c.index.Remove(uri); err == nil {
		c.affected(ch.Affected)
	}
	if c.files[uri] != nil {
		c.files[uri].invalidated = true
	}
}

func (c *catalog) remove(uri source.URI) {
	c.documents.Invalidate(uri)
	if done := c.reading[uri]; done != nil {
		delete(c.reading, uri)
		close(done)
	}
	c.queue.Remove(uri)
	c.removeFacts(uri)
	if f := c.files[uri]; f != nil {
		c.symbolBytes -= f.symbolBytes
		c.symbolCount -= len(f.symbols)
		f.readiness.add(-1)
		c.removeQueryFile(uri, f)
	}
	delete(c.files, uri)
}

func (c *catalog) affected(uris []source.URI) {
	seen, queue := map[source.URI]bool{}, []source.URI{}
	add := func(u source.URI) {
		if !seen[u] {
			seen[u] = true
			queue = append(queue, u)
		}
	}
	for _, u := range uris {
		add(u)
	}
	type sk struct {
		s index.Scope
		k index.Key
	}
	for keys := map[sk]bool{}; len(queue) > 0; queue = queue[1:] {
		u := queue[0]
		if c.files[u] != nil && c.files[u].opened {
			c.publications[string(u)] = true
		}
		if f, found, _ := c.index.GetFile(u); found && f.Fresh {
			for _, sym := range f.Facts.Symbols {
				if k := (sk{f.Scope, sym.Key}); !keys[k] {
					keys[k] = true
					deps, _ := c.index.Dependents(f.Scope, sym.Key)
					for _, dep := range deps {
						add(dep)
					}
				}
			}
		}
	}
	if len(c.publications) > 0 {
		wakeChan(c.events)
	}
}

func (c *catalog) popNext(worker string) (shared.WorkTicket, bool) {
	if c.traceHook != nil {
		var t shared.WorkTicket
		var ok bool
		c.locked(func() {
			t, ok = c.queue.Pop()
			if ok {
				if c.traceHook.onPop != nil {
					c.traceHook.onPop(t, worker)
				}
				c.emitTraceLocked("workerPop", t.URI, c.traceWorkerName(t), nil)
			}
		})
		return t, ok
	}
	return c.queue.Pop()
}

func (c *catalog) worker() {
	c.workerLoop("")
}

func (c *catalog) workerLoop(name string) {
	for c.ctx.Err() == nil {
		if t, ok := c.popNext(name); ok {
			c.process(t)
			continue
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.queue.Wake():
		}
	}
}

func (c *catalog) process(job shared.WorkTicket) {
	defer c.complete(job)
	uri := job.URI
	var f *catalogFile
	var r *catalogRoot
	var stamp, epoch uint64
	var header workspace.Workspace
	var override string
	var opened bool
	var roots []string
	skip := lockVal(&c.mu, func() bool {
		f = c.files[uri]
		if f != nil {
			r = c.roots[f.root]
		}
		if f == nil || f.blocked || r == nil || r.problem != "" {
			return true
		}
		stamp, epoch, header, override, opened, roots = f.stamp, r.epoch, r.header, r.override, f.opened, c.rootNames()
		return false
	})
	if skip {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	trace := c.tracer.Begin("index", "", nil)
	trace.Start()
	ctx = trace.Context(ctx)
	defer func() { trace.Done(); trace.Finish("finished") }()

	worker := c.traceWorkerName(job)
	failFile := func(err error) {
		if err != nil {
			c.finishFile(uri, f, stamp, epoch, err)
			if c.traceHook != nil {
				c.locked(func() { c.emitTraceLocked("workerFail", uri, worker, r) })
			}
		}
	}

	if !opened {
		p, err := filePath(string(uri))
		if err != nil {
			failFile(err)
			return
		}
		cand, err := workspace.Candidate(header, p, roots)
		if err != nil {
			failFile(err)
			return
		}
		if !cand {
			c.locked(func() {
				if !c.stale(uri, f, r, stamp, epoch) {
					c.remove(uri)
				}
			})
			return
		}
	}
	emptySnap, err := source.New(uri, 0, "")
	if err != nil {
		failFile(err)
		return
	}
	sel, err := workspace.OpenDocument(header, emptySnap, override)
	if err != nil {
		failFile(err)
		return
	}
	c.locked(func() {
		if !c.stale(uri, f, r, stamp, epoch) {
			f.target = sel.Target
			c.refreshReadiness(uri)
		}
		c.emitTraceLocked("workerSetTarget", uri, worker, r)
	})
	read, err := c.readSnapshotTraced(ctx, uri, worker)
	if err != nil {
		failFile(err)
		return
	}
	stamp = read.input.stamp
	doc, err := workspace.OpenDocument(header, read.Snapshot, override)
	if err != nil {
		failFile(err)
		return
	}
	snap, hash := read.Snapshot, read.input.hash
	var ticket index.Ticket
	var change index.Change
	reused := false
	stopped := false
	c.locked(func() {
		unchanged := f.hash == hash && f.config == r.identity && f.target.ID == doc.Target.ID && f.problem == ""
		if c.stale(uri, f, r, stamp, epoch) || (unchanged && !f.invalidated) {
			stopped = true
			c.emitTraceLocked("workerIndexBegin", uri, worker, r)
			return
		}
		if ticket, err = c.index.Begin(uri, index.Scope(doc.Target.ID), snap.Revision()); err == nil {
			f.invalidated = true
			c.queryEpoch++
			if unchanged {
				if change, err = c.index.Reuse(ticket); err == nil {
					reused = true
				} else if errors.Is(err, index.ErrNoPrevious) {
					err = nil
				}
			}
		}
		c.refreshReadiness(uri)
		c.emitTraceLocked("workerIndexBegin", uri, worker, r)
	})
	if stopped {
		return
	}
	if err != nil {
		failFile(err)
		return
	}
	var summary analysis.FileSummary
	var facts *analysis.Facts
	if !reused {
		ctx = analysis.WithInvocation(ctx)
		if summary, err = analysis.Summarize(ctx, header, doc); err == nil {
			facts = analysis.CaptureDocumentFacts(ctx, doc)
		}
	}
	c.locked(func() {
		defer c.refreshReadiness(uri)
		if c.stale(uri, f, r, stamp, epoch) {
			c.refreshReadiness(uri)
			c.emitTraceLocked("workerCommit", uri, worker, r)
			return
		}
		fail := func(msg string) {
			f.problem, r.complete = msg, false
			c.queryEpoch++
			wakeChan(c.events)
			c.refreshReadiness(uri)
			c.emitTraceLocked("workerCommit", uri, worker, r)
		}
		if !reused {
			r.parses++
		}
		if err != nil {
			fail(err.Error())
			return
		}
		if !reused {
			sb := 0
			for _, sym := range summary.Symbols {
				sb += len(sym.Name) + len(sym.Container) + len(sym.Location.URI) + 64
			}
			if sb > 64*1024*1024-(c.symbolBytes-f.symbolBytes) || len(summary.Symbols) > 1000000-(c.symbolCount-len(f.symbols)) {
				fail("document symbol summaries exceed the bounded index budget")
				return
			}
			if change, err = c.index.Commit(ticket, summary.Facts); err != nil {
				fail(err.Error())
				return
			}
			c.symbolBytes = c.symbolBytes + sb - f.symbolBytes
			c.symbolCount = c.symbolCount + len(summary.Symbols) - len(f.symbols)
			f.symbols, f.symbolBytes, f.owned = summary.Symbols, sb, summary.Owned
			if ctx.Err() == nil {
				c.facts.Store(facts)
			}
		}
		f.hash, f.target, f.config, f.revision, f.problem, f.invalidated = hash, doc.Target, r.identity, snap.Revision(), "", false
		c.queryEpoch++
		c.affected(change.Affected)
		c.refreshReadiness(uri)
		c.emitTraceLocked("workerCommit", uri, worker, r)
	})
}

func (c *catalog) finishFile(uri source.URI, f *catalogFile, stamp, epoch uint64, err error) {
	c.locked(func() {
		defer c.refreshReadiness(uri)
		switch r := c.roots[f.root]; {
		case c.stale(uri, f, r, stamp, epoch):
		case os.IsNotExist(err) && !f.opened:
			c.remove(uri)
		case err == shared.ErrStale:
			c.mark(uri, shared.Related, false)
		default:
			f.problem, r.complete = err.Error(), false
			c.queryEpoch++
			wakeChan(c.events)
		}
	})
}

func (c *catalog) readSnapshot(ctx context.Context, uri source.URI) (catalogSnapshot, error) {
	return c.readSnapshotTraced(ctx, uri, "")
}

func (c *catalog) readSnapshotTraced(ctx context.Context, uri source.URI, worker string) (catalogSnapshot, error) {
	for {
		var p string
		var ticket shared.ReadTicket
		var done, pending chan struct{}
		var read catalogSnapshot
		var err error
		ready := false
		c.locked(func() {
			if f := c.files[uri]; f != nil && f.blocked {
				err = errors.New(cmp.Or(f.problem, "opened document is unavailable"))
				if worker != "" {
					c.emitTraceLocked("workerReadStart", uri, worker, nil)
				}
				return
			}
			if snap, open := c.documents.Snapshot(uri); open {
				read, ready = c.observeSnapshot(uri, snap), true
				if worker != "" {
					c.emitTraceLocked("workerReadStart", uri, worker, nil)
				}
				return
			}
			if pending = c.reading[uri]; pending != nil {
				return
			}
			p, err = filePath(string(uri))
			if err != nil {
				return
			}
			if c.reading == nil {
				c.reading = map[source.URI]chan struct{}{}
			}
			done = make(chan struct{})
			c.reading[uri] = done
			ticket, err = c.documents.BeginRead(uri)
			if worker != "" {
				c.emitTraceLocked("workerReadStart", uri, worker, nil)
			}
		})
		if ready {
			return read, nil
		}
		if pending != nil {
			select {
			case <-ctx.Done():
				return catalogSnapshot{}, ctx.Err()
			case <-pending:
				continue
			}
		}
		if err != nil {
			if done != nil {
				c.locked(func() {
					if c.reading[uri] == done {
						delete(c.reading, uri)
						close(done)
					}
				})
			}
			return catalogSnapshot{}, err
		}
		return c.readDiskSnapshotTraced(ctx, uri, p, ticket, done, worker)
	}
}

func (c *catalog) readDiskSnapshotTraced(ctx context.Context, uri source.URI, p string, ticket shared.ReadTicket, done chan struct{}, worker string) (catalogSnapshot, error) {
	defer c.locked(func() {
		if c.reading[uri] == done {
			delete(c.reading, uri)
			close(done)
		}
	})
	defer c.documents.DiscardRead(ticket)
	text, err := workspace.ReadText(ctx, p)
	if worker != "" && c.traceHook != nil && c.traceHook.onEvent != nil {
		c.traceHook.onEvent(catalogTraceEvent{Op: "workerDiskIO", URI: uri, Worker: worker})
	}
	if err != nil {
		if worker != "" && c.traceHook != nil {
			c.locked(func() { c.emitTraceLocked("workerReadPublish", uri, worker, nil) })
		}
		return catalogSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return catalogSnapshot{}, err
	}
	hash := sha256.Sum256([]byte(text))
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, err := c.documents.PublishRead(ticket, text)
	if err != nil {
		if worker != "" {
			c.emitTraceLocked("workerReadPublish", uri, worker, nil)
		}
		return catalogSnapshot{}, err
	}
	f := c.files[uri]
	if f != nil && c.roots[f.root] != nil {
		r := c.roots[f.root]
		r.reads++
		r.bytes += uint64(len(text))
	}
	read := c.observeSnapshotHash(uri, snap, hash)
	if f != nil && f.hash == read.input.hash && f.revision != 0 {
		restored, err := source.New(uri, f.revision, text)
		if err != nil {
			return catalogSnapshot{}, err
		}
		read.Snapshot = restored
	}
	if worker != "" {
		c.emitTraceLocked("workerReadPublish", uri, worker, nil)
	}
	return read, nil
}

func (c *catalog) observeSnapshot(uri source.URI, snap source.Snapshot) catalogSnapshot {
	return c.observeSnapshotHash(uri, snap, sha256.Sum256([]byte(snap.Text())))
}

func (c *catalog) observeSnapshotHash(uri source.URI, snap source.Snapshot, hash [32]byte) catalogSnapshot {
	read, f := catalogSnapshot{Snapshot: snap, input: catalogInput{hash: hash}}, c.files[uri]
	if f == nil {
		return read
	}
	prevHash := f.hash
	if f.observed {
		prevHash = f.observedHash
	}
	if read.changed = prevHash != hash && (f.observed || !f.invalidated); read.changed {
		f.stamp++
		c.queryEpoch++
		c.invalidate(uri, f)
		if r := c.roots[f.root]; r != nil {
			r.complete, r.reported = false, false
		}
	}
	f.observedHash, f.observed, read.input.stamp, read.repaired = hash, true, f.stamp, read.changed || f.hash != hash
	c.refreshReadiness(uri)
	return read
}

func (c *catalog) header(root string) (workspace.Workspace, bool, error) {
	var w workspace.Workspace
	var ok bool
	var err error
	c.locked(func() {
		if r := c.roots[root]; r == nil {
			err = errors.New("workspace index is not initialized")
		} else if r.problem != "" {
			w, err = r.header, errors.New(r.problem)
		} else {
			w, ok = r.header, r.complete
		}
	})
	return w, ok, err
}

func (c *catalog) limited(root, target string) string {
	return lockVal(&c.mu, func() string {
		r := c.roots[root]
		if r == nil || !r.reported || r.complete {
			return ""
		}
		if r.scanProblem != "" {
			return r.scanProblem
		}
		for _, f := range c.files {
			if f.root == root && (f.target.ID == target || f.target.ID == "") && f.problem != "" {
				return f.problem
			}
		}
		return "workspace inputs are incomplete"
	})
}

func (c *catalog) document(ctx context.Context, uri string) (workspace.Document, catalogProof, error) {
	for {
		if err := ctx.Err(); err != nil {
			return workspace.Document{}, catalogProof{}, err
		}
		var root, override string
		var r *catalogRoot
		var f *catalogFile
		var header workspace.Workspace
		var proof catalogProof
		var wait chan struct{}
		var lockErr error
		c.locked(func() {
			root = c.rootFor(source.URI(uri))
			r = c.roots[root]
			if r == nil {
				lockErr = errors.New("document is outside workspace")
				return
			}
			if r.problem != "" && r.problem != "configuration pending" {
				lockErr = errors.New(r.problem)
				return
			}
			if r.problem == "configuration pending" {
				if r.headerReady == nil {
					r.headerReady = make(chan struct{})
				}
				wait = r.headerReady
				return
			}
			header, override, f, proof = r.header, r.override, c.files[source.URI(uri)], catalogProof{root: root, epoch: r.epoch}
			if f != nil {
				proof.files = map[source.URI]catalogInput{source.URI(uri): {f.stamp, f.hash}}
			}
		})
		if lockErr != nil {
			return workspace.Document{}, catalogProof{}, lockErr
		}
		if wait != nil {
			select {
			case <-ctx.Done():
				return workspace.Document{}, catalogProof{}, ctx.Err()
			case <-wait:
				continue
			}
		}
		read, err := c.readSnapshot(ctx, source.URI(uri))
		if err != nil {
			return workspace.Document{}, catalogProof{}, err
		}
		doc, err := workspace.OpenDocument(header, read.Snapshot, override)
		if err != nil {
			return workspace.Document{}, catalogProof{}, err
		}
		var staleErr error
		c.locked(func() {
			if c.roots[root] != r || r.epoch != proof.epoch || c.files[source.URI(uri)] != f || (f != nil && f.stamp != read.input.stamp) {
				staleErr = shared.ErrStale
				return
			}
			if f != nil {
				if read.changed || (read.repaired && !c.queue.Pending(source.URI(uri))) {
					c.mark(source.URI(uri), shared.Related, false)
				}
				proof.repaired = read.repaired
				proof.files[source.URI(uri)] = catalogInput{f.stamp, read.input.hash}
			}
		})
		if staleErr != nil {
			return workspace.Document{}, catalogProof{}, staleErr
		}
		c.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
		return doc, proof, nil
	}
}

func (c *catalog) closure(ctx context.Context, header workspace.Workspace, selected, focus string, reverse, all, repair bool) ([]source.URI, error) {
	ctx = analysis.WithInvocation(ctx)
	seen := map[source.URI]bool{}
	var queue []source.URI
	add := func(u source.URI) {
		if !seen[u] {
			seen[u] = true
			queue = append(queue, u)
		}
	}
	if focus != "" {
		add(source.URI(focus))
	}
	if all || reverse {
		c.locked(func() {
			for u, f := range c.files {
				if f.root == header.Root && f.owned && (all || f.opened) && (selected == "" || f.target.Scope == selected) {
					add(u)
				}
			}
		})
	}
	type vk struct {
		s index.Scope
		k index.Key
		r bool
	}
	visited := map[vk]bool{}
	for n := 0; n < len(queue); n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		uri := queue[n]
		f, found, _ := c.index.GetFile(uri)
		if (!found || !f.Fresh) && string(uri) == focus {
			doc, _, dErr := c.document(ctx, focus)
			if dErr != nil {
				return nil, dErr
			}
			sum, err := analysis.Summarize(ctx, header, doc)
			if err != nil {
				return nil, err
			}
			f = index.File{URI: uri, Scope: index.Scope(doc.Target.ID), Facts: sum.Facts, Fresh: true}
		}
		if f.Fresh {
			keys := slices.Clone(f.Facts.Dependencies)
			for _, ref := range f.Facts.References {
				keys = append(keys, ref.Target)
			}
			for _, k := range keys {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if id := (vk{f.Scope, k, false}); !visited[id] {
					visited[id] = true
					defs, _ := c.index.Definitions(f.Scope, k)
					if repair && string(uri) == focus && len(defs) == 0 {
						var err error
						defs, err = analysis.ResourceAlternatives(ctx, c.index, f.Scope, k)
						if err != nil {
							return nil, err
						}
					}
					for _, d := range defs {
						add(d.URI)
					}
				}
			}
			if reverse {
				for _, sym := range f.Facts.Symbols {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					if id := (vk{f.Scope, sym.Key, true}); !visited[id] {
						visited[id] = true
						deps, _ := c.index.Dependents(f.Scope, sym.Key)
						for _, dep := range deps {
							add(dep)
						}
					}
				}
			}
		}
	}
	slices.Sort(queue)
	return queue, nil
}

func (c *catalog) helmExternalDocuments(ctx context.Context, root, override string, roots []string, header workspace.Workspace, caller workspace.Document, buffers map[string]buffer, exclude map[source.URI]bool) ([]workspace.Document, []catalogProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	ctx = analysis.WithInvocation(ctx)
	sum, err := analysis.Summarize(ctx, header, caller)
	if err != nil {
		return nil, nil, err
	}
	seenKeys := make(map[index.Key]bool, len(sum.Facts.References)+len(sum.Facts.Dependencies))
	keys := make([]index.Key, 0, len(sum.Facts.References)+len(sum.Facts.Dependencies))
	addKey := func(k index.Key) {
		if k != "" && !seenKeys[k] {
			seenKeys[k] = true
			keys = append(keys, k)
		}
	}
	for _, ref := range sum.Facts.References {
		addKey(ref.Target)
	}
	for _, dep := range sum.Facts.Dependencies {
		addKey(dep)
	}
	return c.documentsForKeys(ctx, root, override, roots, header, caller, keys, buffers, exclude)
}

func (c *catalog) documentsForKeys(ctx context.Context, root, override string, roots []string, header workspace.Workspace, caller workspace.Document, keys []index.Key, buffers map[string]buffer, exclude map[source.URI]bool) ([]workspace.Document, []catalogProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(keys) == 0 {
		return nil, nil, nil
	}
	scope := index.Scope(caller.Target.ID)
	matched := map[source.URI]bool{}
	var indexedURIs []source.URI
	addURI := func(u source.URI) {
		if u != caller.Snapshot.URI() && !exclude[u] && !matched[u] {
			matched[u] = true
			indexedURIs = append(indexedURIs, u)
		}
	}
	var docs []workspace.Document
	var proofs []catalogProof
	rootReady := false
	if c != nil && c.index != nil {
		c.locked(func() {
			r := c.roots[root]
			if r != nil {
				p := catalogProof{root: root, epoch: r.epoch}
				if r.problem == "" {
					rootReady = true
					if c.scopeReadyLocked(r, caller.Target.ID) {
						p.states = map[index.Scope]uint64{scope: c.scopeGeneration(r, caller.Target.ID)}
					} else {
						_, st := c.index.Definitions(scope, "")
						p.scopeGens = map[index.Scope]uint64{scope: st.Generation}
					}
				}
				proofs = append(proofs, p)
			}
		})
	}
	if rootReady {
		for _, k := range keys {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			defs, _ := c.index.Definitions(scope, k)
			for _, def := range defs {
				addURI(def.URI)
			}
		}
	}
	slices.Sort(indexedURIs)
	for _, u := range indexedURIs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		doc, proof, dErr := c.document(ctx, string(u))
		if dErr != nil {
			if os.IsNotExist(dErr) {
				c.locked(func() { c.remove(u) })
			}
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			continue
		}
		if doc.Target.ID == caller.Target.ID {
			docs = append(docs, doc)
			proofs = append(proofs, proof)
		}
	}
	var wantNames []string
	allNamesKnown := true
	for _, k := range keys {
		var id [3]string
		if json.Unmarshal([]byte(k), &id) != nil || id[2] == "" {
			allNamesKnown = false
			break
		}
		if !slices.Contains(wantNames, id[2]) {
			wantNames = append(wantNames, id[2])
		}
	}
	bufDeps := map[source.URI]bufferProof{}
	bufExclude := make(map[source.URI]bool, 1+len(exclude)+len(matched))
	bufExclude[caller.Snapshot.URI()] = true
	for u := range exclude {
		bufExclude[u] = true
	}
	for u := range matched {
		bufExclude[u] = true
	}
	var pendingOpen []string
	for addr, b := range buffers {
		u := source.URI(addr)
		if bufExclude[u] {
			continue
		}
		p, pErr := filePath(addr)
		if pErr != nil || bestRoot(roots, addr) != root || filepath.Base(p) == ".argo-workflows-ls.yaml" {
			continue
		}
		if b.unavailable != "" {
			bufDeps[u] = bufferProof{opened: true, unavailable: true, version: b.version, revision: b.snapshot.Revision()}
			continue
		}
		bufDeps[u] = bufferProof{opened: true, version: b.version, revision: b.snapshot.Revision()}
		text := b.snapshot.Text()
		if !strings.Contains(text, "WorkflowTemplate") {
			continue
		}
		// Mirrors the literal "WorkflowTemplate" prefilter above: skip open buffers
		// that cannot declare any requested DNS-label resource name.
		if allNamesKnown && !slices.ContainsFunc(wantNames, func(name string) bool { return strings.Contains(text, name) }) {
			continue
		}
		if workspace.HelmTemplate(root, p) && helmsource.HasActions(text) {
			continue
		}
		if rootReady {
			if f, found, _ := c.index.GetFile(u); found && f.Fresh {
				continue
			}
		}
		pendingOpen = append(pendingOpen, addr)
	}
	if root != "" || len(bufDeps) > 0 {
		proofs = append(proofs, catalogProof{
			buffers:       bufDeps,
			bufferRoot:    root,
			bufferExclude: bufExclude,
		})
	}
	slices.Sort(pendingOpen)
	for _, addr := range pendingOpen {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if rootReady {
			doc, proof, dErr := c.document(ctx, addr)
			if dErr == nil {
				if doc.Target.ID == caller.Target.ID {
					docs = append(docs, doc)
					proofs = append(proofs, proof)
				}
				continue
			}
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
		}
		doc, dErr := workspace.OpenDocument(header, buffers[addr].snapshot, override)
		if dErr == nil && doc.Target.ID == caller.Target.ID {
			if c != nil {
				c.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
			}
			docs = append(docs, doc)
		}
	}
	return docs, proofs, nil
}

func (c *catalog) validLocked(proofs []catalogProof) bool {
	return !slices.ContainsFunc(proofs, func(proof catalogProof) bool {
		if proof.hasQueryEpoch && c.queryEpoch != proof.queryEpoch {
			return true
		}
		if proof.root == "" {
			return false
		}
		r := c.roots[proof.root]
		if r == nil || r.epoch != proof.epoch {
			return true
		}
		for sc, gen := range proof.states {
			if !c.scopeReadyLocked(r, string(sc)) || c.scopeGeneration(r, string(sc)) != gen {
				return true
			}
		}
		for sc, gen := range proof.scopeGens {
			_, st := c.index.Definitions(sc, "")
			if st.Generation != gen {
				return true
			}
		}
		for uri, in := range proof.files {
			if f := c.files[uri]; f == nil || (!f.invalidated && f.hash != in.hash) || f.stamp != in.stamp {
				return true
			}
		}
		return false
	})
}

func (c *catalog) candidateProof(root string, cands []index.Definition) (catalogProof, bool) {
	proof := catalogProof{root: root, files: map[source.URI]catalogInput{}}
	ok := lockVal(&c.mu, func() bool {
		r := c.roots[root]
		if r == nil {
			return false
		}
		proof.epoch = r.epoch
		return !slices.ContainsFunc(cands, func(cand index.Definition) bool {
			f := c.files[cand.URI]
			if f == nil || f.blocked || f.problem != "" || f.invalidated || f.revision != cand.Revision {
				return true
			}
			proof.files[cand.URI] = catalogInput{f.stamp, f.hash}
			return false
		})
	})
	return proof, ok
}

func (c *catalog) workspace(ctx context.Context, root, selected, focus string, reverse, all, repair bool) (workspace.Workspace, catalogProof, error) {
	proof := catalogProof{root: root, files: map[source.URI]catalogInput{}, states: map[index.Scope]uint64{}}
	inc := map[string]bool{}
	var w workspace.Workspace
	var lockErr error
	c.locked(func() {
		r := c.roots[root]
		if r == nil {
			lockErr = errors.New("workspace index is not initialized")
			return
		}
		if r.problem != "" {
			lockErr = errors.New(r.problem)
			return
		}
		w, proof.epoch = r.header, r.epoch
		for _, t := range w.Targets {
			if selected == "" || t.Scope == selected {
				if c.scopeReadyLocked(r, t.ID) {
					proof.states[index.Scope(t.ID)] = c.scopeGeneration(r, t.ID)
				} else {
					inc[t.ID] = true
				}
			}
		}
	})
	if lockErr != nil {
		return workspace.Workspace{}, catalogProof{}, lockErr
	}
	uris, err := c.closure(ctx, w, selected, focus, reverse, all, repair)
	if err != nil {
		return workspace.Workspace{}, catalogProof{}, err
	}
	w.Documents, w.IncompleteScopes = nil, inc
	for _, uri := range uris {
		doc, obs, dErr := c.document(ctx, string(uri))
		if dErr != nil {
			if os.IsNotExist(dErr) {
				c.locked(func() { c.remove(uri) })
			}
			proof.states = nil
			w.NotEvaluated = append(w.NotEvaluated, string(uri)+": "+dErr.Error())
			for _, t := range w.Targets {
				w.IncompleteScopes[t.ID] = true
			}
		} else if selected == "" || doc.Target.Scope == selected {
			c.locked(func() {
				f := c.files[uri]
				if obs.repaired {
					delete(proof.states, index.Scope(doc.Target.ID))
					w.IncompleteScopes[doc.Target.ID] = true
				}
				if f == nil || f.problem != "" || f.invalidated {
					w.IncompleteScopes[doc.Target.ID] = true
				}
				if in, ok := obs.files[uri]; ok {
					proof.files[uri] = in
				}
				if strings.HasPrefix(doc.Target.Scope, "opened:") && f != nil && f.problem == "" {
					delete(w.IncompleteScopes, doc.Target.ID)
				}
			})
			w.Documents = append(w.Documents, doc)
		}
	}
	return w, proof, nil
}

func (c *catalog) discover() {
	timer, active := time.NewTicker(10*time.Millisecond), map[*catalogRoot]bool{}
	defer timer.Stop()
	defer func() {
		for r := range active {
			if r.scanner != nil {
				_ = r.scanner.Close()
			}
		}
	}()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.discoverWake:
		case <-timer.C:
		}
		cur := map[*catalogRoot]bool{}
		c.locked(func() {
			for _, r := range c.roots {
				cur[r] = true
			}
		})
		for r := range active {
			if !cur[r] && r.scanner != nil {
				_ = r.scanner.Close()
			}
		}
		active = cur
		more := false
		for r := range cur {
			if c.discoverRoot(r) {
				more = true
			}
			c.locked(func() {
				if c.roots[r.header.Root] == r && !r.reported && time.Since(r.reportedAt) >= time.Second {
					st := "Indexing"
					if r.problem != "" {
						st = "Failed"
					} else if !r.done {
						st = "Discovering"
					}
					data, _ := json.Marshal(indexProgressLog{
						Phase:      "index",
						State:      st,
						Root:       r.header.Root,
						Pass:       r.pass,
						KnownFiles: r.known,
						Queue:      c.queue.Len(),
						Reads:      r.reads,
						ReadBytes:  r.bytes,
						Parses:     r.parses,
						Problem:    r.problem,
					})
					c.logs[r.header.Root], r.reportedAt = string(data), time.Now()
					if st == "Failed" {
						r.lastState, r.reported = st, true
					}
					wakeChan(c.events)
				}
			})
		}
		if more {
			wakeChan(c.discoverWake)
		}
	}
}

func (c *catalog) refreshHeader(r *catalogRoot) {
	c.mu.Lock()
	if r.unavailable != "" || (r.problem != "configuration pending" && time.Since(r.checked) < 30*time.Second) {
		c.mu.Unlock()
		return
	}
	r.checked = time.Now()
	name, override, overlay, epoch := r.header.Root, r.override, r.overlay, r.epoch
	c.mu.Unlock()
	trace := c.tracer.Begin("header", "", nil)
	trace.Start()
	defer func() { trace.Done(); trace.Finish("finished") }()
	header, err := workspace.Describe(applog.WithLogger(trace.Context(c.ctx), c.logger), name, override, overlay)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roots[name] != r || r.epoch != epoch {
		if c.roots[name] == r && r.problem == "configuration pending" {
			wakeChan(c.discoverWake)
		}
		return
	}
	if err != nil {
		if r.problem != err.Error() {
			r.epoch++
		}
		r.problem, r.complete, r.reported = err.Error(), false, false
		r.notifyHeader()
		c.resetRootFiles(name, false, true)
		wakeChan(c.events)
		return
	}
	if id := catalogIdentity(header, override); r.identity != id || r.problem != "" {
		r.header, r.identity, r.problem, r.done, r.complete, r.scanProblem, r.reported, r.epoch = header, id, "", false, false, "", false, r.epoch+1
		r.notifyHeader()
		c.resetRootFiles(name, true, false)
	}
}

func (c *catalog) discoverRoot(r *catalogRoot) bool {
	c.refreshHeader(r)
	var epoch uint64
	var name string
	var pri map[string]bool
	var restart, stop bool
	c.locked(func() {
		if r.problem != "" {
			stop = true
			return
		}
		epoch = r.epoch
		name = r.header.Root
		pri = r.priority
		restart = r.scanner == nil || r.scanEpoch != r.epoch || (r.done && !r.nextPass.IsZero() && !time.Now().Before(r.nextPass))
		r.priority = map[string]bool{}
	})
	if stop {
		return false
	}
	if restart {
		if r.scanner != nil {
			_ = r.scanner.Close()
		}
		scanner, err := shared.NewScanner([]string{name}, shared.ScanOptions{Extensions: []string{".yaml", ".yml"}, ExcludeDirs: []string{".git", "node_modules", "vendor", ".argo-ls"}, MaxDirectories: 100000})
		c.locked(func() {
			r.scanner, r.scanEpoch, r.done, r.nextPass, r.reported, r.complete, r.scanProblem, r.pass, r.scanPass = scanner, epoch, false, time.Time{}, false, false, "", r.pass+1, r.membership.Start()
			if err != nil {
				r.scanProblem, r.done = err.Error(), true
			}
			c.emitTraceLocked("discoverStart", "", "", r)
		})
	}
	if r.scanner == nil {
		return false
	}
	for p := range pri {
		_ = r.scanner.Prioritize(p)
	}
	c.locked(func() {
		if c.roots[name] != r || r.epoch != epoch || r.done || c.queue.Len() > 448 {
			c.finishPass(r)
			stop = true
		}
	})
	if stop {
		return false
	}
	ctx, cancel := context.WithTimeout(c.ctx, 50*time.Millisecond)
	batch, err := r.scanner.Next(ctx, 64)
	cancel()
	c.locked(func() {
		if r.epoch != epoch || c.roots[name] != r {
			stop = true
			return
		}
		for _, is := range batch.Issues {
			r.scanProblem = fmt.Sprintf("%s: %v", is.Path, is.Err)
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			r.scanProblem = err.Error()
		}
		if batch.Done && !batch.Complete && r.scanProblem == "" {
			r.scanProblem = "workspace discovery is incomplete"
		}
	})
	if stop {
		return false
	}
	for _, p := range batch.Files {
		var header workspace.Workspace
		var roots []string
		c.locked(func() {
			if c.roots[r.header.Root] != r || r.epoch != epoch {
				stop = true
				return
			}
			header, roots = r.header, c.rootNames()
		})
		if stop {
			return false
		}
		ok, cErr := workspace.Candidate(header, p, roots)
		addr, uriErr := fileuri.FromPath(p)
		c.locked(func() {
			if r.epoch != epoch || c.roots[header.Root] != r {
				stop = true
				return
			}
			if e := cmp.Or(uriErr, cErr); e != nil {
				r.scanProblem = e.Error()
			} else if ok {
				uri := source.URI(addr)
				if f, added := c.ensureFile(uri, header.Root, &r.scanProblem); f != nil {
					if added {
						r.complete = false
					}
					obs := r.membership.Seen(f.seen)
					f.seen = r.membership.Observe()
					if added || (!f.opened && !obs && !c.queue.Pending(uri)) {
						c.mark(uri, shared.Background, false)
					} else {
						c.refreshReadiness(uri)
					}
					c.emitTraceLocked("discoverObserve", uri, "", r)
				}
			}
		})
		if stop {
			return false
		}
	}
	more := false
	c.locked(func() {
		if c.roots[name] == r && r.epoch == epoch {
			r.done = batch.Done
			if batch.Done {
				c.emitTraceLocked("discoverEnd", "", "", r)
			}
			c.finishPass(r)
			more = !batch.Done && r.problem == "" && c.queue.Len() <= 448 && c.ctx.Err() == nil
		}
	})
	return more
}

func (c *catalog) finishPass(r *catalogRoot) {
	if c.roots[r.header.Root] != r || r.scanEpoch != r.epoch || !r.done || r.reported || r.pending != 0 {
		return
	}
	r.membership.Finish(r.scanPass, r.problem == "" && r.scanProblem == "")
	failed, known, inc := r.problem != "" || r.scanProblem != "", 0, map[string]bool{}
	globalFailure := failed
	for uri, f := range c.files {
		if f.root == r.header.Root {
			if !f.opened && r.scanPass.Missing(f.seen) {
				c.remove(uri)
				c.emitTraceLocked("discoverFinish", uri, "", r)
			} else {
				if c.queue.Pending(uri) {
					return
				}
				known++
				bad := f.problem != "" || f.blocked || f.invalidated
				failed = failed || bad || f.target.ID == ""
				globalFailure = globalFailure || f.target.ID == ""
				if bad {
					inc[f.target.ID] = true
				}
			}
		}
	}
	r.complete, r.reported = !failed, true
	c.emitTraceLocked("discoverFinish", "", "", r)
	if r.nextPass.IsZero() {
		r.nextPass = time.Now().Add(30 * time.Second)
	}
	st := "Ready"
	if failed {
		st = "Limited"
	}
	data, _ := json.Marshal(indexPassLog{
		Phase:             "index",
		State:             st,
		Root:              r.header.Root,
		Generation:        r.epoch,
		Pass:              r.pass,
		Files:             known,
		Queue:             c.queue.Len(),
		Reads:             r.reads,
		ReadBytes:         r.bytes,
		Parses:            r.parses,
		RetainedTextBytes: c.documents.OpenBytes(),
		SymbolBytes:       c.symbolBytes,
	})
	c.logs[r.header.Root], r.reportedAt = string(data), time.Now()
	for u, f := range c.files {
		if f.root == r.header.Root && f.opened && (st != r.lastState || (f.awaiting && !globalFailure && !inc[f.target.ID])) {
			c.publications[string(u)] = true
		}
	}
	r.lastState = st
	wakeChan(c.events)
}

func (c *catalog) removeQueryFile(uri source.URI, f *catalogFile) {
	if slot := f.querySlot; slot >= 0 && slot < len(c.queryFiles) && c.queryFiles[slot] == uri {
		last := len(c.queryFiles) - 1
		moved := c.queryFiles[last]
		c.queryFiles[slot], c.queryFiles[last], c.queryFiles, c.queryEpoch = moved, "", c.queryFiles[:last], c.queryEpoch+1
		if c.files[moved] != nil {
			c.files[moved].querySlot = slot
		}
	}
}

func (c *catalog) lockSymbols(ctx context.Context) error {
	if err := ctx.Err(); err != nil || c.mu.TryLock() {
		return err
	}
	timer := time.NewTicker(time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if c.mu.TryLock() {
				return nil
			}
		}
	}
}

func (c *catalog) symbolPage(ctx context.Context, cur *symbolCursor, rem int) ([]symbolFile, int, error) {
	if err := c.lockSymbols(ctx); err != nil {
		return nil, 0, err
	}
	defer c.mu.Unlock()
	if cur.epoch != c.queryEpoch {
		if c.traceHook != nil && c.traceHook.onEvent != nil {
			c.traceHook.onEvent(catalogTraceEvent{Op: "symPage", OK: false})
		}
		return nil, 0, index.ErrQueryChanged
	}
	pageSize := workspaceSymbolPageSize
	if c.traceHook != nil && c.traceHook.symPageSize > 0 {
		pageSize = c.traceHook.symPageSize
	}
	page := make([]symbolFile, 0, pageSize)
	work := 0
	for cur.next < cur.end && work < pageSize {
		if err := ctx.Err(); err != nil {
			return nil, work, err
		}
		if work >= rem {
			return nil, work, index.ErrQueryBudget
		}
		uri := c.queryFiles[cur.next]
		cur.next, work = cur.next+1, work+1
		if f := c.files[uri]; f != nil && !f.invalidated && !f.blocked && f.problem == "" && c.roots[f.root] != nil {
			page = append(page, symbolFile{uri, f.root, c.roots[f.root].epoch, catalogInput{f.stamp, f.hash}, f.symbols})
		}
	}
	if c.traceHook != nil && c.traceHook.onEvent != nil {
		c.traceHook.onEvent(catalogTraceEvent{Op: "symPage", OK: true})
	}
	return page, work, nil
}

func cmpSym(a, b symbolMatch) int {
	return cmp.Or(cmp.Compare(a.uri, b.uri), cmp.Compare(a.ordinal, b.ordinal))
}

func (c *catalog) workspaceSymbols(ctx context.Context, query string, maxWork int) ([]symbolInformation, []catalogProof, error) {
	if err := c.lockSymbols(ctx); err != nil {
		return nil, nil, err
	}
	cur := symbolCursor{end: len(c.queryFiles), epoch: c.queryEpoch}
	if c.traceHook != nil && c.traceHook.onEvent != nil {
		c.traceHook.onEvent(catalogTraceEvent{Op: "symStart", End: cur.end})
	}
	c.mu.Unlock()
	if maxWork <= 0 {
		return nil, nil, index.ErrQueryBudget
	}
	matches, scanned, rem := []symbolMatch{}, []symbolFile{}, maxWork
	for cur.next < cur.end {
		page, work, pErr := c.symbolPage(ctx, &cur, rem)
		rem -= work
		if pErr != nil {
			return nil, nil, pErr
		}
		for _, f := range page {
			scanned = append(scanned, symbolFile{uri: f.uri, root: f.root, epoch: f.epoch, input: f.input})
			for ord, sym := range f.symbols {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if rem <= 0 {
					return nil, nil, index.ErrQueryBudget
				}
				rem--
				if strings.Contains(sym.Name, query) {
					matches = append(matches, symbolMatch{sym, f.uri, ord, f.root, f.epoch, f.input})
					if len(matches) >= workspaceSymbolLimit*2 {
						slices.SortFunc(matches, cmpSym)
						matches = matches[:workspaceSymbolLimit]
					}
				}
			}
		}
		if c.traceHook != nil && c.traceHook.afterSymPage != nil {
			c.traceHook.afterSymPage(cur.next)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	items, proofs, err := buildSymbolResult(ctx, matches, scanned, cur.epoch, true)
	if err != nil {
		return nil, nil, err
	}
	if err := c.lockSymbols(ctx); err != nil {
		return nil, nil, err
	}
	ok := cur.epoch == c.queryEpoch && c.validLocked(proofs)
	if c.traceHook != nil && c.traceHook.onEvent != nil {
		seenURI := map[string]bool{}
		var matchURIs []string
		for _, m := range matches {
			u := string(m.uri)
			if !seenURI[u] {
				seenURI[u] = true
				matchURIs = append(matchURIs, u)
			}
		}
		slices.Sort(matchURIs)
		c.traceHook.onEvent(catalogTraceEvent{Op: "symFinish", OK: ok, MatchURIs: matchURIs})
	}
	c.mu.Unlock()
	if !ok {
		return nil, nil, index.ErrQueryChanged
	}
	return items, proofs, nil
}

func symbolResult(ctx context.Context, matches []symbolMatch) ([]symbolInformation, []catalogProof, error) {
	return buildSymbolResult(ctx, matches, nil, 0, false)
}

func buildSymbolResult(ctx context.Context, matches []symbolMatch, scanned []symbolFile, queryEpoch uint64, hasQueryEpoch bool) ([]symbolInformation, []catalogProof, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	slices.SortFunc(matches, cmpSym)
	if len(matches) > workspaceSymbolLimit {
		matches = matches[:workspaceSymbolLimit]
	}
	out := make([]symbolInformation, 0, len(matches))
	byRoot := map[string]*catalogProof{}
	record := func(root string, epoch uint64, uri source.URI, input catalogInput) error {
		p := byRoot[root]
		if p == nil {
			p = &catalogProof{root: root, epoch: epoch, files: map[source.URI]catalogInput{}}
			byRoot[root] = p
		}
		if p.epoch != epoch {
			return index.ErrQueryChanged
		}
		p.files[uri] = input
		return nil
	}
	for _, sf := range scanned {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := record(sf.root, sf.epoch, sf.uri, sf.input); err != nil {
			return nil, nil, err
		}
	}
	for _, m := range matches {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if err := record(m.root, m.epoch, m.uri, m.input); err != nil {
			return nil, nil, err
		}
		out = append(out, symbolInformation{
			Name:          m.symbol.Name,
			Kind:          m.symbol.Kind,
			Location:      m.symbol.Location,
			ContainerName: m.symbol.Container,
		})
	}
	outProofs := make([]catalogProof, 0, len(byRoot)+1)
	for _, p := range byRoot {
		if hasQueryEpoch {
			p.hasQueryEpoch, p.queryEpoch = true, queryEpoch
		}
		outProofs = append(outProofs, *p)
	}
	if hasQueryEpoch && len(outProofs) == 0 {
		outProofs = append(outProofs, catalogProof{hasQueryEpoch: true, queryEpoch: queryEpoch})
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	return out, outProofs, nil
}
