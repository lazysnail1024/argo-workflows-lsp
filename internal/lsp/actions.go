package lsp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func decodeCmd[T any](m message, name, invalidMsg string) (T, bool, error) {
	var zero T
	if m.Method != "workspace/executeCommand" && m.Method != "codeAction/resolve" {
		return zero, false, nil
	}
	params := m.Params
	if m.Method == "codeAction/resolve" {
		action, dec := unmarshal[struct{ Command json.RawMessage }](params)
		if !dec || len(action.Command) == 0 {
			return zero, false, nil
		}
		params = action.Command
	}
	cmd, dec := unmarshal[struct {
		Command   string
		Arguments []json.RawMessage
	}](params)
	if !dec || cmd.Command != name {
		return zero, false, nil
	}
	var arg T
	if len(cmd.Arguments) != 1 || json.Unmarshal(cmd.Arguments[0], &arg) != nil {
		return zero, true, newRPCErr(-32602, invalidMsg)
	}
	return arg, true, nil
}

func (s *session) checkEditConfiguration(ctx context.Context, expected *editConfiguration) error {
	if !slices.Contains(s.roots, expected.root) || s.override != expected.override {
		return analysis.Refuse("STALE_INPUT", "edit configuration owner or target override changed")
	}
	uri, overlay, unavail, cErr := s.configOverlay(expected.root)
	if cErr != nil {
		return analysis.Refuse("STALE_INPUT", "edit configuration identity is unavailable: "+fmt.Sprint(cErr))
	}
	if unavail != "" {
		return analysis.Refuse("STALE_INPUT", "edit configuration buffer is unavailable: "+unavail, analysis.Location{URI: uri})
	}
	cur, dErr := workspace.Describe(ctx, expected.root, expected.override, overlay)
	if dErr != nil {
		return analysis.Refuse("STALE_INPUT", "edit configuration is unavailable: "+fmt.Sprint(dErr), analysis.Location{URI: uri})
	}
	if catalogIdentity(cur, expected.override) != expected.identity {
		return analysis.Refuse("STALE_INPUT", "edit configuration changed; request a new action after configuration refresh", analysis.Location{URI: uri})
	}
	return nil
}

func (s *session) actionFingerprint(w workspace.Workspace, local bool) string {
	parts, gens, inc := make([]string, 0, len(w.Documents)), map[string]uint64{}, map[string]bool{}
	for _, d := range w.Documents {
		verID := d.Target.ConfigHash
		if strings.HasPrefix(d.Target.Scope, "opened:") {
			verID = d.Target.ID + "\n" + d.Target.Version
		}
		parts = append(parts, string(d.Snapshot.URI())+"\n"+verID+"\n"+d.Snapshot.Text())
		if !local {
			if w.IncompleteScopes[d.Target.ID] {
				inc[d.Target.ID] = true
			}
			if !strings.HasPrefix(d.Target.Scope, "opened:") {
				_, st := s.catalog.index.Definitions(index.Scope(d.Target.ID), "")
				gens[d.Target.ID] = st.Generation
			}
		}
	}
	slices.Sort(parts)
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	var payload any
	if local {
		payload = []string{hex.EncodeToString(h.Sum(nil)), w.Config.ReferencePolicy, w.Config.DefaultNamespace}
	} else {
		payload = []any{hex.EncodeToString(h.Sum(nil)), w.Config.ReferencePolicy, w.Config.DefaultNamespace, gens, inc}
	}
	in, _ := json.Marshal(payload)
	return shaHex(string(in))
}

func versionedEdit(uri string, b buffer, plan edit.Plan) workspaceEdit {
	return workspaceEdit{
		DocumentChanges: []textDocumentEdit{{
			TextDocument: versionedDocID{URI: uri, Version: b.version},
			Edits:        analysis.PlanEdits(b.snapshot, plan),
		}},
	}
}

func (s *session) localEditWorkspace(d workspace.Document) (workspace.Workspace, error) {
	w, _, err := s.catalog.header(s.root(string(d.Snapshot.URI())))
	if err == nil {
		w.Documents = []workspace.Document{d}
		w.IncompleteScopes = map[string]bool{d.Target.ID: true}
	}
	return w, err
}

func (s *session) addAction(uri, title, ver, fp, scope string, docVer int32, rev source.Revision, plan edit.Plan, local bool) lspCodeAction {
	s.actionSequence++
	plan.Replacements = slices.Clone(plan.Replacements)
	for i, r := range plan.Replacements {
		plan.Replacements[i].ExpectedText = strings.Clone(r.ExpectedText)
		plan.Replacements[i].NewText = strings.Clone(r.NewText)
	}
	token := fmt.Sprintf("%d:%d", s.epoch, s.actionSequence)
	s.actions[token] = pendingAction{uri, title, ver, fp, scope, s.epoch, docVer, rev, plan, local}
	return lspCodeAction{Title: title, Kind: "quickfix", Data: &actionTokenData{Token: token}}
}

func (s *session) resourceEditWorkspace(d workspace.Document) (workspace.Workspace, error) {
	w, proof, err := s.catalog.workspace(s.context(), s.root(string(d.Snapshot.URI())), d.Target.Scope, "", true, true, true)
	if err != nil {
		return w, analysis.Refuse("INDEX_INCOMPLETE", err.Error())
	}
	s.proofs = append(s.proofs, proof)
	return scopeWorkspace(w, d.Target.ID), nil
}

func (s *session) checkResourceBuffers(w workspace.Workspace, files []source.URI) error {
	docs := make(map[source.URI]workspace.Document, len(w.Documents))
	for _, d := range w.Documents {
		docs[d.Snapshot.URI()] = d
	}
	for _, uri := range files {
		b, ok := s.buffers[string(uri)]
		if !ok || b.unavailable != "" {
			return analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "resource rename requires every affected file to be open and versioned", analysis.Location{URI: string(uri)})
		}
		d, found := docs[uri]
		if !found || d.Snapshot.Revision() != b.snapshot.Revision() || d.Snapshot.Text() != b.snapshot.Text() || !compat.Accepted(d.Target.Version) {
			return analysis.Refuse("STALE_INPUT", "resource rename input no longer matches an accepted buffer", analysis.Location{URI: string(uri)})
		}
	}
	return nil
}

func (s *session) handleEdit(m message) (bool, int, error) {
	if !s.versionedEdits {
		return false, 0, wrapRefErr(-32602, m.Method, analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges"))
	}
	if m.Method == "textDocument/codeAction" && len(s.actions) >= 128 {
		s.actions = map[string]pendingAction{}
	}
	ctx, cancel := context.WithTimeout(s.context(), 5*time.Second)
	defer cancel()
	ctx = analysis.WithInvocation(ctx)
	p, err := decodeParam[docParams](m.Params, true)
	if err != nil {
		return false, 0, err
	}
	if m.Method == "codeAction/resolve" {
		act, ok := s.actions[p.Data.Token]
		if !ok {
			return false, 0, newRPCErr(-32801, "code action is stale")
		}
		if act.version != "" && !compat.Accepted(act.version) {
			return false, 0, wrapRefErr(-32602, m.Method, analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled"))
		}
		b, opened := s.buffers[act.uri]
		if !opened || b.unavailable != "" || b.version != act.docVersion || b.snapshot.Revision() != act.revision {
			return false, 0, newRPCErr(-32801, "code action input changed")
		}
		var w workspace.Workspace
		var wErr error
		if act.local {
			var d workspace.Document
			if d, wErr = s.queryDocument(act.uri); wErr == nil {
				w, wErr = s.localEditWorkspace(d)
			}
		} else {
			w, wErr = s.documentWorkspace(act.uri, act.scope)
		}
		if wErr != nil || s.actionFingerprint(w, act.local) != act.fingerprint {
			return false, 0, newRPCErr(-32801, "code action input changed")
		}
		if _, err := edit.Apply(b.snapshot, b.snapshot.Revision()+1, act.plan); err != nil {
			return false, 0, wrapRPCErr(-32801, err)
		}
		ve := versionedEdit(act.uri, b, act.plan)
		return false, 0, s.replyEdit(m.ID, w, lspCodeAction{
			Title: act.title,
			Kind:  "quickfix",
			Edit:  &ve,
			Data:  &actionTokenData{Token: p.Data.Token},
		})
	}
	uri := p.TextDocument.URI
	b, opened := s.buffers[uri]
	if !opened {
		return false, 0, wrapRefErr(-32602, m.Method, analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "edits require an opened versioned document"))
	}
	if name, _ := filePath(uri); m.Method == "textDocument/codeAction" && name == filepath.Join(s.root(uri), ".argo-workflows-ls.yaml") {
		return false, 0, s.reply(m.ID, s.configPinActions(ctx, uri, b, p.Range))
	}
	d, err := s.queryDocument(uri)
	if err != nil {
		return false, 0, wrapRefErr(-32803, "", err)
	}
	if !compat.Accepted(d.Target.Version) {
		if m.Method != "textDocument/codeAction" {
			return false, 0, wrapRefErr(-32602, m.Method, analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled"))
		}
		return false, 0, s.reply(m.ID, s.withRenderAction(uri, nil))
	}
	if m.Method == "textDocument/prepareRename" || m.Method == "textDocument/rename" {
		pos := toPos(p.Position)
		resName, err := analysis.ResourceRenameAt(ctx, b.snapshot, pos)
		if err != nil {
			return false, 0, wrapRefErr(-32602, "", err)
		}
		w, err := s.resourceEditWorkspace(d)
		if err != nil {
			return false, 0, wrapRefErr(-32602, "", err)
		}
		discard := func() {
			for i := range s.proofs {
				s.proofs[i].states, s.proofs[i].files = nil, nil
			}
		}
		if m.Method == "textDocument/prepareRename" {
			res, files, e := proveRenameSelection(s.context(), w, d, pos, resName)
			if e == nil && resName {
				if e = s.checkResourceBuffers(w, files); e != nil {
					discard()
				}
			}
			if e != nil {
				return false, 0, wrapRefErr(-32602, m.Method, e)
			}
			return false, 0, s.reply(m.ID, res)
		}
		if resName {
			plans, e := analysis.RenameResource(ctx, w, uri, pos, p.NewName)
			files := slices.Sorted(maps.Keys(plans))
			if e == nil {
				e = s.checkResourceBuffers(w, files)
			}
			if e != nil {
				discard()
				return false, 0, wrapRefErr(-32602, m.Method, e)
			}
			changes := make([]textDocumentEdit, 0, len(files))
			for _, f := range files {
				buf := s.buffers[string(f)]
				changes = append(changes, textDocumentEdit{
					TextDocument: versionedDocID{URI: string(f), Version: buf.version},
					Edits:        analysis.PlanEdits(buf.snapshot, plans[f]),
				})
			}
			return false, 0, s.replyEdit(m.ID, w, workspaceEdit{DocumentChanges: changes})
		}
		plan, err := analysis.RenameLocal(ctx, b.snapshot, d.Target.Version, pos, p.NewName)
		if err != nil {
			return false, 0, wrapRefErr(-32602, "", err)
		}
		if err := analysis.SafeScopePlan(ctx, w, d, plan); err != nil {
			return false, 0, wrapRefErr(-32602, m.Method, err)
		}
		return false, 0, s.replyEdit(m.ID, w, versionedEdit(uri, b, plan))
	}
	if m.Method != "textDocument/codeAction" {
		return false, 0, newRPCErr(-32601, "unknown edit method")
	}
	local, err := s.localEditWorkspace(d)
	if err != nil {
		return false, 0, wrapRefErr(-32803, "", err)
	}
	result := []lspCodeAction{}
	fieldFixes := analysis.FieldFixes(analysis.WithLogicalResult(ctx), b.snapshot, d.Target.Version, p.Range)
	collect := func(w workspace.Workspace, fp string, isLocal bool) {
		for _, fix := range append(slices.Clone(fieldFixes), analysis.ValueFixes(analysis.WithLogicalResult(ctx), w, d, p.Range)...) {
			if (isLocal && analysis.SafeLocalPlan(ctx, w, d, fix.Plan) == nil) || (!isLocal && (fix.Code != "FIX_FIELD_NAME" || analysis.SafeScopePlan(ctx, w, d, fix.Plan) == nil)) {
				result = append(result, s.addAction(string(d.Snapshot.URI()), fix.Title, d.Target.Version, fp, d.Target.Scope, b.version, d.Snapshot.Revision(), fix.Plan, isLocal))
			}
		}
	}
	collect(local, s.actionFingerprint(local, true), true)
	if len(result) == 0 {
		w, err := s.workspace(s.root(uri), "")
		if err != nil {
			return false, 0, wrapRefErr(-32803, "", err)
		}
		if !w.IncompleteScopes[d.Target.ID] {
			collect(w, s.actionFingerprint(scopeWorkspace(w, d.Target.ID), false), false)
		}
	}
	return false, 0, s.reply(m.ID, s.withRenderAction(uri, result))
}

func (s *session) configPinActions(ctx context.Context, uri string, b buffer, rng analysis.Range) []lspCodeAction {
	result := []lspCodeAction{}
	w, err := s.workspace(s.root(uri), "")
	if err != nil {
		return result
	}
	if slices.Contains(slices.Collect(maps.Values(w.IncompleteScopes)), true) {
		return result
	}
	fix, err := analysis.ConfigPin(ctx, b.snapshot, w, s.override, rng)
	if err != nil {
		return result
	}
	applied, err := edit.Apply(b.snapshot, b.snapshot.Revision()+1, fix.Plan)
	if err != nil {
		return result
	}
	text := applied.Text()
	after, err := workspace.Describe(s.context(), s.root(uri), s.override, &text)
	if err != nil {
		return result
	}
	for _, d := range w.Documents {
		addr := string(d.Snapshot.URI())
		if _, opened := s.buffers[addr]; !opened {
			p, err := filePath(addr)
			if err != nil {
				return result
			}
			cand, err := workspace.Candidate(after, p, s.roots)
			if err != nil {
				return result
			}
			if !cand {
				continue
			}
		}
		doc, err := workspace.OpenDocument(after, d.Snapshot, s.override)
		if err != nil {
			return result
		}
		after.Documents = append(after.Documents, doc)
	}
	after.IncompleteScopes, after.NotEvaluated = w.IncompleteScopes, w.NotEvaluated
	mismatch := len(after.Documents) != len(w.Documents) || slices.ContainsFunc(w.Documents, func(d workspace.Document) bool {
		return !slices.ContainsFunc(after.Documents, func(o workspace.Document) bool {
			return o.Snapshot.URI() == d.Snapshot.URI() && o.Target.ID == d.Target.ID && o.Target.Version == d.Target.Version
		}) || analysis.SafeScopePlan(ctx, w, d, edit.Plan{BaseRevision: d.Snapshot.Revision()}) != nil
	})
	if mismatch {
		return result
	}
	return append(result, s.addAction(uri, fix.Title, "", s.actionFingerprint(w, false), "", b.version, b.snapshot.Revision(), fix.Plan, false))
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

func (c *catalog) explanationReadiness(root, target string) (bool, catalogProof) {
	proof := catalogProof{root: root, states: map[index.Scope]uint64{}}
	ready := false
	c.locked(func() {
		if r := c.roots[root]; r != nil {
			proof.epoch, ready = r.epoch, c.scopeReadyLocked(r, target)
			if ready {
				proof.states[index.Scope(target)] = c.scopeGeneration(r, target)
			}
		}
	})
	return ready, proof
}

func (s *session) explainAnalysis(uri string, position *analysis.Position) (analysis.AnalysisExplanation, error) {
	b, opened := s.buffers[uri]
	if !opened {
		return analysis.AnalysisExplanation{}, analysis.Refuse("AFFECTED_FILE_NOT_OPEN", "analysis explanation requires an open document", analysis.Location{URI: uri})
	}
	unavail := func(r *analysis.Refusal) analysis.AnalysisExplanation {
		return analysis.AnalysisExplanation{
			Root:          s.root(uri),
			Roots:         slices.Clone(s.roots),
			Scope:         "unknown",
			InputIdentity: analysis.ExplainInput(b.snapshot, "buffer", &b.version, ""),
			Phase:         "unavailable",
			Reasons:       []*analysis.Refusal{r},
			References:    &analysis.ReferenceStatus{},
			Operations:    map[string]analysis.OperationAvailability{"rename": operationRefusal("rename", r)},
		}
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
	s.proofs = append(s.proofs, rp)
	status := analysis.ExplainDocument(s.context(), d, "buffer", &b.version, complete)
	status.Roots = slices.Clone(s.roots)
	w := workspace.Workspace{Root: d.Target.Root, Documents: []workspace.Document{d}, IncompleteScopes: map[string]bool{d.Target.ID: true}}
	s.catalog.locked(func() {
		phase := "configuration"
		if r := s.catalog.roots[s.root(uri)]; r != nil {
			w.Config = r.header.Config
			if r.problem == "" {
				if !r.done {
					phase = "discovering"
				} else if r.pending != 0 {
					phase = "indexing"
				} else {
					phase = "limited"
				}
			}
		}
		if !complete && status.Completeness.Document {
			status.Phase = phase
		}
	})
	if complete {
		if acq, aErr := s.resourceEditWorkspace(d); aErr == nil {
			w = acq
		} else {
			status.Reasons = append(status.Reasons, analysis.Refuse("INDEX_INCOMPLETE", aErr.Error()))
		}
	}
	if w.IncompleteScopes[d.Target.ID] {
		status.Completeness.Workspace = false
		if status.Completeness.Document {
			status.Phase = "indexing"
		}
	}
	status.ExplainCompatibility(s.context(), d, w)
	if position == nil {
		return status, nil
	}
	cands, err := s.collectReferenceCandidates(d, w, position)
	if err != nil {
		return status, err
	}
	if cands != nil {
		status.ReferenceCandidates = cands.explanation
	}
	status.References = &analysis.ReferenceStatus{}
	if !status.Completeness.Workspace {
		status.References.Refusal = analysis.Refuse("INDEX_INCOMPLETE", "reference search requires the complete selected scope")
		status.Operations["rename"] = operationRefusal("rename", analysis.Refuse("INDEX_INCOMPLETE", "rename requires the complete selected scope"))
		return status, nil
	}
	pos := toPos(position)
	var files []source.URI
	status.References.Count = len(analysis.ScopeReferences(s.context(), w, uri, pos, false))
	status.References.Complete = status.Completeness.Document && status.Completeness.Workspace
	res, proofErr := analysis.ResourceRenameAt(s.context(), d.Snapshot, pos)
	if proofErr == nil {
		_, files, proofErr = proveRenameSelection(s.context(), w, d, pos, res)
	}
	if proofErr != nil {
		status.References.Complete = false
		status.References.Refusal = operationRefusal("references", proofErr).Refusal
	}
	renameErr := proofErr
	if !s.versionedEdits {
		renameErr = analysis.Refuse("CLIENT_CAPABILITY_MISSING", "client does not support versioned documentChanges")
	} else if !compat.Accepted(d.Target.Version) {
		renameErr = analysis.Refuse("TARGET_UNKNOWN", "experimental target edits are disabled")
	}
	if renameErr == nil {
		renameErr = s.checkResourceBuffers(w, files)
	}
	if renameErr != nil {
		status.Operations["rename"] = operationRefusal("rename", renameErr)
	} else {
		status.Operations["rename"] = analysis.OperationAvailability{Operation: "rename", Allowed: true}
	}
	return status, nil
}

func explanationMessage(st analysis.AnalysisExplanation) string {
	seen := map[string]bool{}
	lines := []string{fmt.Sprintf("Argo Workflows analysis (%s input, version %v): root %s; scope %s; document complete: %t; workspace scope complete: %t.", st.InputIdentity.Source, *st.InputIdentity.Version, st.Root, st.Scope, st.Completeness.Document, st.Completeness.Workspace)}
	addRefusal := func(r *analysis.Refusal, pfx string) {
		k := r.ReasonCode + ":" + r.Message
		if !seen[k] {
			seen[k] = true
			lines = append(lines, r.ReasonCode+": "+r.Message+" "+r.NextStep)
		}
		for _, loc := range r.RelatedLocations {
			lines = append(lines, pfx+loc.URI)
		}
	}
	for _, r := range st.Reasons {
		addRefusal(r, "Related file: ")
	}
	if comp := st.Compatibility; comp != nil {
		lines = append(lines, comp.Label+" (per resource; controller execution and admission are unmodeled):")
		for i, res := range comp.Resources {
			if i == 4 {
				lines = append(lines, fmt.Sprintf("%d additional resources are available in the structured explanation.", len(comp.Resources)-i))
				break
			}
			rng := ""
			if res.Evaluated && len(res.Candidates) > 0 {
				rng = fmt.Sprintf("; first %s, last %s (may contain gaps)", res.Candidates[0], res.Candidates[len(res.Candidates)-1])
			}
			if !res.Evaluated {
				lines = append(lines, res.Kind+"/"+res.Name+": candidate analysis unavailable.")
			} else {
				lines = append(lines, fmt.Sprintf("%s/%s: %d candidates%s; schema %d, modeled rules %d; unknown areas %d.", res.Kind, res.Name, len(res.Candidates), rng, len(res.SchemaCandidates), len(res.SemanticCandidates), len(res.Unknowns)))
			}
		}
		if !comp.Evaluated {
			lines = append(lines, "Candidate evaluation is incomplete; review the current input.")
		}
	}
	if c := st.ReferenceCandidates; c != nil {
		lines = append(lines, fmt.Sprintf("%s. Enumeration complete: %t; scope complete: %t; truncated: %t.", c.Label, c.Complete, c.ScopeComplete, c.Truncated), c.ReasonCode+": "+c.Message+" "+c.NextStep)
		for _, it := range c.Items {
			lines = append(lines, "Candidate: "+candDesc(st.Root, it))
		}
	}
	if st.References != nil {
		if st.References.Complete {
			lines = append(lines, fmt.Sprintf("Complete static reference proof: %d references found.", st.References.Count))
		} else {
			lines = append(lines, fmt.Sprintf("Reference completeness is unknown; %d references observed so far.", st.References.Count))
		}
		if st.References.Refusal != nil {
			addRefusal(st.References.Refusal, "")
		}
	}
	if op, ok := st.Operations["rename"]; ok {
		if op.Allowed {
			lines = append(lines, "Rename is available for the selected symbol; execution revalidates its inputs.")
		} else {
			addRefusal(op.Refusal, "Affected file: ")
		}
	}
	return strings.Join(lines, "\n")
}

func (s *session) explanationRequest(m message) (bool, error) {
	if m.Method == "textDocument/codeAction" {
		if p, ok := unmarshal[docParams](m.Params); ok {
			allow := func(k string) bool {
				return len(p.Context.Only) == 0 || slices.ContainsFunc(p.Context.Only, func(r string) bool { return r == "" || r == k || strings.HasPrefix(k, r+".") })
			}
			s.explainPosition = &p.Range.Start
			s.explainActionAllowed = allow("source.explainAnalysis")
			s.candidateActionAllowed = allow(referenceCandidateActionKind)
			if len(p.Context.Only) == 1 && (p.Context.Only[0] == "source.explainAnalysis" || p.Context.Only[0] == referenceCandidateActionKind) {
				return true, s.reply(m.ID, []lspCodeAction{})
			}
		}
		if !s.versionedEdits {
			return true, s.reply(m.ID, s.withRenderAction(s.focus, []lspCodeAction{}))
		}
		return false, nil
	}
	if m.Method == "argo-workflows/explainAnalysis" {
		p, err := decodeParam[docParams](m.Params, false)
		if err != nil {
			return true, err
		}
		status, err := s.explainAnalysis(p.TextDocument.URI, p.Position)
		if err != nil {
			return true, wrapRefErr(-32803, "explainAnalysis", err)
		}
		return true, s.reply(m.ID, status)
	}
	arg, ok, err := decodeCmd[explanationArgument](m, explainCommand, "invalid explanation arguments")
	if !ok {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	b, opened := s.buffers[arg.URI]
	epoch, _ := s.rootEpochs(arg.URI)
	if !opened || b.version != arg.Version || s.epoch != arg.Epoch || epoch != arg.RootEpoch {
		return true, wrapRefErr(-32801, "explainAnalysis", analysis.Refuse("STALE_INPUT", "analysis explanation input changed"))
	}
	if m.Method == "codeAction/resolve" {
		return true, s.reply(m.ID, json.RawMessage(m.Params))
	}
	status, err := s.explainAnalysis(arg.URI, arg.Position)
	if err != nil {
		return true, wrapRefErr(-32803, "explainAnalysis", err)
	}
	return true, s.finishCommand(m.ID, status, explanationMessage(status), "", "", nil)
}

func (s *session) referenceCandidateInput(uri string) (workspace.Document, workspace.Workspace, error) {
	b, opened := s.buffers[uri]
	name, _ := filePath(uri)
	if !opened || b.unavailable != "" || s.root(uri) == "" || filepath.Base(name) == ".argo-workflows-ls.yaml" {
		return workspace.Document{}, workspace.Workspace{}, analysis.Refuse("STALE_INPUT", "resource candidate source is unavailable")
	}
	if workspace.HelmTemplate(s.root(uri), name) && helmsource.HasActions(b.snapshot.Text()) {
		return workspace.Document{}, workspace.Workspace{}, analysis.Refuse("UNMODELED_BINDING", "resource candidates require ordinary YAML")
	}
	doc, err := s.queryDocument(uri)
	if err != nil {
		return workspace.Document{}, workspace.Workspace{}, err
	}
	var header workspace.Workspace
	var headerErr error
	s.catalog.locked(func() {
		if r := s.catalog.roots[s.root(uri)]; r == nil || r.problem != "" {
			headerErr = analysis.Refuse("ANALYSIS_UNAVAILABLE", "resource candidate configuration is unavailable")
		} else {
			header = r.header
			header.Documents = []workspace.Document{doc}
			s.proofs = append(s.proofs, catalogProof{root: s.root(uri), epoch: r.epoch})
		}
	})
	return doc, header, headerErr
}

func (s *session) collectReferenceCandidates(doc workspace.Document, w workspace.Workspace, pos *analysis.Position) (*referenceCandidateSet, error) {
	if pos == nil {
		return nil, nil
	}
	root := s.root(string(doc.Snapshot.URI()))
	ready, proof := s.catalog.explanationReadiness(root, doc.Target.ID)
	status, rows, qErr := analysis.QueryReferenceCandidates(s.context(), doc, w.Config, toPos(pos), s.catalog.index)
	if qErr != nil {
		return nil, qErr
	}
	if status == nil {
		return nil, nil
	}
	s.proofs = append(s.proofs, proof)
	status.ScopeComplete = ready && !w.IncompleteScopes[doc.Target.ID]
	status.Complete = status.Complete && ready && !w.IncompleteScopes[doc.Target.ID]
	result := &referenceCandidateSet{explanation: status}
	docs := map[source.URI]workspace.Document{}
	for _, in := range w.Documents {
		docs[in.Snapshot.URI()] = in
	}
	for _, row := range rows {
		cand, found := docs[row.URI]
		if !found {
			cur, p, dErr := s.catalog.document(s.context(), string(row.URI))
			if dErr != nil {
				return nil, dErr
			}
			s.proofs = append(s.proofs, p)
			cand, docs[row.URI] = cur, cur
		}
		if cand.Target.ID != doc.Target.ID || cand.Snapshot.Revision() != row.Revision {
			return nil, analysis.Refuse("STALE_INPUT", "resource candidate source or scope changed")
		}
		item, exact, lErr := analysis.ReferenceCandidateLocation(s.context(), cand, w.Config, row)
		if lErr != nil {
			return nil, lErr
		}
		if !exact {
			status.Complete = false
			continue
		}
		status.Items = append(status.Items, item)
		result.targets = append(result.targets, referenceCandidateTarget{
			Key:      string(row.Symbol.Key),
			SymbolID: string(row.Symbol.ID),
			Revision: row.Revision,
			SHA256:   shaHex(cand.Snapshot.Text()),
			Location: item.Location,
		})
	}
	cProof, cur := s.catalog.candidateProof(root, rows)
	if !cur {
		return nil, analysis.Refuse("STALE_INPUT", "resource candidates changed during inspection")
	}
	s.proofs = append(s.proofs, cProof)
	return result, s.context().Err()
}

func candDesc(root string, item analysis.ReferenceCandidate) string {
	file := item.Location.URI
	if name, e := filePath(file); e == nil {
		if rel, e := filepath.Rel(root, name); e == nil {
			file = filepath.ToSlash(rel)
		}
	}
	return fmt.Sprintf("%s %s \u00b7 namespace: %s \u00b7 %s:%d", item.Kind, item.Name, cmp.Or(item.Namespace, "unknown"), file, item.Location.Range.Start.Line+1)
}

func (s *session) referenceCandidateFailure(id json.RawMessage, err error) error {
	var refusal *analysis.Refusal
	code := 0
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		code = -32800
	} else if errors.Is(err, index.ErrQueryChanged) || (errors.As(err, &refusal) && refusal.ReasonCode == "STALE_INPUT") {
		code = -32801
	}
	if code != 0 {
		return s.failure(id, code, err.Error())
	}
	return s.failureError(id, -32803, referenceCandidateCommand, err)
}

func (s *session) referenceCandidateRequest(m message) (bool, error) {
	arg, ok, err := decodeCmd[referenceCandidateArgument](m, referenceCandidateCommand, "invalid resource candidate arguments")
	if !ok {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if arg.Position == nil {
		return true, newRPCErr(-32602, "invalid resource candidate arguments")
	}
	b, opened := s.buffers[arg.URI]
	epoch, _ := s.rootEpochs(arg.URI)
	if !opened || b.version != arg.Version || b.snapshot.Revision() != arg.Revision || s.epoch != arg.Epoch || s.root(arg.URI) != arg.Root || epoch != arg.RootEpoch {
		return true, s.referenceCandidateFailure(m.ID, analysis.Refuse("STALE_INPUT", "resource candidate action input changed"))
	}
	doc, header, err := s.referenceCandidateInput(arg.URI)
	if err != nil {
		return true, s.referenceCandidateFailure(m.ID, err)
	}
	id := catalogIdentity(header, s.override)
	if doc.Target.ID != arg.Scope || shaHex(id) != arg.ConfigurationHash {
		return true, s.referenceCandidateFailure(m.ID, analysis.Refuse("STALE_INPUT", "resource candidate configuration changed"))
	}
	cfg := &editConfiguration{arg.Root, s.override, id}
	if err := s.checkEditConfiguration(s.context(), cfg); err != nil {
		return true, s.referenceCandidateFailure(m.ID, err)
	}
	res, err := s.collectReferenceCandidates(doc, header, arg.Position)
	if err != nil {
		return true, s.referenceCandidateFailure(m.ID, err)
	}
	idx := -1
	if res != nil {
		idx = slices.Index(res.targets, arg.Target)
	}
	if idx < 0 {
		return true, s.referenceCandidateFailure(m.ID, analysis.Refuse("STALE_INPUT", "resource candidate is no longer present at its original location"))
	}
	s.editConfiguration = cfg
	if m.Method == "codeAction/resolve" {
		return true, s.reply(m.ID, json.RawMessage(m.Params))
	}
	item := res.explanation.Items[idx]
	suffix := ""
	if !s.showDocument {
		suffix = " This client does not support showDocument; open the returned location manually."
	}
	msg := "Resource candidate: " + candDesc(arg.Root, item) + ". Binding unproven: " + item.Message + suffix
	return true, s.finishCommand(m.ID, candidateResult{Location: item.Location, Message: msg}, msg, referenceCandidateRequestPrefix+string(m.ID), item.Location.URI, item.Location.Range)
}

func (s *session) renderDocument(uri string) (string, error) {
	root := s.root(uri)
	b, ok := s.buffers[uri]
	if !ok || root == "" || b.unavailable != "" {
		return "", errors.New("render requires an available open chart document")
	}
	name, err := filePath(uri)
	if err != nil {
		return "", err
	}
	chart, err := workspace.NearestChart(name)
	if err != nil {
		return "", err
	}
	realRoot, e1 := filepath.EvalSymlinks(root)
	realChart, e2 := filepath.EvalSymlinks(chart)
	if !insideDir(root, chart) || e1 != nil || e2 != nil || !insideDir(realRoot, realChart) {
		return "", errors.New("chart is outside workspace")
	}
	if !workspace.HelmTemplate(root, name) {
		return "", errors.New("select a Workflow chart template")
	}
	snap := b.snapshot
	if helmsource.HasActions(snap.Text()) {
		if proj, safe := helmsource.Identity(snap); safe {
			snap = proj
		}
	}
	owned, oErr := analysis.OwnsSnapshot(s.context(), snap)
	if oErr != nil || !owned {
		return "", errors.New("select an Argo Workflows chart template")
	}
	return chart, nil
}

func (s *session) resolveRender(uri, profile string) (workspace.RenderRequest, error) {
	if _, err := s.renderDocument(uri); err != nil {
		return workspace.RenderRequest{}, err
	}
	name, err := filePath(uri)
	if err != nil {
		return workspace.RenderRequest{}, err
	}
	return workspace.ResolveRenderRequest(s.context(), workspace.RenderOptions{
		Root:               s.root(uri),
		File:               name,
		TargetVersion:      s.override,
		Profile:            profile,
		RequireChartInRoot: true,
	})
}

func (s *session) renderSaved(req workspace.RenderRequest) error {
	for uri, b := range s.buffers {
		name, err := filePath(uri)
		if err != nil {
			continue
		}
		realPath, _ := filepath.EvalSymlinks(name)
		affected := insideDir(req.Chart, name) || (realPath != "" && insideDir(req.ChartRealPath, realPath))
		inputPath := ""
		info, _ := os.Stat(name)
		for p, resolved := range req.InputRealPaths {
			if other, e := os.Stat(p); name == p || (realPath != "" && realPath == resolved) || (info != nil && e == nil && os.SameFile(info, other)) {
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

func (s *session) renderRequest(m message) (bool, error) {
	if s.render == nil {
		return false, nil
	}
	if m.Method == "textDocument/codeAction" {
		p, ok := unmarshal[docParams](m.Params)
		if !ok {
			return false, nil
		}
		_, e := s.renderDocument(p.TextDocument.URI)
		if e != nil || (s.versionedEdits && !helmsource.HasActions(s.buffers[p.TextDocument.URI].snapshot.Text())) {
			return false, nil
		}
		return true, s.reply(m.ID, s.withRenderAction(p.TextDocument.URI, nil))
	}
	arg, ok, err := decodeCmd[renderArgument](m, "argo-workflows.renderCheck", "invalid render action arguments")
	if !ok {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	refuse := func(reason error) (bool, error) {
		if err := s.failure(m.ID, -32801, reason.Error()); err != nil || m.Method != "workspace/executeCommand" || s.context().Err() != nil {
			return true, err
		}
		return true, s.showMsg(2, "Argo Workflows render-check refused: "+reason.Error())
	}
	b, opened := s.buffers[arg.URI]
	_, inEpoch := s.rootEpochs(arg.URI)
	var req workspace.RenderRequest
	rErr := workspace.ErrRenderInputsChanged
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
	if rErr != nil {
		code := -32803
		if errors.Is(rErr, workspace.ErrRenderInputsChanged) {
			code = -32801
		} else if errors.Is(rErr, context.Canceled) || errors.Is(rErr, context.DeadlineExceeded) {
			code = -32800
		}
		return true, wrapRPCErr(code, rErr)
	}
	if !req.Current(s.context()) {
		return true, wrapRPCErr(-32801, workspace.ErrRenderInputsChanged)
	}
	gen, _ := res["generatedFile"].(string)
	uri, uErr := fileuri.FromPath(gen)
	if !s.showDocument {
		uri, uErr = "", nil
	}
	msg := fmt.Sprintf("Argo Workflows render-check finished (exit %v). Generated YAML: %v", res["exitCode"], res["generatedFile"])
	showURI := ""
	if uErr == nil {
		showURI = uri
	}
	return true, cmp.Or(s.finishCommand(m.ID, res, msg, "argo-workflows-render:"+uri, showURI, nil), uErr)
}

func (s *session) withRenderAction(uri string, actions []lspCodeAction) []lspCodeAction {
	out := actions
	if s.render == nil || !s.explainActionAllowed {
		return out
	}
	if _, err := s.renderDocument(uri); err != nil {
		return out
	}
	root := s.root(uri)
	header, err := workspace.Describe(s.context(), root, s.override, nil)
	if err != nil {
		return out
	}
	b := s.buffers[uri]
	_, inEpoch := s.rootEpochs(uri)
	for _, prof := range append([]string{""}, slices.Sorted(maps.Keys(header.Config.RenderProfiles))...) {
		if req, err := s.resolveRender(uri, prof); err == nil {
			arg := renderArgument{
				explanationArgument: explanationArgument{URI: uri, Version: b.version, Epoch: s.epoch, RootEpoch: inEpoch},
				Root:                root,
				Revision:            b.snapshot.Revision(),
				Profile:             prof,
				RequestIdentity:     req.RequestIdentity,
			}
			title := "Argo Workflows: render and check saved chart"
			if prof != "" {
				title += " (" + prof + ")"
			}
			out = append(out, cmdAction(title, "source", "argo-workflows.renderCheck", arg))
		}
	}
	return out
}
