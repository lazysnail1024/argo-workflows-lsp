// Package lsp owns stdio framing and adapts standard LSP messages to immutable inputs.
package lsp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

const (
	explainCommand                  = "argo-workflows.explainAnalysis"
	referenceCandidateCommand       = "argo-workflows.openReferenceCandidate"
	referenceCandidateActionKind    = "source.openReferenceCandidate"
	referenceCandidateRequestPrefix = "argo-workflows-candidate:"
	catalogTextLimit                = 128 * 1024 * 1024
	workspaceSymbolWorkLimit        = 1100000
	workspaceSymbolLimit            = 20000
	workspaceSymbolPageSize         = 64
	defaultSlowOpThreshold          = 3 * time.Second
)

type (
	M             = map[string]any
	RenderCommand func(context.Context, workspace.RenderRequest) (M, error)
	Options       struct {
		Render          RenderCommand
		Trace           bool
		InProcess       bool
		Logger          *slog.Logger
		SlowOpThreshold time.Duration
		traceHook       *schedulerTraceHook
	}
	schedulerTraceEvent struct {
		Op                  string
		Method              string
		ID                  string
		URI                 string
		Lane                int
		Epoch               uint64
		Version             int32
		Unavailable         bool
		Accepted            bool
		Launched            bool
		Delivered           bool
		AbortedBeforeFinish bool
		Failed              bool
		Kind                string
		Code                int
		EmptyChange         bool
		WholeChange         bool
		OverBudget          bool
	}
	schedulerTraceHook struct {
		onStart            func(*catalog)
		onEvent            func(schedulerTraceEvent)
		beforeWorkerFinish func(method, id string)
	}
	catalogTraceEvent struct {
		Op              string
		URI             source.URI
		Worker          string
		Text            string
		Known           int
		Unknown         int
		Pending         int
		Members         int
		UnreadyTarget   int
		UnreadyNoTarget int
		ScopeReady      bool
		QueryFilesLen   int
		End             int
		OK              bool
		MatchURIs       []string
	}
	catalogTraceHook struct {
		onEvent        func(catalogTraceEvent)
		onPop          func(job shared.WorkTicket, worker string)
		workers        int
		targetID       string
		symPageSize    int
		afterSymPage   func(next int)
		beforeComplete func(job shared.WorkTicket)
		workerName     func(job shared.WorkTicket) string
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
		cancelCode        int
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
		output, log                                                 []byte
		state                                                       session
		err                                                         error
		canceled, background, foreign, final, local                 bool
		diskChecked, diskValid                                      bool
		epoch                                                       uint64
		uri                                                         string
		proofs                                                      []catalogProof
		facts                                                       *analysis.Facts
		lane                                                        int
		trace                                                       *worktrace.Span
	}
	pendingAction struct {
		uri, title, version, fingerprint, scope string
		epoch                                   uint64
		docVersion                              int32
		revision                                source.Revision
		plan                                    edit.Plan
		local                                   bool
	}
	editConfiguration struct {
		root, override, identity string
	}
	explanationArgument struct {
		URI       string             `json:"uri"`
		Version   int32              `json:"version"`
		Epoch     uint64             `json:"epoch"`
		RootEpoch uint64             `json:"rootEpoch"`
		Position  *analysis.Position `json:"position,omitempty"`
	}
	renderArgument struct {
		explanationArgument
		Root            string          `json:"root"`
		Revision        source.Revision `json:"revision"`
		Profile         string          `json:"profile,omitempty"`
		RequestIdentity string          `json:"requestIdentity"`
	}
	referenceCandidateTarget struct {
		Key      string            `json:"key"`
		SymbolID string            `json:"symbolId"`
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
	referenceCandidateSet struct {
		explanation *analysis.ReferenceCandidateExplanation
		targets     []referenceCandidateTarget
	}
	session struct {
		tracer                                                                                                                                            *worktrace.Tracer
		logger                                                                                                                                            *slog.Logger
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
		logger                   *slog.Logger
		mu                       sync.Mutex
		wg                       sync.WaitGroup
		started                  bool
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
		traceHook                *catalogTraceHook
	}
	catalogInput struct {
		stamp uint64
		hash  [32]byte
	}
	bufferProof struct {
		opened      bool
		unavailable bool
		version     int32
		revision    source.Revision
	}
	diskFileProof struct {
		exists     bool
		unreadable bool
		info       fs.FileInfo
		size       int64
		hash       [32]byte
	}
	diskDirProof struct {
		exists  bool
		info    fs.FileInfo
		entries map[string]fs.FileMode
	}
	catalogProof struct {
		root          string
		epoch         uint64
		hasQueryEpoch bool
		queryEpoch    uint64
		states        map[index.Scope]uint64
		scopeGens     map[index.Scope]uint64
		files         map[source.URI]catalogInput
		buffers       map[source.URI]bufferProof
		bufferRoot    string
		bufferExclude map[source.URI]bool
		diskFiles     map[string]diskFileProof
		diskDirs      map[string]diskDirProof
		repaired      bool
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

	// Strongly typed JSON-RPC and LSP wire payloads.
	rpcNotification struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}
	rpcRequest struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}
	rpcResponse struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}
	rpcErrorBody struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    any    `json:"data,omitempty"`
	}
	rpcErrorResponse struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcErrorBody    `json:"error"`
	}
	showMessageParams struct {
		Type    int    `json:"type"`
		Message string `json:"message"`
	}
	showDocumentParams struct {
		URI       string `json:"uri"`
		External  bool   `json:"external"`
		TakeFocus bool   `json:"takeFocus"`
		Selection any    `json:"selection,omitempty"`
	}
	lspDiagnostic struct {
		Range    analysis.Range `json:"range"`
		Code     string         `json:"code"`
		Source   string         `json:"source"`
		Severity int            `json:"severity"`
		Message  string         `json:"message"`
	}
	publishDiagnosticsParams struct {
		URI         string          `json:"uri"`
		Version     *int32          `json:"version,omitempty"`
		Diagnostics []lspDiagnostic `json:"diagnostics"`
	}
	lspCommand struct {
		Title     string `json:"title"`
		Command   string `json:"command"`
		Arguments []any  `json:"arguments"`
	}
	actionTokenData struct {
		Token string `json:"token"`
	}
	lspCodeAction struct {
		Title   string           `json:"title"`
		Kind    string           `json:"kind"`
		Command *lspCommand      `json:"command,omitempty"`
		Edit    *workspaceEdit   `json:"edit,omitempty"`
		Data    *actionTokenData `json:"data,omitempty"`
	}
	versionedDocID struct {
		URI     string `json:"uri"`
		Version int32  `json:"version"`
	}
	textDocumentEdit struct {
		TextDocument versionedDocID `json:"textDocument"`
		Edits        any            `json:"edits"`
	}
	workspaceEdit struct {
		DocumentChanges []textDocumentEdit `json:"documentChanges"`
	}
	workspaceFoldersCaps struct {
		Supported           bool `json:"supported"`
		ChangeNotifications bool `json:"changeNotifications"`
	}
	workspaceCaps struct {
		WorkspaceFolders workspaceFoldersCaps `json:"workspaceFolders"`
	}
	completionOpts struct {
		ResolveProvider bool `json:"resolveProvider"`
	}
	executeCommandOpts struct {
		Commands []string `json:"commands"`
	}
	saveOpts struct {
		IncludeText bool `json:"includeText"`
	}
	textDocumentSyncOpts struct {
		OpenClose bool     `json:"openClose"`
		Change    int      `json:"change"`
		Save      saveOpts `json:"save"`
	}
	codeActionOpts struct {
		ResolveProvider bool     `json:"resolveProvider"`
		CodeActionKinds []string `json:"codeActionKinds"`
	}
	renameOpts struct {
		PrepareProvider bool `json:"prepareProvider"`
	}
	serverCapabilities struct {
		Workspace               workspaceCaps        `json:"workspace"`
		PositionEncoding        string               `json:"positionEncoding"`
		CompletionProvider      completionOpts       `json:"completionProvider"`
		HoverProvider           bool                 `json:"hoverProvider"`
		DefinitionProvider      bool                 `json:"definitionProvider"`
		ReferencesProvider      bool                 `json:"referencesProvider"`
		DocumentSymbolProvider  bool                 `json:"documentSymbolProvider"`
		WorkspaceSymbolProvider bool                 `json:"workspaceSymbolProvider"`
		ExecuteCommandProvider  executeCommandOpts   `json:"executeCommandProvider"`
		TextDocumentSync        textDocumentSyncOpts `json:"textDocumentSync"`
		CodeActionProvider      codeActionOpts       `json:"codeActionProvider"`
		RenameProvider          *renameOpts          `json:"renameProvider,omitempty"`
	}
	serverInfo struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	initializeResult struct {
		Capabilities serverCapabilities `json:"capabilities"`
		ServerInfo   serverInfo         `json:"serverInfo"`
	}
	symbolInformation struct {
		Name          string            `json:"name"`
		Kind          int               `json:"kind"`
		Location      analysis.Location `json:"location"`
		ContainerName string            `json:"containerName"`
	}
	candidateResult struct {
		Location analysis.Location `json:"location"`
		Message  string            `json:"message"`
	}
	indexProgressLog struct {
		Phase      string `json:"phase"`
		State      string `json:"state"`
		Root       string `json:"root"`
		Pass       uint64 `json:"pass"`
		KnownFiles int    `json:"knownFiles"`
		Queue      int    `json:"queue"`
		Reads      uint64 `json:"reads"`
		ReadBytes  uint64 `json:"readBytes"`
		Parses     uint64 `json:"parses"`
		Problem    string `json:"problem"`
	}
	indexPassLog struct {
		Phase             string `json:"phase"`
		State             string `json:"state"`
		Root              string `json:"root"`
		Generation        uint64 `json:"generation"`
		Pass              uint64 `json:"pass"`
		Files             int    `json:"files"`
		Queue             int    `json:"queue"`
		Reads             uint64 `json:"reads"`
		ReadBytes         uint64 `json:"readBytes"`
		Parses            uint64 `json:"parses"`
		RetainedTextBytes int    `json:"retainedTextBytes"`
		SymbolBytes       int    `json:"symbolBytes"`
	}
)

var filePath = fileuri.Path

func (e rpcErr) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e rpcErr) Unwrap() error { return e.err }

func newRPCErr(code int, msg string) error {
	return rpcErr{code: code, err: errors.New(msg)}
}

func wrapRPCErr(code int, err error) error {
	if err == nil {
		return nil
	}
	return rpcErr{code: code, err: err}
}

func wrapRefErr(code int, op string, err error) error {
	if err == nil {
		return nil
	}
	return rpcErr{code: code, op: op, err: err, ref: true}
}

func unmarshal[T any](b []byte) (T, bool) {
	var v T
	return v, json.Unmarshal(b, &v) == nil
}

func decodeParam[T any](raw json.RawMessage, ref bool) (T, error) {
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, rpcErr{code: -32602, err: err, ref: ref}
	}
	return v, nil
}

func (s *session) context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

func (s *session) logS() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return applog.Discard()
}

func (s *session) root(u string) string { return bestRoot(s.roots, u) }

func lockVal[T any](mu *sync.Mutex, fn func() T) T {
	mu.Lock()
	defer mu.Unlock()
	return fn()
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func toPos(p *analysis.Position) source.Position {
	if p == nil {
		return source.Position{}
	}
	return source.Position{Line: p.Line, UTF16Column: p.Character}
}

func insideDir(r, n string) bool {
	rel, err := filepath.Rel(r, n)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func bestRoot(roots []string, uri string) string {
	best := ""
	if name, err := filePath(uri); err == nil {
		for _, r := range roots {
			if insideDir(r, name) && len(r) > len(best) {
				best = r
			}
		}
	}
	return best
}

func editMethod(m string) bool {
	return slices.Contains([]string{"textDocument/codeAction", "codeAction/resolve", "textDocument/prepareRename", "textDocument/rename"}, m)
}

func laneFor(m string) int {
	if slices.Contains([]string{"textDocument/hover", "textDocument/completion", "textDocument/documentSymbol"}, m) {
		return 0
	}
	return 1
}

func scopeWorkspace(w workspace.Workspace, t string) workspace.Workspace {
	w.Documents = slices.DeleteFunc(slices.Clone(w.Documents), func(d workspace.Document) bool { return d.Target.ID != t })
	return w
}

func analysisStatus(code, reason string) lspDiagnostic {
	msg := "Analysis did not complete: " + reason + ". Correct the input or configuration to retry."
	if strings.Contains(reason, "deadline exceeded") {
		msg = "Analysis timed out: " + reason + ". Save the document to retry; check the language server log if this persists."
	}
	return lspDiagnostic{Range: analysis.Range{}, Code: code, Source: "argo-workflows", Severity: 2, Message: msg}
}

func cmdAction(t, k, c string, a any) lspCodeAction {
	return lspCodeAction{
		Title:   t,
		Kind:    k,
		Command: &lspCommand{Title: t, Command: c, Arguments: []any{a}},
	}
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
