package lsp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func (s *session) queueRequest(m message) queuedRequest {
	q := queuedRequest{message: m, epoch: s.epoch, trace: s.tracer.Begin("request", m.Method, m.ID)}
	p, ok := unmarshal[docParams](m.Params)
	if !ok {
		return q
	}
	if m.Method == "codeAction/resolve" {
		q.input.uri = s.actions[p.Data.Token].uri
	} else {
		q.input.uri = p.TextDocument.URI
	}
	q.input.readOnly = q.input.uri != "" && slices.Contains([]string{
		"textDocument/hover", "textDocument/completion", "textDocument/documentSymbol",
		"textDocument/definition", "textDocument/references", "argo-workflows/explainAnalysis",
	}, m.Method)
	if !q.input.readOnly {
		return q
	}
	b, opened := s.buffers[q.input.uri]
	q.input.root = s.root(q.input.uri)
	q.input.override = s.override
	q.input.opened = opened
	q.input.revision = b.snapshot.Revision()
	q.input.version = b.version
	q.input.unavailable = b.unavailable
	s.catalog.locked(func() {
		q.input.rootState = s.catalog.roots[q.input.root]
		if q.input.rootState != nil {
			q.input.rootEpoch = q.input.rootState.inputEpoch
		}
	})
	return q
}

func (s *session) requestCurrent(q queuedRequest) bool {
	in := q.input
	if s.shutdown || (!in.readOnly && q.epoch != s.epoch) {
		return false
	}
	b, opened := s.buffers[in.uri]
	return !in.readOnly || (s.root(in.uri) == in.root && s.override == in.override && opened == in.opened &&
		(!opened || (b.snapshot.Revision() == in.revision && b.version == in.version && b.unavailable == in.unavailable)) &&
		lockVal(&s.catalog.mu, func() bool {
			r := s.catalog.roots[in.root]
			return r == in.rootState && (r == nil || r.inputEpoch == in.rootEpoch)
		}))
}

func diskFileUnchanged(path string, dp diskFileProof) bool {
	if !dp.exists {
		cur, err := os.Lstat(path)
		if !dp.unreadable {
			return os.IsNotExist(err)
		}
		if err != nil {
			return false
		}
		if !cur.Mode().IsRegular() {
			return true
		}
		_, rErr := workspace.ReadText(context.Background(), path)
		return rErr != nil
	}
	cur, err := os.Lstat(path)
	if err != nil || !cur.Mode().IsRegular() || cur.Size() != dp.size {
		return false
	}
	if dp.info != nil && (!os.SameFile(cur, dp.info) || !cur.ModTime().Equal(dp.info.ModTime())) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(cur, opened) || opened.Size() != dp.size {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, dp.size+1))
	if err != nil || n != dp.size {
		return false
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	if sum != dp.hash {
		return false
	}
	after, err := os.Lstat(path)
	return err == nil && after.Mode().IsRegular() && os.SameFile(opened, after)
}

func (s *session) proofsValid(proofs []catalogProof) bool {
	if !s.catalog.valid(proofs) {
		return false
	}
	for _, proof := range proofs {
		for uri, dep := range proof.buffers {
			b, opened := s.buffers[string(uri)]
			if !dep.opened {
				if opened {
					return false
				}
				continue
			}
			if !opened || (b.unavailable != "") != dep.unavailable || b.version != dep.version || b.snapshot.Revision() != dep.revision {
				return false
			}
		}
		for path, dp := range proof.diskFiles {
			if !diskFileUnchanged(path, dp) {
				return false
			}
		}
	}
	return true
}

func Serve(in io.Reader, out, log io.Writer, render ...RenderCommand) int {
	opts := Options{}
	if len(render) > 0 {
		opts.Render = render[0]
	}
	return ServeWithOptions(in, out, log, opts)
}

func ServeWithOptions(in io.Reader, out, log io.Writer, opts Options) int {
	if prev := debug.SetMemoryLimit(-1); !opts.InProcess && prev > 288*1024*1024 {
		debug.SetMemoryLimit(288 * 1024 * 1024)
		defer debug.SetMemoryLimit(prev)
	}
	if opts.Trace {
		log = worktrace.LockedWriter(log)
	} else {
		log = worktrace.Writer(log)
	}
	tracer, closeTrace := worktrace.New(log), func() {}
	if opts.Trace {
		tracer, closeTrace = worktrace.NewEnabled(log)
	}
	defer closeTrace()

	logger := opts.Logger
	if logger == nil {
		logger = applog.FromEnv(log)
	}
	slowThreshold := opts.SlowOpThreshold
	if slowThreshold == 0 {
		slowThreshold = defaultSlowOpThreshold
	}
	monitor := worktrace.NewMonitor(slowThreshold, logger, tracer)

	cat, err := newCatalogUnstarted(tracer, logger)
	if err != nil {
		fmt.Fprintln(log, "LSP catalog:", err)
		return 2
	}
	lifecycle := newLifecycleManager(logger, monitor, cat)
	if err := lifecycle.Start(context.Background()); err != nil {
		fmt.Fprintln(log, "LSP lifecycle:", err)
		return 2
	}
	if opts.traceHook != nil && opts.traceHook.onStart != nil {
		opts.traceHook.onStart(cat)
	}
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer closeCancel()
		_ = lifecycle.Close(closeCtx)
	}()

	s := session{
		out:     out,
		log:     log,
		tracer:  tracer,
		logger:  logger,
		render:  opts.Render,
		catalog: cat,
		buffers: map[string]buffer{},
		actions: map[string]pendingAction{},
		pending: map[string]bool{},
	}

	type input struct {
		message message
		err     error
	}
	incoming, stop, finished := make(chan input, 16), make(chan struct{}), make(chan workerResult, 16)
	defer close(stop)
	go func() {
		for r, err := bufio.NewReader(in), error(nil); err == nil; {
			var m message
			m, err = read(r)
			select {
			case incoming <- input{m, err}:
			case <-stop:
				return
			}
		}
	}()

	var bgCancel context.CancelFunc
	debounceTimer := time.NewTimer(time.Hour)
	debounceTimer.Stop()
	var debounceC <-chan time.Time
	var lanes [2]requestLane
	bgRun := false
	cleared := map[string]bool{}
	var due time.Time

	defer func() {
		debounceTimer.Stop()
		if bgCancel != nil {
			bgCancel()
		}
		for _, l := range lanes {
			if l.cancel != nil {
				l.cancel()
			}
		}
	}()

	emitTrace := func(ev schedulerTraceEvent) {
		if opts.traceHook != nil && opts.traceHook.onEvent != nil {
			opts.traceHook.onEvent(ev)
		}
	}
	parseWireOutcome := func(raw []byte) (string, int) {
		idx := bytes.Index(raw, []byte("\r\n\r\n"))
		if idx < 0 {
			return "result", 0
		}
		var env struct {
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw[idx+4:], &env); err == nil && env.Error != nil {
			return "error", env.Error.Code
		}
		return "result", 0
	}

	cancelQueued := func(q queuedRequest, code int, reason, out string) {
		if out == "cancelled" {
			q.trace.Cancel()
		}
		_ = s.failure(q.message.ID, code, reason)
		q.trace.Reply(out)
		q.trace.Finish(out)
	}
	cancelActive := func(l *requestLane, code int, reason string) {
		l.active.trace.Cancel()
		l.cancel()
		if !l.canceled {
			_ = s.failure(l.active.message.ID, code, reason)
			out := "cancelled"
			if code == -32801 {
				out = "stale"
			}
			l.active.trace.Reply(out)
			l.canceled = true
			l.cancelCode = code
		}
	}
	abort := func(code int, reason string, all bool) {
		for i := range lanes {
			if lanes[i].running && (all || !s.requestCurrent(*lanes[i].active)) {
				cancelActive(&lanes[i], code, reason)
			}
		}
		if bgRun {
			bgCancel()
		}
	}
	launch := func(req *queuedRequest, uris []string) {
		timeout := 5 * time.Second
		if req != nil && req.message.Method == "workspace/executeCommand" {
			timeout = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		var trace *worktrace.Span
		if req != nil {
			trace = req.trace
			ctx = applog.WithLogger(ctx, logger.With("method", req.message.Method))
		} else {
			trace = s.tracer.Begin("publication", "", nil)
			ctx = applog.WithLogger(ctx, logger.With("component", "publication"))
		}
		ctx = analysis.WithInvocation(workspace.WithSnapshotBudget(trace.Context(ctx), s.catalog.documents.OpenBytes()))
		st := s
		bg := req == nil
		laneID := -1
		st.ctx = ctx
		st.factInput = nil
		st.factBoundary = ""
		st.factMixed = false
		st.proofs = nil
		st.editConfiguration = nil
		st.pending = nil
		st.workspaces = map[workspaceKey]workspace.Workspace{}
		st.roots = slices.Clone(s.roots)
		st.buffers = maps.Clone(s.buffers)
		st.actions = maps.Clone(s.actions)

		if bg {
			bgRun, bgCancel = true, cancel
		} else {
			laneID = laneFor(req.message.Method)
			lanes[laneID].running = true
			lanes[laneID].canceled = false
			lanes[laneID].cancelCode = 0
			lanes[laneID].cancel = cancel
			lanes[laneID].active = req
		}

		go func() {
			opName := "publication"
			if req != nil {
				opName = req.message.Method
			}
			stopWatch := monitor.Start(ctx, opName)
			defer stopWatch()

			trace.Start()
			var output, logs bytes.Buffer
			st.out, st.log = &output, &logs
			send := func(r workerResult) bool {
				select {
				case finished <- r:
					return true
				case <-stop:
					return false
				}
			}
			var err error
			var proofs []catalogProof
			var facts *analysis.Facts
			if req != nil {
				st.method, st.focus = req.message.Method, req.input.uri
				_, _, err = st.handle(req.message)
				if opts.traceHook != nil {
					kind, code := parseWireOutcome(output.Bytes())
					emitTrace(schedulerTraceEvent{
						Op:     "execute",
						Method: req.message.Method,
						ID:     string(req.message.ID),
						URI:    req.input.uri,
						Lane:   laneID,
						Failed: kind == "error",
						Kind:   kind,
						Code:   code,
					})
					if opts.traceHook.beforeWorkerFinish != nil {
						opts.traceHook.beforeWorkerFinish(req.message.Method, string(req.message.ID))
					}
				}
			} else {
				var owned []string
				for _, uri := range uris {
					b, open := st.buffers[uri]
					name, pErr := filePath(uri)
					isOwned := open && st.root(uri) != "" && pErr == nil && (!workspace.HelmTemplate(st.root(uri), name) || !helmsource.HasActions(b.snapshot.Text()))
					if isOwned && filepath.Base(name) != ".argo-workflows-ls.yaml" && b.unavailable == "" {
						var oErr error
						isOwned, oErr = analysis.OwnsSnapshot(st.context(), b.snapshot)
						if oErr != nil {
							fmt.Fprintln(st.log, "diagnostic ownership unresolved:", uri, oErr)
						}
					}
					if isOwned {
						owned = append(owned, uri)
					} else {
						output.Reset()
						if err = st.publishDiagnostics(uri, []lspDiagnostic{}); err != nil || !send(workerResult{output: bytes.Clone(output.Bytes()), epoch: st.epoch, background: true, uri: uri, foreign: true}) {
							if err == nil {
								return
							}
							break
						}
					}
				}
				for i := 0; i < len(owned) && err == nil && ctx.Err() == nil; i++ {
					uri := owned[i]
					output.Reset()
					st.focus = uri
					st.method = ""
					st.workspaces = map[workspaceKey]workspace.Workspace{}
					st.proofs = nil
					st.localPublication = false
					if err = st.publish(uri); err == nil && ctx.Err() == nil {
						proofs = append(proofs, st.proofs...)
						if !send(workerResult{output: bytes.Clone(output.Bytes()), epoch: st.epoch, background: true, uri: uri, proofs: st.proofs, local: st.localPublication}) {
							return
						}
					}
				}
				output.Reset()
				st.proofs = proofs
			}
			if err == nil && st.factInput != nil && ctx.Err() == nil {
				facts = analysis.CaptureFacts(ctx, *st.factInput)
			}
			st.ctx, st.factInput, st.workspaces, st.buffers = nil, nil, nil, nil
			trace.Done()
			send(workerResult{
				output:     bytes.Clone(output.Bytes()),
				log:        logs.Bytes(),
				state:      st,
				facts:      facts,
				err:        err,
				canceled:   ctx.Err() != nil,
				epoch:      st.epoch,
				background: bg,
				final:      true,
				proofs:     st.proofs,
				lane:       laneID,
				trace:      trace,
			})
		}()
	}

	for {
		if !s.shutdown {
			for i := range lanes {
				for l := &lanes[i]; !l.running && len(l.queue) > 0; {
					q := l.queue[0]
					l.queue = l.queue[1:]
					if !s.requestCurrent(q) {
						cancelQueued(q, -32801, "input changed before request execution", "stale")
						emitTrace(schedulerTraceEvent{
							Op:       "dispatch",
							Method:   q.message.Method,
							ID:       string(q.message.ID),
							URI:      q.input.uri,
							Lane:     i,
							Launched: false,
							Kind:     "error",
							Code:     -32801,
						})
					} else {
						launch(&q, nil)
						emitTrace(schedulerTraceEvent{
							Op:       "dispatch",
							Method:   q.message.Method,
							ID:       string(q.message.ID),
							URI:      q.input.uri,
							Lane:     i,
							Launched: true,
						})
						break
					}
				}
			}
			if !bgRun && len(s.pending) > 0 && !due.IsZero() && !time.Now().Before(due) {
				due = time.Time{}
				launch(nil, slices.Sorted(maps.Keys(s.pending)))
			}
		}
		debounceTimer.Stop()
		debounceC = nil
		if !s.shutdown && !bgRun && len(s.pending) > 0 && !due.IsZero() {
			debounceTimer.Reset(max(0, time.Until(due)))
			debounceC = debounceTimer.C
		}
		select {
		case in := <-incoming:
			if in.err != nil {
				if in.err != io.EOF {
					fmt.Fprintln(log, "LSP transport:", in.err)
					logger.Warn("LSP transport error", "error", in.err)
				}
				abort(-32800, "transport closed", true)
				return 2
			}
			m := in.message
			switch {
			case m.Method == "$/cancelRequest":
				if p, ok := unmarshal[struct{ ID json.RawMessage }](m.Params); ok {
					for i := range lanes {
						l := &lanes[i]
						if l.active != nil && bytes.Equal(l.active.message.ID, p.ID) && !l.canceled {
							cancelActive(l, -32800, "request cancelled")
							emitTrace(schedulerTraceEvent{
								Op:     "cancel",
								Method: l.active.message.Method,
								ID:     string(l.active.message.ID),
								URI:    l.active.input.uri,
								Lane:   i,
								Kind:   "error",
								Code:   -32800,
							})
						}
						l.queue = slices.DeleteFunc(l.queue, func(q queuedRequest) bool {
							match := bytes.Equal(q.message.ID, p.ID)
							if match {
								cancelQueued(q, -32800, "request cancelled", "cancelled")
							}
							return match
						})
					}
				}
				continue
			case m.Method == "":
				continue
			case len(m.ID) > 0 && m.Method != "initialize" && m.Method != "shutdown":
				l := &lanes[laneFor(m.Method)]
				if s.shutdown || len(l.queue) >= 8 {
					code, reason := -32803, "request queue is full"
					if s.shutdown {
						code, reason = -32600, "server is shutting down"
					}
					q := s.queueRequest(m)
					cancelQueued(q, code, reason, "refused")
					emitTrace(schedulerTraceEvent{
						Op:       "enqueue",
						Method:   m.Method,
						ID:       string(m.ID),
						URI:      q.input.uri,
						Lane:     laneFor(m.Method),
						Accepted: false,
						Kind:     "error",
						Code:     code,
					})
				} else {
					q := s.queueRequest(m)
					l.queue = append(l.queue, q)
					emitTrace(schedulerTraceEvent{
						Op:       "enqueue",
						Method:   m.Method,
						ID:       string(m.ID),
						URI:      q.input.uri,
						Lane:     laneFor(m.Method),
						Accepted: true,
					})
				}
				continue
			case m.Method == "shutdown":
				abort(-32800, "server is shutting down", true)
				for i := range lanes {
					for _, q := range lanes[i].queue {
						cancelQueued(q, -32800, "server is shutting down", "cancelled")
					}
					lanes[i].queue = nil
				}
				s.pending = map[string]bool{}
			}
			epoch, trace := s.epoch, s.tracer.Begin("input", m.Method, m.ID)
			trace.Start()
			s.ctx = applog.WithLogger(trace.Context(context.Background()), logger.With("method", m.Method))
			done, code, err := s.accept(m)
			s.ctx = nil
			trace.Done()
			if len(m.ID) > 0 {
				trace.Reply("delivered")
			}
			trace.Finish("accepted")
			if err != nil || done {
				if err != nil {
					fmt.Fprintln(log, "LSP:", err)
					logger.Error("LSP input error", "method", m.Method, "error", err)
					return 2
				}
				abort(-32800, "server exiting", true)
				return code
			}
			if epoch != s.epoch {
				clear(cleared)
				abort(-32801, "input changed during request", false)
				due = time.Now().Add(120 * time.Millisecond)
			}
			if opts.traceHook != nil {
				switch m.Method {
				case "textDocument/didOpen":
					if p, ok := unmarshal[docParams](m.Params); ok {
						b := s.buffers[p.TextDocument.URI]
						emitTrace(schedulerTraceEvent{
							Op:          "open",
							Method:      m.Method,
							URI:         p.TextDocument.URI,
							Epoch:       s.epoch,
							Version:     b.version,
							Unavailable: b.unavailable != "",
							OverBudget:  b.unavailable != "",
						})
					}
				case "textDocument/didChange":
					if p, ok := unmarshal[struct {
						TextDocument struct {
							URI     string `json:"uri"`
							Version int32  `json:"version"`
						} `json:"textDocument"`
						ContentChanges []struct {
							Range any    `json:"range"`
							Text  string `json:"text"`
						} `json:"contentChanges"`
					}](m.Params); ok {
						b := s.buffers[p.TextDocument.URI]
						if len(p.ContentChanges) == 0 {
							emitTrace(schedulerTraceEvent{
								Op:          "emptyChange",
								Method:      m.Method,
								URI:         p.TextDocument.URI,
								Epoch:       s.epoch,
								Version:     b.version,
								Unavailable: b.unavailable != "",
								EmptyChange: true,
							})
						} else {
							whole := len(p.ContentChanges) == 1 && p.ContentChanges[0].Range == nil
							emitTrace(schedulerTraceEvent{
								Op:          "change",
								Method:      m.Method,
								URI:         p.TextDocument.URI,
								Epoch:       s.epoch,
								Version:     b.version,
								Unavailable: b.unavailable != "",
								WholeChange: whole,
								OverBudget:  b.unavailable != "" && whole,
							})
						}
					}
				case "textDocument/didClose":
					if p, ok := unmarshal[docParams](m.Params); ok {
						emitTrace(schedulerTraceEvent{
							Op:     "close",
							Method: m.Method,
							URI:    p.TextDocument.URI,
							Epoch:  s.epoch,
						})
					}
				case "shutdown":
					emitTrace(schedulerTraceEvent{
						Op:     "shutdown",
						Method: m.Method,
						Epoch:  s.epoch,
					})
				}
			}
		case res := <-finished:
			if len(res.log) > 0 {
				_, _ = log.Write(res.log)
			}
			if res.background && !res.final {
				if !s.shutdown && res.epoch == s.epoch && s.proofsValid(res.proofs) {
					if _, err := out.Write(res.output); err != nil {
						return 2
					}
					keep := false
					s.catalog.locked(func() {
						if f := s.catalog.files[source.URI(res.uri)]; f != nil && f.opened {
							ready := s.catalog.scopeReadyLocked(s.catalog.roots[f.root], f.target.ID)
							f.awaiting, keep = res.local && !ready, res.local && ready
						}
					})
					if !keep {
						delete(s.pending, res.uri)
					}
					if res.foreign {
						cleared[res.uri] = true
					}
				}
				continue
			}
			var lane *requestLane
			if res.background {
				bgCancel()
				bgRun = false
			} else {
				lane = &lanes[res.lane]
				lane.cancel()
				lane.running = false
			}
			sameEp := res.epoch == s.epoch
			cur := res.epoch == s.epoch && !s.shutdown
			valid := s.proofsValid(res.proofs)
			var editErr error
			if lane != nil {
				cur = s.requestCurrent(*lane.active)
			}
			if lane != nil && cur && valid && !res.canceled && !lane.canceled && res.err == nil && res.state.editConfiguration != nil {
				ctx, cancel := context.WithTimeout(res.trace.Context(s.catalog.ctx), 5*time.Second)
				editErr = s.checkEditConfiguration(ctx, res.state.editConfiguration)
				cancel()
				cur = s.requestCurrent(*lane.active)
				valid = editErr == nil && s.proofsValid(res.proofs)
			}
			outcome := "discarded"
			var finishKind string
			var finishCode int
			finishDelivered := false
			finishAborted := lane != nil && lane.canceled
			if finishAborted {
				finishKind, finishCode = "error", lane.cancelCode
			}
			if cur && valid && !res.canceled && (lane == nil || !lane.canceled) {
				outcome = "delivered"
				finishDelivered = true
				if res.err != nil {
					fmt.Fprintln(log, "LSP worker:", res.err)
					logger.Error("LSP worker error", "error", res.err)
					return 2
				}
				if !res.background {
					finishKind, finishCode = parseWireOutcome(res.output)
					if _, err := out.Write(res.output); err != nil {
						return 2
					}
					res.trace.Reply("delivered")
					if editMethod(lane.active.message.Method) {
						s.actions, s.actionSequence = res.state.actions, res.state.actionSequence
					}
				}
				if sameEp && res.facts != nil {
					s.catalog.retainFacts(res.facts, res.proofs)
				}
			} else if lane != nil && !lane.canceled {
				stale := !cur || !valid
				if stale {
					outcome = "stale"
					finishKind, finishCode = "error", -32801
				} else {
					outcome = "cancelled"
					finishKind, finishCode = "error", -32800
				}
				if editErr != nil {
					_ = s.failureError(lane.active.message.ID, -32801, lane.active.message.Method, editErr)
				} else if stale {
					_ = s.failure(lane.active.message.ID, -32801, "workspace input changed during request")
				} else {
					_ = s.failure(lane.active.message.ID, -32800, "request timed out or cancelled")
				}
				res.trace.Reply(outcome)
			}
			if lane != nil && opts.traceHook != nil {
				emitTrace(schedulerTraceEvent{
					Op:                  "finish",
					Method:              lane.active.message.Method,
					ID:                  string(lane.active.message.ID),
					URI:                 lane.active.input.uri,
					Lane:                res.lane,
					Epoch:               s.epoch,
					Delivered:           finishDelivered,
					AbortedBeforeFinish: finishAborted,
					Kind:                finishKind,
					Code:                finishCode,
				})
			}
			if res.background && cur && res.canceled {
				for uri := range s.pending {
					if err := s.publishDiagnostics(uri, []lspDiagnostic{analysisStatus("WF_ANALYSIS_INCOMPLETE", "analysis deadline exceeded")}); err != nil {
						return 2
					}
					delete(s.pending, uri)
				}
			}
			if lane != nil {
				lane.active = nil
			}
			res.trace.Finish(outcome)
			if !s.shutdown && len(s.pending) > 0 && due.IsZero() {
				due = time.Now().Add(120 * time.Millisecond)
			}
		case <-s.catalog.events:
			var uris, lines []string
			s.catalog.locked(func() {
				uris = slices.Sorted(maps.Keys(s.catalog.publications))
				lines = slices.Collect(maps.Values(s.catalog.logs))
				s.catalog.publications = map[string]bool{}
				s.catalog.logs = map[string]string{}
			})
			for _, line := range lines {
				fmt.Fprintln(log, line)
			}
			if !s.shutdown && len(uris) > 0 {
				for _, u := range uris {
					if _, ok := s.buffers[u]; ok && !cleared[u] {
						s.pending[u] = true
					}
				}
				if due.IsZero() {
					due = time.Now().Add(120 * time.Millisecond)
				}
			}
		case <-debounceC:
		}
	}
}
