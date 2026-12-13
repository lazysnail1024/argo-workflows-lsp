package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func TestAuditBug1EmptyDidChangeFencesInFlightEdits(t *testing.T) {
	_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: empty-change-wf",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      container:",
		"        image: alpine",
		"        imagePullPolcy: Always",
		"",
	}, "\n")
	_, wfURI := writeURIL(t, root, "wf.yaml", wfText)
	openDocL(t, &s, wfURI, wfText)
	drainCatalog(t, s.catalog)

	// Request a codeAction token at version 1.
	var caOut bytes.Buffer
	s.out = &caOut
	s.ctx = timeoutL(t)
	s.method = "textDocument/codeAction"
	s.focus = wfURI
	caParams := lmust(json.Marshal(M{
		"textDocument": M{"uri": wfURI},
		"range":        M{"start": M{"line": 0, "character": 0}, "end": M{"line": 12, "character": 0}},
		"context":      M{"only": []string{"quickfix"}},
	}))
	_, _, err := s.handle(message{ID: json.RawMessage("1"), Method: "textDocument/codeAction", Params: caParams})
	okL(t, err)
	rawCA := caOut.Bytes()
	idxCA := bytes.Index(rawCA, []byte("\r\n\r\n"))
	assertL(t, idxCA >= 0, "missing codeAction response framing")
	var caResp struct {
		Result []struct {
			Title string           `json:"title"`
			Data  *actionTokenData `json:"data"`
		} `json:"result"`
	}
	okL(t, json.Unmarshal(rawCA[idxCA+4:], &caResp))
	assertL(t, len(caResp.Result) > 0 && caResp.Result[0].Data != nil, "expected quickfix token")
	token := caResp.Result[0].Data.Token

	// Queue both a rename request and a codeAction/resolve request while at version 1.
	renameQ := s.queueRequest(message{
		ID:     json.RawMessage("2"),
		Method: "textDocument/rename",
		Params: lmust(json.Marshal(M{
			"textDocument": M{"uri": wfURI},
			"position":     M{"line": 7, "character": 12},
			"newName":      "main-v2",
		})),
	})
	resolveQ := s.queueRequest(message{
		ID:     json.RawMessage("3"),
		Method: "codeAction/resolve",
		Params: lmust(json.Marshal(M{
			"title": caResp.Result[0].Title,
			"kind":  "quickfix",
			"data":  M{"token": token},
		})),
	})
	assertL(t, !renameQ.input.readOnly && !resolveQ.input.readOnly, "expected edit requests to be non-readOnly")
	assertL(t, s.requestCurrent(renameQ) && s.requestCurrent(resolveQ), "expected requests current before empty didChange")

	// Empty didChange bumps document version from 1 to 2.
	acceptL(t, &s, "textDocument/didChange", M{
		"textDocument":   M{"uri": wfURI, "version": 2},
		"contentChanges": []M{},
	})
	assertL(t, s.buffers[wfURI].version == 2, "expected version updated to 2")
	assertL(t, !s.requestCurrent(renameQ), "in-flight rename remained current after version-bumping empty didChange")
	assertL(t, !s.requestCurrent(resolveQ), "in-flight codeAction/resolve remained current after version-bumping empty didChange")
}

func TestAuditBug4HelmQueryUnavailableBufferAndDiskFence(t *testing.T) {
	tplV1 := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: chart-local-tpl",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: render",
		"      container:",
		`        image: {{ .Values.image | default "alpine" | quote }}`,
		"",
	}, "\n")
	callerText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: {{ .Release.Name }}-wf",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: run",
		"            templateRef:",
		"              name: chart-local-tpl",
		"              template: render",
		"",
	}, "\n")

	t.Run("unavailable open sibling buffer recovered during helmQuery", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		_, tplURI := writeURIL(t, root, "charts/biz/templates/local-tpl.yaml", tplV1)
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)

		openDocL(t, &s, tplURI, tplV1)
		openDocL(t, &s, callerURI, callerText)
		// Force tplURI into unavailable state via >5 MiB didChange.
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": tplURI, "version": 2},
			"contentChanges": []M{{"text": strings.Repeat("x", 5*1024*1024+64)}},
		})
		assertL(t, s.buffers[tplURI].unavailable != "", "expected tplURI unavailable")
		drainCatalog(t, s.catalog)

		pos := helmPosAt(t, callerText, "template: render", len("template: "))
		defMsg := message{
			ID:     json.RawMessage("1"),
			Method: "textDocument/definition",
			Params: lmust(json.Marshal(M{
				"textDocument": M{"uri": callerURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
			})),
		}
		worker := s
		worker.ctx = timeoutL(t)
		worker.out = &bytes.Buffer{}
		worker.log = &bytes.Buffer{}
		worker.method = defMsg.Method
		worker.focus = callerURI
		worker.proofs = nil
		worker.buffers = maps.Clone(s.buffers)

		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)

		// Concurrently recover tplURI via full-text didChange.
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": tplURI, "version": 3},
			"contentChanges": []M{{"text": tplV1}},
		})
		assertL(t, s.buffers[tplURI].unavailable == "", "expected tplURI recovered")
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale helmQuery after unavailable sibling buffer recovered")
	})

	t.Run("unopened disk chart file modified during helmQuery", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		tplPath, _ := writeURIL(t, root, "charts/biz/templates/local-tpl.yaml", tplV1)
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)

		openDocL(t, &s, callerURI, callerText)
		drainCatalog(t, s.catalog)

		pos := helmPosAt(t, callerText, "template: render", len("template: "))
		defMsg := message{
			ID:     json.RawMessage("1"),
			Method: "textDocument/definition",
			Params: lmust(json.Marshal(M{
				"textDocument": M{"uri": callerURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
			})),
		}
		worker := s
		worker.ctx = timeoutL(t)
		worker.out = &bytes.Buffer{}
		worker.log = &bytes.Buffer{}
		worker.method = defMsg.Method
		worker.focus = callerURI
		worker.proofs = nil
		worker.buffers = maps.Clone(s.buffers)

		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
		assertL(t, s.proofsValid(worker.proofs), "expected proofsValid true before disk mutation")

		// Concurrently modify unopened disk chart file (same-size overwrite to catch mtime/size-only checks too).
		modified := strings.Replace(tplV1, "alpine", "ubuntu", 1)
		assertL(t, len(modified) == len(tplV1), "expected same-size disk replacement")
		okL(t, os.WriteFile(filepath.Clean(tplPath), []byte(modified), 0o600))
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale helmQuery after concurrent disk chart modification")
	})
}

func TestAuditRound2Defect1HelmExternalProofsAndCatalogFences(t *testing.T) {
	extTpl := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: ext-shared-tpl",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: work",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	callerText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: {{ .Release.Name }}-wf",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: run",
		"            templateRef:",
		"              name: ext-shared-tpl",
		"              template: work",
		"",
	}, "\n")
	newDefWorker := func(s *session, callerURI string) (session, message) {
		pos := helmPosAt(t, callerText, "template: work", len("template: "))
		defMsg := message{
			ID:     json.RawMessage("1"),
			Method: "textDocument/definition",
			Params: lmust(json.Marshal(M{
				"textDocument": M{"uri": callerURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
			})),
		}
		worker := *s
		worker.ctx = timeoutL(t)
		worker.out = &bytes.Buffer{}
		worker.log = &bytes.Buffer{}
		worker.method = defMsg.Method
		worker.focus = callerURI
		worker.proofs = nil
		worker.buffers = maps.Clone(s.buffers)
		return worker, defMsg
	}

	t.Run("non-chart unavailable sibling buffer recovered during helmQuery", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		_, extURI := writeURIL(t, root, "ext/shared.yaml", extTpl)
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)

		openDocL(t, &s, extURI, extTpl)
		openDocL(t, &s, callerURI, callerText)
		// Force non-chart sibling buffer into unavailable state (>5 MiB).
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": extURI, "version": 2},
			"contentChanges": []M{{"text": strings.Repeat("x", 5*1024*1024+64)}},
		})
		assertL(t, s.buffers[extURI].unavailable != "", "expected non-chart extURI unavailable")
		drainCatalog(t, s.catalog)

		worker, defMsg := newDefWorker(&s, callerURI)
		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)

		// Concurrently recover non-chart sibling buffer via full-text didChange.
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": extURI, "version": 3},
			"contentChanges": []M{{"text": extTpl}},
		})
		assertL(t, s.buffers[extURI].unavailable == "", "expected extURI recovered")
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale empty helmQuery after non-chart unavailable sibling buffer recovered")
	})

	t.Run("rootReady zero definitions hit records scope generation proof", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)
		openDocL(t, &s, callerURI, callerText)
		drainCatalog(t, s.catalog)

		worker, defMsg := newDefWorker(&s, callerURI)
		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
		assertL(t, s.proofsValid(worker.proofs), "expected proofs valid before new disk definition appears")

		// Concurrently create and index a matching external WorkflowTemplate on disk.
		_, extURI := writeURIL(t, root, "ext/shared.yaml", extTpl)
		acceptL(t, &s, "workspace/didChangeWatchedFiles", M{"changes": []M{{"uri": extURI, "type": 1}}})
		drainCatalog(t, s.catalog)
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale 0-hit helmQuery after external WorkflowTemplate was indexed into scope")
	})

	t.Run("non-matching external open sibling buffer edited to match during helmQuery", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		nonMatchText := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: unrelated\n"
		_, extURI := writeURIL(t, root, "ext/shared.yaml", nonMatchText)
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)

		openDocL(t, &s, extURI, nonMatchText)
		openDocL(t, &s, callerURI, callerText)
		// Put root into problem state so fallback open-buffer scan is the sole path.
		s.catalog.locked(func() { s.catalog.roots[root].problem = "configuration pending" })

		worker, defMsg := newDefWorker(&s, callerURI)
		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
		assertL(t, s.proofsValid(worker.proofs), "expected proofs valid before sibling edit")

		// Concurrently edit non-matching open sibling buffer to declare ext-shared-tpl.
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": extURI, "version": 2},
			"contentChanges": []M{{"text": extTpl}},
		})
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale helmQuery after skipped non-matching open sibling buffer was edited to match")
	})
}

func TestAuditRound2Defect2ChartTemplatesNewFileAndNonBlockingDiskProof(t *testing.T) {
	callerText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: {{ .Release.Name }}-wf",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: run",
		"            templateRef:",
		"              name: newly-created-tpl",
		"              template: work",
		"",
	}, "\n")
	newTplText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: newly-created-tpl",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: work",
		"      container:",
		`        image: {{ .Values.image | default "alpine" | quote }}`,
		"",
	}, "\n")

	t.Run("newly created template file in chart templates invalidates helmQuery proof", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)
		openDocL(t, &s, callerURI, callerText)
		drainCatalog(t, s.catalog)

		pos := helmPosAt(t, callerText, "template: work", len("template: "))
		defMsg := message{
			ID:     json.RawMessage("1"),
			Method: "textDocument/definition",
			Params: lmust(json.Marshal(M{
				"textDocument": M{"uri": callerURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
			})),
		}
		worker := s
		worker.ctx = timeoutL(t)
		worker.out = &bytes.Buffer{}
		worker.log = &bytes.Buffer{}
		worker.method = defMsg.Method
		worker.focus = callerURI
		worker.proofs = nil
		worker.buffers = maps.Clone(s.buffers)

		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
		assertL(t, s.proofsValid(worker.proofs), "expected proofs valid before creating new template file")

		// Concurrently create a brand-new template YAML file in chart/templates/.
		writeURIL(t, root, "charts/biz/templates/new-tpl.yaml", newTplText)
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale helmQuery after brand-new template file created in chart/templates/")
	})

	t.Run("newly created subdirectory template in chart templates invalidates helmQuery proof", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)
		openDocL(t, &s, callerURI, callerText)
		drainCatalog(t, s.catalog)

		pos := helmPosAt(t, callerText, "template: work", len("template: "))
		defMsg := message{
			ID:     json.RawMessage("1"),
			Method: "textDocument/definition",
			Params: lmust(json.Marshal(M{
				"textDocument": M{"uri": callerURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
			})),
		}
		worker := s
		worker.ctx = timeoutL(t)
		worker.out = &bytes.Buffer{}
		worker.log = &bytes.Buffer{}
		worker.method = defMsg.Method
		worker.focus = callerURI
		worker.proofs = nil
		worker.buffers = maps.Clone(s.buffers)

		handled, err := worker.helmQuery(defMsg)
		assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
		assertL(t, s.proofsValid(worker.proofs), "expected proofs valid before creating subdir template")

		writeURIL(t, root, "charts/biz/templates/sub/new-tpl.yaml", newTplText)
		assertL(t, !s.proofsValid(worker.proofs), "proofsValid accepted stale helmQuery after new subdirectory template created in chart/templates/sub/")
	})
}

func TestAuditBug5WorkspaceSymbolsPaginationAndProofCompleteness(t *testing.T) {
	t.Run("addFile during pagination returns ErrQueryChanged", func(t *testing.T) {
		c := symbolCatalog()
		for n := range workspaceSymbolPageSize + 1 {
			admitSymbols(c, source.URI(fmt.Sprintf("file:///%03d.yaml", n)), "alpha")
		}
		cursor := symbolCursor{end: len(c.queryFiles), epoch: c.queryEpoch}
		page, work, err := c.symbolPage(context.Background(), &cursor, workspaceSymbolWorkLimit)
		assertL(t, err == nil && len(page) == workspaceSymbolPageSize && work == workspaceSymbolPageSize, "page 1 failed: %v", err)

		admitSymbols(c, "file:///added-mid-page.yaml", "beta")
		_, _, err = c.symbolPage(context.Background(), &cursor, workspaceSymbolWorkLimit)
		assertL(t, errors.Is(err, index.ErrQueryChanged), "addFile during pagination escaped ErrQueryChanged: got %v", err)
	})

	t.Run("non-matching file mutation invalidates empty-match proofs", func(t *testing.T) {
		c := symbolCatalog()
		admitSymbols(c, "file:///a.yaml", "alpha")
		items, proofs, err := c.workspaceSymbols(context.Background(), "beta", workspaceSymbolWorkLimit)
		assertL(t, err == nil && len(items) == 0, "expected 0 matches, got %d err=%v", len(items), err)
		assertL(t, c.valid(proofs), "expected proofs valid before mutation")

		// Mutate non-matching file to now match "beta".
		f := c.files["file:///a.yaml"]
		f.stamp++
		f.symbols[0].Name = "beta"
		assertL(t, !c.valid(proofs), "empty-match workspaceSymbols proofs failed to detect non-matching file becoming a match")
	})

	t.Run("newly added file invalidates prior workspaceSymbols proofs", func(t *testing.T) {
		c := symbolCatalog()
		admitSymbols(c, "file:///a.yaml", "alpha")
		items, proofs, err := c.workspaceSymbols(context.Background(), "alpha", workspaceSymbolWorkLimit)
		assertL(t, err == nil && len(items) == 1, "expected 1 match, got %d err=%v", len(items), err)
		assertL(t, c.valid(proofs), "expected proofs valid before addFile")

		admitSymbols(c, "file:///b.yaml", "alpha")
		assertL(t, !c.valid(proofs), "workspaceSymbols proofs failed to detect newly added file")
	})
}
