package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func runLSPRequest(t *testing.T, s *session, ctx context.Context, method, uri string, params M) (json.RawMessage, *rpcErrorBody) {
	t.Helper()
	var out bytes.Buffer
	worker := *s
	worker.out = &out
	worker.ctx = ctx
	worker.method = method
	worker.focus = uri
	worker.proofs = nil
	worker.workspaces = map[workspaceKey]workspace.Workspace{}
	rawParams := lmust(json.Marshal(params))
	done, _, err := worker.handle(message{ID: json.RawMessage("1"), Method: method, Params: rawParams})
	assertL(t, !done && err == nil, "%s handle failed: done=%v err=%v", method, done, err)
	raw := out.Bytes()
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	assertL(t, idx >= 0, "%s missing LSP framing: %q", method, string(raw))
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcErrorBody   `json:"error"`
	}
	okL(t, json.Unmarshal(raw[idx+4:], &resp))
	if worker.catalog != nil && len(worker.proofs) > 0 {
		assertL(t, worker.catalog.valid(worker.proofs), "%s proofs invalidated unexpectedly", method)
	}
	return resp.Result, resp.Error
}

func runDefinition(t *testing.T, s *session, ctx context.Context, uri string, pos analysis.Position) []analysis.Location {
	t.Helper()
	res, rpcE := runLSPRequest(t, s, ctx, "textDocument/definition", uri, M{
		"textDocument": M{"uri": uri},
		"position":     M{"line": pos.Line, "character": pos.Character},
	})
	assertL(t, rpcE == nil, "definition unexpected RPC error: %+v", rpcE)
	var locs []analysis.Location
	okL(t, json.Unmarshal(res, &locs))
	return locs
}

func runDocumentSymbols(t *testing.T, s *session, ctx context.Context, uri string) []M {
	t.Helper()
	res, rpcE := runLSPRequest(t, s, ctx, "textDocument/documentSymbol", uri, M{
		"textDocument": M{"uri": uri},
	})
	assertL(t, rpcE == nil, "documentSymbol unexpected RPC error: %+v", rpcE)
	var items []M
	okL(t, json.Unmarshal(res, &items))
	return items
}

func TestDamagedYAMLReadOnlyDefinitionAndSymbolsViaLSP(t *testing.T) {
	cfg := strings.Join([]string{
		"schemaVersion: 1",
		"targetVersion: \"3.6.0\"",
		"scopes:",
		"  - name: app",
		"    include: [\"app/**/*.yaml\"]",
		"  - name: other",
		"    include: [\"other/**/*.yaml\"]",
		"",
	}, "\n")
	c, root, s := newReadyCatalog(t, cfg)
	s.versionedEdits = true

	// Indexed disk WorkflowTemplate in scope app, namespace argo.
	diskWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: disk-lib",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: notify",
		"      inputs:",
		"        parameters:",
		"          - name: channel",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	// Same-name WorkflowTemplate in OTHER scope must never leak.
	otherScopeWT := strings.Replace(diskWT, "image: alpine", "image: other-scope", 1)
	// Same-name WorkflowTemplate in DIFFERENT namespace must never leak.
	otherNSWT := strings.Replace(diskWT, "namespace: argo", "namespace: other-ns", 1)
	// Indexed ClusterWorkflowTemplate usable without namespace.
	clusterWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: ClusterWorkflowTemplate",
		"metadata:",
		"  name: cluster-lib",
		"spec:",
		"  templates:",
		"    - name: audit",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")

	diskWTPath := filepath.Join(root, "app", "disk-lib.yaml")
	otherScopePath := filepath.Join(root, "other", "disk-lib.yaml")
	otherNSPath := filepath.Join(root, "app", "other-ns.yaml")
	clusterPath := filepath.Join(root, "app", "cluster-lib.yaml")
	for p, body := range map[string]string{
		diskWTPath:     diskWT,
		otherScopePath: otherScopeWT,
		otherNSPath:    otherNSWT,
		clusterPath:    clusterWT,
	} {
		okL(t, os.MkdirAll(filepath.Dir(p), 0o755))
		okL(t, os.WriteFile(p, []byte(body), 0o600))
		indexDiskFile(t, c, lmust(fileuri.FromPath(p)))
	}

	diskWTURI := lmust(fileuri.FromPath(diskWTPath))
	clusterURI := lmust(fileuri.FromPath(clusterPath))

	// Unsaved open-buffer WorkflowTemplate (not on disk, not yet indexed).
	openWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: unsaved-lib",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: render",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	openWTPath := filepath.Join(root, "app", "unsaved-lib.yaml")
	openWTURI := lmust(fileuri.FromPath(openWTPath))
	openWTSnap := lmust(c.documents.Open(source.URI(openWTURI), openWT))
	s.buffers[openWTURI] = buffer{snapshot: openWTSnap, version: 1}

	// Damaged Workflow referencing local templates, DAG tasks, disk WT, unsaved open WT, and ClusterWT.
	damagedWF := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: caller",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      dag:",
		"        tasks:",
		"          - name: build",
		"            template: local-worker",
		"          - name: notify-disk",
		"            dependencies: [build]",
		"            templateRef:",
		"              name: disk-lib",
		"              template: notify",
		"            arguments:",
		"              parameters:",
		"                - name: channel",
		"                  value: ops",
		"          - name: render-open",
		"            depends: build.Succeeded",
		"            templateRef:",
		"              name: unsaved-lib",
		"              template: render",
		"          - name: audit-cluster",
		"            templateRef:",
		"              name: cluster-lib",
		"              template: audit",
		"              clusterScope: true",
		"          - name: broken",
		"            args: [a, b",
		"    - name: local-worker",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	wfPath := filepath.Join(root, "app", "caller.yaml")
	wfURI := lmust(fileuri.FromPath(wfPath))
	wfSnap := lmust(c.documents.Open(source.URI(wfURI), damagedWF))
	s.buffers[wfURI] = buffer{snapshot: wfSnap, version: 1}
	ctx := context.Background()

	// 1. Local template definition
	locs := runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "template: local-worker", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == wfURI && locs[0].Range.Start.Line == helmPosAt(t, damagedWF, "- name: local-worker", 0).Line, "local template def: %+v", locs)

	// 2. DAG dependencies & depends
	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "dependencies: [build]", 15))
	assertL(t, len(locs) == 1 && locs[0].URI == wfURI && locs[0].Range.Start.Line == helmPosAt(t, damagedWF, "- name: build", 0).Line, "dag dependencies def: %+v", locs)

	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "depends: build.Succeeded", 9))
	assertL(t, len(locs) == 1 && locs[0].URI == wfURI && locs[0].Range.Start.Line == helmPosAt(t, damagedWF, "- name: build", 0).Line, "dag depends def: %+v", locs)

	// 3. Indexed disk WorkflowTemplate (only app/disk-lib.yaml in argo ns, not other scope or other-ns)
	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "name: disk-lib", 6))
	assertL(t, len(locs) == 1 && locs[0].URI == diskWTURI && locs[0].Range.Start.Line == helmPosAt(t, diskWT, "name: disk-lib", 0).Line, "disk WT name def: %+v", locs)

	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "template: notify", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == diskWTURI && locs[0].Range.Start.Line == helmPosAt(t, diskWT, "- name: notify", 0).Line, "disk WT template def: %+v", locs)

	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "- name: channel", 8))
	assertL(t, len(locs) == 1 && locs[0].URI == diskWTURI && locs[0].Range.Start.Line == helmPosAt(t, diskWT, "- name: channel", 0).Line, "disk WT arg def: %+v", locs)

	// 4. Unsaved open-buffer WorkflowTemplate
	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "template: render", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == openWTURI && locs[0].Range.Start.Line == helmPosAt(t, openWT, "- name: render", 0).Line, "open WT template def: %+v", locs)

	// 5. ClusterWorkflowTemplate
	locs = runDefinition(t, &s, ctx, wfURI, helmPosAt(t, damagedWF, "template: audit", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == clusterURI && locs[0].Range.Start.Line == helmPosAt(t, clusterWT, "- name: audit", 0).Line, "cluster WT def: %+v", locs)

	// 6. DocumentSymbol returns intact outline on damaged YAML
	syms := runDocumentSymbols(t, &s, ctx, wfURI)
	var names []string
	for _, sym := range syms {
		names = append(names, sym["name"].(string))
	}
	assertL(t, strings.Join(names, ",") == "main,build,notify-disk,render-open,audit-cluster,broken,local-worker", "damaged document symbols mismatch: %v", names)

	// 7. Safety boundary: Diagnostics still report WF_ANALYSIS_INCOMPLETE, Rename refuses, and QuickFix stays empty!
	var diagOut bytes.Buffer
	pub := s
	pub.out = &diagOut
	pub.ctx = ctx
	pub.pending = nil
	okL(t, pub.publish(wfURI))
	assertL(t, strings.Contains(diagOut.String(), "WF_ANALYSIS_INCOMPLETE"), "damaged doc diagnostics must stay incomplete: %s", diagOut.String())

	_, renErr := runLSPRequest(t, &s, ctx, "textDocument/prepareRename", wfURI, M{
		"textDocument": M{"uri": wfURI},
		"position":     M{"line": helmPosAt(t, damagedWF, "template: local-worker", 10).Line, "character": helmPosAt(t, damagedWF, "template: local-worker", 10).Character},
	})
	assertL(t, renErr != nil, "prepareRename must still refuse on damaged document")

	caRaw, caErr := runLSPRequest(t, &s, ctx, "textDocument/codeAction", wfURI, M{
		"textDocument": M{"uri": wfURI},
		"range":        M{"start": M{"line": 0, "character": 0}, "end": M{"line": 40, "character": 0}},
		"context":      M{"diagnostics": []M{}, "only": []string{"quickfix"}},
	})
	assertL(t, caErr != nil && caErr.Code == -32803, "quickfix codeAction must refuse incomplete damaged document, got err=%+v raw=%s", caErr, string(caRaw))
}

func TestDamagedYAMLMultiDocSiblingAndNoNamespaceGuards(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")

	// Indexed disk target in argo namespace.
	diskWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: ext-lib\n  namespace: argo\nspec:\n  templates:\n    - name: ping\n      container:\n        image: alpine\n"
	diskPath := filepath.Join(root, "ext-lib.yaml")
	okL(t, os.WriteFile(diskPath, []byte(diskWT), 0o600))
	diskURI := lmust(fileuri.FromPath(diskPath))
	indexDiskFile(t, c, diskURI)

	// Multi-document file:
	// - Doc 0: complete Workflow calling both disk ext-lib and Doc 1 same-file sibling WT
	// - Doc 1: complete sibling WorkflowTemplate
	// - Doc 2: damaged Workflow without namespace (must NOT guess ext-lib!)
	multi := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: complete-caller",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: call-ext",
		"            templateRef:",
		"              name: ext-lib",
		"              template: ping",
		"        - - name: call-sibling",
		"            templateRef:",
		"              name: sibling-lib",
		"              template: pong",
		"---",
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: sibling-lib",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: pong",
		"      container:",
		"        image: alpine",
		"---",
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: damaged-no-ns",
		"spec:",
		"  workflowTemplateRef:",
		"    name: ext-lib",
		"  podGC:",
		"    strategy: [",
		"",
	}, "\n")
	multiPath := filepath.Join(root, "multi.yaml")
	multiURI := lmust(fileuri.FromPath(multiPath))
	snap := lmust(c.documents.Open(source.URI(multiURI), multi))
	s.buffers[multiURI] = buffer{snapshot: snap, version: 1}
	ctx := context.Background()

	// Complete Doc 0 resolves ext-lib on disk even though Doc 2 is damaged.
	locs := runDefinition(t, &s, ctx, multiURI, helmPosAt(t, multi, "template: ping", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == diskURI && locs[0].Range.Start.Line == helmPosAt(t, diskWT, "- name: ping", 0).Line, "doc0->disk def: %+v", locs)

	// Complete Doc 0 resolves same-file sibling Doc 1.
	locs = runDefinition(t, &s, ctx, multiURI, helmPosAt(t, multi, "template: pong", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == multiURI && locs[0].Range.Start.Line == helmPosAt(t, multi, "- name: pong", 0).Line, "doc0->sibling def: %+v", locs)

	// Damaged Doc 2 without namespace or defaultNamespace must NOT guess ext-lib.
	idx := strings.LastIndex(multi, "name: ext-lib")
	p2 := lmust(snap.Position(idx + 6))
	locs = runDefinition(t, &s, ctx, multiURI, analysis.Position{Line: p2.Line, Character: p2.UTF16Column})
	assertL(t, len(locs) == 0, "doc2 without namespace must not guess ext-lib, got %+v", locs)
}

func TestLSPCompleteDocProjectionFailureAndMultiDocArgMerge(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")

	wtYAML := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: shared-tpl",
		"  namespace: argo",
		"spec:",
		"  entrypoint: run",
		"  templates:",
		"    - name: run",
		"      inputs:",
		"        parameters:",
		"          - name: msg",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	wtPath := filepath.Join(root, "shared.yaml")
	okL(t, os.WriteFile(wtPath, []byte(wtYAML), 0o600))
	wtURI := lmust(fileuri.FromPath(wtPath))
	indexDiskFile(t, c, wtURI)

	// 1. Syntactically complete file failing strict projection (duplicate key) must NEVER enter CST recovery.
	dupComplete := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: dup-complete",
		"  namespace: argo",
		"spec:",
		"  entrypoint: run",
		"  entrypoint: run",
		"  workflowTemplateRef:",
		"    name: shared-tpl",
		"",
	}, "\n")
	dupPath := filepath.Join(root, "dup.yaml")
	dupURI := lmust(fileuri.FromPath(dupPath))
	s.buffers[dupURI] = buffer{snapshot: lmust(c.documents.Open(source.URI(dupURI), dupComplete)), version: 1}

	// 2. Multi-doc file: complete Doc 0 with workflowTemplateRef + spec.arguments.parameters + damaged Doc 1.
	multiArg := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: arg-caller",
		"  namespace: argo",
		"spec:",
		"  workflowTemplateRef:",
		"    name: shared-tpl",
		"  arguments:",
		"    parameters:",
		"      - name: msg",
		"        value: hello",
		"---",
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: broken-doc",
		"spec:",
		"  podGC:",
		"    strategy: [",
		"",
	}, "\n")
	multiPath := filepath.Join(root, "multi-arg.yaml")
	multiURI := lmust(fileuri.FromPath(multiPath))
	s.buffers[multiURI] = buffer{snapshot: lmust(c.documents.Open(source.URI(multiURI), multiArg)), version: 1}
	ctx := context.Background()

	// Complete file failing strict projection must return empty even when s.workspace fails.
	locs := runDefinition(t, &s, ctx, dupURI, helmPosAt(t, dupComplete, "name: shared-tpl", 6))
	assertL(t, len(locs) == 0, "complete doc with duplicate key must not bypass strict projection, got %+v", locs)

	// Multi-doc complete Doc 0 spec.arguments.parameters merges self + external input declaration.
	locs = runDefinition(t, &s, ctx, multiURI, helmPosAt(t, multiArg, "- name: msg", 8))
	hasSelf, hasExt := false, false
	wantExtLine := helmPosAt(t, wtYAML, "- name: msg", 0).Line
	for _, loc := range locs {
		if loc.URI == multiURI {
			hasSelf = true
		}
		if loc.URI == wtURI && loc.Range.Start.Line == wantExtLine {
			hasExt = true
		}
	}
	assertL(t, hasSelf && hasExt, "multi-doc complete Doc 0 arg must return both self and external input, got %+v", locs)
}
