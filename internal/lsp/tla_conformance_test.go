package lsp

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"strings"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

// TestTLACatalogDiscoverRecreateWhileRetiredWorkerRunning reproduces the
// counterexample discovered by TLC on MC_Phase1_Catalog (Inv_ReadinessAccounting
// and Inv_NoOrphanedDiscoveredFile):
//   1. A disk file has an active WorkQueue execution ticket popped by a worker.
//   2. A delete watcher event calls c.remove(uri), retiring the active ticket
//      while deleting c.files[uri]. WorkQueue.Pending(uri) remains true.
//   3. Before the retired worker calls c.complete(job), the file is recreated
//      and discovered by discoverRoot. Skipping c.mark because Pending(uri) is
//      true leaves readiness counters desynced and the recreated file stranded
//      forever with empty target after the retired worker exits.
func TestTLACatalogDiscoverRecreateWhileRetiredWorkerRunning(t *testing.T) {
	c, root, _ := newReadyCatalog(t, testCfgClosed)
	p, uri := writeURIL(t, root, "a.yaml", testLibYAML)
	u := source.URI(uri)

	// 1. Register disk file and pop a worker reservation without completing it.
	c.locked(func() { c.diskEvent(u, false) })
	retiredJob := popJob(t, c)
	assertL(t, retiredJob.URI == u, "expected popped job for %s, got %s", u, retiredJob.URI)

	// 2. Delete on disk and process watcher delete -> c.remove(u) retires the job.
	okL(t, os.Remove(p))
	c.locked(func() { c.diskEvent(u, true) })
	c.locked(func() {
		assertL(t, c.files[u] == nil, "expected file removed from c.files")
		assertL(t, c.queue.Pending(u), "expected retired worker to keep queue.Pending(u) true")
	})

	// 3. Recreate file on disk and run discoverRoot BEFORE retiredJob completes.
	writeL(t, p, testLibYAML)
	r := c.roots[root]
	c.locked(func() {
		r.done = false
		r.scanEpoch = 0
		r.reported = false
	})
	_ = c.discoverRoot(r)

	// Immediately after discovery, readiness counters must match c.files and
	// a deferred rerun must be queued in WorkQueue.
	c.locked(func() {
		f := c.files[u]
		assertL(t, f != nil, "expected recreated file in c.files")
		assertL(t, r.known == len(c.files), "readiness known=%d != len(c.files)=%d", r.known, len(c.files))
		assertL(t, r.unknown == 1, "readiness unknown=%d, want 1", r.unknown)
		assertL(t, c.queue.Waiting(u), "expected recreated file queued for rerun while retired worker is active")
	})

	// 4. Retired worker finishes; deferred rerun must now index the recreated file.
	c.complete(retiredJob)
	drainCatalog(t, c)
	c.locked(func() {
		f := c.files[u]
		assertL(t, f != nil && f.target.ID != "", "recreated file stranded without target: %+v", f)
		assertL(t, r.unknown == 0, "expected unknown=0 after drain, got %d", r.unknown)
		assertL(t, c.scopeReadyLocked(r, f.target.ID), "expected scope ready after drain")
	})
}

// TestTLASchedulerReadOnlyCrossFileBufferFence reproduces the counterexample
// discovered by TLC on MC_Phase1_Scheduler (Inv_NoStaleDeliveredResult):
//   1. Two Helm chart buffers (caller.yaml, local-tpl.yaml) are open at v1.
//   2. A readOnly textDocument/definition request on caller.yaml is launched
//      with cloned worker buffers (local-tpl.yaml at v1).
//   3. Concurrently, didChange edits local-tpl.yaml to v2 (s.epoch bumps,
//      caller.yaml unchanged, root.inputEpoch unchanged).
//   4. The worker finishes reading cloned v1 local-tpl.yaml. The scheduler's
//      delivery gate MUST reject the stale result instead of delivering v1
//      coordinates after v2 was already accepted.
func TestTLASchedulerReadOnlyCrossFileBufferFence(t *testing.T) {
	_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")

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
	tplV2 := "\n\n\n" + tplV1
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
	_, tplURI := writeURIL(t, root, "charts/biz/templates/local-tpl.yaml", tplV1)
	_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)

	openDocL(t, &s, tplURI, tplV1)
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
	q := s.queueRequest(defMsg)
	assertL(t, q.input.readOnly, "expected definition to be readOnly")

	// Snapshot worker state exactly as ServeWithOptions launch() does.
	worker := s
	worker.ctx = timeoutL(t)
	worker.out = &bytes.Buffer{}
	worker.log = &bytes.Buffer{}
	worker.method = defMsg.Method
	worker.focus = q.input.uri
	worker.proofs = nil
	worker.buffers = maps.Clone(s.buffers)

	// Concurrently mutate local-tpl.yaml to v2 on the coordinator.
	acceptL(t, &s, "textDocument/didChange", M{
		"textDocument":   M{"uri": tplURI, "version": 2},
		"contentChanges": []M{{"text": tplV2}},
	})

	// Worker completes using its cloned v1 buffer snapshot.
	handled, err := worker.helmQuery(defMsg)
	assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)

	// Exact delivery check from scheduler.go:472-485:
	// cur && valid MUST be false because local-tpl.yaml changed while worker ran.
	cur := s.requestCurrent(q)
	valid := s.proofsValid(worker.proofs)
	assertL(t, !(cur && valid), "stale helmQuery result passed delivery fence after concurrent didChange on dependency buffer")
}

// TestTLACatalogDocumentsForKeysFallbackBufferFence verifies that when the
// catalog root is not ready and documentsForKeys falls back to cloned open
// buffers, it attaches buffer proofs so proofsValid rejects stale results after
// a concurrent edit to the referenced open buffer.
func TestTLACatalogDocumentsForKeysFallbackBufferFence(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	wtV1 := testLibYAML
	wtV2 := "\n\n" + testLibYAML
	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: caller-wf",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: call",
		"            templateRef:",
		"              name: library",
		"              template: work",
		"",
	}, "\n")
	_, wtURI := writeURIL(t, root, "lib.yaml", wtV1)
	_, wfURI := writeURIL(t, root, "wf.yaml", wfText)

	openDocL(t, &s, wtURI, wtV1)
	openDocL(t, &s, wfURI, wfText)

	// Mark root unready so documentsForKeys uses the cloned open-buffer fallback.
	header := c.roots[root].header
	c.locked(func() { c.roots[root].problem = "configuration pending" })

	clonedBufs := maps.Clone(s.buffers)
	callerDoc, err := s.bufferDocument(wfURI)
	okL(t, err)

	// Concurrently edit lib.yaml to v2 on the coordinator.
	acceptL(t, &s, "textDocument/didChange", M{
		"textDocument":   M{"uri": wtURI, "version": 2},
		"contentChanges": []M{{"text": wtV2}},
	})

	docs, proofs, err := c.helmExternalDocuments(timeoutL(t), root, "", s.roots, header, callerDoc, clonedBufs, nil)
	okL(t, err)
	assertL(t, len(docs) == 1, "expected 1 fallback open document, got %d", len(docs))
	assertL(t, !s.proofsValid(proofs), "expected fallback buffer proof to reject stale open buffer after concurrent didChange")
}

// TestTLACodeActionResolveRejectsUnavailableBufferAfterOversizedChange
// reproduces the counterexample discovered by TLC on MC_Phase2_EditActions
// (Inv_NoCorruptedWorkspaceEdit):
//   1. Open a valid Workflow with a fixable field typo at version 1.
//   2. Request textDocument/codeAction -> returns a quickfix token for rev 1.
//   3. Send an oversized (>5 MiB) didChange at version 2 -> refuseBuffer marks
//      b.unavailable != "" and bumps b.version = 2 while retaining the old v1
//      snapshot (rev 1).
//   4. Request codeAction/resolve with the v1 token -> MUST refuse as stale
//      (-32801), NEVER emit a WorkspaceEdit stamped with version 2 computed
//      from stale v1 byte offsets.
func TestTLACodeActionResolveRejectsUnavailableBufferAfterOversizedChange(t *testing.T) {
	_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: typo-wf",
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

	// Step 2: request codeAction at version 1.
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
	assertL(t, len(caResp.Result) > 0 && caResp.Result[0].Data != nil, "expected quickfix token, got %+v", caResp.Result)
	token := caResp.Result[0].Data.Token

	// Step 3: send an oversized (>5 MiB) didChange at version 2.
	oversized := strings.Repeat("a", 5*1024*1024+64)
	acceptL(t, &s, "textDocument/didChange", M{
		"textDocument":   M{"uri": wfURI, "version": 2},
		"contentChanges": []M{{"text": oversized}},
	})
	assertL(t, s.buffers[wfURI].unavailable != "", "expected buffer marked unavailable after >5 MiB didChange")
	assertL(t, s.buffers[wfURI].version == 2, "expected buffer version bumped to 2")

	// Step 4: resolve the v1 token -> MUST return RPC error -32801, NOT a v2 edit!
	var resOut bytes.Buffer
	s.out = &resOut
	s.method = "codeAction/resolve"
	resParams := lmust(json.Marshal(M{
		"title": caResp.Result[0].Title,
		"kind":  "quickfix",
		"data":  M{"token": token},
	}))
	_, _, err = s.handle(message{ID: json.RawMessage("2"), Method: "codeAction/resolve", Params: resParams})
	okL(t, err)
	rawRes := resOut.Bytes()
	idxRes := bytes.Index(rawRes, []byte("\r\n\r\n"))
	assertL(t, idxRes >= 0, "missing resolve response framing")
	var resResp struct {
		Result any `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	okL(t, json.Unmarshal(rawRes[idxRes+4:], &resResp))
	assertL(t, resResp.Error != nil && resResp.Error.Code == -32801, "expected -32801 stale error on unavailable buffer, got result=%+v error=%+v", resResp.Result, resResp.Error)
}
