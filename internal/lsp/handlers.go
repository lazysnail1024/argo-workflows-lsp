package lsp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	protocol "github.com/tliron/glsp/protocol_3_16"
)

func (s *session) rootEpochs(uri string) (uint64, uint64) {
	var ep, inEp uint64
	s.catalog.locked(func() {
		if r := s.catalog.roots[s.root(uri)]; r != nil {
			ep, inEp = r.epoch, r.inputEpoch
		}
	})
	return ep, inEp
}

func (s *session) configOverlay(root string) (string, *string, string, error) {
	uri, err := fileuri.FromPath(filepath.Join(root, ".argo-workflows-ls.yaml"))
	if err != nil {
		return "", nil, "", err
	}
	var overlay *string
	unavail := ""
	if b, ok := s.buffers[uri]; ok {
		t := b.snapshot.Text()
		overlay, unavail = &t, b.unavailable
	}
	return uri, overlay, unavail, nil
}

func (s *session) workspace(root, selected string) (workspace.Workspace, error) {
	if cached, ok := s.workspaces[workspaceKey{root, selected}]; ok && s.context().Err() == nil {
		return cached, nil
	}
	reverse := s.method == "textDocument/references" || editMethod(s.method) || s.callerDefinitions
	focus := s.focus
	if p, e := filePath(focus); e == nil && filepath.Base(p) == ".argo-workflows-ls.yaml" {
		focus = ""
	}
	w, proof, err := s.catalog.workspace(s.context(), root, selected, focus, reverse, focus == "", s.method == "textDocument/codeAction" || s.method == "codeAction/resolve")
	if err != nil {
		return workspace.Workspace{}, err
	}
	s.proofs = append(s.proofs, proof)
	if s.context().Err() == nil && s.workspaces != nil {
		s.workspaces[workspaceKey{root, selected}] = w
		if boundary := analysis.FactBoundary(w); boundary == "" || (s.factBoundary != "" && s.factBoundary != boundary) {
			s.factMixed, s.factInput = true, nil
		} else if !s.factMixed && s.factInput == nil {
			s.catalog.facts.Restore(s.context(), w)
			s.factBoundary, s.factInput = boundary, &w
		}
	}
	return w, nil
}

func (s *session) documentWorkspace(uri, scope string) (workspace.Workspace, error) {
	root := s.root(uri)
	if root == "" {
		return workspace.Workspace{}, errors.New("document is outside workspace")
	}
	if scope != "opened:"+uri {
		return s.workspace(root, scope)
	}
	w, err := s.workspace(root, "")
	if err != nil {
		return workspace.Workspace{}, err
	}
	i := slices.IndexFunc(w.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri && d.Target.Scope == scope })
	if i < 0 {
		return workspace.Workspace{}, errors.New("document scope changed")
	}
	return scopeWorkspace(w, w.Documents[i].Target.ID), nil
}

func (s *session) publishDiagnostics(uri string, diags []lspDiagnostic) error {
	params := publishDiagnosticsParams{URI: uri, Diagnostics: diags}
	if b, ok := s.buffers[uri]; ok {
		v := b.version
		params.Version = &v
	}
	return s.notify("textDocument/publishDiagnostics", params)
}

func (s *session) publishAll() error {
	for u := range s.buffers {
		if err := s.publish(u); err != nil {
			return err
		}
	}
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
		if unavail {
			fmt.Fprintln(s.log, b.unavailable)
			return s.publishDiagnostics(uri, []lspDiagnostic{analysisStatus("WF_ANALYSIS_UNAVAILABLE", b.unavailable)})
		}
		fmt.Fprintln(s.log, "document is outside workspace roots")
		return s.publishDiagnostics(uri, []lspDiagnostic{})
	}
	if cfgPath, err := filePath(uri); err == nil && filepath.Base(cfgPath) == ".argo-workflows-ls.yaml" {
		var overlay *string
		if opened {
			t := b.snapshot.Text()
			overlay = &t
		}
		diags := []lspDiagnostic{}
		if _, err := workspace.Describe(s.context(), filepath.Dir(cfgPath), s.override, overlay); err != nil {
			diags = []lspDiagnostic{{Range: analysis.Range{}, Code: "WF_CONFIGURATION_ERROR", Source: "argo-workflows", Severity: 1, Message: err.Error()}}
		}
		return s.publishDiagnostics(uri, diags)
	}
	doc, err := s.bufferDocument(uri)
	if err != nil {
		return s.publishDiagnostics(uri, []lspDiagnostic{analysisStatus("WF_ANALYSIS_UNAVAILABLE", err.Error())})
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
			for _, d := range ext {
				if d.URI == uri {
					result.Diagnostics = append(result.Diagnostics, d)
				}
			}
			if !comp[doc.Snapshot.URI()].Completed || in.IncompleteScopes[doc.Target.ID] {
				result.NotEvaluated = append(result.NotEvaluated, "external reference analysis incomplete")
			}
			result.NotEvaluated = append(result.NotEvaluated, in.NotEvaluated...)
			s.localPublication = in.IncompleteScopes[doc.Target.ID]
		} else {
			result.NotEvaluated = append(result.NotEvaluated, err.Error())
		}
	} else {
		headerMsg := ""
		if headerErr != nil && headerErr.Error() != "configuration pending" {
			headerMsg = fmt.Sprint(headerErr)
		}
		if msg := cmp.Or(headerMsg, s.catalog.limited(root, doc.Target.ID)); msg != "" {
			result.NotEvaluated = append(result.NotEvaluated, msg)
		}
	}
	diags := []lspDiagnostic{}
	if !compat.Accepted(doc.Target.Version) {
		diags = append(diags, lspDiagnostic{
			Range:    analysis.Range{},
			Code:     "WF_EXPERIMENTAL_TARGET",
			Source:   "argo-workflows",
			Severity: 2,
			Message:  compat.ExperimentalReason(doc.Target.Version),
		})
	}
	for _, d := range result.Diagnostics {
		sev := 1
		switch d.Severity {
		case "Warning":
			sev = 2
		case "Information":
			sev = 3
		case "Hint":
			sev = 4
		}
		diags = append(diags, lspDiagnostic{
			Range:    d.Range,
			Code:     d.Code,
			Source:   d.Source,
			Severity: sev,
			Message:  d.Message,
		})
	}
	if len(result.NotEvaluated) > 0 {
		diags = append(diags, analysisStatus("WF_ANALYSIS_INCOMPLETE", strings.Join(result.NotEvaluated, "; ")))
	}
	return s.publishDiagnostics(uri, diags)
}

func (s *session) bufferDocument(uri string) (workspace.Document, error) {
	root := s.root(uri)
	if root == "" {
		return workspace.Document{}, errors.New("document is outside workspace")
	}
	snap, err := source.New(source.URI(uri), 0, "")
	if err != nil {
		return workspace.Document{}, err
	}
	if b, ok := s.buffers[uri]; ok {
		if b.unavailable != "" {
			return workspace.Document{}, errors.New(b.unavailable)
		}
		snap = b.snapshot
	}
	if s.catalog != nil {
		var h workspace.Workspace
		var ep uint64
		ready := false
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
	_, overlay, unavail, err := s.configOverlay(root)
	if err != nil {
		return workspace.Document{}, err
	}
	if unavail != "" {
		return workspace.Document{}, errors.New(unavail)
	}
	return workspace.OpenBuffer(s.context(), root, s.override, overlay, snap)
}

func (s *session) queryDocument(uri string) (workspace.Document, error) {
	if s.root(uri) == "" {
		return workspace.Document{}, errors.New("document is outside workspace")
	}
	if _, ok := s.buffers[uri]; ok {
		doc, err := s.bufferDocument(uri)
		if err != nil {
			return workspace.Document{}, err
		}
		if s.catalog != nil {
			s.catalog.facts.Restore(s.context(), workspace.Workspace{Documents: []workspace.Document{doc}})
		}
		return doc, nil
	}
	doc, proof, err := s.catalog.document(s.context(), uri)
	if err != nil {
		return workspace.Document{}, err
	}
	s.proofs = append(s.proofs, proof)
	return doc, nil
}

func (s *session) bufferBudget(uri string, size int) string {
	name, _ := filePath(uri)
	limit := 5 * 1024 * 1024
	if filepath.Base(name) == ".argo-workflows-ls.yaml" {
		limit = 1024 * 1024
	}
	if size > limit {
		return fmt.Sprintf("buffer exceeds %d MiB", limit/(1024*1024))
	}
	if size > workspace.MaxSnapshotBytes-(s.catalog.documents.OpenBytes()-len(s.buffers[uri].snapshot.Text())) {
		return "retained open-buffer text exceeds 128 MiB"
	}
	return ""
}

func (s *session) refuseBuffer(uri string, version int32, reason string) error {
	s.epoch++
	b, ok := s.buffers[uri]
	if !ok {
		var err error
		if b.snapshot, err = s.catalog.documents.Open(source.URI(uri), ""); errors.Is(err, shared.ErrLimit) {
			b.snapshot, _ = source.New(source.URI(uri), 0, "")
		} else if err != nil {
			return err
		}
	}
	b.version, b.unavailable = version, reason
	s.buffers[uri] = b
	maps.DeleteFunc(s.actions, func(_ string, act pendingAction) bool { return act.uri == uri })
	fmt.Fprintln(s.log, reason)
	return s.publish(uri)
}

func (s *session) commitBuffer(uri string, version int32, snap source.Snapshot, err error, logOnly bool) error {
	if errors.Is(err, shared.ErrLimit) {
		return s.refuseBuffer(uri, version, "open document capacity exceeded")
	}
	if err != nil {
		if logOnly {
			fmt.Fprintln(s.log, err)
			return nil
		}
		return err
	}
	s.epoch++
	s.buffers[uri] = buffer{snapshot: snap, version: version}
	return s.publish(uri)
}

func helmLiteralScalar(n yamlview.Node) bool {
	return n.Kind() == yamlview.Scalar && !strings.Contains(n.Raw(), "{{")
}

func helmDocSafe(doc yamlview.Document, allowDynamicCallerName, targetsOnly bool) (safe, isTarget bool) {
	if !doc.Complete() {
		return false, false
	}
	var apiVersion, kind string
	for _, m := range doc.Root().Members() {
		key := strings.Trim(m.Key.Raw(), "\"'")
		if key == "<<" || strings.Contains(m.Key.Raw(), "\\") {
			return false, false
		}
		if key == "apiVersion" {
			if !helmLiteralScalar(m.Value) {
				return false, false
			}
			apiVersion = strings.Trim(m.Value.Raw(), "\"'")
		}
		if key == "kind" {
			if !helmLiteralScalar(m.Value) {
				return false, false
			}
			kind = strings.Trim(m.Value.Raw(), "\"'")
		}
	}
	argoAPI := strings.HasPrefix(apiVersion, "argoproj.io/")
	targetKind := argoAPI && (kind == "WorkflowTemplate" || kind == "ClusterWorkflowTemplate")
	callerKind := argoAPI && (kind == "Workflow" || kind == "CronWorkflow")
	if targetsOnly {
		if !targetKind {
			return true, false
		}
	} else if !targetKind && !callerKind {
		return true, false
	}
	callerOnly := allowDynamicCallerName && callerKind
	for _, m := range doc.Root().Members() {
		if strings.Trim(m.Key.Raw(), "\"'") != "metadata" {
			continue
		}
		if m.Value.Kind() != yamlview.Mapping {
			return false, false
		}
		for _, f := range m.Value.Members() {
			n := strings.Trim(f.Key.Raw(), "\"'")
			if strings.Contains(f.Key.Raw(), "\\") || n == "<<" || ((n == "namespace" || (n == "name" && !callerOnly)) && !helmLiteralScalar(f.Value)) {
				return false, false
			}
		}
	}
	return true, targetKind
}

func (s *session) helmHeader(ctx context.Context, root string) (workspace.Workspace, error) {
	if s.catalog != nil {
		var h workspace.Workspace
		var ep uint64
		ready := false
		s.catalog.locked(func() {
			if r := s.catalog.roots[root]; r != nil && r.problem == "" {
				h, ep, ready = r.header, r.epoch, true
			}
		})
		if ready {
			s.proofs = append(s.proofs, catalogProof{root: root, epoch: ep})
			return h, nil
		}
	}
	_, overlay, unavail, err := s.configOverlay(root)
	if err != nil {
		return workspace.Workspace{}, err
	}
	if unavail != "" {
		return workspace.Workspace{}, errors.New(unavail)
	}
	return workspace.Describe(ctx, root, s.override, overlay)
}

func dedupLocations(groups ...[]analysis.Location) []analysis.Location {
	out := []analysis.Location{}
	seen := map[analysis.Location]bool{}
	for _, locs := range groups {
		for _, loc := range locs {
			if !seen[loc] {
				seen[loc] = true
				out = append(out, loc)
			}
		}
	}
	return out
}

func (s *session) helmQuery(m message) (bool, error) {
	p, ok := unmarshal[protocol.TextDocumentPositionParams](m.Params)
	if len(m.ID) == 0 || !strings.HasPrefix(m.Method, "textDocument/") || !ok {
		return false, nil
	}
	uri := string(p.TextDocument.URI)
	b, opened := s.buffers[uri]
	name, pErr := filePath(uri)
	root := s.root(uri)
	if !opened || pErr != nil || root == "" || !workspace.HelmTemplate(root, name) || !helmsource.HasActions(b.snapshot.Text()) {
		return false, nil
	}
	if m.Method != "textDocument/definition" {
		return true, s.reply(m.ID, nil)
	}
	ctx := analysis.WithInvocation(s.context())
	projected, ok := helmsource.Project(ctx, b.snapshot)
	if !ok {
		return true, s.reply(m.ID, nil)
	}
	d, err := s.bufferDocument(uri)
	if err != nil {
		return true, wrapRPCErr(-32803, err)
	}
	pos := source.Position{Line: p.Position.Line, UTF16Column: p.Position.Character}
	localResults := analysis.Definitions(ctx, projected, d.Target.Version, pos)

	worktrace.Parse(ctx, worktrace.ParseHelmCalls, len(projected.Text()))
	callerView, vErr := yamlview.Parse(ctx, projected)
	if vErr != nil {
		return true, s.reply(m.ID, dedupLocations(localResults))
	}
	for _, doc := range callerView.Documents() {
		if safe, _ := helmDocSafe(doc, true, false); !safe {
			return true, s.reply(m.ID, dedupLocations(localResults))
		}
	}

	header, err := s.helmHeader(ctx, root)
	if err != nil {
		return true, wrapRPCErr(-32803, err)
	}
	callerDoc := d
	callerDoc.Snapshot = projected

	chartWS := header
	chartWS.IncompleteScopes = map[string]bool{}
	chartWS.Documents = []workspace.Document{callerDoc}
	chartURIs := map[source.URI]bool{callerDoc.Snapshot.URI(): true}
	chartBufDeps := map[source.URI]bufferProof{}
	chartDiskDeps := map[string]diskFileProof{}
	chartDiskDirs := map[string]diskDirProof{}

	chart, cErr := workspace.NearestChart(name)
	if cErr != nil {
		chart, cErr = workspace.NearestChart(filepath.Dir(name))
	}
	if cErr == nil {
		tmplDir := filepath.Join(chart, "templates")
		count := 0
		walkErr := filepath.WalkDir(tmplDir, func(p string, e fs.DirEntry, wErr error) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if wErr != nil {
				if p == tmplDir {
					return wErr
				}
				return nil
			}
			if e.IsDir() {
				if info, sErr := os.Lstat(p); sErr == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					chartDiskDirs[p] = diskDirProof{exists: true, info: info, entries: map[string]fs.FileMode{}}
				}
				if p != tmplDir {
					if parent, ok := chartDiskDirs[filepath.Dir(p)]; ok {
						parent.entries[e.Name()] = e.Type()
					}
				}
				return nil
			}
			if filepath.Ext(p) == ".yaml" || filepath.Ext(p) == ".yml" {
				if parent, ok := chartDiskDirs[filepath.Dir(p)]; ok {
					parent.entries[e.Name()] = e.Type()
				}
			}
			if e.Type()&fs.ModeSymlink != 0 || (filepath.Ext(p) != ".yaml" && filepath.Ext(p) != ".yml") {
				return nil
			}
			count++
			if count > 5000 {
				return fs.ErrInvalid
			}
			other, err := fileuri.FromPath(p)
			if err != nil || other == uri {
				return nil
			}
			var text string
			var orig source.Snapshot
			hasSnap := false
			if buf, found := s.buffers[other]; found {
				if buf.unavailable != "" {
					chartBufDeps[source.URI(other)] = bufferProof{
						opened:      true,
						unavailable: true,
						version:     buf.version,
						revision:    buf.snapshot.Revision(),
					}
					return nil
				}
				orig, text, hasSnap = buf.snapshot, buf.snapshot.Text(), true
				chartBufDeps[source.URI(other)] = bufferProof{
					opened:   true,
					version:  buf.version,
					revision: buf.snapshot.Revision(),
				}
			} else {
				infoBefore, statErr := os.Lstat(p)
				var rErr error
				text, rErr = workspace.ReadText(ctx, p)
				if rErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if strings.Contains(rErr.Error(), "128 MiB") {
						return rErr
					}
					chartBufDeps[source.URI(other)] = bufferProof{opened: false}
					chartDiskDeps[p] = diskFileProof{exists: false, unreadable: statErr == nil}
					return nil
				}
				chartBufDeps[source.URI(other)] = bufferProof{opened: false}
				chartDiskDeps[p] = diskFileProof{
					exists: true,
					info:   infoBefore,
					size:   int64(len(text)),
					hash:   sha256.Sum256([]byte(text)),
				}
			}
			if !strings.Contains(text, "WorkflowTemplate") {
				return nil
			}
			if !hasSnap {
				var sErr error
				orig, sErr = source.New(source.URI(other), 1, text)
				if sErr != nil {
					return nil
				}
			}
			snap := orig
			if helmsource.HasActions(text) {
				var safe bool
				snap, safe = helmsource.Project(ctx, snap)
				if !safe {
					return nil
				}
			}
			worktrace.Parse(ctx, worktrace.ParseHelmCalls, len(snap.Text()))
			view, vErr := yamlview.Parse(ctx, snap)
			if vErr != nil {
				return nil
			}
			hasTarget := false
			for _, doc := range view.Documents() {
				safe, isTarget := helmDocSafe(doc, false, true)
				if !safe {
					return nil
				}
				if isTarget {
					hasTarget = true
				}
			}
			if !hasTarget {
				return nil
			}
			doc, err := workspace.OpenDocument(header, orig, s.override)
			if err != nil {
				return nil
			}
			if doc.Target.ID == d.Target.ID {
				doc.Snapshot = snap
				chartWS.Documents = append(chartWS.Documents, doc)
				chartURIs[doc.Snapshot.URI()] = true
			}
			return nil
		})
		if walkErr != nil {
			if ctx.Err() != nil {
				return true, s.reply(m.ID, dedupLocations(localResults))
			}
			chartWS.Documents = []workspace.Document{callerDoc}
			chartURIs = map[source.URI]bool{callerDoc.Snapshot.URI(): true}
			chartDiskDeps = nil
			if errors.Is(walkErr, fs.ErrNotExist) {
				chartDiskDirs = map[string]diskDirProof{tmplDir: {exists: false}}
			} else {
				chartDiskDirs = nil
			}
		}
	}

	chartResults := analysis.ExternalDefinitions(ctx, chartWS, uri, pos)
	if len(chartBufDeps) > 0 || len(chartDiskDeps) > 0 || len(chartDiskDirs) > 0 {
		s.proofs = append(s.proofs, catalogProof{buffers: chartBufDeps, diskFiles: chartDiskDeps, diskDirs: chartDiskDirs})
	}

	var extResults []analysis.Location
	if ctx.Err() == nil {
		extDocs, extProofs, extErr := s.catalog.helmExternalDocuments(ctx, root, s.override, s.roots, header, callerDoc, s.buffers, chartURIs)
		if extErr == nil {
			if len(extProofs) > 0 {
				s.proofs = append(s.proofs, extProofs...)
			}
			if len(extDocs) > 0 {
				indexWS := header
				indexWS.IncompleteScopes = map[string]bool{}
				indexWS.Documents = append([]workspace.Document{callerDoc}, extDocs...)
				extResults = analysis.ExternalDefinitions(ctx, indexWS, uri, pos)
			}
		}
	}

	return true, s.reply(m.ID, dedupLocations(localResults, chartResults, extResults))
}

func (s *session) recoverDefinitions(ctx context.Context, d workspace.Document, pos source.Position, wsFailed, wantLocal bool) ([]analysis.Location, error) {
	ctx = analysis.WithInvocation(ctx)
	if !analysis.HasIncompleteDocument(ctx, d.Snapshot) {
		return []analysis.Location{}, nil
	}
	uri := string(d.Snapshot.URI())
	root := s.root(uri)
	var header workspace.Workspace
	var headerLoaded, hasHeader bool
	var headerErr error
	loadHeader := func() (workspace.Workspace, bool, error) {
		if headerLoaded {
			return header, hasHeader, headerErr
		}
		headerLoaded = true
		if root == "" {
			return workspace.Workspace{}, false, nil
		}
		h, hErr := s.helmHeader(ctx, root)
		if hErr != nil {
			if ctx.Err() != nil {
				headerErr = ctx.Err()
			}
			return workspace.Workspace{}, false, headerErr
		}
		header, hasHeader = h, true
		return header, true, nil
	}
	defaultNS := func() (string, error) {
		h, ok, err := loadHeader()
		if !ok || err != nil {
			return "", err
		}
		return h.Config.DefaultNamespace, nil
	}
	local, query, err := analysis.RecoverDefinition(ctx, d.Snapshot, defaultNS, d.Target.ID, d.Target.Version, pos, wantLocal, wsFailed)
	if err != nil {
		return nil, err
	}
	if len(local) > 0 {
		return local, nil
	}
	if query == nil {
		return []analysis.Location{}, nil
	}
	h, ok, hErr := loadHeader()
	if hErr != nil {
		return nil, hErr
	}
	if !ok {
		return []analysis.Location{}, nil
	}
	var extDocs []workspace.Document
	if s.catalog != nil {
		var extProofs []catalogProof
		var extErr error
		extDocs, extProofs, extErr = s.catalog.documentsForKeys(ctx, root, s.override, s.roots, h, d, []index.Key{query.Key}, s.buffers, nil)
		if extErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return []analysis.Location{}, nil
		}
		s.proofs = append(s.proofs, extProofs...)
	}
	targetWS := h
	targetWS.IncompleteScopes = map[string]bool{}
	targetWS.Documents = append([]workspace.Document{d}, extDocs...)
	return analysis.ResolveRecoveredExternalDefinitions(ctx, query, targetWS), ctx.Err()
}

func (s *session) accept(m message) (bool, int, error) {
	if slices.Contains([]string{
		"initialize", "textDocument/didOpen", "textDocument/didChange", "textDocument/didClose",
		"textDocument/didSave", "workspace/didChangeWorkspaceFolders",
		"workspace/didChangeConfiguration", "workspace/didChangeWatchedFiles",
	}, m.Method) {
		s.catalog.mu.Lock()
		defer s.catalog.mu.Unlock()
		done, code, err := s.handle(m)
		if err == nil && !done && s.initialized && !s.shutdown {
			s.catalog.syncInputs(s, m)
		}
		return done, code, err
	}
	return s.handle(m)
}

func (s *session) handle(m message) (bool, int, error) {
	done, code, err := s.dispatch(m)
	if err != nil {
		var re rpcErr
		if errors.As(err, &re) {
			return false, 0, s.writeRPCError(m.ID, m.Method, err)
		}
	}
	return done, code, err
}

func (s *session) dispatch(m message) (bool, int, error) {
	if m.Method == "exit" {
		if s.shutdown {
			return true, 0, nil
		}
		return true, 1, nil
	}
	if m.Method == "initialize" {
		if s.initialized {
			return false, 0, newRPCErr(-32600, "already initialized")
		}
		p, err := decodeParam[struct {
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
		if err != nil {
			return false, 0, err
		}
		s.override = p.InitializationOptions.TargetVersion
		s.versionedEdits = p.Capabilities.Workspace.WorkspaceEdit.DocumentChanges
		s.showDocument = p.Capabilities.Window.ShowDocument.Support
		s.initialized = true
		for _, f := range p.WorkspaceFolders {
			root, err := filePath(f.URI)
			if err != nil {
				return false, 0, wrapRPCErr(-32602, err)
			}
			if !slices.Contains(s.roots, root) {
				s.roots = append(s.roots, root)
			}
		}
		if len(s.roots) == 0 && p.RootURI != "" {
			root, err := filePath(p.RootURI)
			if err != nil {
				return false, 0, wrapRPCErr(-32602, err)
			}
			s.roots = []string{root}
		}
		cmds := []string{explainCommand, referenceCandidateCommand}
		if s.render != nil {
			cmds = append(cmds, "argo-workflows.renderCheck")
		}
		kinds := []string{"source", "quickfix"}
		if s.versionedEdits {
			kinds = []string{"quickfix", "source"}
		}
		caps := serverCapabilities{
			Workspace:               workspaceCaps{WorkspaceFolders: workspaceFoldersCaps{Supported: true, ChangeNotifications: true}},
			PositionEncoding:        "utf-16",
			CompletionProvider:      completionOpts{ResolveProvider: false},
			HoverProvider:           true,
			DefinitionProvider:      true,
			ReferencesProvider:      true,
			DocumentSymbolProvider:  true,
			WorkspaceSymbolProvider: true,
			ExecuteCommandProvider:  executeCommandOpts{Commands: cmds},
			TextDocumentSync:        textDocumentSyncOpts{OpenClose: true, Change: 2, Save: saveOpts{IncludeText: false}},
			CodeActionProvider:      codeActionOpts{ResolveProvider: true, CodeActionKinds: kinds},
		}
		if s.versionedEdits {
			caps.RenameProvider = &renameOpts{PrepareProvider: true}
		}
		return false, 0, s.reply(m.ID, initializeResult{
			Capabilities: caps,
			ServerInfo:   serverInfo{Name: "argo-workflows-ls", Version: buildinfo.ServerVersion},
		})
	}
	if !s.initialized {
		return false, 0, newRPCErr(-32002, "server not initialized")
	}
	if s.shutdown {
		return false, 0, newRPCErr(-32600, "server is shutting down")
	}
	if p, ok := unmarshal[docParams](m.Params); len(m.ID) > 0 && strings.HasPrefix(m.Method, "textDocument/") && ok {
		if b, opened := s.buffers[p.TextDocument.URI]; opened && b.unavailable != "" {
			return false, 0, newRPCErr(-32602, b.unavailable)
		}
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
		p, err := decodeParam[docParams](m.Params, false)
		if err != nil {
			return false, 0, err
		}
		d, err := s.queryDocument(p.TextDocument.URI)
		if err != nil {
			return false, 0, wrapRPCErr(-32803, err)
		}
		ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
		defer cancel()
		pos, uri := toPos(p.Position), string(d.Snapshot.URI())
		if m.Method == "textDocument/references" {
			w, err := s.workspace(s.root(uri), d.Target.Scope)
			if err != nil {
				return false, 0, wrapRPCErr(-32803, err)
			}
			return false, 0, s.reply(m.ID, analysis.ScopeReferences(ctx, scopeWorkspace(w, d.Target.ID), uri, pos, p.Context.IncludeDeclaration))
		}
		res, needsCallers := analysis.DefinitionsWithCallers(ctx, d.Snapshot, d.Target.Version, pos)
		s.callerDefinitions = needsCallers
		wsFailed := false
		if w, e := s.workspace(s.root(uri), d.Target.Scope); e == nil {
			res = append(res, analysis.ExternalDefinitions(ctx, scopeWorkspace(w, d.Target.ID), uri, pos)...)
		} else {
			wsFailed = true
		}
		if len(res) == 0 || wsFailed {
			rec, err := s.recoverDefinitions(ctx, d, pos, wsFailed, len(res) == 0)
			if err != nil {
				return false, 0, wrapRPCErr(-32803, err)
			}
			res = dedupLocations(res, rec)
		}
		return false, 0, s.reply(m.ID, res)
	case "textDocument/documentSymbol":
		p, err := decodeParam[docParams](m.Params, false)
		if err != nil {
			return false, 0, err
		}
		d, err := s.queryDocument(p.TextDocument.URI)
		if err != nil {
			return false, 0, wrapRPCErr(-32803, err)
		}
		return false, 0, s.reply(m.ID, analysis.DocumentSymbols(s.context(), d.Snapshot, d.Target.Version))
	case "workspace/symbol":
		p, err := decodeParam[struct{ Query string }](m.Params, false)
		if err != nil {
			return false, 0, err
		}
		items, proofs, e := s.catalog.workspaceSymbols(s.context(), p.Query, workspaceSymbolWorkLimit)
		if e != nil {
			code := -32803
			if errors.Is(e, index.ErrQueryChanged) {
				code = -32801
			}
			return false, 0, wrapRPCErr(code, e)
		}
		s.proofs = append(s.proofs, proofs...)
		return false, 0, s.reply(m.ID, items)
	case "textDocument/completion", "textDocument/hover":
		p, err := decodeParam[protocol.TextDocumentPositionParams](m.Params, false)
		if err != nil {
			return false, 0, err
		}
		doc, err := s.queryDocument(string(p.TextDocument.URI))
		if err != nil {
			return false, 0, wrapRPCErr(-32803, err)
		}
		ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
		defer cancel()
		pos := source.Position{Line: p.Position.Line, UTF16Column: p.Position.Character}
		var result any
		var e error
		if m.Method == "textDocument/completion" {
			fields, fErr := analysis.CompleteFields(ctx, doc.Snapshot, doc.Target.Version, pos)
			skipNames := false
			if fErr == nil && len(fields) > 0 && fields[0]["kind"] == 10 {
				if off, oErr := doc.Snapshot.Offset(pos); oErr == nil {
					txt := doc.Snapshot.Text()
					ls := strings.LastIndexByte(txt[:off], '\n') + 1
					le := strings.IndexByte(txt[off:], '\n')
					if le < 0 {
						le = len(txt)
					} else {
						le += off
					}
					skipNames = !strings.Contains(txt[ls:le], "{{")
				}
			}
			var names []M
			var nErr error
			if !skipNames {
				names, nErr = analysis.CompleteNames(ctx, doc.Snapshot, doc.Target.Version, pos)
			}
			e = cmp.Or(nErr, fErr)
			items := append(fields, names...)
			if e == nil && len(items) == 0 && analysis.ExternalNamePosition(ctx, doc.Snapshot, doc.Target.Version, pos) {
				uri := string(doc.Snapshot.URI())
				w, wErr := s.documentWorkspace(uri, doc.Target.Scope)
				if wErr != nil {
					return false, 0, wrapRPCErr(-32803, wErr)
				}
				ext, cands, extErr := analysis.CompleteExternalNames(ctx, scopeWorkspace(w, doc.Target.ID), uri, pos, s.catalog.index)
				e, items = extErr, append(items, ext...)
				if len(cands) > 0 {
					proof, cur := s.catalog.candidateProof(s.root(uri), cands)
					if !cur {
						return false, 0, newRPCErr(-32801, "resource candidates changed during completion")
					}
					s.proofs = append(s.proofs, proof)
				}
			}
			result = items
		} else if result, e = analysis.HoverField(ctx, doc.Snapshot, doc.Target.Version, pos); result != nil {
			if hover, ok := result.(M); ok {
				if contents, ok := hover["contents"].(M); ok {
					src := doc.Target.Source
					if s.override != "" {
						src = "editor settings override"
					}
					note := "experimental read-only target; analysis remains incomplete"
					if compat.Accepted(doc.Target.Version) {
						note = "accepted local editing target"
					}
					contents["value"] = fmt.Sprint(contents["value"]) + "\n\nTarget selection: " + src + " \u00b7 scope: " + doc.Target.Scope + " \u00b7 " + note
				}
			}
		}
		if e != nil {
			return false, 0, wrapRPCErr(-32803, e)
		}
		return false, 0, s.reply(m.ID, result)
	case "initialized", "$/cancelRequest":
	case "shutdown":
		s.shutdown = true
		return false, 0, s.reply(m.ID, nil)
	case "textDocument/didOpen":
		p, err := decodeParam[protocol.DidOpenTextDocumentParams](m.Params, false)
		if err != nil {
			return false, 0, err
		}
		uri := string(p.TextDocument.URI)
		if reason := s.bufferBudget(uri, len(p.TextDocument.Text)); reason != "" {
			return false, 0, s.refuseBuffer(uri, p.TextDocument.Version, reason)
		}
		var snap source.Snapshot
		var e error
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
			if e != nil {
				fmt.Fprintln(s.log, e)
			} else {
				fmt.Fprintln(s.log, "ignored stale or unopened buffer change")
			}
			return false, 0, nil
		}
		if len(p.ContentChanges) == 0 {
			b.version = p.TextDocument.Version
			s.buffers[uri] = b
			maps.DeleteFunc(s.actions, func(_ string, act pendingAction) bool { return act.uri == uri })
			s.epoch++
			return false, 0, nil
		}
		snap, avail, changes := b.snapshot, b.unavailable == "", make([]source.Change, 0, len(p.ContentChanges))
		for n, ch := range p.ContentChanges {
			var sp source.Span
			var txt string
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
			if n+1 < len(p.ContentChanges) {
				snap, e = snap.Apply(snap.Revision()+1, changes[len(changes)-1:])
			}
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
				if p0, e := filePath(add.URI); e == nil && !slices.Contains(s.roots, p0) {
					s.roots = append(s.roots, p0)
				}
			}
			s.epoch++
			return false, 0, s.publishAll()
		}
	case "textDocument/didSave", "workspace/didChangeWatchedFiles", "workspace/didChangeConfiguration":
		s.epoch++
		if m.Method == "workspace/didChangeConfiguration" {
			p, err := decodeParam[struct {
				Settings struct{ TargetVersion string }
			}](m.Params, false)
			if err != nil {
				return false, 0, err
			}
			s.override = p.Settings.TargetVersion
			return false, 0, s.publishAll()
		}
		if p, ok := unmarshal[docParams](m.Params); m.Method == "textDocument/didSave" && ok {
			return false, 0, s.publish(p.TextDocument.URI)
		}
	default:
		return false, 0, newRPCErr(-32601, "method not implemented")
	}
	return false, 0, nil
}
