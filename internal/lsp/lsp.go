// Package lsp owns stdio framing and adapts standard LSP messages to immutable inputs.
package lsp

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	protocol "github.com/tliron/glsp/protocol_3_16"
)

const (
	explainCommand, referenceCandidateCommand, referenceCandidateActionKind, referenceCandidateRequestPrefix = "argo-workflows.explainAnalysis", "argo-workflows.openReferenceCandidate", "source.openReferenceCandidate", "argo-workflows-candidate:"
	catalogTextLimit, workspaceSymbolWorkLimit, workspaceSymbolLimit, workspaceSymbolPageSize                = 128 * 1024 * 1024, 1100000, 20000, 64
)

type (
	M             = map[string]any
	RenderCommand func(context.Context, workspace.RenderRequest) (M, error)
	Options       struct {
		Render           RenderCommand
		Trace, InProcess bool
	}
	message struct {
		JSONRPC, Method           string
		ID, Params, Result, Error json.RawMessage
	}
	docParams struct {
		TextDocument struct{ URI string }
		Data         struct{ Token string }
		Position     *analysis.Position
		Range        analysis.Range
		NewName      string
		Context      struct {
			Only               []string
			IncludeDeclaration bool
		}
	}
	buffer struct {
		snapshot    source.Snapshot
		version     int32
		unavailable string
	}
	workspaceKey struct{ root, scope string }
	lspErr       struct{ err error }
	rpcErr       struct {
		code int
		op   string
		err  error
		ref  bool
	}
	requestLane struct {
		cancel            context.CancelFunc
		active            *queuedRequest
		running, canceled bool
		queue             []queuedRequest
	}
	requestInput struct {
		uri, root, override, unavailable string
		readOnly, opened                 bool
		revision                         source.Revision
		version                          int32
		rootState                        *catalogRoot
		rootEpoch                        uint64
	}
	queuedRequest struct {
		message message
		epoch   uint64
		input   requestInput
		trace   *worktrace.Span
	}
	workerResult struct {
		output, log                                 []byte
		state                                       session
		err                                         error
		canceled, background, foreign, final, local bool
		epoch                                       uint64
		uri                                         string
		proofs                                      []catalogProof
		facts                                       *analysis.Facts
		lane                                        int
		trace                                       *worktrace.Span
	}
	pendingAction struct {
		uri, title, version, fingerprint, scope string
		epoch                                   uint64
		revision                                source.Revision
		plan                                    edit.Plan
		local                                   bool
	}
	editConfiguration   struct{ root, override, identity string }
	explanationArgument struct {
		URI       string             `json:"uri"`
		Version   int32              `json:"version"`
		Epoch     uint64             `json:"epoch"`
		RootEpoch uint64             `json:"rootEpoch"`
		Position  *analysis.Position `json:"position,omitempty"`
	}
	referenceCandidateTarget struct {
		Key      string            `json:"key"`
		Symbol   string            `json:"symbol"`
		Revision source.Revision   `json:"revision"`
		SHA256   string            `json:"sha256"`
		Location analysis.Location `json:"location"`
	}
	referenceCandidateArgument struct {
		explanationArgument
		Revision          source.Revision          `json:"revision"`
		Root              string                   `json:"root"`
		Scope             string                   `json:"scope"`
		ConfigurationHash string                   `json:"configurationHash"`
		Target            referenceCandidateTarget `json:"target"`
	}
	renderArgument struct {
		explanationArgument
		Root            string          `json:"root"`
		Revision        source.Revision `json:"revision"`
		Profile         string          `json:"profile"`
		RequestIdentity string          `json:"requestIdentity"`
	}
	referenceCandidateSet struct {
		explanation *analysis.ReferenceCandidateExplanation
		targets     []referenceCandidateTarget
	}
	session struct {
		tracer                                                                                                                                            *worktrace.Tracer
		explainActionAllowed, candidateActionAllowed, showDocument, callerDefinitions, localPublication, factMixed, initialized, shutdown, versionedEdits bool
		explainPosition                                                                                                                                   *analysis.Position
		render                                                                                                                                            RenderCommand
		catalog                                                                                                                                           *catalog
		focus, method, factBoundary, override                                                                                                             string
		proofs                                                                                                                                            []catalogProof
		editConfiguration                                                                                                                                 *editConfiguration
		factInput                                                                                                                                         *workspace.Workspace
		workspaces                                                                                                                                        map[workspaceKey]workspace.Workspace
		ctx                                                                                                                                               context.Context
		pending                                                                                                                                           map[string]bool
		out, log                                                                                                                                          io.Writer
		roots                                                                                                                                             []string
		buffers                                                                                                                                           map[string]buffer
		epoch, actionSequence                                                                                                                             uint64
		actions                                                                                                                                           map[string]pendingAction
	}
	catalogReadiness struct {
		root             *catalogRoot
		target           string
		unready, pending bool
	}
	catalogRoot struct {
		header                                                           workspace.Workspace
		override, identity, problem, scanProblem, unavailable, lastState string
		membership                                                       shared.Membership
		scanPass                                                         shared.ScanPass
		epoch, inputEpoch, pass, scanEpoch, reads, bytes, parses         uint64
		scanner                                                          *shared.Scanner
		priority                                                         map[string]bool
		done, complete, reported                                         bool
		nextPass, checked, reportedAt                                    time.Time
		overlay                                                          *string
		headerReady                                                      chan struct{}
		known, unknown, pending                                          int
		unready, members                                                 map[string]int
	}
	catalogFile struct {
		root, config, problem                                   string
		target                                                  workspace.Target
		seen                                                    shared.Observation
		stamp                                                   uint64
		revision                                                source.Revision
		hash, observedHash                                      [32]byte
		observed, opened, blocked, invalidated, owned, awaiting bool
		symbols                                                 []analysis.DomainSymbol
		symbolBytes, querySlot                                  int
		readiness                                               catalogReadiness
	}
	catalog struct {
		tracer                   *worktrace.Tracer
		mu                       sync.Mutex
		ctx                      context.Context
		cancel                   context.CancelFunc
		documents                *shared.Documents
		index                    *index.Index
		facts                    analysis.FactStore
		queue                    *shared.WorkQueue
		roots                    map[string]*catalogRoot
		files                    map[source.URI]*catalogFile
		reading                  map[source.URI]chan struct{}
		queryFiles               []source.URI
		queryEpoch               uint64
		events, discoverWake     chan struct{}
		publications             map[string]bool
		logs                     map[string]string
		symbolBytes, symbolCount int
	}
	catalogInput struct {
		stamp uint64
		hash  [32]byte
	}
	catalogProof struct {
		root     string
		epoch    uint64
		states   map[index.Scope]uint64
		files    map[source.URI]catalogInput
		repaired bool
	}
	catalogSnapshot struct {
		source.Snapshot
		input             catalogInput
		changed, repaired bool
	}
	symbolCursor struct {
		next, end int
		epoch     uint64
	}
	symbolFile struct {
		uri     source.URI
		root    string
		epoch   uint64
		input   catalogInput
		symbols []analysis.DomainSymbol
	}
	symbolMatch struct {
		symbol  analysis.DomainSymbol
		uri     source.URI
		ordinal int
		root    string
		epoch   uint64
		input   catalogInput
	}
)

var filePath, errStop = fileuri.Path, errors.New("")

func pick[T any](c bool, a, b T) T { return map[bool]T{true: a, false: b}[c] }
func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func each[T any](s []T, fn func(T)) {
	for _, v := range s {
		fn(v)
	}
}
func eachMap[K comparable, V any](m map[K]V, fn func(K, V)) {
	for k, v := range m {
		fn(k, v)
	}
}
func addIf[T any](s *[]T, ok bool, v ...T)                    { doIf(ok, func() { *s = append(*s, v...) }) }
func putIf[K comparable, V any](m map[K]V, k K, v V, ok bool) { doIf(ok, func() { m[k] = v }) }
func setIf[T any](p *T, ok bool, v T)                         { doIf(ok, func() { *p = v }) }
func set2[A, B any](p *A, q *B, ok bool, a A, b B)            { doIf(ok, func() { *p, *q = a, b }) }
func delKey[K comparable, V any](m map[K]V, k K, ok bool)     { doIf(ok, func() { delete(m, k) }) }
func do1[A any](ok bool, f func(A), a A)                      { doIf(ok, func() { f(a) }) }
func do2[A, B any](ok bool, f func(A, B), a A, b B)           { doIf(ok, func() { f(a, b) }) }
func lcheck(e error)                                          { doIf(e != nil, func() { panic(lspErr{e}) }) }
func lmust[T any](v T, e error) T                             { lcheck(e); return v }
func lreq(ok bool, e error)                                   { doIf(!ok, func() { panic(lspErr{e}) }) }
func lstop(ok bool)                                           { doIf(ok, func() { panic(lspErr{errStop}) }) }
func lreqf(ok bool, f string, a ...any)                       { doIf(!ok, func() { panic(lspErr{fmt.Errorf(f, a...)}) }) }
func unmarshal[T any](b []byte) (v T, ok bool)                { return v, json.Unmarshal(b, &v) == nil }
func failRPC(c int, m string)                                 { panic(rpcErr{code: c, err: errors.New(m)}) }
func failIf(ok bool, c int, m string)                         { doIf(ok, func() { failRPC(c, m) }) }
func failErr(c int, e error)                                  { doIf(e != nil, func() { panic(rpcErr{code: c, err: e}) }) }
func failRef(c int, op string, e error)                       { doIf(e != nil, func() { panic(rpcErr{c, op, e, true}) }) }
func failRefIf(ok bool, c int, op string, e error)            { doIf(ok, func() { failRef(c, op, e) }) }
func rpc32602[T any](v T, e error) T                          { failErr(-32602, e); return v }
func rpc32801[T any](v T, e error) T                          { failErr(-32801, e); return v }
func rpc32803[T any](v T, e error) T                          { failErr(-32803, e); return v }
func ref32602[T any](v T, e error) T                          { failRef(-32602, "", e); return v }
func ref32803[T any](v T, e error) T                          { failRef(-32803, "", e); return v }
func refExplain[T any](v T, e error) T                        { failRef(-32803, "explainAnalysis", e); return v }
func (s *session) context() context.Context                   { return pick(s.ctx != nil, s.ctx, context.Background()) }
func (s *session) root(u string) string                       { return bestRoot(s.roots, u) }
func (s *session) notify(m string, p any) error {
	return s.write(M{"jsonrpc": "2.0", "method": m, "params": p})
}
func (s *session) showMsg(t int, m string) error {
	return s.notify("window/showMessage", M{"type": t, "message": m})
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
func (c *catalog) complete(j shared.WorkTicket) {
	c.locked(func() { c.queue.Complete(j); c.refreshReadiness(j.URI) })
}
func (c *catalog) retainFacts(f *analysis.Facts, p []catalogProof) {
	c.locked(func() { do1(c.validLocked(p), c.facts.Store, f) })
}
func (r *catalogRoot) notifyHeader() {
	doIf(r.headerReady != nil, func() { close(r.headerReady); r.headerReady = nil })
}
func lockVal[T any](mu *sync.Mutex, fn func() T) T { mu.Lock(); defer mu.Unlock(); return fn() }
func shaHex(s string) string                       { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func decodeParam[T any](raw json.RawMessage, ref bool) (v T) {
	e := json.Unmarshal(raw, &v)
	doIf(e != nil, func() { panic(rpcErr{code: -32602, err: e, ref: ref}) })
	return v
}
func lcatch(errp *error) {
	if r := recover(); r != nil {
		e, ok := r.(lspErr)
		doIf(!ok, func() { panic(r) })
		setIf(errp, errp != nil && e.err != errStop, e.err)
	}
}
func toPos(p *analysis.Position) source.Position {
	p = cmp.Or(p, &analysis.Position{})
	return source.Position{Line: p.Line, UTF16Column: p.Character}
}
func insideDir(r, n string) bool {
	rel, err := filepath.Rel(r, n)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
func bestRoot(roots []string, uri string) (best string) {
	if name, err := filePath(uri); err == nil {
		each(roots, func(r string) { setIf(&best, insideDir(r, name) && len(r) > len(best), r) })
	}
	return best
}
func editMethod(m string) bool {
	return slices.Contains([]string{"textDocument/codeAction", "codeAction/resolve", "textDocument/prepareRename", "textDocument/rename"}, m)
}
func laneFor(m string) int {
	return pick(slices.Contains([]string{"textDocument/hover", "textDocument/completion", "textDocument/documentSymbol"}, m), 0, 1)
}
func scopeWorkspace(w workspace.Workspace, t string) workspace.Workspace {
	w.Documents = slices.DeleteFunc(slices.Clone(w.Documents), func(d workspace.Document) bool { return d.Target.ID != t })
	return w
}
func analysisStatus(code, reason string) M {
	return M{"range": analysis.Range{}, "code": code, "source": "argo-workflows", "severity": 2, "message": pick(strings.Contains(reason, "deadline exceeded"), "Analysis timed out: "+reason+". Save the document to retry; check the language server log if this persists.", "Analysis did not complete: "+reason+". Correct the input or configuration to retry.")}
}
func cmdAction(t, k, c string, a any) M {
	return M{"title": t, "kind": k, "command": M{"title": t, "command": c, "arguments": []any{a}}}
}
func catalogIdentity(h workspace.Workspace, o string) string {
	d, _ := json.Marshal([]any{h.Config, h.Targets, o})
	return string(d)
}
func wakeChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
func read(r *bufio.Reader) (m message, err error) {
	defer lcatch(&err)
	length, size := -1, 0
	for {
		line := lmust(r.ReadString('\n'))
		size += len(line)
		lreqf(size <= 8192, "header exceeds limit")
		if line == "\r\n" {
			break
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		lreqf(ok, "invalid header")
		doIf(strings.EqualFold(k, "Content-Length"), func() {
			lreqf(length == -1, "duplicate Content-Length")
			length = lmust(strconv.Atoi(strings.TrimSpace(v)))
		})
	}
	lreqf(length >= 0 && length <= 10*1024*1024, "invalid Content-Length")
	data := make([]byte, length)
	lmust(io.ReadFull(r, data))
	lcheck(json.Unmarshal(data, &m))
	lreqf(m.JSONRPC == "2.0", "invalid JSON-RPC request")
	if m.Method != "" {
		lreqf(len(m.Result) == 0 && len(m.Error) == 0, "invalid JSON-RPC request")
		return m, nil
	}
	fields, id := map[string]json.RawMessage(nil), ""
	_ = json.Unmarshal(data, &fields)
	_, has := fields["method"]
	lreqf(!has && len(m.Params) == 0 && json.Unmarshal(m.ID, &id) == nil && (strings.HasPrefix(id, "argo-workflows-render:") || strings.HasPrefix(id, referenceCandidateRequestPrefix)) && (len(m.Result) == 0) != (len(m.Error) == 0), "invalid JSON-RPC response")
	doIf(len(m.Error) > 0, func() {
		f, ok := unmarshal[struct {
			Code    *int
			Message *string
		}](m.Error)
		lreqf(ok && f.Code != nil && f.Message != nil, "invalid JSON-RPC response error")
	})
	return m, nil
}
func (s *session) write(value any) (err error) {
	defer lcatch(&err)
	data := lmust(json.Marshal(value))
	lreqf(len(data) <= 10*1024*1024, "output exceeds limit")
	_, err = fmt.Fprintf(s.out, "Content-Length: %d\r\n\r\n%s", len(data), data)
	return err
}
func (s *session) finishCommand(id json.RawMessage, result any, msg, showID, showURI string, sel any) (err error) {
	defer lcatch(&err)
	lcheck(s.reply(id, result))
	lcheck(s.showMsg(3, msg))
	lstop(!s.showDocument || showURI == "")
	params := M{"uri": showURI, "external": false, "takeFocus": true}
	putIf(params, "selection", sel, sel != nil)
	return s.write(M{"jsonrpc": "2.0", "id": showID, "method": "window/showDocument", "params": params})
}
func (s *session) reply(id json.RawMessage, result any) error {
	if actions, ok := result.([]M); s.method == "textDocument/codeAction" && ok {
		if s.candidateActionAllowed && s.explainPosition != nil {
			if doc, header, err := s.referenceCandidateInput(s.focus); err == nil {
				res, err := s.collectReferenceCandidates(doc, header, s.explainPosition)
				if err != nil {
					return s.referenceCandidateFailure(id, err)
				}
				doIf(res != nil, func() {
					b, root, cfgHash := s.buffers[s.focus], s.root(s.focus), shaHex(catalogIdentity(header, s.override))
					epoch, _ := s.rootEpochs(s.focus)
					for i, item := range res.explanation.Items {
						actions = append(actions, cmdAction("Argo Workflows: open candidate "+candDesc(root, item)+" (binding unproven)", referenceCandidateActionKind, referenceCandidateCommand, referenceCandidateArgument{explanationArgument{s.focus, b.version, s.epoch, epoch, s.explainPosition}, b.snapshot.Revision(), root, doc.Target.ID, cfgHash, res.targets[i]}))
					}
				})
			}
		}
		if b, opened := s.buffers[s.focus]; s.explainActionAllowed && opened && s.root(s.focus) != "" {
			if name, _ := filePath(s.focus); filepath.Base(name) != ".argo-workflows-ls.yaml" {
				epoch, _ := s.rootEpochs(s.focus)
				actions = append(actions, cmdAction("Argo Workflows: explain current analysis", "source.explainAnalysis", explainCommand, explanationArgument{s.focus, b.version, s.epoch, epoch, s.explainPosition}))
			}
		}
		result = actions
	}
	return s.write(M{"jsonrpc": "2.0", "id": id, "result": result})
}
func (s *session) replyEdit(id json.RawMessage, w workspace.Workspace, result any) error {
	s.editConfiguration = &editConfiguration{w.Root, s.override, catalogIdentity(w, s.override)}
	return s.reply(id, result)
}
func operationRefusal(op string, err error) analysis.OperationAvailability {
	r := (*analysis.Refusal)(nil)
	doIf(!errors.As(err, &r), func() { r = analysis.Refuse("SAFETY_UNPROVEN", err.Error()) })
	return analysis.OperationAvailability{Operation: op, Refusal: r}
}
func (s *session) failureError(id json.RawMessage, code int, op string, err error) (out error) {
	defer lcatch(&out)
	lstop(len(id) == 0)
	return s.write(M{"jsonrpc": "2.0", "id": id, "error": M{"code": code, "message": err.Error(), "data": operationRefusal(op, err)}})
}
func (s *session) failure(id json.RawMessage, code int, text string) (out error) {
	defer lcatch(&out)
	if code == -32801 || code == -32800 {
		return s.failureError(id, code, s.method, analysis.Refuse(pick(code == -32801, "STALE_INPUT", "CANCELLED"), text))
	}
	lstop(len(id) == 0)
	return s.write(M{"jsonrpc": "2.0", "id": id, "error": M{"code": code, "message": text}})
}
func (s *session) rootEpochs(uri string) (ep, inEp uint64) {
	s.catalog.locked(func() {
		doIf(s.catalog.roots[s.root(uri)] != nil, func() { r := s.catalog.roots[s.root(uri)]; ep, inEp = r.epoch, r.inputEpoch })
	})
	return ep, inEp
}
func (s *session) configOverlay(root string) (uri string, overlay *string, unavail string, err error) {
	if uri, err = fileuri.FromPath(filepath.Join(root, ".argo-workflows-ls.yaml")); err == nil {
		if b, ok := s.buffers[uri]; ok {
			t := b.snapshot.Text()
			overlay, unavail = &t, b.unavailable
		}
	}
	return uri, overlay, unavail, err
}
func (s *session) workspace(root, selected string) (w workspace.Workspace, err error) {
	defer lcatch(&err)
	if cached, ok := s.workspaces[workspaceKey{root, selected}]; ok && s.context().Err() == nil {
		return cached, nil
	}
	reverse, focus := s.method == "textDocument/references" || editMethod(s.method) || s.callerDefinitions, s.focus
	p, e := filePath(focus)
	setIf(&focus, e == nil && filepath.Base(p) == ".argo-workflows-ls.yaml", "")
	w, proof, wErr := s.catalog.workspace(s.context(), root, selected, focus, reverse, focus == "", s.method == "textDocument/codeAction" || s.method == "codeAction/resolve")
	lcheck(wErr)
	s.proofs = append(s.proofs, proof)
	doIf(s.context().Err() == nil && s.workspaces != nil, func() {
		s.workspaces[workspaceKey{root, selected}] = w
		if boundary := analysis.FactBoundary(w); boundary == "" || s.factBoundary != "" && s.factBoundary != boundary {
			s.factMixed, s.factInput = true, nil
		} else if !s.factMixed && s.factInput == nil {
			s.catalog.facts.Restore(s.context(), w)
			s.factBoundary, s.factInput = boundary, &w
		}
	})
	return w, nil
}
func (s *session) documentWorkspace(uri, scope string) (w workspace.Workspace, err error) {
	defer lcatch(&err)
	root := s.root(uri)
	lreqf(root != "", "document is outside workspace")
	if scope != "opened:"+uri {
		return s.workspace(root, scope)
	}
	w = lmust(s.workspace(root, ""))
	i := slices.IndexFunc(w.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri && d.Target.Scope == scope })
	lreqf(i >= 0, "document scope changed")
	return scopeWorkspace(w, w.Documents[i].Target.ID), nil
}
func (s *session) publishDiagnostics(uri string, diags []M) error {
	params := M{"uri": uri, "diagnostics": diags}
	b, ok := s.buffers[uri]
	putIf(params, "version", any(b.version), ok)
	return s.notify("textDocument/publishDiagnostics", params)
}
func (s *session) publishAll() (err error) {
	defer lcatch(&err)
	eachMap(s.buffers, func(u string, _ buffer) { lcheck(s.publish(u)) })
	return nil
}
func (s *session) publish(uri string) error {
	if s.pending != nil {
		s.pending[uri] = true
		return nil
	}
	b, opened := s.buffers[uri]
	root := s.root(uri)
	if unavail := opened && b.unavailable != ""; unavail || root == "" {
		fmt.Fprintln(s.log, pick(unavail, b.unavailable, "document is outside workspace roots"))
		return s.publishDiagnostics(uri, pick(unavail, []M{analysisStatus("WF_ANALYSIS_UNAVAILABLE", b.unavailable)}, []M{}))
	}
	if cfgPath, err := filePath(uri); err == nil && filepath.Base(cfgPath) == ".argo-workflows-ls.yaml" {
		overlay, diags := (*string)(nil), []M{}
		doIf(opened, func() { t := b.snapshot.Text(); overlay = &t })
		if _, err := workspace.Describe(s.context(), filepath.Dir(cfgPath), s.override, overlay); err != nil {
			diags = []M{{"range": analysis.Range{}, "code": "WF_CONFIGURATION_ERROR", "source": "argo-workflows", "severity": 1, "message": err.Error()}}
		}
		return s.publishDiagnostics(uri, diags)
	}
	doc, err := s.bufferDocument(uri)
	if err != nil {
		return s.publishDiagnostics(uri, []M{analysisStatus("WF_ANALYSIS_UNAVAILABLE", err.Error())})
	}
	ctx, cancel := context.WithTimeout(analysis.WithLogicalResult(s.context()), 5*time.Second)
	defer cancel()
	s.catalog.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
	result := analysis.AnalyzeSchema(ctx, doc.Snapshot, doc.Target.Version)
	_, _, headerErr := s.catalog.header(root)
	s.localPublication = true
	if s.catalog.scopeReady(root, doc.Target.ID) || strings.HasPrefix(doc.Target.Scope, "opened:") {
		if in, err := s.workspace(root, doc.Target.Scope); err == nil {
			ext, comp := analysis.ExternalDiagnostics(ctx, scopeWorkspace(in, doc.Target.ID))
			each(ext, func(d analysis.Diagnostic) { addIf(&result.Diagnostics, d.URI == uri, d) })
			addIf(&result.NotEvaluated, !comp[doc.Snapshot.URI()].Completed || in.IncompleteScopes[doc.Target.ID], "external reference analysis incomplete")
			result.NotEvaluated, s.localPublication = append(result.NotEvaluated, in.NotEvaluated...), in.IncompleteScopes[doc.Target.ID]
		} else {
			result.NotEvaluated = append(result.NotEvaluated, err.Error())
		}
	} else if msg := cmp.Or(pick(headerErr != nil && headerErr.Error() != "configuration pending", fmt.Sprint(headerErr), ""), s.catalog.limited(root, doc.Target.ID)); msg != "" {
		result.NotEvaluated = append(result.NotEvaluated, msg)
	}
	diags := []M{}
	addIf(&diags, !compat.Accepted(doc.Target.Version), M{"range": analysis.Range{}, "code": "WF_EXPERIMENTAL_TARGET", "source": "argo-workflows", "severity": 2, "message": compat.ExperimentalReason(doc.Target.Version)})
	each(result.Diagnostics, func(d analysis.Diagnostic) {
		diags = append(diags, M{"range": d.Range, "code": d.Code, "source": d.Source, "severity": cmp.Or(map[string]int{"Warning": 2, "Information": 3, "Hint": 4}[d.Severity], 1), "message": d.Message})
	})
	addIf(&diags, len(result.NotEvaluated) > 0, analysisStatus("WF_ANALYSIS_INCOMPLETE", strings.Join(result.NotEvaluated, "; ")))
	return s.publishDiagnostics(uri, diags)
}
func (s *session) bufferDocument(uri string) (doc workspace.Document, err error) {
	defer lcatch(&err)
	root := s.root(uri)
	lreqf(root != "", "document is outside workspace")
	snap := lmust(source.New(source.URI(uri), 0, ""))
	b, ok := s.buffers[uri]
	setIf(&snap, ok, b.snapshot)
	if s.catalog != nil {
		h, ep, ready := workspace.Workspace{}, uint64(0), false
		s.catalog.locked(func() {
			if r := s.catalog.roots[root]; r != nil && r.problem == "" {
				h, ep, ready = r.header, r.epoch, true
			}
		})
		if ready {
			s.proofs = append(s.proofs, catalogProof{root: root, epoch: ep})
			return workspace.OpenDocument(h, snap, s.override)
		}
	}
	_, overlay, unavail, cErr := s.configOverlay(root)
	lcheck(cErr)
	lreqf(unavail == "", "%s", unavail)
	return workspace.OpenBuffer(s.context(), root, s.override, overlay, snap)
}
func (s *session) queryDocument(uri string) (doc workspace.Document, err error) {
	defer lcatch(&err)
	lreqf(s.root(uri) != "", "document is outside workspace")
	if _, ok := s.buffers[uri]; ok {
		doc = lmust(s.bufferDocument(uri))
		doIf(s.catalog != nil, func() {
			s.catalog.facts.Restore(s.context(), workspace.Workspace{Documents: []workspace.Document{doc}})
		})
		return doc, nil
	}
	doc, proof, dErr := s.catalog.document(s.context(), uri)
	lcheck(dErr)
	s.proofs = append(s.proofs, proof)
	return doc, nil
}
func (s *session) bufferBudget(uri string, size int) string {
	name, _ := filePath(uri)
	limit := pick(filepath.Base(name) == ".argo-workflows-ls.yaml", 1024*1024, 5*1024*1024)
	return pick(size > limit, fmt.Sprintf("buffer exceeds %d MiB", limit/(1024*1024)), pick(size > workspace.MaxSnapshotBytes-(s.catalog.documents.OpenBytes()-len(s.buffers[uri].snapshot.Text())), "retained open-buffer text exceeds 128 MiB", ""))
}
func (s *session) refuseBuffer(uri string, version int32, reason string) error {
	s.epoch++
	b, ok := s.buffers[uri]
	if !ok {
		err := error(nil)
		if b.snapshot, err = s.catalog.documents.Open(source.URI(uri), ""); errors.Is(err, shared.ErrLimit) {
			b.snapshot, _ = source.New(source.URI(uri), 0, "")
		} else if err != nil {
			return err
		}
	}
	b.version, b.unavailable = version, reason
	s.buffers[uri] = b
	fmt.Fprintln(s.log, reason)
	return s.publish(uri)
}
func (s *session) commitBuffer(uri string, version int32, snap source.Snapshot, err error, logOnly bool) error {
	if errors.Is(err, shared.ErrLimit) {
		return s.refuseBuffer(uri, version, "open document capacity exceeded")
	}
	if err != nil {
		doIf(logOnly, func() { fmt.Fprintln(s.log, err) })
		return pick(logOnly, error(nil), err)
	}
	s.epoch, s.buffers[uri] = s.epoch+1, buffer{snapshot: snap, version: version}
	return s.publish(uri)
}
func (s *session) helmQuery(m message) (handled bool, err error) {
	defer lcatch(&err)
	p, ok := unmarshal[protocol.TextDocumentPositionParams](m.Params)
	lstop(len(m.ID) == 0 || !strings.HasPrefix(m.Method, "textDocument/") || !ok)
	uri := string(p.TextDocument.URI)
	b, opened := s.buffers[uri]
	name, pErr := filePath(uri)
	lstop(!opened || pErr != nil || !workspace.HelmTemplate(s.root(uri), name) || !helmsource.HasActions(b.snapshot.Text()))
	projected, ok := helmsource.Project(s.context(), b.snapshot)
	if m.Method != "textDocument/definition" || !ok {
		return true, s.reply(m.ID, nil)
	}
	d, pos := rpc32803(s.bufferDocument(uri)), source.Position{Line: p.Position.Line, UTF16Column: p.Position.Character}
	results, chart, cErr := analysis.Definitions(s.context(), projected, d.Target.Version, pos), "", error(nil)
	if chart, cErr = workspace.NearestChart(name); cErr != nil {
		return true, s.reply(m.ID, results)
	}
	header := rpc32803(workspace.Describe(s.context(), s.root(uri), s.override, nil))
	w, count := header, 0
	w.Documents = nil
	if filepath.WalkDir(filepath.Join(chart, "templates"), func(p string, e fs.DirEntry, wErr error) (err error) {
		defer lcatch(&err)
		lcheck(errors.Join(wErr, s.context().Err()))
		lstop(e.IsDir() || e.Type()&fs.ModeSymlink != 0 || filepath.Ext(p) != ".yaml" && filepath.Ext(p) != ".yml")
		count++
		lreq(count <= 5000, fs.ErrInvalid)
		other, snap := lmust(fileuri.FromPath(p)), source.Snapshot{}
		if buf, found := s.buffers[other]; found {
			lreq(buf.unavailable == "", fs.ErrInvalid)
			snap = buf.snapshot
		} else {
			snap = lmust(source.New(source.URI(other), 1, lmust(workspace.ReadText(s.context(), p))))
		}
		orig := snap
		if helmsource.HasActions(snap.Text()) {
			safe := false
			snap, safe = helmsource.Project(s.context(), snap)
			lreq(safe, fs.ErrInvalid)
		}
		worktrace.Parse(s.context(), worktrace.ParseHelmCalls, len(snap.Text()))
		view, vErr := yamlview.Parse(s.context(), snap)
		lreq(vErr == nil, fs.ErrInvalid)
		lit := func(n yamlview.Node) bool { return n.Kind() == yamlview.Scalar && !strings.Contains(n.Raw(), "{{") }
		lreq(!slices.ContainsFunc(view.Documents(), func(doc yamlview.Document) bool {
			callerOnly := slices.ContainsFunc(doc.Root().Members(), func(m yamlview.Member) bool {
				k := strings.Trim(m.Value.Raw(), "\"'")
				return strings.Trim(m.Key.Raw(), "\"'") == "kind" && lit(m.Value) && (k == "Workflow" || k == "CronWorkflow")
			})
			return !doc.Complete() || slices.ContainsFunc(doc.Root().Members(), func(m yamlview.Member) bool {
				key := strings.Trim(m.Key.Raw(), "\"'")
				return key == "<<" || strings.Contains(m.Key.Raw(), "\\") || (key == "apiVersion" || key == "kind") && !lit(m.Value) ||
					key == "metadata" && (m.Value.Kind() != yamlview.Mapping || slices.ContainsFunc(m.Value.Members(), func(f yamlview.Member) bool {
						n := strings.Trim(f.Key.Raw(), "\"'")
						return strings.Contains(f.Key.Raw(), "\\") || n == "<<" || (n == "namespace" || n == "name" && !callerOnly) && !lit(f.Value)
					}))
			})
		}), fs.ErrInvalid)
		if doc := lmust(workspace.OpenDocument(header, orig, s.override)); doc.Target.ID == d.Target.ID {
			doc.Snapshot = snap
			w.Documents = append(w.Documents, doc)
		}
		return nil
	}) == nil {
		results = append(results, analysis.ExternalDefinitions(s.context(), w, uri, pos)...)
	}
	return true, s.reply(m.ID, results)
}
func decodeCmd[T any](m message, name, invalidMsg string) (arg T, ok bool) {
	defer lcatch(nil)
	lstop(m.Method != "workspace/executeCommand" && m.Method != "codeAction/resolve")
	params := m.Params
	if m.Method == "codeAction/resolve" {
		action, dec := unmarshal[struct{ Command json.RawMessage }](params)
		lstop(!dec || len(action.Command) == 0)
		params = action.Command
	}
	cmd, dec := unmarshal[struct {
		Command   string
		Arguments []json.RawMessage
	}](params)
	lstop(!dec || cmd.Command != name)
	failIf(len(cmd.Arguments) != 1 || json.Unmarshal(cmd.Arguments[0], &arg) != nil, -32602, invalidMsg)
	return arg, true
}
func (s *session) checkEditConfiguration(ctx context.Context, expected *editConfiguration) (err error) {
	defer lcatch(&err)
	lreq(slices.Contains(s.roots, expected.root) && s.override == expected.override, analysis.Refuse("STALE_INPUT", "edit configuration owner or target override changed"))
	uri, overlay, unavail, cErr := s.configOverlay(expected.root)
	lreq(cErr == nil, analysis.Refuse("STALE_INPUT", "edit configuration identity is unavailable: "+fmt.Sprint(cErr)))
	lreq(unavail == "", analysis.Refuse("STALE_INPUT", "edit configuration buffer is unavailable: "+unavail, analysis.Location{URI: uri}))
	cur, dErr := workspace.Describe(ctx, expected.root, expected.override, overlay)
	lreq(dErr == nil, analysis.Refuse("STALE_INPUT", "edit configuration is unavailable: "+fmt.Sprint(dErr), analysis.Location{URI: uri}))
	lreq(catalogIdentity(cur, expected.override) == expected.identity, analysis.Refuse("STALE_INPUT", "edit configuration changed; request a new action after configuration refresh", analysis.Location{URI: uri}))
	return nil
}
func (s *session) actionFingerprint(w workspace.Workspace, local bool) string {
	parts, gens, inc := make([]string, 0, len(w.Documents)), map[string]uint64{}, map[string]bool{}
	for _, d := range w.Documents {
		parts = append(parts, string(d.Snapshot.URI())+"\n"+pick(strings.HasPrefix(d.Target.Scope, "opened:"), d.Target.ID+"\n"+d.Target.Version, d.Target.ConfigHash)+"\n"+d.Snapshot.Text())
		doIf(!local, func() {
			putIf(inc, d.Target.ID, true, w.IncompleteScopes[d.Target.ID])
			doIf(!strings.HasPrefix(d.Target.Scope, "opened:"), func() {
				_, st := s.catalog.index.Definitions(index.Scope(d.Target.ID), "")
				gens[d.Target.ID] = st.Generation
			})
		})
	}
	slices.Sort(parts)
	h := sha256.New()
	each(parts, func(p string) { fmt.Fprintf(h, "%d:%s", len(p), p) })
	in, _ := json.Marshal(pick[any](local, []string{hex.EncodeToString(h.Sum(nil)), w.Config.ReferencePolicy, w.Config.DefaultNamespace}, []any{hex.EncodeToString(h.Sum(nil)), w.Config.ReferencePolicy, w.Config.DefaultNamespace, gens, inc}))
	return shaHex(string(in))
}
func versionedEdit(uri string, b buffer, plan edit.Plan) any {
	return M{"documentChanges": []any{M{"textDocument": M{"uri": uri, "version": b.version}, "edits": analysis.PlanEdits(b.snapshot, plan)}}}
}
func (s *session) localEditWorkspace(d workspace.Document) (workspace.Workspace, error) {
	w, _, err := s.catalog.header(s.root(string(d.Snapshot.URI())))
	doIf(err == nil, func() { w.Documents, w.IncompleteScopes = []workspace.Document{d}, map[string]bool{d.Target.ID: true} })
	return w, err
}
func (s *session) addAction(uri, title, ver, fp, scope string, rev source.Revision, plan edit.Plan, local bool) M {
	s.actionSequence, plan.Replacements = s.actionSequence+1, slices.Clone(plan.Replacements)
	for i, r := range plan.Replacements {
		plan.Replacements[i].ExpectedText, plan.Replacements[i].NewText = strings.Clone(r.ExpectedText), strings.Clone(r.NewText)
	}
	token := fmt.Sprintf("%d:%d", s.epoch, s.actionSequence)
	s.actions[token] = pendingAction{uri, title, ver, fp, scope, s.epoch, rev, plan, local}
	return M{"title": title, "kind": "quickfix", "data": M{"token": token}}
}
func (s *session) resourceEditWorkspace(d workspace.Document) (workspace.Workspace, error) {
	w, proof, err := s.catalog.workspace(s.context(), s.root(string(d.Snapshot.URI())), d.Target.Scope, "", true, true, true)
	if err != nil {
		return w, analysis.Refuse("INDEX_INCOMPLETE", err.Error())
	}
	s.proofs = append(s.proofs, proof)
	return scopeWorkspace(w, d.Target.ID), nil
}
func (s *session) checkResourceBuffers(w workspace.Workspace, files []source.URI) (err error) {
	defer lcatch(&err)
	docs := make(map[source.URI]workspace.Document, len(w.Documents))
	each(w.Documents, func(d workspace.Document) { docs[d.Snapshot.URI()] = d })
	for _, uri := range files {
		b, ok := s.buffers[string(uri)]
		lreq(ok && b.unavailable == "", analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "resource rename requires every affected file to be open and versioned", analysis.Location{URI: string(uri)}))
		d, found := docs[uri]
		lreq(found && d.Snapshot.Revision() == b.snapshot.Revision() && d.Snapshot.Text() == b.snapshot.Text() && compat.Accepted(d.Target.Version), analysis.Refuse("STALE_INPUT", "resource rename input no longer matches an accepted buffer", analysis.Location{URI: string(uri)}))
	}
	return nil
}
func (s *session) handleEdit(m message) (bool, int, error) {
	failRefIf(!s.versionedEdits, -32602, m.Method, analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges"))
	doIf(m.Method == "textDocument/codeAction" && len(s.actions) >= 128, func() { s.actions = map[string]pendingAction{} })
	ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
	defer cancel()
	ctx, p := analysis.WithInvocation(ctx), decodeParam[docParams](m.Params, true)
	if m.Method == "codeAction/resolve" {
		act, ok := s.actions[p.Data.Token]
		failIf(!ok, -32801, "code action is stale")
		failRefIf(act.version != "" && !compat.Accepted(act.version), -32602, m.Method, analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled"))
		b, opened := s.buffers[act.uri]
		w, err := workspace.Workspace{}, error(nil)
		if act.local {
			var d workspace.Document
			if d, err = s.queryDocument(act.uri); err == nil {
				w, err = s.localEditWorkspace(d)
			}
		} else {
			w, err = s.documentWorkspace(act.uri, act.scope)
		}
		failIf(err != nil || !opened || b.snapshot.Revision() != act.revision || s.actionFingerprint(w, act.local) != act.fingerprint, -32801, "code action input changed")
		rpc32801(edit.Apply(b.snapshot, b.snapshot.Revision()+1, act.plan))
		return false, 0, s.replyEdit(m.ID, w, M{"title": act.title, "kind": "quickfix", "edit": versionedEdit(act.uri, b, act.plan), "data": M{"token": p.Data.Token}})
	}
	uri := p.TextDocument.URI
	b, opened := s.buffers[uri]
	failRefIf(!opened, -32602, m.Method, analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "edits require an opened versioned document"))
	if name, _ := filePath(uri); m.Method == "textDocument/codeAction" && name == filepath.Join(s.root(uri), ".argo-workflows-ls.yaml") {
		return false, 0, s.reply(m.ID, s.configPinActions(ctx, uri, b, p.Range))
	}
	d := ref32803(s.queryDocument(uri))
	if !compat.Accepted(d.Target.Version) {
		failRefIf(m.Method != "textDocument/codeAction", -32602, m.Method, analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled"))
		return false, 0, s.reply(m.ID, s.withRenderAction(uri, nil))
	}
	if m.Method == "textDocument/prepareRename" || m.Method == "textDocument/rename" {
		pos := toPos(p.Position)
		resName, w := ref32602(analysis.ResourceRenameAt(ctx, b.snapshot, pos)), ref32602(s.resourceEditWorkspace(d))
		discard := func() {
			for i := range s.proofs {
				s.proofs[i].states, s.proofs[i].files = nil, nil
			}
		}
		if m.Method == "textDocument/prepareRename" {
			res, files, e := proveRenameSelection(s.context(), w, d, pos, resName)
			doIf(e == nil && resName, func() { e = s.checkResourceBuffers(w, files); doIf(e != nil, discard) })
			failRef(-32602, m.Method, e)
			return false, 0, s.reply(m.ID, res)
		}
		if resName {
			plans, e := analysis.RenameResource(ctx, w, uri, pos, p.NewName)
			files := slices.Sorted(maps.Keys(plans))
			doIf(e == nil, func() { e = s.checkResourceBuffers(w, files) })
			doIf(e != nil, discard)
			failRef(-32602, m.Method, e)
			changes := make([]any, 0, len(files))
			each(files, func(f source.URI) {
				buf := s.buffers[string(f)]
				changes = append(changes, M{"textDocument": M{"uri": f, "version": buf.version}, "edits": analysis.PlanEdits(buf.snapshot, plans[f])})
			})
			return false, 0, s.replyEdit(m.ID, w, M{"documentChanges": changes})
		}
		plan := ref32602(analysis.RenameLocal(ctx, b.snapshot, d.Target.Version, pos, p.NewName))
		failRef(-32602, m.Method, analysis.SafeScopePlan(ctx, w, d, plan))
		return false, 0, s.replyEdit(m.ID, w, versionedEdit(uri, b, plan))
	}
	failIf(m.Method != "textDocument/codeAction", -32601, "unknown edit method")
	local, result, fieldFixes := ref32803(s.localEditWorkspace(d)), []M{}, analysis.FieldFixes(analysis.WithLogicalResult(ctx), b.snapshot, d.Target.Version, p.Range)
	collect := func(w workspace.Workspace, fp string, isLocal bool) {
		for _, fix := range append(slices.Clone(fieldFixes), analysis.ValueFixes(analysis.WithLogicalResult(ctx), w, d, p.Range)...) {
			if isLocal && analysis.SafeLocalPlan(ctx, w, d, fix.Plan) == nil || !isLocal && (fix.Code != "FIX_FIELD_NAME" || analysis.SafeScopePlan(ctx, w, d, fix.Plan) == nil) {
				result = append(result, s.addAction(string(d.Snapshot.URI()), fix.Title, d.Target.Version, fp, d.Target.Scope, d.Snapshot.Revision(), fix.Plan, isLocal))
			}
		}
	}
	collect(local, s.actionFingerprint(local, true), true)
	if len(result) == 0 {
		if w := ref32803(s.workspace(s.root(uri), "")); !w.IncompleteScopes[d.Target.ID] {
			collect(w, s.actionFingerprint(scopeWorkspace(w, d.Target.ID), false), false)
		}
	}
	return false, 0, s.reply(m.ID, s.withRenderAction(uri, result))
}
func (s *session) configPinActions(ctx context.Context, uri string, b buffer, rng analysis.Range) []M {
	result, err := []M{}, error(nil)
	defer lcatch(&err)
	w := lmust(s.workspace(s.root(uri), ""))
	lstop(slices.Contains(slices.Collect(maps.Values(w.IncompleteScopes)), true))
	fix := lmust(analysis.ConfigPin(ctx, b.snapshot, w, s.override, rng))
	text := lmust(edit.Apply(b.snapshot, b.snapshot.Revision()+1, fix.Plan)).Text()
	after := lmust(workspace.Describe(s.context(), s.root(uri), s.override, &text))
	for _, d := range w.Documents {
		addr := string(d.Snapshot.URI())
		if _, opened := s.buffers[addr]; opened || lmust(workspace.Candidate(after, lmust(filePath(addr)), s.roots)) {
			after.Documents = append(after.Documents, lmust(workspace.OpenDocument(after, d.Snapshot, s.override)))
		}
	}
	after.IncompleteScopes, after.NotEvaluated = w.IncompleteScopes, w.NotEvaluated
	lstop(len(after.Documents) != len(w.Documents) || slices.ContainsFunc(w.Documents, func(d workspace.Document) bool {
		return !slices.ContainsFunc(after.Documents, func(o workspace.Document) bool {
			return o.Snapshot.URI() == d.Snapshot.URI() && o.Target.ID == d.Target.ID && o.Target.Version == d.Target.Version
		}) || analysis.SafeScopePlan(ctx, w, d, edit.Plan{BaseRevision: d.Snapshot.Revision()}) != nil
	}))
	return append(result, s.addAction(uri, fix.Title, "", s.actionFingerprint(w, false), "", b.snapshot.Revision(), fix.Plan, false))
}
func proveRenameSelection(ctx context.Context, w workspace.Workspace, d workspace.Document, pos source.Position, resName bool) (any, []source.URI, error) {
	if err := analysis.SafeScopePlan(ctx, w, d, edit.Plan{BaseRevision: d.Snapshot.Revision()}); err != nil {
		return nil, nil, err
	}
	if !resName {
		res, err := analysis.PrepareRename(ctx, d.Snapshot, d.Target.Version, pos)
		return res, nil, err
	}
	return analysis.PrepareResourceRename(ctx, w, string(d.Snapshot.URI()), pos)
}
func (c *catalog) explanationReadiness(root, target string) (ready bool, proof catalogProof) {
	proof = catalogProof{root: root, states: map[index.Scope]uint64{}}
	c.locked(func() {
		if r := c.roots[root]; r != nil {
			proof.epoch, ready = r.epoch, c.scopeReadyLocked(r, target)
			doIf(ready, func() { proof.states[index.Scope(target)] = c.scopeGeneration(r, target) })
		}
	})
	return ready, proof
}
func (s *session) explainAnalysis(uri string, position *analysis.Position) (status analysis.AnalysisExplanation, err error) {
	defer lcatch(&err)
	b, opened := s.buffers[uri]
	lreq(opened, analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "analysis explanation requires an open document", analysis.Location{URI: uri}))
	unavail := func(r *analysis.Refusal) analysis.AnalysisExplanation {
		return analysis.AnalysisExplanation{Root: s.root(uri), Roots: slices.Clone(s.roots), Scope: "unknown", InputIdentity: analysis.ExplainInput(b.snapshot, "buffer", &b.version, ""), Phase: "unavailable", Reasons: []*analysis.Refusal{r}, References: &analysis.ReferenceStatus{}, Operations: map[string]analysis.OperationAvailability{"rename": operationRefusal("rename", r)}}
	}
	if b.unavailable != "" {
		st := unavail(analysis.Refuse("ANALYSIS_UNAVAILABLE", b.unavailable))
		st.InputIdentity.SHA256, st.InputIdentity.Revision = "", 0
		return st, nil
	}
	if name, _ := filePath(uri); workspace.HelmTemplate(s.root(uri), name) && helmsource.HasActions(b.snapshot.Text()) {
		return unavail(analysis.Refuse("DYNAMIC_REFERENCE", "Helm source requires the explicit render and check saved chart action before rendered-result analysis.")), nil
	}
	d, dErr := s.bufferDocument(uri)
	if dErr != nil {
		return unavail(analysis.Refuse("ANALYSIS_UNAVAILABLE", dErr.Error())), nil
	}
	complete, rp := s.catalog.explanationReadiness(s.root(uri), d.Target.ID)
	s.proofs, status = append(s.proofs, rp), analysis.ExplainDocument(s.context(), d, "buffer", &b.version, complete)
	status.Roots = slices.Clone(s.roots)
	w := workspace.Workspace{Root: d.Target.Root, Documents: []workspace.Document{d}, IncompleteScopes: map[string]bool{d.Target.ID: true}}
	s.catalog.locked(func() {
		phase := "configuration"
		if r := s.catalog.roots[s.root(uri)]; r != nil {
			w.Config = r.header.Config
			setIf(&phase, r.problem == "", pick(!r.done, "discovering", pick(r.pending != 0, "indexing", "limited")))
		}
		setIf(&status.Phase, !complete && status.Completeness.Document, phase)
	})
	if complete {
		if acq, aErr := s.resourceEditWorkspace(d); aErr == nil {
			w = acq
		} else {
			status.Reasons = append(status.Reasons, analysis.Refuse("INDEX_INCOMPLETE", aErr.Error()))
		}
	}
	doIf(w.IncompleteScopes[d.Target.ID], func() {
		status.Completeness.Workspace, status.Phase = false, pick(status.Completeness.Document, "indexing", status.Phase)
	})
	status.ExplainCompatibility(s.context(), d, w)
	lstop(position == nil)
	cands := lmust(s.collectReferenceCandidates(d, w, position))
	doIf(cands != nil, func() { status.ReferenceCandidates = cands.explanation })
	status.References = &analysis.ReferenceStatus{}
	if !status.Completeness.Workspace {
		status.References.Refusal, status.Operations["rename"] = analysis.Refuse("INDEX_INCOMPLETE", "reference search requires the complete selected scope"), operationRefusal("rename", analysis.Refuse("INDEX_INCOMPLETE", "rename requires the complete selected scope"))
		return status, nil
	}
	pos, files := toPos(position), []source.URI(nil)
	status.References.Count, status.References.Complete = len(analysis.ScopeReferences(s.context(), w, uri, pos, false)), status.Completeness.Document && status.Completeness.Workspace
	res, proofErr := analysis.ResourceRenameAt(s.context(), d.Snapshot, pos)
	doIf(proofErr == nil, func() { _, files, proofErr = proveRenameSelection(s.context(), w, d, pos, res) })
	doIf(proofErr != nil, func() {
		status.References.Complete, status.References.Refusal = false, operationRefusal("references", proofErr).Refusal
	})
	renameErr := pick(!s.versionedEdits, error(analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges")), pick(!compat.Accepted(d.Target.Version), error(analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled")), proofErr))
	doIf(renameErr == nil, func() { renameErr = s.checkResourceBuffers(w, files) })
	status.Operations["rename"] = analysis.OperationAvailability{Operation: "rename", Allowed: true}
	doIf(renameErr != nil, func() { status.Operations["rename"] = operationRefusal("rename", renameErr) })
	return status, nil
}
func explanationMessage(st analysis.AnalysisExplanation) string {
	seen, lines := map[string]bool{}, []string{fmt.Sprintf("Argo Workflows analysis (%s input, version %v): root %s; scope %s; document complete: %t; workspace scope complete: %t.", st.InputIdentity.Source, *st.InputIdentity.Version, st.Root, st.Scope, st.Completeness.Document, st.Completeness.Workspace)}
	addRefusal := func(r *analysis.Refusal, pfx string) {
		k := r.ReasonCode + ":" + r.Message
		doIf(!seen[k], func() { seen[k], lines = true, append(lines, r.ReasonCode+": "+r.Message+" "+r.NextStep) })
		each(r.RelatedLocations, func(loc analysis.Location) { lines = append(lines, pfx+loc.URI) })
	}
	each(st.Reasons, func(r *analysis.Refusal) { addRefusal(r, "Related file: ") })
	if comp := st.Compatibility; comp != nil {
		lines = append(lines, comp.Label+" (per resource; controller execution and admission are unmodeled):")
		for i, res := range comp.Resources {
			if i == 4 {
				lines = append(lines, fmt.Sprintf("%d additional resources are available in the structured explanation.", len(comp.Resources)-i))
				break
			}
			rng := ""
			doIf(res.Evaluated && len(res.Candidates) > 0, func() {
				rng = fmt.Sprintf("; first %s, last %s (may contain gaps)", res.Candidates[0], res.Candidates[len(res.Candidates)-1])
			})
			lines = append(lines, pick(!res.Evaluated, res.Kind+"/"+res.Name+": candidate analysis unavailable.", fmt.Sprintf("%s/%s: %d candidates%s; schema %d, modeled rules %d; unknown areas %d.", res.Kind, res.Name, len(res.Candidates), rng, len(res.SchemaCandidates), len(res.SemanticCandidates), len(res.Unknowns))))
		}
		addIf(&lines, !comp.Evaluated, "Candidate evaluation is incomplete; review the current input.")
	}
	if c := st.ReferenceCandidates; c != nil {
		lines = append(lines, fmt.Sprintf("%s. Enumeration complete: %t; scope complete: %t; truncated: %t.", c.Label, c.Complete, c.ScopeComplete, c.Truncated), c.ReasonCode+": "+c.Message+" "+c.NextStep)
		each(c.Items, func(it analysis.ReferenceCandidate) {
			lines = append(lines, "Candidate: "+candDesc(st.Root, it))
		})
	}
	if st.References != nil {
		lines = append(lines, fmt.Sprintf(pick(st.References.Complete, "Complete static reference proof: %d references found.", "Reference completeness is unknown; %d references observed so far."), st.References.Count))
		do2(st.References.Refusal != nil, addRefusal, st.References.Refusal, "")
	}
	if op, ok := st.Operations["rename"]; ok {
		addIf(&lines, op.Allowed, "Rename is available for the selected symbol; execution revalidates its inputs.")
		do2(!op.Allowed, addRefusal, op.Refusal, "Affected file: ")
	}
	return strings.Join(lines, "\n")
}
func (s *session) explanationRequest(m message) (bool, error) {
	if m.Method == "textDocument/codeAction" {
		if p, ok := unmarshal[docParams](m.Params); ok {
			allow := func(k string) bool {
				return len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(r string) bool { return r == "" || r == k || strings.HasPrefix(k, r+".") })
			}
			s.explainPosition, s.explainActionAllowed, s.candidateActionAllowed = &p.Range.Start, allow("source.explainAnalysis"), allow(referenceCandidateActionKind)
			if len(p.Context.Only) == 1 && (p.Context.Only[0] == "source.explainAnalysis" || p.Context.Only[0] == referenceCandidateActionKind) {
				return true, s.reply(m.ID, []M{})
			}
		}
		if !s.versionedEdits {
			return true, s.reply(m.ID, s.withRenderAction(s.focus, []M{}))
		}
		return false, nil
	}
	if m.Method == "argo-workflows/explainAnalysis" {
		p := decodeParam[docParams](m.Params, false)
		return true, s.reply(m.ID, refExplain(s.explainAnalysis(p.TextDocument.URI, p.Position)))
	}
	arg, ok := decodeCmd[explanationArgument](m, explainCommand, "invalid explanation arguments")
	if !ok {
		return false, nil
	}
	b, opened := s.buffers[arg.URI]
	epoch, _ := s.rootEpochs(arg.URI)
	failRefIf(!opened || b.version != arg.Version || s.epoch != arg.Epoch || epoch != arg.RootEpoch, -32801, "explainAnalysis", analysis.Refuse("STALE_INPUT", "analysis explanation input changed"))
	if m.Method == "codeAction/resolve" {
		return true, s.reply(m.ID, json.RawMessage(m.Params))
	}
	status := refExplain(s.explainAnalysis(arg.URI, arg.Position))
	return true, s.finishCommand(m.ID, status, explanationMessage(status), "", "", nil)
}
func (s *session) referenceCandidateInput(uri string) (doc workspace.Document, header workspace.Workspace, err error) {
	defer lcatch(&err)
	b, opened := s.buffers[uri]
	name, _ := filePath(uri)
	lreq(opened && b.unavailable == "" && s.root(uri) != "" && filepath.Base(name) != ".argo-workflows-ls.yaml", analysis.Refuse("STALE_INPUT", "resource candidate source is unavailable"))
	lreq(!workspace.HelmTemplate(s.root(uri), name) || !helmsource.HasActions(b.snapshot.Text()), analysis.Refuse("UNMODELED_BINDING", "resource candidates require ordinary YAML"))
	doc = lmust(s.queryDocument(uri))
	s.catalog.locked(func() {
		if r := s.catalog.roots[s.root(uri)]; r == nil || r.problem != "" {
			err = analysis.Refuse("ANALYSIS_UNAVAILABLE", "resource candidate configuration is unavailable")
		} else {
			header, header.Documents, s.proofs = r.header, []workspace.Document{doc}, append(s.proofs, catalogProof{root: s.root(uri), epoch: r.epoch})
		}
	})
	return doc, header, err
}
func (s *session) collectReferenceCandidates(doc workspace.Document, w workspace.Workspace, pos *analysis.Position) (res *referenceCandidateSet, err error) {
	defer lcatch(&err)
	lstop(pos == nil)
	root := s.root(string(doc.Snapshot.URI()))
	ready, proof := s.catalog.explanationReadiness(root, doc.Target.ID)
	status, rows, qErr := analysis.QueryReferenceCandidates(s.context(), doc, w.Config, toPos(pos), s.catalog.index)
	lcheck(qErr)
	lstop(status == nil)
	s.proofs, status.ScopeComplete, status.Complete = append(s.proofs, proof), ready && !w.IncompleteScopes[doc.Target.ID], status.Complete && ready && !w.IncompleteScopes[doc.Target.ID]
	result, docs := &referenceCandidateSet{explanation: status}, map[source.URI]workspace.Document{}
	each(w.Documents, func(in workspace.Document) { docs[in.Snapshot.URI()] = in })
	for _, row := range rows {
		cand, found := docs[row.URI]
		if !found {
			cur, p, dErr := s.catalog.document(s.context(), string(row.URI))
			lcheck(dErr)
			s.proofs, cand, docs[row.URI] = append(s.proofs, p), cur, cur
		}
		lreq(cand.Target.ID == doc.Target.ID && cand.Snapshot.Revision() == row.Revision, analysis.Refuse("STALE_INPUT", "resource candidate source or scope changed"))
		item, exact, lErr := analysis.ReferenceCandidateLocation(s.context(), cand, w.Config, row)
		lcheck(lErr)
		if !exact {
			status.Complete = false
			continue
		}
		status.Items = append(status.Items, item)
		result.targets = append(result.targets, referenceCandidateTarget{string(row.Symbol.Key), string(row.Symbol.ID), row.Revision, shaHex(cand.Snapshot.Text()), item.Location})
	}
	proof, cur := s.catalog.candidateProof(root, rows)
	lreq(cur, analysis.Refuse("STALE_INPUT", "resource candidates changed during inspection"))
	s.proofs = append(s.proofs, proof)
	return result, s.context().Err()
}
func candDesc(root string, item analysis.ReferenceCandidate) string {
	file := item.Location.URI
	if name, e := filePath(file); e == nil {
		rel, e := filepath.Rel(root, name)
		setIf(&file, e == nil, filepath.ToSlash(rel))
	}
	return fmt.Sprintf("%s %s \u00b7 namespace: %s \u00b7 %s:%d", item.Kind, item.Name, cmp.Or(item.Namespace, "unknown"), file, item.Location.Range.Start.Line+1)
}
func (s *session) referenceCandidateFailure(id json.RawMessage, err error) error {
	refusal := (*analysis.Refusal)(nil)
	if code := pick(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded), -32800, pick(errors.Is(err, index.ErrQueryChanged) || errors.As(err, &refusal) && refusal.ReasonCode == "STALE_INPUT", -32801, 0)); code != 0 {
		return s.failure(id, code, err.Error())
	}
	return s.failureError(id, -32803, referenceCandidateCommand, err)
}
func (s *session) referenceCandidateRequest(m message) (handled bool, outErr error) {
	arg, ok := decodeCmd[referenceCandidateArgument](m, referenceCandidateCommand, "invalid resource candidate arguments")
	if !ok {
		return false, nil
	}
	failIf(arg.Position == nil, -32602, "invalid resource candidate arguments")
	fail := error(nil)
	defer func() { doIf(fail != nil, func() { outErr = s.referenceCandidateFailure(m.ID, fail) }) }()
	defer lcatch(&fail)
	b, opened := s.buffers[arg.URI]
	epoch, _ := s.rootEpochs(arg.URI)
	lreq(opened && b.version == arg.Version && b.snapshot.Revision() == arg.Revision && s.epoch == arg.Epoch && s.root(arg.URI) == arg.Root && epoch == arg.RootEpoch, analysis.Refuse("STALE_INPUT", "resource candidate action input changed"))
	doc, header, err := s.referenceCandidateInput(arg.URI)
	lcheck(err)
	id := catalogIdentity(header, s.override)
	lreq(doc.Target.ID == arg.Scope && shaHex(id) == arg.ConfigurationHash, analysis.Refuse("STALE_INPUT", "resource candidate configuration changed"))
	cfg := &editConfiguration{arg.Root, s.override, id}
	lcheck(s.checkEditConfiguration(s.context(), cfg))
	res, idx := lmust(s.collectReferenceCandidates(doc, header, arg.Position)), -1
	doIf(res != nil, func() { idx = slices.Index(res.targets, arg.Target) })
	lreq(idx >= 0, analysis.Refuse("STALE_INPUT", "resource candidate is no longer present at its original location"))
	s.editConfiguration = cfg
	if m.Method == "codeAction/resolve" {
		return true, s.reply(m.ID, json.RawMessage(m.Params))
	}
	item := res.explanation.Items[idx]
	msg := "Resource candidate: " + candDesc(arg.Root, item) + ". Binding unproven: " + item.Message + pick(s.showDocument, "", " This client does not support showDocument; open the returned location manually.")
	return true, s.finishCommand(m.ID, M{"location": item.Location, "message": msg}, msg, referenceCandidateRequestPrefix+string(m.ID), item.Location.URI, item.Location.Range)
}
func (s *session) renderDocument(uri string) (chart string, err error) {
	defer lcatch(&err)
	root := s.root(uri)
	b, ok := s.buffers[uri]
	lreqf(ok && root != "" && b.unavailable == "", "render requires an available open chart document")
	name := lmust(filePath(uri))
	chart = lmust(workspace.NearestChart(name))
	realRoot, e1 := filepath.EvalSymlinks(root)
	realChart, e2 := filepath.EvalSymlinks(chart)
	lreqf(insideDir(root, chart) && e1 == nil && e2 == nil && insideDir(realRoot, realChart), "chart is outside workspace")
	lreqf(workspace.HelmTemplate(root, name), "select a Workflow chart template")
	snap := b.snapshot
	doIf(helmsource.HasActions(snap.Text()), func() { proj, safe := helmsource.Identity(snap); setIf(&snap, safe, proj) })
	owned, oErr := analysis.OwnsSnapshot(s.context(), snap)
	lreqf(oErr == nil && owned, "select an Argo Workflows chart template")
	return chart, nil
}
func (s *session) resolveRender(uri, profile string) (req workspace.RenderRequest, err error) {
	defer lcatch(&err)
	lmust(s.renderDocument(uri))
	return workspace.ResolveRenderRequest(s.context(), workspace.RenderOptions{Root: s.root(uri), File: lmust(filePath(uri)), TargetVersion: s.override, Profile: profile, RequireChartInRoot: true})
}
func (s *session) renderSaved(req workspace.RenderRequest) error {
	for uri, b := range s.buffers {
		name, err := filePath(uri)
		if err != nil {
			continue
		}
		real, _ := filepath.EvalSymlinks(name)
		affected, inputPath := insideDir(req.Chart, name) || real != "" && insideDir(req.ChartRealPath, real), ""
		info, _ := os.Stat(name)
		for p, resolved := range req.InputRealPaths {
			if other, e := os.Stat(p); name == p || real != "" && real == resolved || info != nil && e == nil && os.SameFile(info, other) {
				affected, inputPath = true, p
				break
			}
		}
		if !affected {
			continue
		}
		if b.unavailable == "" {
			if inputPath != "" {
				if shaHex(b.snapshot.Text()) == req.InputSHA256[inputPath] {
					continue
				}
			} else if disk, err := workspace.ReadText(s.context(), name); err == nil && disk == b.snapshot.Text() {
				continue
			}
		}
		return fmt.Errorf("save all chart buffers, configuration and selected values before render-check: %s", name)
	}
	return nil
}
func (s *session) renderRequest(m message) (handled bool, err error) {
	defer lcatch(&err)
	lstop(s.render == nil)
	if m.Method == "textDocument/codeAction" {
		p, ok := unmarshal[docParams](m.Params)
		lstop(!ok)
		_, e := s.renderDocument(p.TextDocument.URI)
		lstop(e != nil || s.versionedEdits && !helmsource.HasActions(s.buffers[p.TextDocument.URI].snapshot.Text()))
		return true, s.reply(m.ID, s.withRenderAction(p.TextDocument.URI, nil))
	}
	arg, ok := decodeCmd[renderArgument](m, "argo-workflows.renderCheck", "invalid render action arguments")
	lstop(!ok)
	refuse := func(reason error) (bool, error) {
		if err := s.failure(m.ID, -32801, reason.Error()); err != nil || m.Method != "workspace/executeCommand" || s.context().Err() != nil {
			return true, err
		}
		return true, s.showMsg(2, "Argo Workflows render-check refused: "+reason.Error())
	}
	b, opened := s.buffers[arg.URI]
	_, inEpoch := s.rootEpochs(arg.URI)
	req, rErr := workspace.RenderRequest{}, workspace.ErrRenderInputsChanged
	if opened && b.version == arg.Version && b.snapshot.Revision() == arg.Revision && s.epoch == arg.Epoch && s.root(arg.URI) == arg.Root && inEpoch == arg.RootEpoch {
		req, rErr = s.resolveRender(arg.URI, arg.Profile)
	}
	if rErr != nil || req.RequestIdentity != arg.RequestIdentity {
		return refuse(workspace.ErrRenderInputsChanged)
	}
	if m.Method == "codeAction/resolve" {
		return true, s.reply(m.ID, json.RawMessage(m.Params))
	}
	if sErr := s.renderSaved(req); sErr != nil {
		return refuse(sErr)
	}
	res, rErr := s.render(s.context(), req)
	failErr(pick(errors.Is(rErr, workspace.ErrRenderInputsChanged), -32801, pick(errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded), -32800, -32803)), rErr)
	failErr(-32801, pick(req.Current(s.context()), nil, workspace.ErrRenderInputsChanged))
	gen, _ := res["generatedFile"].(string)
	uri, uErr := fileuri.FromPath(gen)
	set2(&uri, &uErr, !s.showDocument, "", nil)
	msg := fmt.Sprintf("Argo Workflows render-check finished (exit %v). Generated YAML: %v", res["exitCode"], res["generatedFile"])
	return true, cmp.Or(s.finishCommand(m.ID, res, msg, "argo-workflows-render:"+uri, pick(uErr == nil, uri, ""), nil), uErr)
}
func (s *session) withRenderAction(uri string, actions []M) (out []M) {
	defer lcatch(nil)
	out = actions
	lstop(s.render == nil || !s.explainActionAllowed)
	_, err := s.renderDocument(uri)
	lstop(err != nil)
	root := s.root(uri)
	header, err := workspace.Describe(s.context(), root, s.override, nil)
	lstop(err != nil)
	b, inEpoch := s.buffers[uri], uint64(0)
	_, inEpoch = s.rootEpochs(uri)
	for _, prof := range append([]string{""}, slices.Sorted(maps.Keys(header.Config.RenderProfiles))...) {
		if req, err := s.resolveRender(uri, prof); err == nil {
			arg := renderArgument{explanationArgument{URI: uri, Version: b.version, Epoch: s.epoch, RootEpoch: inEpoch}, root, b.snapshot.Revision(), prof, req.RequestIdentity}
			out = append(out, cmdAction("Argo Workflows: render and check saved chart"+pick(prof == "", "", " ("+prof+")"), "source", "argo-workflows.renderCheck", arg))
		}
	}
	return out
}
func (s *session) handle(m message) (done bool, code int, err error) {
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(rpcErr)
			doIf(!ok, func() { panic(r) })
			if e.ref {
				err = s.failureError(m.ID, e.code, cmp.Or(e.op, m.Method), e.err)
			} else {
				err = s.failure(m.ID, e.code, e.err.Error())
			}
		}
	}()
	if m.Method == "exit" {
		return true, pick(s.shutdown, 0, 1), nil
	}
	if m.Method == "initialize" {
		failIf(s.initialized, -32600, "already initialized")
		p := decodeParam[struct {
			RootURI      string
			Capabilities struct {
				Window    struct{ ShowDocument struct{ Support bool } }
				Workspace struct {
					WorkspaceEdit struct{ DocumentChanges bool }
				}
			}
			WorkspaceFolders      []struct{ URI string }
			InitializationOptions struct{ TargetVersion string }
		}](m.Params, false)
		s.override, s.versionedEdits, s.showDocument, s.initialized = p.InitializationOptions.TargetVersion, p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges, p.Capabilities.Window.ShowDocument.Support, true
		for _, f := range p.WorkspaceFolders {
			root := rpc32602(filePath(f.URI))
			addIf(&s.roots, !slices.Contains(s.roots, root), root)
		}
		doIf(len(s.roots) == 0 && p.RootURI != "", func() { s.roots = []string{rpc32602(filePath(p.RootURI))} })
		cmds := []string{explainCommand, referenceCandidateCommand}
		addIf(&cmds, s.render != nil, "argo-workflows.renderCheck")
		caps := M{"workspace": M{"workspaceFolders": M{"supported": true, "changeNotifications": true}}, "positionEncoding": "utf-16", "completionProvider": M{"resolveProvider": false}, "hoverProvider": true, "definitionProvider": true, "referencesProvider": true, "documentSymbolProvider": true, "workspaceSymbolProvider": true, "executeCommandProvider": M{"commands": cmds}, "textDocumentSync": M{"openClose": true, "change": 2, "save": M{"includeText": false}}, "codeActionProvider": M{"resolveProvider": true, "codeActionKinds": pick(s.versionedEdits, []string{"quickfix", "source"}, []string{"source", "quickfix"})}}
		putIf(caps, "renameProvider", any(M{"prepareProvider": true}), s.versionedEdits)
		return false, 0, s.reply(m.ID, M{"capabilities": caps, "serverInfo": M{"name": "argo-workflows-ls", "version": buildinfo.ServerVersion}})
	}
	failIf(!s.initialized, -32002, "server not initialized")
	failIf(s.shutdown, -32600, "server is shutting down")
	if p, ok := unmarshal[docParams](m.Params); len(m.ID) > 0 && strings.HasPrefix(m.Method, "textDocument/") && ok {
		b, opened := s.buffers[p.TextDocument.URI]
		failIf(opened && b.unavailable != "", -32602, b.unavailable)
	}
	for _, fn := range []func(message) (bool, error){s.referenceCandidateRequest, s.explanationRequest, s.renderRequest, s.helmQuery} {
		if handled, e := fn(m); handled {
			return false, 0, e
		}
	}
	switch m.Method {
	case "textDocument/codeAction", "codeAction/resolve", "textDocument/prepareRename", "textDocument/rename":
		return s.handleEdit(m)
	case "textDocument/definition", "textDocument/references":
		p := decodeParam[docParams](m.Params, false)
		d := rpc32803(s.queryDocument(p.TextDocument.URI))
		ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
		defer cancel()
		pos, uri := toPos(p.Position), string(d.Snapshot.URI())
		if m.Method == "textDocument/references" {
			w := rpc32803(s.workspace(s.root(uri), d.Target.Scope))
			return false, 0, s.reply(m.ID, analysis.ScopeReferences(ctx, scopeWorkspace(w, d.Target.ID), uri, pos, p.Context.IncludeDeclaration))
		}
		s.callerDefinitions = analysis.DefinitionNeedsCallers(ctx, d.Snapshot, d.Target.Version, pos)
		res := analysis.Definitions(ctx, d.Snapshot, d.Target.Version, pos)
		if w, e := s.workspace(s.root(uri), d.Target.Scope); e == nil {
			res = append(res, analysis.ExternalDefinitions(ctx, scopeWorkspace(w, d.Target.ID), uri, pos)...)
		}
		doIf(len(res) == 0, func() {
			res = rpc32803(analysis.RecoverLocalTemplateDefinitions(ctx, d.Snapshot, d.Target.Version, pos))
		})
		return false, 0, s.reply(m.ID, res)
	case "textDocument/documentSymbol":
		d := rpc32803(s.queryDocument(decodeParam[docParams](m.Params, false).TextDocument.URI))
		return false, 0, s.reply(m.ID, analysis.DocumentSymbols(s.context(), d.Snapshot, d.Target.Version))
	case "workspace/symbol":
		items, proofs, e := s.catalog.workspaceSymbols(s.context(), decodeParam[struct{ Query string }](m.Params, false).Query, workspaceSymbolWorkLimit)
		failErr(pick(errors.Is(e, index.ErrQueryChanged), -32801, -32803), e)
		s.proofs = append(s.proofs, proofs...)
		return false, 0, s.reply(m.ID, items)
	case "textDocument/completion", "textDocument/hover":
		p := decodeParam[protocol.TextDocumentPositionParams](m.Params, false)
		doc := rpc32803(s.queryDocument(string(p.TextDocument.URI)))
		ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
		defer cancel()
		pos, result, e := source.Position{Line: p.Position.Line, UTF16Column: p.Position.Character}, any(nil), error(nil)
		if m.Method == "textDocument/completion" {
			fields, fErr := analysis.CompleteFields(ctx, doc.Snapshot, doc.Target.Version, pos)
			names, nErr := analysis.CompleteNames(ctx, doc.Snapshot, doc.Target.Version, pos)
			e, items := cmp.Or(nErr, fErr), append(fields, names...)
			if e == nil && len(items) == 0 && analysis.ExternalNamePosition(ctx, doc.Snapshot, doc.Target.Version, pos) {
				uri := string(doc.Snapshot.URI())
				w := rpc32803(s.documentWorkspace(uri, doc.Target.Scope))
				ext, cands, extErr := analysis.CompleteExternalNames(ctx, scopeWorkspace(w, doc.Target.ID), uri, pos, s.catalog.index)
				e, items = extErr, append(items, ext...)
				if len(cands) > 0 {
					proof, cur := s.catalog.candidateProof(s.root(uri), cands)
					failIf(!cur, -32801, "resource candidates changed during completion")
					s.proofs = append(s.proofs, proof)
				}
			}
			result = items
		} else if result, e = analysis.HoverField(ctx, doc.Snapshot, doc.Target.Version, pos); result != nil {
			if hover, ok := result.(M); ok {
				if contents, ok := hover["contents"].(M); ok {
					contents["value"] = fmt.Sprint(contents["value"]) + "\n\nTarget selection: " + pick(s.override != "", "editor settings override", doc.Target.Source) + " \u00b7 scope: " + doc.Target.Scope + " \u00b7 " + pick(compat.Accepted(doc.Target.Version), "accepted local editing target", "experimental read-only target; analysis remains incomplete")
				}
			}
		}
		failErr(-32803, e)
		return false, 0, s.reply(m.ID, result)
	case "initialized", "$/cancelRequest":
	case "shutdown":
		s.shutdown = true
		return false, 0, s.reply(m.ID, nil)
	case "textDocument/didOpen":
		p := decodeParam[protocol.DidOpenTextDocumentParams](m.Params, false)
		uri := string(p.TextDocument.URI)
		if reason := s.bufferBudget(uri, len(p.TextDocument.Text)); reason != "" {
			return false, 0, s.refuseBuffer(uri, p.TextDocument.Version, reason)
		}
		snap, e := source.Snapshot{}, error(nil)
		if cur, opened := s.catalog.documents.Snapshot(source.URI(uri)); opened {
			snap, e = s.catalog.documents.Change(source.URI(uri), cur.Revision(), []source.Change{{Range: source.Span{End: len(cur.Text())}, Text: p.TextDocument.Text}})
		} else {
			snap, e = s.catalog.documents.Open(source.URI(uri), p.TextDocument.Text)
		}
		return false, 0, s.commitBuffer(uri, p.TextDocument.Version, snap, e, false)
	case "textDocument/didChange":
		var p protocol.DidChangeTextDocumentParams
		e := json.Unmarshal(m.Params, &p)
		uri := string(p.TextDocument.URI)
		b, ok := s.buffers[uri]
		if e != nil || !ok || p.TextDocument.Version <= b.version {
			fmt.Fprintln(s.log, pick(e != nil, any(e), "ignored stale or unopened buffer change"))
			return false, 0, nil
		}
		if len(p.ContentChanges) == 0 {
			b.version = p.TextDocument.Version
			s.buffers[uri] = b
			return false, 0, nil
		}
		snap, avail, changes := b.snapshot, b.unavailable == "", make([]source.Change, 0, len(p.ContentChanges))
		for n, ch := range p.ContentChanges {
			sp, txt := source.Span{}, ""
			switch c := ch.(type) {
			case protocol.TextDocumentContentChangeEvent:
				if !avail {
					return false, 0, s.refuseBuffer(uri, p.TextDocument.Version, "buffer unavailable after resource refusal; a full replacement or close/reopen is required")
				}
				start, e1 := snap.Offset(source.Position{Line: c.Range.Start.Line, UTF16Column: c.Range.Start.Character})
				end, e2 := snap.Offset(source.Position{Line: c.Range.End.Line, UTF16Column: c.Range.End.Character})
				if e1 != nil || e2 != nil {
					fmt.Fprintln(s.log, "invalid UTF-16 change boundary")
					return false, 0, nil
				}
				sp, txt = source.Span{Start: start, End: end}, c.Text
			case protocol.TextDocumentContentChangeEventWhole:
				avail, sp, txt = true, source.Span{End: len(snap.Text())}, c.Text
			default:
				return false, 0, fmt.Errorf("unsupported change")
			}
			if reason := s.bufferBudget(uri, len(snap.Text())-(sp.End-sp.Start)+len(txt)); reason != "" {
				return false, 0, s.refuseBuffer(uri, p.TextDocument.Version, reason)
			}
			changes = append(changes, source.Change{Range: sp, Text: txt})
			doIf(n+1 < len(p.ContentChanges), func() { snap, e = snap.Apply(snap.Revision()+1, changes[len(changes)-1:]) })
			if e != nil {
				fmt.Fprintln(s.log, e)
				return false, 0, nil
			}
		}
		if _, opened := s.catalog.documents.Snapshot(source.URI(uri)); opened {
			snap, e = s.catalog.documents.Change(source.URI(uri), b.snapshot.Revision(), changes)
		} else if snap, e = b.snapshot.Apply(b.snapshot.Revision()+1, changes); e == nil {
			snap, e = s.catalog.documents.Open(source.URI(uri), snap.Text())
		}
		return false, 0, s.commitBuffer(uri, p.TextDocument.Version, snap, e, true)
	case "textDocument/didClose":
		if p, ok := unmarshal[docParams](m.Params); ok {
			uri := p.TextDocument.URI
			s.catalog.documents.Close(source.URI(uri))
			delete(s.buffers, uri)
			maps.DeleteFunc(s.actions, func(_ string, act pendingAction) bool { return act.uri == uri })
			s.epoch++
			return false, 0, s.publish(uri)
		}
	case "workspace/didChangeWorkspaceFolders":
		if p, ok := unmarshal[struct {
			Event struct{ Added, Removed []struct{ URI string } }
		}](m.Params); ok {
			for _, rem := range p.Event.Removed {
				p0, _ := filePath(rem.URI)
				maps.DeleteFunc(s.actions, func(_ string, act pendingAction) bool { return s.root(act.uri) == p0 })
				s.catalog.facts.Clear()
				s.roots = slices.DeleteFunc(s.roots, func(r string) bool { return r == p0 })
			}
			for _, add := range p.Event.Added {
				p0, e := filePath(add.URI)
				addIf(&s.roots, e == nil && !slices.Contains(s.roots, p0), p0)
			}
			s.epoch++
			return false, 0, s.publishAll()
		}
	case "textDocument/didSave", "workspace/didChangeWatchedFiles", "workspace/didChangeConfiguration":
		s.epoch++
		if m.Method == "workspace/didChangeConfiguration" {
			s.override = decodeParam[struct {
				Settings struct{ TargetVersion string }
			}](m.Params, false).Settings.TargetVersion
			return false, 0, s.publishAll()
		}
		if p, ok := unmarshal[docParams](m.Params); m.Method == "textDocument/didSave" && ok {
			return false, 0, s.publish(p.TextDocument.URI)
		}
	default:
		failRPC(-32601, "method not implemented")
	}
	return false, 0, nil
}
func (s *session) queueRequest(m message) (q queuedRequest) {
	defer lcatch(nil)
	q = queuedRequest{message: m, epoch: s.epoch, trace: s.tracer.Begin("request", m.Method, m.ID)}
	p, ok := unmarshal[docParams](m.Params)
	lstop(!ok)
	q.input.uri = pick(m.Method == "codeAction/resolve", s.actions[p.Data.Token].uri, p.TextDocument.URI)
	q.input.readOnly = q.input.uri != "" && slices.Contains([]string{"textDocument/hover", "textDocument/completion", "textDocument/documentSymbol", "textDocument/definition", "textDocument/references", "argo-workflows/explainAnalysis"}, m.Method)
	lstop(!q.input.readOnly)
	b, opened := s.buffers[q.input.uri]
	q.input.root, q.input.override, q.input.opened, q.input.revision, q.input.version, q.input.unavailable = s.root(q.input.uri), s.override, opened, b.snapshot.Revision(), b.version, b.unavailable
	s.catalog.locked(func() {
		q.input.rootState = s.catalog.roots[q.input.root]
		doIf(q.input.rootState != nil, func() { q.input.rootEpoch = q.input.rootState.inputEpoch })
	})
	return q
}
func (s *session) requestCurrent(q queuedRequest) bool {
	in := q.input
	if s.shutdown || !in.readOnly && q.epoch != s.epoch {
		return false
	}
	b, opened := s.buffers[in.uri]
	return !in.readOnly || s.root(in.uri) == in.root && s.override == in.override && opened == in.opened && (!opened || b.snapshot.Revision() == in.revision && b.version == in.version && b.unavailable == in.unavailable) && lockVal(&s.catalog.mu, func() bool {
		r := s.catalog.roots[in.root]
		return r == in.rootState && (r == nil || r.inputEpoch == in.rootEpoch)
	})
}
func Serve(in io.Reader, out, log io.Writer, render ...RenderCommand) int {
	opts := Options{}
	doIf(len(render) > 0, func() { opts.Render = render[0] })
	return ServeWithOptions(in, out, log, opts)
}
func ServeWithOptions(in io.Reader, out, log io.Writer, opts Options) int {
	if prev := debug.SetMemoryLimit(-1); !opts.InProcess && prev > 288*1024*1024 {
		debug.SetMemoryLimit(288 * 1024 * 1024)
		defer debug.SetMemoryLimit(prev)
	}
	log = pick(opts.Trace, worktrace.LockedWriter, worktrace.Writer)(log)
	tracer, closeTrace := worktrace.New(log), func() {}
	doIf(opts.Trace, func() { tracer, closeTrace = worktrace.NewEnabled(log) })
	defer closeTrace()
	s, err := session{out: out, log: log, tracer: tracer, render: opts.Render, buffers: map[string]buffer{}, actions: map[string]pendingAction{}, pending: map[string]bool{}}, error(nil)
	if s.catalog, err = newCatalog(s.tracer); err != nil {
		fmt.Fprintln(log, "LSP catalog:", err)
		return 2
	}
	defer s.catalog.cancel()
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
	bgCancel, debounceTimer, debounceC, lanes, bgRun, cleared, due := context.CancelFunc(nil), time.NewTimer(time.Hour), (<-chan time.Time)(nil), [2]requestLane{}, false, map[string]bool{}, time.Time{}
	debounceTimer.Stop()
	defer func() {
		debounceTimer.Stop()
		doIf(bgCancel != nil, bgCancel)
		each(lanes[:], func(l requestLane) { doIf(l.cancel != nil, l.cancel) })
	}()
	cancelQueued := func(q queuedRequest, code int, reason, out string) {
		doIf(out == "cancelled", q.trace.Cancel)
		_ = s.failure(q.message.ID, code, reason)
		q.trace.Reply(out)
		q.trace.Finish(out)
	}
	cancelActive := func(l *requestLane, code int, reason string) {
		l.active.trace.Cancel()
		l.cancel()
		doIf(!l.canceled, func() {
			_ = s.failure(l.active.message.ID, code, reason)
			l.active.trace.Reply(pick(code == -32801, "stale", "cancelled"))
			l.canceled = true
		})
	}
	abort := func(code int, reason string, all bool) {
		for i := range lanes {
			doIf(lanes[i].running && (all || !s.requestCurrent(*lanes[i].active)), func() { cancelActive(&lanes[i], code, reason) })
		}
		doIf(bgRun, bgCancel)
	}
	launch := func(req *queuedRequest, uris []string) {
		ctx, cancel := context.WithTimeout(context.Background(), pick(req != nil && req.message.Method == "workspace/executeCommand", 30*time.Second, 5*time.Second))
		trace := (*worktrace.Span)(nil)
		doIf(req != nil, func() { trace = req.trace })
		doIf(req == nil, func() { trace = s.tracer.Begin("publication", "", nil) })
		ctx, st, bg, laneID := analysis.WithInvocation(workspace.WithSnapshotBudget(trace.Context(ctx), s.catalog.documents.OpenBytes())), s, req == nil, -1
		st.ctx, st.factInput, st.factBoundary, st.factMixed, st.proofs, st.editConfiguration, st.pending, st.workspaces, st.roots, st.buffers, st.actions = ctx, nil, "", false, nil, nil, nil, map[workspaceKey]workspace.Workspace{}, slices.Clone(s.roots), maps.Clone(s.buffers), maps.Clone(s.actions)
		if bg {
			bgRun, bgCancel = true, cancel
		} else {
			laneID = laneFor(req.message.Method)
			lanes[laneID].running, lanes[laneID].canceled, lanes[laneID].cancel, lanes[laneID].active = true, false, cancel, req
		}
		go func() {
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
			err, proofs, facts := error(nil), []catalogProof(nil), (*analysis.Facts)(nil)
			if req != nil {
				st.method, st.focus = req.message.Method, req.input.uri
				_, _, err = st.handle(req.message)
			} else {
				owned := []string(nil)
				for _, uri := range uris {
					b, open := st.buffers[uri]
					name, pErr := filePath(uri)
					isOwned := open && st.root(uri) != "" && pErr == nil && (!workspace.HelmTemplate(st.root(uri), name) || !helmsource.HasActions(b.snapshot.Text()))
					if isOwned && filepath.Base(name) != ".argo-workflows-ls.yaml" && b.unavailable == "" {
						oErr := error(nil)
						isOwned, oErr = analysis.OwnsSnapshot(st.context(), b.snapshot)
						doIf(oErr != nil, func() { fmt.Fprintln(st.log, "diagnostic ownership unresolved:", uri, oErr) })
					}
					if isOwned {
						owned = append(owned, uri)
					} else {
						output.Reset()
						if err = st.publishDiagnostics(uri, []M{}); err != nil || !send(workerResult{output: bytes.Clone(output.Bytes()), epoch: st.epoch, background: true, uri: uri, foreign: true}) {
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
					st.focus, st.method, st.workspaces, st.proofs, st.localPublication = uri, "", map[workspaceKey]workspace.Workspace{}, nil, false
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
			doIf(err == nil && st.factInput != nil && ctx.Err() == nil, func() { facts = analysis.CaptureFacts(ctx, *st.factInput) })
			st.ctx, st.factInput, st.workspaces, st.buffers = nil, nil, nil, nil
			trace.Done()
			send(workerResult{output: bytes.Clone(output.Bytes()), log: logs.Bytes(), state: st, facts: facts, err: err, canceled: ctx.Err() != nil, epoch: st.epoch, background: bg, final: true, proofs: st.proofs, lane: laneID, trace: trace})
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
					} else {
						launch(&q, nil)
						break
					}
				}
			}
			doIf(!bgRun && len(s.pending) > 0 && !due.IsZero() && !time.Now().Before(due), func() { due = time.Time{}; launch(nil, slices.Sorted(maps.Keys(s.pending))) })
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
				doIf(in.err != io.EOF, func() { fmt.Fprintln(log, "LSP transport:", in.err) })
				abort(-32800, "transport closed", true)
				return 2
			}
			m := in.message
			switch {
			case m.Method == "$/cancelRequest":
				if p, ok := unmarshal[struct{ ID json.RawMessage }](m.Params); ok {
					for i := range lanes {
						l := &lanes[i]
						doIf(l.active != nil && bytes.Equal(l.active.message.ID, p.ID) && !l.canceled, func() { cancelActive(l, -32800, "request cancelled") })
						l.queue = slices.DeleteFunc(l.queue, func(q queuedRequest) bool {
							match := bytes.Equal(q.message.ID, p.ID)
							doIf(match, func() { cancelQueued(q, -32800, "request cancelled", "cancelled") })
							return match
						})
					}
				}
				continue
			case m.Method == "":
				continue
			case len(m.ID) > 0 && m.Method != "initialize" && m.Method != "shutdown":
				if l := &lanes[laneFor(m.Method)]; s.shutdown || len(l.queue) >= 8 {
					cancelQueued(queuedRequest{message: m, trace: s.tracer.Begin("request", m.Method, m.ID)}, pick(s.shutdown, -32600, -32803), pick(s.shutdown, "server is shutting down", "request queue is full"), "refused")
				} else {
					l.queue = append(l.queue, s.queueRequest(m))
				}
				continue
			case m.Method == "shutdown":
				abort(-32800, "server is shutting down", true)
				for i := range lanes {
					each(lanes[i].queue, func(q queuedRequest) { cancelQueued(q, -32800, "server is shutting down", "cancelled") })
					lanes[i].queue = nil
				}
				s.pending = map[string]bool{}
			}
			epoch, trace := s.epoch, s.tracer.Begin("input", m.Method, m.ID)
			trace.Start()
			s.ctx = trace.Context(context.Background())
			done, code, err := s.accept(m)
			s.ctx = nil
			trace.Done()
			do1(len(m.ID) > 0, trace.Reply, "delivered")
			trace.Finish("accepted")
			if err != nil || done {
				doIf(err != nil, func() { fmt.Fprintln(log, "LSP:", err) })
				doIf(err == nil, func() { abort(-32800, "server exiting", true) })
				return pick(err != nil, 2, code)
			}
			if epoch != s.epoch {
				clear(cleared)
				abort(-32801, "input changed during request", false)
				due = time.Now().Add(120 * time.Millisecond)
			}
		case res := <-finished:
			doIf(len(res.log) > 0, func() { _, _ = log.Write(res.log) })
			if res.background && !res.final {
				if !s.shutdown && res.epoch == s.epoch && s.catalog.valid(res.proofs) {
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
					delKey(s.pending, res.uri, !keep)
					putIf(cleared, res.uri, true, res.foreign)
				}
				continue
			}
			lane := (*requestLane)(nil)
			doIf(res.background, func() { bgCancel(); bgRun = false })
			doIf(!res.background, func() { lane = &lanes[res.lane]; lane.cancel(); lane.running = false })
			sameEp, cur, valid, editErr := res.epoch == s.epoch, res.epoch == s.epoch && !s.shutdown, s.catalog.valid(res.proofs), error(nil)
			doIf(lane != nil, func() { cur = s.requestCurrent(*lane.active) })
			if lane != nil && cur && valid && !res.canceled && !lane.canceled && res.err == nil && res.state.editConfiguration != nil {
				ctx, cancel := context.WithTimeout(res.trace.Context(s.catalog.ctx), 5*time.Second)
				editErr = s.checkEditConfiguration(ctx, res.state.editConfiguration)
				cancel()
				cur, valid = s.requestCurrent(*lane.active), editErr == nil && s.catalog.valid(res.proofs)
			}
			outcome := "discarded"
			if cur && valid && !res.canceled && (lane == nil || !lane.canceled) {
				outcome = "delivered"
				if res.err != nil {
					fmt.Fprintln(log, "LSP worker:", res.err)
					return 2
				}
				if !res.background {
					if _, err := out.Write(res.output); err != nil {
						return 2
					}
					res.trace.Reply("delivered")
					set2(&s.actions, &s.actionSequence, editMethod(lane.active.message.Method), res.state.actions, res.state.actionSequence)
				}
				do2(sameEp && res.facts != nil, s.catalog.retainFacts, res.facts, res.proofs)
			} else if lane != nil && !lane.canceled {
				stale := !cur || !valid
				outcome = pick(stale, "stale", "cancelled")
				if editErr != nil {
					_ = s.failureError(lane.active.message.ID, -32801, lane.active.message.Method, editErr)
				} else {
					_ = s.failure(lane.active.message.ID, pick(stale, -32801, -32800), pick(stale, "workspace input changed during request", "request timed out or cancelled"))
				}
				res.trace.Reply(outcome)
			}
			if res.background && cur && res.canceled {
				for uri := range s.pending {
					if err := s.publishDiagnostics(uri, []M{analysisStatus("WF_ANALYSIS_INCOMPLETE", "analysis deadline exceeded")}); err != nil {
						return 2
					}
					delete(s.pending, uri)
				}
			}
			doIf(lane != nil, func() { lane.active = nil })
			res.trace.Finish(outcome)
			doIf(!s.shutdown && len(s.pending) > 0 && due.IsZero(), func() { due = time.Now().Add(120 * time.Millisecond) })
		case <-s.catalog.events:
			uris, lines := []string(nil), []string(nil)
			s.catalog.locked(func() {
				uris, lines, s.catalog.publications, s.catalog.logs = slices.Sorted(maps.Keys(s.catalog.publications)), slices.Collect(maps.Values(s.catalog.logs)), map[string]bool{}, map[string]string{}
			})
			each(lines, func(line string) { fmt.Fprintln(log, line) })
			if !s.shutdown && len(uris) > 0 {
				each(uris, func(u string) { _, ok := s.buffers[u]; putIf(s.pending, u, true, ok && !cleared[u]) })
				doIf(due.IsZero(), func() { due = time.Now().Add(120 * time.Millisecond) })
			}
		case <-debounceC:
		}
	}
}
func newCatalog(tracers ...*worktrace.Tracer) (c *catalog, err error) {
	defer lcatch(&err)
	ctx, cancel := context.WithCancel(context.Background())
	c = &catalog{ctx: ctx, cancel: cancel, documents: lmust(shared.NewDocuments(shared.DocumentLimits{Entries: 100002, FileBytes: 5 * 1024 * 1024, OpenBytes: catalogTextLimit})), index: lmust(index.New(index.Limits{Files: 100000, Symbols: 1000000, References: 2000000, Bytes: catalogTextLimit})), queue: lmust(shared.NewWorkQueue(512, 100002)), roots: map[string]*catalogRoot{}, files: map[source.URI]*catalogFile{}, events: make(chan struct{}, 1), discoverWake: make(chan struct{}, 1), publications: map[string]bool{}, logs: map[string]string{}}
	doIf(len(tracers) > 0, func() { c.tracer = tracers[0] })
	go c.discover()
	go c.worker()
	go c.worker()
	return c, nil
}
func (c *catalog) scopeReadyLocked(r *catalogRoot, t string) bool {
	return r != nil && r.problem == "" && r.scanProblem == "" && r.done && r.unknown == 0 && r.unready[t] == 0
}
func (c *catalog) stale(u source.URI, f *catalogFile, r *catalogRoot, st, ep uint64) bool {
	return c.files[u] != f || f.stamp != st || c.roots[f.root] != r || r == nil || r.epoch != ep
}
func (c *catalog) addFile(u source.URI, f *catalogFile) {
	f.querySlot, c.queryFiles, c.files[u] = len(c.queryFiles), append(c.queryFiles, u), f
}
func (st catalogReadiness) add(delta int) {
	if r := st.root; r != nil {
		bump := func(m *map[string]int, k string) {
			doIf(*m == nil, func() { *m = map[string]int{} })
			(*m)[k] += delta
			delKey(*m, k, (*m)[k] == 0)
		}
		r.known += delta
		doIf(st.target == "", func() { r.unknown += delta })
		do2(st.target != "", bump, &r.members, st.target)
		doIf(st.pending, func() { r.pending += delta })
		do2(st.unready, bump, &r.unready, st.target)
	}
}
func (c *catalog) refreshReadiness(uri source.URI) {
	if f := c.files[uri]; f != nil {
		pend := c.queue != nil && c.queue.Pending(uri)
		if next := (catalogReadiness{c.roots[f.root], f.target.ID, pend || f.blocked || f.problem != "" || f.invalidated, pend}); next != f.readiness {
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
			doIf(clearTarget, func() { f.target = workspace.Target{} })
			c.mark(uri, shared.Background, true)
			putIf(c.publications, string(uri), true, notifyOpen && f.opened)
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
func (s *session) accept(m message) (bool, int, error) {
	if slices.Contains([]string{"initialize", "textDocument/didOpen", "textDocument/didChange", "textDocument/didClose", "textDocument/didSave", "workspace/didChangeWorkspaceFolders", "workspace/didChangeConfiguration", "workspace/didChangeWatchedFiles"}, m.Method) {
		s.catalog.mu.Lock()
		defer s.catalog.mu.Unlock()
		done, code, err := s.handle(m)
		do2(err == nil && !done && s.initialized && !s.shutdown, s.catalog.syncInputs, s, m)
		return done, code, err
	}
	return s.handle(m)
}
func (c *catalog) syncInputs(s *session, m message) {
	cur, rootsChanged := map[string]bool{}, m.Method == "workspace/didChangeWorkspaceFolders"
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
			rootsChanged, r = true, &catalogRoot{header: workspace.Workspace{Root: root}, priority: map[string]bool{}, problem: "configuration pending"}
			c.roots[root] = r
		}
		cfgURI, overlay, unavail, _ := s.configOverlay(root)
		cfgEv := m.Method == "workspace/didChangeConfiguration" || hasWP && (wp.TextDocument.URI == cfgURI || slices.ContainsFunc(wp.Changes, func(ch wpChange) bool { return ch.URI == cfgURI }))
		changed := r.override != s.override || !(r.overlay == overlay || r.overlay != nil && overlay != nil && *r.overlay == *overlay) || r.unavailable != unavail || cfgEv
		r.override, r.overlay, r.unavailable = s.override, overlay, unavail
		if changed {
			r.epoch, r.inputEpoch, r.reported, r.checked, r.nextPass, r.problem, r.scanProblem, r.complete = r.epoch+1, r.inputEpoch+1, false, time.Time{}, time.Time{}, cmp.Or(unavail, "configuration pending"), "", false
			doIf(unavail != "", r.notifyHeader)
			c.resetRootFiles(root, true, true)
			wakeChan(c.events)
			wakeChan(c.discoverWake)
		}
	}
	eachMap(c.roots, func(root string, st *catalogRoot) {
		doIf(!cur[root], func() { rootsChanged = true; st.notifyHeader(); delete(c.roots, root) })
	})
	if rootsChanged {
		eachMap(c.roots, func(_ string, r *catalogRoot) {
			r.epoch, r.inputEpoch, r.done, r.complete, r.reported, r.nextPass = r.epoch+1, r.inputEpoch+1, false, false, false, time.Time{}
		})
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
			}
		}
	}
	for addr, b := range s.buffers {
		uri, root := source.URI(addr), c.rootFor(source.URI(addr))
		if p, _ := filePath(addr); root != "" && filepath.Base(p) != ".argo-workflows-ls.yaml" {
			if f, _ := c.ensureFile(uri, root, &c.roots[root].problem); f != nil && !(f.opened && f.revision == b.snapshot.Revision() && f.blocked == (b.unavailable != "")) {
				if f.opened, f.revision, f.blocked, f.seen = true, b.snapshot.Revision(), b.unavailable != "", c.roots[root].membership.Observe(); f.blocked {
					f.stamp, f.problem = f.stamp+1, b.unavailable
					c.queue.Remove(uri)
					c.removeFacts(uri)
					c.refreshReadiness(uri)
				} else {
					c.mark(uri, shared.Current, true)
					putIf(c.roots[root].priority, filepath.Dir(p), true, len(c.roots[root].priority) < 64)
				}
			}
		}
	}
	do2(hasWP && m.Method == "textDocument/didSave", c.diskEvent, source.URI(wp.TextDocument.URI), false)
	each(pick(hasWP && m.Method != "textDocument/didSave", wp.Changes, nil), func(ch wpChange) {
		c.diskEvent(source.URI(ch.URI), ch.Type == 3)
	})
}
func (c *catalog) diskEvent(uri source.URI, deleted bool) {
	defer lcatch(nil)
	root := c.rootFor(uri)
	_, open := c.documents.Snapshot(uri)
	lstop(open || root == "")
	do1(deleted, c.remove, uri)
	lstop(deleted)
	p, err := filePath(string(uri))
	lstop(err != nil)
	if ok, err := workspace.Candidate(c.roots[root].header, p, c.rootNames()); err != nil {
		c.roots[root].problem = err.Error()
	} else if ok {
		if f, _ := c.ensureFile(uri, root, &c.roots[root].problem); f != nil {
			f.seen = c.roots[root].membership.Observe()
			c.documents.Invalidate(uri)
			c.mark(uri, shared.Related, true)
		}
	}
}
func (c *catalog) mark(uri source.URI, pri shared.Priority, inv bool) {
	defer c.refreshReadiness(uri)
	if f := c.files[uri]; f != nil && !f.blocked {
		r := c.roots[f.root]
		if inv {
			f.stamp, f.observed = f.stamp+1, false
			c.invalidate(uri, f)
			doIf(r != nil, func() { r.complete, r.reported = false, false })
		}
		if r != nil && r.problem == "" {
			if err := c.queue.Put(shared.Job{URI: uri, Priority: pick(f.opened, shared.Current, pri)}); err != nil {
				f.problem = err.Error()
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
	ch, err := c.index.Remove(uri)
	do1(err == nil, c.affected, ch.Affected)
	doIf(c.files[uri] != nil, func() { c.files[uri].invalidated = true })
}
func (c *catalog) remove(uri source.URI) {
	c.documents.Invalidate(uri)
	doIf(c.reading[uri] != nil, func() { done := c.reading[uri]; delete(c.reading, uri); close(done) })
	c.queue.Remove(uri)
	c.removeFacts(uri)
	if f := c.files[uri]; f != nil {
		c.symbolBytes, c.symbolCount = c.symbolBytes-f.symbolBytes, c.symbolCount-len(f.symbols)
		f.readiness.add(-1)
		c.removeQueryFile(uri, f)
	}
	delete(c.files, uri)
}
func (c *catalog) affected(uris []source.URI) {
	seen, queue := map[source.URI]bool{}, []source.URI{}
	add := func(u source.URI) { doIf(!seen[u], func() { seen[u], queue = true, append(queue, u) }) }
	each(uris, add)
	type sk struct {
		s index.Scope
		k index.Key
	}
	for keys := map[sk]bool{}; len(queue) > 0; queue = queue[1:] {
		u := queue[0]
		putIf(c.publications, string(u), true, c.files[u] != nil && c.files[u].opened)
		if f, found, _ := c.index.GetFile(u); found && f.Fresh {
			for _, sym := range f.Facts.Symbols {
				if k := (sk{f.Scope, sym.Key}); !keys[k] {
					keys[k] = true
					deps, _ := c.index.Dependents(f.Scope, sym.Key)
					each(deps, add)
				}
			}
		}
	}
	do1(len(c.publications) > 0, wakeChan, c.events)
}
func (c *catalog) worker() {
	for c.ctx.Err() == nil {
		if t, ok := c.queue.Pop(); ok {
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
	uri, f, r, stamp, epoch, header, override, opened, roots := job.URI, (*catalogFile)(nil), (*catalogRoot)(nil), uint64(0), uint64(0), workspace.Workspace{}, "", false, []string(nil)
	if lockVal(&c.mu, func() bool {
		f = c.files[uri]
		doIf(f != nil, func() { r = c.roots[f.root] })
		if f == nil || f.blocked || r == nil || r.problem != "" {
			return true
		}
		stamp, epoch, header, override, opened, roots = f.stamp, r.epoch, r.header, r.override, f.opened, c.rootNames()
		return false
	}) {
		return
	}
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	trace := c.tracer.Begin("index", "", nil)
	trace.Start()
	ctx, prepErr := trace.Context(ctx), error(nil)
	defer func() { trace.Done(); trace.Finish("finished") }()
	defer func() { doIf(prepErr != nil, func() { c.finishFile(uri, f, stamp, epoch, prepErr) }) }()
	defer lcatch(&prepErr)
	if !opened && !lmust(workspace.Candidate(header, lmust(filePath(string(uri))), roots)) {
		c.locked(func() { do1(!c.stale(uri, f, r, stamp, epoch), c.remove, uri) })
		return
	}
	sel := lmust(workspace.OpenDocument(header, lmust(source.New(uri, 0, "")), override))
	c.locked(func() {
		doIf(!c.stale(uri, f, r, stamp, epoch), func() { f.target = sel.Target; c.refreshReadiness(uri) })
	})
	read := lmust(c.readSnapshot(ctx, uri))
	stamp = read.input.stamp
	doc := lmust(workspace.OpenDocument(header, read.Snapshot, override))
	snap, hash, ticket, change, reused, err := read.Snapshot, sha256.Sum256([]byte(read.Snapshot.Text())), index.Ticket{}, index.Change{}, false, error(nil)
	c.locked(func() {
		unchanged := f.hash == hash && f.config == r.identity && f.target.ID == doc.Target.ID && f.problem == ""
		lstop(c.stale(uri, f, r, stamp, epoch) || unchanged && !f.invalidated)
		if ticket, err = c.index.Begin(uri, index.Scope(doc.Target.ID), snap.Revision()); err == nil {
			f.invalidated = true
			if unchanged {
				if change, err = c.index.Reuse(ticket); err == nil {
					reused = true
				} else if errors.Is(err, index.ErrNoPrevious) {
					err = nil
				}
			}
		}
		c.refreshReadiness(uri)
	})
	lcheck(err)
	summary, facts := analysis.FileSummary{}, (*analysis.Facts)(nil)
	doIf(!reused, func() {
		ctx = analysis.WithInvocation(ctx)
		if summary, err = analysis.Summarize(ctx, header, doc); err == nil {
			facts = analysis.CaptureDocumentFacts(ctx, doc)
		}
	})
	c.locked(func() {
		defer c.refreshReadiness(uri)
		lstop(c.stale(uri, f, r, stamp, epoch))
		fail := func(msg string) { f.problem, r.complete = msg, false; wakeChan(c.events) }
		doIf(!reused, func() { r.parses++ })
		if err != nil {
			fail(err.Error())
			return
		}
		if !reused {
			sb := 0
			each(summary.Symbols, func(sym analysis.DomainSymbol) { sb += len(sym.Name) + len(sym.Container) + len(sym.Location.URI) + 64 })
			if sb > 64*1024*1024-(c.symbolBytes-f.symbolBytes) || len(summary.Symbols) > 1000000-(c.symbolCount-len(f.symbols)) {
				fail("document symbol summaries exceed the bounded index budget")
				return
			}
			if change, err = c.index.Commit(ticket, summary.Facts); err != nil {
				fail(err.Error())
				return
			}
			c.symbolBytes, c.symbolCount, f.symbols, f.symbolBytes, f.owned = c.symbolBytes+sb-f.symbolBytes, c.symbolCount+len(summary.Symbols)-len(f.symbols), summary.Symbols, sb, summary.Owned
			do1(ctx.Err() == nil, c.facts.Store, facts)
		}
		f.hash, f.target, f.config, f.revision, f.problem, f.invalidated = hash, doc.Target, r.identity, snap.Revision(), "", false
		c.affected(change.Affected)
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
			wakeChan(c.events)
		}
	})
}
func (c *catalog) readSnapshot(ctx context.Context, uri source.URI) (read catalogSnapshot, err error) {
	defer lcatch(&err)
	for {
		p, ticket, done, pending, ready := "", shared.ReadTicket{}, (chan struct{})(nil), (chan struct{})(nil), false
		c.locked(func() {
			if f := c.files[uri]; f != nil && f.blocked {
				lcheck(errors.New(cmp.Or(f.problem, "opened document is unavailable")))
			}
			if snap, open := c.documents.Snapshot(uri); open {
				read, ready = c.observeSnapshot(uri, snap), true
				return
			}
			if pending = c.reading[uri]; pending != nil {
				return
			}
			p = lmust(filePath(string(uri)))
			doIf(c.reading == nil, func() { c.reading = map[source.URI]chan struct{}{} })
			done = make(chan struct{})
			c.reading[uri] = done
			ticket, err = c.documents.BeginRead(uri)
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
			c.locked(func() { doIf(c.reading[uri] == done, func() { delete(c.reading, uri); close(done) }) })
			return catalogSnapshot{}, err
		}
		return c.readDiskSnapshot(ctx, uri, p, ticket, done)
	}
}
func (c *catalog) readDiskSnapshot(ctx context.Context, uri source.URI, p string, ticket shared.ReadTicket, done chan struct{}) (read catalogSnapshot, err error) {
	defer lcatch(&err)
	defer c.locked(func() { doIf(c.reading[uri] == done, func() { delete(c.reading, uri); close(done) }) })
	defer c.documents.DiscardRead(ticket)
	text := lmust(workspace.ReadText(ctx, p))
	lcheck(ctx.Err())
	c.mu.Lock()
	defer c.mu.Unlock()
	snap, f := lmust(c.documents.PublishRead(ticket, text)), c.files[uri]
	doIf(f != nil && c.roots[f.root] != nil, func() {
		r := c.roots[f.root]
		r.reads, r.bytes = r.reads+1, r.bytes+uint64(len(text))
	})
	read = c.observeSnapshot(uri, snap)
	doIf(f != nil && f.hash == read.input.hash && f.revision != 0, func() { read.Snapshot = lmust(source.New(uri, f.revision, text)) })
	return read, nil
}
func (c *catalog) observeSnapshot(uri source.URI, snap source.Snapshot) catalogSnapshot {
	hash := sha256.Sum256([]byte(snap.Text()))
	read, f := catalogSnapshot{Snapshot: snap, input: catalogInput{hash: hash}}, c.files[uri]
	if f == nil {
		return read
	}
	if read.changed = pick(f.observed, f.observedHash, f.hash) != hash && (f.observed || !f.invalidated); read.changed {
		f.stamp++
		c.invalidate(uri, f)
		doIf(c.roots[f.root] != nil, func() { r := c.roots[f.root]; r.complete, r.reported = false, false })
	}
	f.observedHash, f.observed, read.input.stamp, read.repaired = hash, true, f.stamp, read.changed || f.hash != hash
	c.refreshReadiness(uri)
	return read
}
func (c *catalog) header(root string) (w workspace.Workspace, ok bool, err error) {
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
func (c *catalog) document(ctx context.Context, uri string) (doc workspace.Document, proof catalogProof, err error) {
	defer lcatch(&err)
	for {
		lcheck(ctx.Err())
		root, override, r, f, header, wait := "", "", (*catalogRoot)(nil), (*catalogFile)(nil), workspace.Workspace{}, (chan struct{})(nil)
		c.locked(func() {
			root = c.rootFor(source.URI(uri))
			r = c.roots[root]
			lreq(r != nil, errors.New("document is outside workspace"))
			lreq(r.problem == "" || r.problem == "configuration pending", errors.New(r.problem))
			if r.problem == "configuration pending" {
				doIf(r.headerReady == nil, func() { r.headerReady = make(chan struct{}) })
				wait = r.headerReady
				return
			}
			header, override, f, proof = r.header, r.override, c.files[source.URI(uri)], catalogProof{root: root, epoch: r.epoch}
			doIf(f != nil, func() { proof.files = map[source.URI]catalogInput{source.URI(uri): {f.stamp, f.hash}} })
		})
		if wait != nil {
			select {
			case <-ctx.Done():
				return workspace.Document{}, catalogProof{}, ctx.Err()
			case <-wait:
				continue
			}
		}
		read := lmust(c.readSnapshot(ctx, source.URI(uri)))
		doc = lmust(workspace.OpenDocument(header, read.Snapshot, override))
		c.locked(func() {
			lreq(!(c.roots[root] != r || r.epoch != proof.epoch || c.files[source.URI(uri)] != f || f != nil && f.stamp != read.input.stamp), shared.ErrStale)
			doIf(f != nil, func() {
				doIf(read.changed || read.repaired && !c.queue.Pending(source.URI(uri)), func() { c.mark(source.URI(uri), shared.Related, false) })
				proof.repaired, proof.files[source.URI(uri)] = read.repaired, catalogInput{f.stamp, read.input.hash}
			})
		})
		c.facts.Restore(ctx, workspace.Workspace{Documents: []workspace.Document{doc}})
		return doc, proof, nil
	}
}
func (c *catalog) closure(ctx context.Context, header workspace.Workspace, selected, focus string, reverse, all, repair bool) (queue []source.URI, err error) {
	defer lcatch(&err)
	ctx, seen := analysis.WithInvocation(ctx), map[source.URI]bool{}
	add := func(u source.URI) { doIf(!seen[u], func() { seen[u], queue = true, append(queue, u) }) }
	do1(focus != "", add, source.URI(focus))
	doIf(all || reverse, func() {
		c.locked(func() {
			eachMap(c.files, func(u source.URI, f *catalogFile) {
				do1(f.root == header.Root && f.owned && (all || f.opened) && (selected == "" || f.target.Scope == selected), add, u)
			})
		})
	})
	type vk struct {
		s index.Scope
		k index.Key
		r bool
	}
	visited := map[vk]bool{}
	for n := 0; n < len(queue); n++ {
		lcheck(ctx.Err())
		uri := queue[n]
		f, found, _ := c.index.GetFile(uri)
		if (!found || !f.Fresh) && string(uri) == focus {
			doc, _, dErr := c.document(ctx, focus)
			lcheck(dErr)
			f = index.File{URI: uri, Scope: index.Scope(doc.Target.ID), Facts: lmust(analysis.Summarize(ctx, header, doc)).Facts, Fresh: true}
		}
		if f.Fresh {
			keys := slices.Clone(f.Facts.Dependencies)
			each(f.Facts.References, func(ref index.Reference) { keys = append(keys, ref.Target) })
			for _, k := range keys {
				lcheck(ctx.Err())
				if id := (vk{f.Scope, k, false}); !visited[id] {
					visited[id] = true
					defs, _ := c.index.Definitions(f.Scope, k)
					doIf(repair && string(uri) == focus && len(defs) == 0, func() { defs = lmust(analysis.ResourceAlternatives(ctx, c.index, f.Scope, k)) })
					each(defs, func(d index.Definition) { add(d.URI) })
				}
			}
			if reverse {
				for _, sym := range f.Facts.Symbols {
					lcheck(ctx.Err())
					if id := (vk{f.Scope, sym.Key, true}); !visited[id] {
						visited[id] = true
						deps, _ := c.index.Dependents(f.Scope, sym.Key)
						each(deps, add)
					}
				}
			}
		}
	}
	slices.Sort(queue)
	return queue, nil
}
func (c *catalog) validLocked(proofs []catalogProof) bool {
	return !slices.ContainsFunc(proofs, func(proof catalogProof) bool {
		r := c.roots[proof.root]
		if r == nil || r.epoch != proof.epoch {
			return true
		}
		for sc, gen := range proof.states {
			if !c.scopeReadyLocked(r, string(sc)) || c.scopeGeneration(r, string(sc)) != gen {
				return true
			}
		}
		for uri, in := range proof.files {
			if f := c.files[uri]; f == nil || !f.invalidated && f.hash != in.hash || f.stamp != in.stamp {
				return true
			}
		}
		return false
	})
}
func (c *catalog) candidateProof(root string, cands []index.Definition) (proof catalogProof, ok bool) {
	proof = catalogProof{root: root, files: map[source.URI]catalogInput{}}
	return proof, lockVal(&c.mu, func() bool {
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
}
func (c *catalog) workspace(ctx context.Context, root, selected, focus string, reverse, all, repair bool) (w workspace.Workspace, proof catalogProof, err error) {
	defer lcatch(&err)
	proof, inc := catalogProof{root: root, files: map[source.URI]catalogInput{}, states: map[index.Scope]uint64{}}, map[string]bool{}
	c.locked(func() {
		r := c.roots[root]
		lreq(r != nil, errors.New("workspace index is not initialized"))
		lreq(r.problem == "", errors.New(r.problem))
		w, proof.epoch = r.header, r.epoch
		each(w.Targets, func(t workspace.Target) {
			doIf(selected == "" || t.Scope == selected, func() {
				if c.scopeReadyLocked(r, t.ID) {
					proof.states[index.Scope(t.ID)] = c.scopeGeneration(r, t.ID)
				} else {
					inc[t.ID] = true
				}
			})
		})
	})
	uris := lmust(c.closure(ctx, w, selected, focus, reverse, all, repair))
	w.Documents, w.IncompleteScopes = nil, inc
	for _, uri := range uris {
		doc, obs, dErr := c.document(ctx, string(uri))
		if dErr != nil {
			doIf(os.IsNotExist(dErr), func() { c.locked(func() { c.remove(uri) }) })
			proof.states, w.NotEvaluated = nil, append(w.NotEvaluated, string(uri)+": "+dErr.Error())
			each(w.Targets, func(t workspace.Target) { w.IncompleteScopes[t.ID] = true })
		} else if selected == "" || doc.Target.Scope == selected {
			c.locked(func() {
				f := c.files[uri]
				doIf(obs.repaired, func() { delete(proof.states, index.Scope(doc.Target.ID)); w.IncompleteScopes[doc.Target.ID] = true })
				putIf(w.IncompleteScopes, doc.Target.ID, true, f == nil || f.problem != "" || f.invalidated)
				in, ok := obs.files[uri]
				putIf(proof.files, uri, in, ok)
				delKey(w.IncompleteScopes, doc.Target.ID, strings.HasPrefix(doc.Target.Scope, "opened:") && f != nil && f.problem == "")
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
			doIf(r.scanner != nil, func() { _ = r.scanner.Close() })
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
		c.locked(func() { eachMap(c.roots, func(_ string, r *catalogRoot) { cur[r] = true }) })
		eachMap(active, func(r *catalogRoot, _ bool) { doIf(!cur[r] && r.scanner != nil, func() { _ = r.scanner.Close() }) })
		active = cur
		for r := range cur {
			c.discoverRoot(r)
			c.locked(func() {
				if c.roots[r.header.Root] == r && !r.reported && time.Since(r.reportedAt) >= time.Second {
					st := pick(r.problem != "", "Failed", pick(!r.done, "Discovering", "Indexing"))
					data, _ := json.Marshal(M{"phase": "index", "state": st, "root": r.header.Root, "pass": r.pass, "knownFiles": r.known, "queue": c.queue.Len(), "reads": r.reads, "readBytes": r.bytes, "parses": r.parses, "problem": r.problem})
					c.logs[r.header.Root], r.reportedAt = string(data), time.Now()
					doIf(st == "Failed", func() { r.lastState, r.reported = st, true })
					wakeChan(c.events)
				}
			})
		}
	}
}
func (c *catalog) refreshHeader(r *catalogRoot) {
	c.mu.Lock()
	if r.unavailable != "" || r.problem != "configuration pending" && time.Since(r.checked) < 30*time.Second {
		c.mu.Unlock()
		return
	}
	r.checked = time.Now()
	name, override, overlay, epoch := r.header.Root, r.override, r.overlay, r.epoch
	c.mu.Unlock()
	trace := c.tracer.Begin("header", "", nil)
	trace.Start()
	defer func() { trace.Done(); trace.Finish("finished") }()
	header, err := workspace.Describe(trace.Context(c.ctx), name, override, overlay)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.roots[name] != r || r.epoch != epoch {
		do1(c.roots[name] == r && r.problem == "configuration pending", wakeChan, c.discoverWake)
		return
	}
	if err != nil {
		doIf(r.problem != err.Error(), func() { r.epoch++ })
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
func (c *catalog) discoverRoot(r *catalogRoot) {
	defer lcatch(nil)
	c.refreshHeader(r)
	epoch, name, pri, restart := uint64(0), "", map[string]bool(nil), false
	c.locked(func() {
		lstop(r.problem != "")
		epoch, name, pri, restart, r.priority = r.epoch, r.header.Root, r.priority, r.scanner == nil || r.scanEpoch != r.epoch || r.done && !r.nextPass.IsZero() && !time.Now().Before(r.nextPass), map[string]bool{}
	})
	if restart {
		doIf(r.scanner != nil, func() { _ = r.scanner.Close() })
		scanner, err := shared.NewScanner([]string{name}, shared.ScanOptions{Extensions: []string{".yaml", ".yml"}, ExcludeDirs: []string{".git", "node_modules", "vendor", ".argo-ls"}, MaxDirectories: 100000})
		c.locked(func() {
			r.scanner, r.scanEpoch, r.done, r.nextPass, r.reported, r.complete, r.scanProblem, r.pass, r.scanPass = scanner, epoch, false, time.Time{}, false, false, "", r.pass+1, r.membership.Start()
			doIf(err != nil, func() { r.scanProblem, r.done = err.Error(), true })
		})
	}
	lstop(r.scanner == nil)
	eachMap(pri, func(p string, _ bool) { _ = r.scanner.Prioritize(p) })
	c.locked(func() {
		doIf(c.roots[name] != r || r.epoch != epoch || r.done || c.queue.Len() > 448, func() { c.finishPass(r); lstop(true) })
	})
	ctx, cancel := context.WithTimeout(c.ctx, 50*time.Millisecond)
	batch, err := r.scanner.Next(ctx, 64)
	cancel()
	c.locked(func() {
		lstop(r.epoch != epoch || c.roots[name] != r)
		each(batch.Issues, func(is shared.ScanIssue) { r.scanProblem = fmt.Sprintf("%s: %v", is.Path, is.Err) })
		doIf(err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled), func() { r.scanProblem = err.Error() })
		setIf(&r.scanProblem, batch.Done && !batch.Complete && r.scanProblem == "", "workspace discovery is incomplete")
	})
	for _, p := range batch.Files {
		header, roots := workspace.Workspace{}, []string(nil)
		c.locked(func() {
			lstop(c.roots[r.header.Root] != r || r.epoch != epoch)
			header, roots = r.header, c.rootNames()
		})
		ok, cErr := workspace.Candidate(header, p, roots)
		addr, uriErr := fileuri.FromPath(p)
		c.locked(func() {
			lstop(r.epoch != epoch || c.roots[header.Root] != r)
			if e := cmp.Or(uriErr, cErr); e != nil {
				r.scanProblem = e.Error()
			} else if ok {
				uri := source.URI(addr)
				if f, added := c.ensureFile(uri, header.Root, &r.scanProblem); f != nil {
					setIf(&r.complete, added, false)
					obs := r.membership.Seen(f.seen)
					f.seen = r.membership.Observe()
					doIf(!f.opened && !obs && !c.queue.Pending(uri), func() { c.mark(uri, shared.Background, false) })
				}
			}
		})
	}
	c.locked(func() { doIf(c.roots[name] == r && r.epoch == epoch, func() { r.done = batch.Done; c.finishPass(r) }) })
}
func (c *catalog) finishPass(r *catalogRoot) {
	defer lcatch(nil)
	lstop(c.roots[r.header.Root] != r || r.scanEpoch != r.epoch || !r.done || r.reported || r.pending != 0)
	r.membership.Finish(r.scanPass, r.problem == "" && r.scanProblem == "")
	failed, known, inc := r.problem != "" || r.scanProblem != "", 0, map[string]bool{}
	globalFailure := failed
	for uri, f := range c.files {
		if f.root == r.header.Root {
			if !f.opened && r.scanPass.Missing(f.seen) {
				c.remove(uri)
			} else {
				lstop(c.queue.Pending(uri))
				known++
				bad := f.problem != "" || f.blocked || f.invalidated
				failed, globalFailure = failed || bad || f.target.ID == "", globalFailure || f.target.ID == ""
				putIf(inc, f.target.ID, true, bad)
			}
		}
	}
	r.complete, r.reported = !failed, true
	doIf(r.nextPass.IsZero(), func() { r.nextPass = time.Now().Add(30 * time.Second) })
	st := pick(failed, "Limited", "Ready")
	data, _ := json.Marshal(M{"phase": "index", "state": st, "root": r.header.Root, "generation": r.epoch, "pass": r.pass, "files": known, "queue": c.queue.Len(), "reads": r.reads, "readBytes": r.bytes, "parses": r.parses, "retainedTextBytes": c.documents.OpenBytes(), "symbolBytes": c.symbolBytes})
	c.logs[r.header.Root], r.reportedAt = string(data), time.Now()
	eachMap(c.files, func(u source.URI, f *catalogFile) {
		putIf(c.publications, string(u), true, f.root == r.header.Root && f.opened && (st != r.lastState || f.awaiting && !globalFailure && !inc[f.target.ID]))
	})
	r.lastState = st
	wakeChan(c.events)
}
func (c *catalog) removeQueryFile(uri source.URI, f *catalogFile) {
	if slot := f.querySlot; slot >= 0 && slot < len(c.queryFiles) && c.queryFiles[slot] == uri {
		last := len(c.queryFiles) - 1
		moved := c.queryFiles[last]
		c.queryFiles[slot], c.queryFiles[last], c.queryFiles, c.queryEpoch = moved, "", c.queryFiles[:last], c.queryEpoch+1
		doIf(c.files[moved] != nil, func() { c.files[moved].querySlot = slot })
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
func (c *catalog) symbolPage(ctx context.Context, cur *symbolCursor, rem int) (page []symbolFile, work int, err error) {
	defer lcatch(&err)
	lcheck(c.lockSymbols(ctx))
	defer c.mu.Unlock()
	lreq(cur.epoch == c.queryEpoch, index.ErrQueryChanged)
	page = make([]symbolFile, 0, workspaceSymbolPageSize)
	for cur.next < cur.end && work < workspaceSymbolPageSize {
		lcheck(ctx.Err())
		lreq(work < rem, index.ErrQueryBudget)
		uri := c.queryFiles[cur.next]
		cur.next, work = cur.next+1, work+1
		if f := c.files[uri]; f != nil && !f.invalidated && !f.blocked && f.problem == "" && c.roots[f.root] != nil {
			page = append(page, symbolFile{uri, f.root, c.roots[f.root].epoch, catalogInput{f.stamp, f.hash}, f.symbols})
		}
	}
	return page, work, nil
}
func cmpSym(a, b symbolMatch) int {
	return cmp.Or(cmp.Compare(a.uri, b.uri), cmp.Compare(a.ordinal, b.ordinal))
}
func (c *catalog) workspaceSymbols(ctx context.Context, query string, maxWork int) (items []M, proofs []catalogProof, err error) {
	defer lcatch(&err)
	lcheck(c.lockSymbols(ctx))
	cur := symbolCursor{end: len(c.queryFiles), epoch: c.queryEpoch}
	c.mu.Unlock()
	lreq(maxWork > 0, index.ErrQueryBudget)
	matches, rem := []symbolMatch{}, maxWork
	for cur.next < cur.end {
		page, work, pErr := c.symbolPage(ctx, &cur, rem)
		rem -= work
		lcheck(pErr)
		for _, f := range page {
			for ord, sym := range f.symbols {
				lcheck(ctx.Err())
				lreq(rem > 0, index.ErrQueryBudget)
				rem--
				if strings.Contains(sym.Name, query) {
					matches = append(matches, symbolMatch{sym, f.uri, ord, f.root, f.epoch, f.input})
					doIf(len(matches) >= workspaceSymbolLimit*2, func() { slices.SortFunc(matches, cmpSym); matches = matches[:workspaceSymbolLimit] })
				}
			}
		}
	}
	lcheck(ctx.Err())
	lcheck(c.lockSymbols(ctx))
	ok := cur.epoch == c.queryEpoch
	c.mu.Unlock()
	lreq(ok, index.ErrQueryChanged)
	return symbolResult(ctx, matches)
}
func symbolResult(ctx context.Context, matches []symbolMatch) (result []M, proofs []catalogProof, err error) {
	defer lcatch(&err)
	lcheck(ctx.Err())
	slices.SortFunc(matches, cmpSym)
	setIf(&matches, len(matches) > workspaceSymbolLimit, matches[:min(len(matches), workspaceSymbolLimit)])
	out, byRoot := make([]M, 0, len(matches)), map[string]*catalogProof{}
	for _, m := range matches {
		lcheck(ctx.Err())
		p := byRoot[m.root]
		doIf(p == nil, func() {
			p = &catalogProof{root: m.root, epoch: m.epoch, files: map[source.URI]catalogInput{}}
			byRoot[m.root] = p
		})
		lreq(p.epoch == m.epoch, index.ErrQueryChanged)
		p.files[m.uri] = m.input
		out = append(out, M{"name": m.symbol.Name, "kind": m.symbol.Kind, "location": m.symbol.Location, "containerName": m.symbol.Container})
	}
	outProofs := make([]catalogProof, 0, len(byRoot))
	eachMap(byRoot, func(_ string, p *catalogProof) { outProofs = append(outProofs, *p) })
	lcheck(ctx.Err())
	return out, outProofs, nil
}
