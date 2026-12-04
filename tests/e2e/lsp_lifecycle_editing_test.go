package e2e_test

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestSubprocessLSPLifecycleAndShutdown(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-lsp", map[string]any{"expected": "tests/e2e/wf3-lsp.expected.json"})

	// 1. Complete wf3-lsp stdio-buffer-lifecycle over real subprocess stdio.
	t.Run("stdio-buffer-lifecycle", func(t *testing.T) {
		var exp struct {
			PositionEncoding string `json:"positionEncoding"`
			SyncKind         int    `json:"syncKind"`
			Code             string `json:"code"`
			Line             int    `json:"line"`
			Character        int    `json:"character"`
			CleanExit        int    `json:"cleanExit"`
		}
		readExpectedJSON(t, "tests/e2e/wf3-lsp.expected.json", &exp)

		validBytes, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "schema", "valid.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		mixedBytes, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "schema", "mixed.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		ws := realTempDir(t)
		wfPath := writeFile(t, ws, "workflow.yaml", string(validBytes))
		cfgPath := writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")

		client := newSubprocessLSP(t, []string{ws}, lspClientOpts{})
		badText := string(mixedBytes)

		// Open v1 with mixed.yaml buffer overriding valid.yaml on disk.
		client.Open(wfPath, badText, 1)
		ds := client.WaitDiagnostics(wfPath, 1)
		if len(ds) != 1 || ds[0]["code"] != exp.Code || ds[0]["source"] != "argo-workflows" {
			t.Fatalf("open v1 unexpected diags: %v", ds)
		}
		st := ds[0]["range"].(map[string]any)["start"].(map[string]any)
		if intFromAny(st["line"]) != exp.Line || intFromAny(st["character"]) != exp.Character {
			t.Fatalf("open v1 start=%v want %d:%d", st, exp.Line, exp.Character)
		}

		// Incremental edit v2 repairs parallelism type error.
		client.ChangeRange(wfPath, 2, map[string]any{
			"start": map[string]any{"line": 6, "character": 15},
			"end":   map[string]any{"line": 6, "character": 20},
		}, "2")
		if ds2 := client.WaitDiagnostics(wfPath, 2); len(ds2) != 0 {
			t.Fatalf("incremental repair expected 0 diags, got %v", ds2)
		}

		// Completion, hover, definition, references, documentSymbol.
		comp := client.RequestSettled("textDocument/completion", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 6, "character": 2},
		})
		labels := map[string]bool{}
		for _, it := range mapSlice(comp["result"]) {
			labels[it["label"].(string)] = true
		}
		if !labels["activeDeadlineSeconds"] || labels["parallelism"] {
			t.Fatalf("completion mismatch: activeDeadlineSeconds=%v parallelism=%v", labels["activeDeadlineSeconds"], labels["parallelism"])
		}

		hov := client.RequestSettled("textDocument/hover", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 6, "character": 4},
		})
		hovVal := hov["result"].(map[string]any)["contents"].(map[string]any)["value"].(string)
		if !strings.Contains(hovVal, "integer") || !strings.Contains(hovVal, "3.6.0") {
			t.Fatalf("hover mismatch: %s", hovVal)
		}

		def := client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 5, "character": 15},
		})
		defLocs := mapSlice(def["result"])
		if len(defLocs) != 1 || defLocs[0]["uri"] != fileURI(wfPath) || intFromAny(defLocs[0]["range"].(map[string]any)["start"].(map[string]any)["line"]) != 8 {
			t.Fatalf("definition mismatch: %v", defLocs)
		}

		refs := client.RequestSettled("textDocument/references", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 8, "character": 13},
			"context":      map[string]any{"includeDeclaration": true},
		})
		refLines := []int{}
		for _, loc := range mapSlice(refs["result"]) {
			refLines = append(refLines, intFromAny(loc["range"].(map[string]any)["start"].(map[string]any)["line"]))
		}
		sort.Ints(refLines)
		if !reflect.DeepEqual(refLines, []int{5, 8}) {
			t.Fatalf("references lines=%v want [5 8]", refLines)
		}

		syms := client.RequestSettled("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
		})
		symItems := mapSlice(syms["result"])
		if len(symItems) != 1 || symItems[0]["name"] != "main" {
			t.Fatalf("symbols mismatch: %v", symItems)
		}

		// Stale version regression (v1 after v2) must be rejected.
		staleText := strings.ReplaceAll(strings.ReplaceAll(badText, "entrypoint: main", "entrypoint: obsolete"), "name: main", "name: obsolete")
		client.Change(wfPath, staleText, 1)
		symsAfterStale := client.RequestSettled("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
		})
		if items := mapSlice(symsAfterStale["result"]); len(items) != 1 || items[0]["name"] != "main" {
			t.Fatalf("stale v1 corrupted symbols: %v", items)
		}

		// Re-open invalid v3, break config via open buffer -> WF_ANALYSIS_UNAVAILABLE, repair config -> restores SCHEMA_TYPE, close -> reverts to clean disk.
		client.Change(wfPath, badText, 3)
		client.WaitDiagnostics(wfPath, 3)
		client.Open(cfgPath, "schemaVersion: 1\ntargetVersion: \"99.0.0\"\n", 1)
		if dsBadCfg, err := client.WaitDiagnosticsMatching(wfPath, 3, func(d []map[string]any) bool {
			return hasDiagCode(d, "WF_ANALYSIS_UNAVAILABLE")
		}, 10*time.Second); err != nil {
			t.Fatalf("invalid config buffer did not surface WF_ANALYSIS_UNAVAILABLE: %v (last=%v)", err, dsBadCfg)
		}
		client.Change(cfgPath, "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n", 2)
		if dsRepaired, err := client.WaitDiagnosticsMatching(wfPath, 3, func(d []map[string]any) bool {
			return len(d) == 1 && d[0]["code"] == exp.Code
		}, 10*time.Second); err != nil {
			t.Fatalf("repaired config buffer did not restore SCHEMA_TYPE: %v (last=%v)", err, dsRepaired)
		}
		client.CloseDoc(cfgPath)
		client.CloseDoc(wfPath)
		if dsDisk := client.WaitDiagnostics(wfPath, -1); len(dsDisk) != 0 {
			t.Fatalf("close did not restore clean disk diagnostics: %v", dsDisk)
		}
		if code := client.Close(); code != exp.CleanExit {
			t.Fatalf("clean shutdown exit=%d want=%d", code, exp.CleanExit)
		}
	})

	// 2. Active-request shutdown + worktrace cancel worker-release (wf-shutdown-active + worktrace).
	t.Run("active-shutdown-and-worktrace-cancel", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		baseApp := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: app}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		appPath := writeFile(t, ws, "app.yaml", baseApp)

		// Build a multi-doc heavy file to exercise cancellation & worker release.
		docs := make([]string, 300)
		for i := range docs {
			docs[i] = strings.Replace(baseApp, "name: app", fmt.Sprintf("name: heavy%d", i), 1)
		}
		heavyText := strings.Join(docs, "---\n")
		heavyPath := writeFile(t, ws, "heavy.yaml", heavyText)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{Trace: true})
		client.Open(appPath, baseApp, 1)
		client.WaitDiagnostics(appPath, 1)
		client.Open(heavyPath, heavyText, 1)

		client.sendRaw("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(heavyPath)},
			"range":        map[string]any{"start": map[string]any{"line": 4, "character": 2}, "end": map[string]any{"line": 4, "character": 15}},
			"context":      map[string]any{"diagnostics": []any{}},
		}, 700)
		started700 := false
		startDeadline := time.Now().Add(1 * time.Second)
		for time.Now().Before(startDeadline) {
			for _, r := range client.WorkRecords() {
				if jsonIDEquals(r["requestId"], 700) && r["event"] == "start" {
					started700 = true
					break
				}
			}
			if started700 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		client.Notify("$/cancelRequest", map[string]any{"id": 700})
		cancelResp, err := client.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], 700) }, 5*time.Second)
		if err != nil {
			t.Fatalf("cancel response wait: %v", err)
		}
		if errObj, ok := cancelResp["error"].(map[string]any); ok && intFromAny(errObj["code"]) != -32800 {
			t.Fatalf("unexpected cancel error: %v", errObj)
		}
		if started700 {
			relDeadline := time.Now().Add(5 * time.Second)
			finished := false
			for time.Now().Before(relDeadline) {
				for _, r := range client.WorkRecords() {
					if jsonIDEquals(r["requestId"], 700) && r["event"] == "finish" {
						finished = true
						break
					}
				}
				if finished {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !finished {
				t.Fatalf("cancelled request 700 did not emit finish worktrace record within 5s")
			}
		}

		// Follow-up heavy-lane request must succeed cleanly.
		expResp := client.RequestSettled("argo-workflows/explainAnalysis", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(appPath)},
		})
		if expResp["error"] != nil {
			t.Fatalf("follow-up explainAnalysis failed: %v", expResp["error"])
		}

		// Queue multiple requests and shut down immediately: must complete cleanly well within 5s.
		for i := 0; i < 6; i++ {
			client.sendRaw("textDocument/hover", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(appPath)},
				"position":     map[string]any{"line": 4, "character": 4},
			}, 900+i)
		}
		t0 := time.Now()
		code := client.Close()
		if code != 0 || time.Since(t0) > 5*time.Second {
			t.Fatalf("active shutdown failed: exit=%d elapsed=%s", code, time.Since(t0))
		}
		if len(client.WorkRecords()) == 0 {
			t.Fatalf("expected non-empty worktrace records with Trace=true")
		}
	})
}

func TestQuickFixesAndLocalRename(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", map[string]any{"expected": []string{"tests/e2e/wf-quickfixes.expected.json", "tests/e2e/wf-local-rename.expected.json"}})

	// 1. Field fix, unrelated watched file keeps action valid, stale rejection, local template rename, public template rename refusal (wf5-edits).
	t.Run("field-fix-and-local-rename", func(t *testing.T) {
		validBytes, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "schema", "valid.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(validBytes), "parallelism", "paralelism", 1)
		ws := realTempDir(t)
		cfgPath := writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		wfPath := writeFile(t, ws, "case.yaml", text)
		_ = cfgPath

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(wfPath, text, 1)
		ds := client.WaitDiagnostics(wfPath, 1)

		acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"range":        map[string]any{"start": map[string]any{"line": 6, "character": 2}, "end": map[string]any{"line": 6, "character": 12}},
			"context":      map[string]any{"diagnostics": ds},
		})["result"])
		var fixAction map[string]any
		for _, a := range acts {
			if title, _ := a["title"].(string); strings.Contains(title, "parallelism") {
				fixAction = a
				break
			}
		}
		if fixAction == nil {
			t.Fatalf("missing field-name quickfix for paralelism: %v", acts)
		}

		// Adding an unrelated peer via watched files must keep the local field fix valid.
		depPath := writeFile(t, ws, "dependency.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: helper}\nspec: {templates: [{name: noop, container: {image: alpine}}]}\n")
		client.Notify("workspace/didChangeWatchedFiles", map[string]any{
			"changes": []map[string]any{{"uri": fileURI(depPath), "type": 1}},
		})
		// Wait until workspace/symbol sees noop.
		symDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(symDeadline) {
			if len(mapSlice(client.Request("workspace/symbol", map[string]any{"query": "noop"})["result"])) > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		resolved := client.Request("codeAction/resolve", fixAction)
		if resolved["error"] != nil {
			t.Fatalf("unrelated peer broke local fix resolve: %v", resolved["error"])
		}
		editObj := resolved["result"].(map[string]any)["edit"].(map[string]any)
		fixed := applyWorkspaceEdit(t, editObj, map[string]string{fileURI(wfPath): text}, map[string]int{fileURI(wfPath): 1})[fileURI(wfPath)]
		wantFixed := strings.Replace(text, "paralelism", "parallelism", 1)
		if fixed != wantFixed {
			t.Fatalf("fixed bytes mismatch:\ngot:\n%s\nwant:\n%s", fixed, wantFixed)
		}

		client.Change(wfPath, fixed, 2)
		if ds2 := client.WaitDiagnostics(wfPath, 2); len(ds2) != 0 {
			t.Fatalf("after field fix expected 0 diags, got %v", ds2)
		}

		// Old action must now be rejected as stale (-32801).
		staleResp := client.Request("codeAction/resolve", fixAction)
		if staleResp["error"] == nil || intFromAny(staleResp["error"].(map[string]any)["code"]) != -32801 {
			t.Fatalf("expected stale -32801 on old action, got %v", staleResp)
		}

		// Local template prepareRename + rename.
		prep := client.RequestSettled("textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 5, "character": 15},
		})
		if prep["error"] != nil || prep["result"].(map[string]any)["placeholder"] != "main" {
			t.Fatalf("prepareRename unexpected: %v", prep)
		}
		ren := client.RequestSettled("textDocument/rename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 5, "character": 15},
			"newName":      "renamed",
		})
		if ren["error"] != nil {
			t.Fatalf("rename error: %v", ren["error"])
		}
		renamed := applyWorkspaceEdit(t, ren["result"].(map[string]any), map[string]string{fileURI(wfPath): fixed}, map[string]int{fileURI(wfPath): 2})[fileURI(wfPath)]
		wantRenamed := strings.Replace(strings.Replace(fixed, "entrypoint: main", "entrypoint: renamed", 1), "name: main", "name: renamed", 1)
		if renamed != wantRenamed {
			t.Fatalf("rename bytes mismatch:\ngot:\n%s\nwant:\n%s", renamed, wantRenamed)
		}
		client.Change(wfPath, renamed, 3)
		if ds3 := client.WaitDiagnostics(wfPath, 3); len(ds3) != 0 {
			t.Fatalf("after rename expected 0 diags, got %v", ds3)
		}

		// Public WorkflowTemplate local template rename must be refused with -32602.
		pubText := strings.Replace(renamed, "kind: Workflow", "kind: WorkflowTemplate", 1)
		client.Change(wfPath, pubText, 4)
		client.WaitDiagnostics(wfPath, 4)
		pubPrep := client.Request("textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     map[string]any{"line": 5, "character": 15},
		})
		if pubPrep["error"] == nil || intFromAny(pubPrep["error"].(map[string]any)["code"]) != -32602 {
			t.Fatalf("public template rename expected -32602, got %v", pubPrep)
		}
	})

	// 2. Enum quickfix & pin-version quickfix persistence (preserving CRLF, comments, and YAML document end marker ...).
	t.Run("enum-and-pin-quickfixes", func(t *testing.T) {
		ws := realTempDir(t)
		cfgText := "schemaVersion: 1\r\n# keep comment\r\n...\r\n"
		cfgPath := writeFile(t, ws, ".argo-workflows-ls.yaml", cfgText)
		wfText := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: enum}\nspec:\n  artifactGC:\n    strategy: BadStrategy\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		wfPath := writeFile(t, ws, "wf.yaml", wfText)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{TargetVersion: "3.6.0"})
		client.Open(cfgPath, cfgText, 1)
		client.Open(wfPath, wfText, 1)
		ds := client.WaitDiagnostics(wfPath, 1)

		// Enum quickfix on BadStrategy.
		pos := posOf(t, wfText, "BadStrategy", 1)
		acts := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"range":        map[string]any{"start": pos, "end": pos},
			"context":      map[string]any{"diagnostics": ds},
		})["result"])
		var neverAct map[string]any
		for _, a := range acts {
			if title, _ := a["title"].(string); strings.Contains(title, "Never") {
				neverAct = a
				break
			}
		}
		if neverAct == nil {
			t.Fatalf("expected Never enum quickfix, got %v", acts)
		}
		resEnum := client.Request("codeAction/resolve", neverAct)
		fixedWF := applyWorkspaceEdit(t, resEnum["result"].(map[string]any)["edit"].(map[string]any),
			map[string]string{fileURI(wfPath): wfText}, map[string]int{fileURI(wfPath): 1})[fileURI(wfPath)]
		if !strings.Contains(fixedWF, `strategy: "Never"`) && !strings.Contains(fixedWF, "strategy: Never") {
			t.Fatalf("enum quickfix unexpected result:\n%s", fixedWF)
		}

		// Pin version quickfix inserts targetVersion: "3.6.0" before "..." keeping CRLF and comment.
		pinActs := mapSlice(client.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(cfgPath)},
			"range":        map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 0}},
			"context":      map[string]any{"diagnostics": []any{}},
		})["result"])
		var pinAct map[string]any
		for _, a := range pinActs {
			if title, _ := a["title"].(string); strings.Contains(title, "3.6.0") {
				pinAct = a
				break
			}
		}
		if pinAct == nil {
			t.Fatalf("expected pin-version action for 3.6.0, got %v", pinActs)
		}
		resPin := client.Request("codeAction/resolve", pinAct)
		pinnedCfg := applyWorkspaceEdit(t, resPin["result"].(map[string]any)["edit"].(map[string]any),
			map[string]string{fileURI(cfgPath): cfgText}, map[string]int{fileURI(cfgPath): 1})[fileURI(cfgPath)]
		idxTarget := strings.Index(pinnedCfg, "targetVersion")
		idxEnd := strings.Index(pinnedCfg, "...")
		if idxTarget < 0 || idxEnd < 0 || idxTarget > idxEnd || !strings.Contains(pinnedCfg, "# keep comment") || !strings.Contains(pinnedCfg, "\r\n") {
			t.Fatalf("pin quickfix broke CRLF/comment/document-end:\n%q", pinnedCfg)
		}
		// Fresh CLI with no override must read pinned 3.6.0 cleanly.
		persistWS := realTempDir(t)
		writeFile(t, persistWS, ".argo-workflows-ls.yaml", pinnedCfg)
		writeFile(t, persistWS, "wf.yaml", fixedWF)
		ec, stdout, _ := runCLIInProc("check", "--root", persistWS, "--format", "json")
		if ec != 0 || !strings.Contains(string(stdout), `"3.6.0"`) {
			t.Fatalf("persisted pin CLI check failed: exit=%d stdout=%s", ec, string(stdout))
		}
	})
}

func TestResourceRenameAndReferenceCandidates(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)

	const (
		cfgClosed = "schemaVersion: 1\ntargetVersion: \"3.6.0\"\nreferencePolicy: closed\n"
		libYAML   = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: library, namespace: argo}\nspec:\n  entrypoint: work\n  templates:\n    - name: work\n      container: {image: alpine}\n"
		callerYML = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      dag:\n        tasks:\n          - name: run\n            templateRef: {name: library, template: work}\n"
		wholeYML  = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: whole, namespace: argo}\nspec:\n  workflowTemplateRef: {name: library}\n"
	)

	// 1. Cross-file WorkflowTemplate rename across templateRef and workflowTemplateRef.
	t.Run("cross-file-resource-rename", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", cfgClosed)
		libPath := writeFile(t, ws, "library.yaml", libYAML)
		callerPath := writeFile(t, ws, "caller.yaml", callerYML)
		wholePath := writeFile(t, ws, "whole.yaml", wholeYML)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(libPath, libYAML, 3)
		client.Open(callerPath, callerYML, 4)
		client.Open(wholePath, wholeYML, 5)
		client.WaitDiagnostics(libPath, 3)
		client.WaitDiagnostics(callerPath, 4)
		client.WaitDiagnostics(wholePath, 5)

		pos := posOf(t, libYAML, "name: library", 6)
		prep := client.RequestSettled("textDocument/prepareRename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(libPath)},
			"position":     pos,
		})
		if prep["error"] != nil || prep["result"].(map[string]any)["placeholder"] != "library" {
			t.Fatalf("resource prepareRename failed: %v", prep)
		}
		ren := client.RequestSettled("textDocument/rename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(libPath)},
			"position":     pos,
			"newName":      "renamed",
		})
		if ren["error"] != nil {
			t.Fatalf("resource rename failed: %v", ren["error"])
		}
		updated := applyWorkspaceEdit(t, ren["result"].(map[string]any), map[string]string{
			fileURI(libPath):    libYAML,
			fileURI(callerPath): callerYML,
			fileURI(wholePath):  wholeYML,
		}, map[string]int{
			fileURI(libPath):    3,
			fileURI(callerPath): 4,
			fileURI(wholePath):  5,
		})
		if updated[fileURI(libPath)] != strings.Replace(libYAML, "name: library", `name: "renamed"`, 1) ||
			updated[fileURI(callerPath)] != strings.Replace(callerYML, "name: library", `name: "renamed"`, 1) ||
			updated[fileURI(wholePath)] != strings.Replace(wholeYML, "name: library", `name: "renamed"`, 1) {
			t.Fatalf("cross-file resource rename bytes mismatch: %v", updated)
		}

		// Refusal when an affected caller is closed.
		ws2 := realTempDir(t)
		writeFile(t, ws2, ".argo-workflows-ls.yaml", cfgClosed)
		lib2 := writeFile(t, ws2, "library.yaml", libYAML)
		writeFile(t, ws2, "caller.yaml", callerYML)
		c2 := newInProcLSP(t, []string{ws2}, lspClientOpts{})
		c2.Open(lib2, libYAML, 1)
		c2.WaitDiagnostics(lib2, 1)
		refused := c2.RequestSettled("textDocument/rename", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(lib2)},
			"position":     pos,
			"newName":      "renamed",
		})
		if refused["error"] == nil || intFromAny(refused["error"].(map[string]any)["code"]) != -32602 {
			t.Fatalf("closed caller resource rename expected -32602, got %v", refused)
		}
	})

	// 2. EOF unclosed flow-collection definition recovery.
	t.Run("eof-definition-recovery", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", cfgClosed)
		text := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: rec}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n  arguments: [\n"
		p := writeFile(t, ws, "rec.yaml", text)
		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(p, text, 1)
		def := client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(p)},
			"position":     posOf(t, text, "entrypoint: main", 12),
		})
		locs := mapSlice(def["result"])
		if len(locs) != 1 || intFromAny(locs[0]["range"].(map[string]any)["start"].(map[string]any)["line"]) != 6 {
			t.Fatalf("EOF definition recovery failed: %v", def)
		}
	})

	// 3. Static Helm source navigation & structural action refusal.
	t.Run("static-helm-source-navigation", func(t *testing.T) {
		helmWF := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: sample, namespace: default}\nspec:\n  entrypoint: main\n  arguments:\n    parameters:\n      - name: message\n        value: hello\n  templates:\n    - name: main\n      steps:\n        - - name: invoke\n            template: leaf\n    - name: leaf\n      container:\n        image: {{ .Values.image }}\n        args: [\"{{ `{{workflow.parameters.message}}` }}\"]\n"
		ws := realTempDir(t)
		writeFile(t, ws, "Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n")
		wfPath := writeFile(t, ws, "templates/workflow.yaml", helmWF)

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.OpenLang(wfPath, helmWF, 1, "helm")
		if ds := client.WaitDiagnostics(wfPath, 1); len(ds) != 0 {
			t.Fatalf("Helm source must not emit false render diagnostics: %v", ds)
		}
		def := client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     posOf(t, helmWF, "template: leaf", 10),
		})
		locs := mapSlice(def["result"])
		if len(locs) == 0 || locs[0]["uri"] != fileURI(wfPath) {
			t.Fatalf("Helm static local definition failed: %v", def)
		}
		// Structural Helm control flow must refuse static navigation cleanly.
		structText := "{{ if .Values.enabled }}\n" + helmWF
		client.Change(wfPath, structText, 2)
		defStruct := client.RequestSettled("textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(wfPath)},
			"position":     posOf(t, structText, "template: leaf", 10),
		})
		if defStruct["error"] != nil || len(mapSlice(defStruct["result"])) != 0 {
			t.Fatalf("structural Helm action must return empty definition: %v", defStruct)
		}
	})

	// 4. Unbound reference candidates (source.openReferenceCandidate) with window/showDocument and fallback.
	t.Run("reference-candidates-showDocument-and-fallback", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", cfgClosed)
		unboundCaller := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller}\nspec:\n  workflowTemplateRef: {name: library}\n"
		libTeamA := strings.Replace(libYAML, "namespace: argo", "namespace: team-a", 1)
		cPath := writeFile(t, ws, "caller.yaml", unboundCaller)
		lPath := writeFile(t, ws, "library.yaml", libTeamA)

		// Client supporting window/showDocument.
		cShow := newInProcLSP(t, []string{ws}, lspClientOpts{ShowDocument: boolPtr(true)})
		cShow.Open(cPath, unboundCaller, 1)
		cShow.Open(lPath, libTeamA, 1)
		cShow.WaitDiagnostics(cPath, 1)
		pos := posOf(t, unboundCaller, "name: library", 6)
		acts := mapSlice(cShow.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(cPath)},
			"range":        map[string]any{"start": pos, "end": pos},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"source.openReferenceCandidate"}},
		})["result"])
		if len(acts) != 1 {
			t.Fatalf("expected 1 reference candidate action, got %v", acts)
		}
		execResp := cShow.Request("workspace/executeCommand", acts[0]["command"])
		if execResp["error"] != nil {
			t.Fatalf("execute openReferenceCandidate failed: %v", execResp["error"])
		}
		shown := cShow.WaitHostRequests(1, 5*time.Second)
		if len(shown) != 1 || shown[0]["method"] != "window/showDocument" || shown[0]["params"].(map[string]any)["uri"] != fileURI(lPath) {
			t.Fatalf("expected window/showDocument for %s, got %v", fileURI(lPath), shown)
		}
		// Verify session stays healthy after replying to window/showDocument.
		symResp := cShow.RequestSettled("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(cPath)},
		})
		if symResp["error"] != nil {
			t.Fatalf("follow-up request after showDocument failed: %v", symResp["error"])
		}

		// Client without window/showDocument receives location + message fallback.
		cNoShow := newInProcLSP(t, []string{ws}, lspClientOpts{ShowDocument: boolPtr(false)})
		cNoShow.Open(cPath, unboundCaller, 1)
		cNoShow.Open(lPath, libTeamA, 1)
		cNoShow.WaitDiagnostics(cPath, 1)
		acts2 := mapSlice(cNoShow.RequestSettled("textDocument/codeAction", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(cPath)},
			"range":        map[string]any{"start": pos, "end": pos},
			"context":      map[string]any{"diagnostics": []any{}, "only": []string{"source.openReferenceCandidate"}},
		})["result"])
		if len(acts2) != 1 {
			t.Fatalf("expected 1 candidate action on no-showDocument host, got %v", acts2)
		}
		ex2 := cNoShow.Request("workspace/executeCommand", acts2[0]["command"])
		if ex2["error"] != nil {
			t.Fatalf("fallback execute error: %v", ex2["error"])
		}
		// Barrier request ensures all server frames from executeCommand have been received.
		_ = cNoShow.RequestSettled("textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(cPath)},
		})
		if len(cNoShow.HostRequests()) != 0 {
			t.Fatalf("no-showDocument host must not receive window/showDocument")
		}
	})
}
