package e2e_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestLocalDomainFixtures(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", map[string]any{"expected": "tests/e2e/wf4-local.expected.json"})

	var exp map[string]any
	readExpectedJSON(t, "tests/e2e/wf4-local.expected.json", &exp)
	targetVer := exp["targetVersion"].(string)
	exitCodes := exp["exitCodes"].(map[string]any)

	fixtureNames := []string{
		"missing", "valid", "duplicate", "dag", "depends", "arguments", "defaults",
		"stepduplicate", "inputscope", "outputmissing", "dagscope", "stepscope",
		"dynamicindex", "referencevalid", "publicinputs",
	}
	for _, name := range fixtureNames {
		name := name
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "domain", name+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			ws := realTempDir(t)
			writeFile(t, ws, "case.yaml", string(raw))
			ec, stdout, _ := runCLIInProc("check", "--root", ws, "--target-version", targetVer, "--format", "json")
			wantExit := intFromAny(exitCodes[name])
			if ec != wantExit {
				t.Fatalf("%s exit=%d want=%d stdout=%s", name, ec, wantExit, string(stdout))
			}
			var rep map[string]any
			if err := json.Unmarshal(stdout, &rep); err != nil {
				t.Fatal(err)
			}
			if rep["analysisComplete"] != true || intFromAny(rep["filesAnalyzed"]) != 1 || intFromAny(rep["resourcesAnalyzed"]) != 1 {
				t.Fatalf("%s unexpected envelope: %v", name, rep)
			}
			gotSet := map[string]bool{}
			var wfDiags []map[string]any
			for _, d := range mapSlice(rep["diagnostics"]) {
				code := d["code"].(string)
				if strings.HasPrefix(code, "WF_") {
					gotSet[code] = true
					wfDiags = append(wfDiags, d)
				}
			}
			gotCodes := []string{}
			for c := range gotSet {
				gotCodes = append(gotCodes, c)
			}
			sort.Strings(gotCodes)
			wantCodes := []string{}
			for _, item := range exp[name].([]any) {
				wantCodes = append(wantCodes, item.(string))
			}
			sort.Strings(wantCodes)
			if !reflect.DeepEqual(gotCodes, wantCodes) {
				t.Fatalf("%s WF codes=%v want=%v", name, gotCodes, wantCodes)
			}
			if name == "missing" {
				st := wfDiags[0]["range"].(map[string]any)["start"].(map[string]any)
				if intFromAny(st["line"]) != 4 || intFromAny(st["character"]) != 14 {
					t.Fatalf("missing start=%v want 4:14", st)
				}
			}
		})
	}
}

func TestExternalDomainResolution(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"expected": "tests/e2e/wf4-external.expected.json"})

	var exp map[string]any
	readExpectedJSON(t, "tests/e2e/wf4-external.expected.json", &exp)
	exitCodes := exp["exitCodes"].(map[string]any)

	const (
		consumer = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: consumer, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      steps:\n        - - name: invoke\n            templateRef: {name: shared, template: run}\n"
		external = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: shared, namespace: argo}\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
	)

	scenarios := []string{"resolved", "missing-open", "missing-closed", "wrong-namespace", "missing-template", "ambiguous", "unknown-namespace"}
	for _, name := range scenarios {
		name := name
		t.Run(name, func(t *testing.T) {
			ws := realTempDir(t)
			cText := consumer
			if name == "unknown-namespace" {
				cText = strings.Replace(consumer, ", namespace: argo", "", 1)
			}
			cPath := writeFile(t, ws, "consumer.yaml", cText)
			policy := "open"
			if name == "missing-closed" || name == "unknown-namespace" {
				policy = "closed"
			}
			writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\nreferencePolicy: "+policy+"\n")
			if !strings.HasPrefix(name, "missing-") || name == "missing-template" {
				eText := external
				switch name {
				case "wrong-namespace":
					eText = strings.Replace(external, "namespace: argo", "namespace: elsewhere", 1)
				case "missing-template":
					eText = strings.Replace(external, "name: run", "name: other", 1)
				case "unknown-namespace":
					eText = strings.Replace(external, ", namespace: argo", "", 1)
				}
				writeFile(t, ws, "external.yaml", eText)
			}
			if name == "ambiguous" {
				writeFile(t, ws, "external2.yaml", external)
			}
			ec, stdout, _ := runCLIInProc("check", "--root", ws, "--file", cPath, "--format", "json")
			if ec != intFromAny(exitCodes[name]) {
				t.Fatalf("%s exit=%d want=%d stdout=%s", name, ec, intFromAny(exitCodes[name]), string(stdout))
			}
			var rep map[string]any
			_ = json.Unmarshal(stdout, &rep)
			got := [][2]string{}
			for _, d := range mapSlice(rep["diagnostics"]) {
				code := d["code"].(string)
				if strings.HasPrefix(code, "WF_TEMPLATE_REF") {
					got = append(got, [2]string{code, d["severity"].(string)})
				}
			}
			sort.Slice(got, func(i, j int) bool { return got[i][0] < got[j][0] || (got[i][0] == got[j][0] && got[i][1] < got[j][1]) })
			want := [][2]string{}
			for _, pair := range exp[name].([]any) {
				arr := pair.([]any)
				want = append(want, [2]string{arr[0].(string), arr[1].(string)})
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s external diags=%v want=%v", name, got, want)
			}
		})
	}

	// Damaged YAML in unrelated scope B must not downgrade closed-policy Error in complete scope A.
	t.Run("other-scope-damaged-isolation", func(t *testing.T) {
		ws := realTempDir(t)
		callerPath := writeFile(t, ws, "a/caller.yaml", consumer)
		writeFile(t, ws, "b/broken.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: [broken\n")
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\nreferencePolicy: closed\nscopes:\n  - name: a\n    include: [\"a/**/*.yaml\"]\n  - name: b\n    include: [\"b/**/*.yaml\"]\n")
		ec, stdout, _ := runCLIInProc("check", "--root", ws, "--file", callerPath, "--format", "json")
		if ec != 2 {
			t.Fatalf("other-scope-damaged expected exit 2, got %d", ec)
		}
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		foundErr := false
		for _, d := range mapSlice(rep["diagnostics"]) {
			if d["code"] == "WF_TEMPLATE_REF_UNRESOLVED" && d["severity"] == "Error" {
				foundErr = true
			}
		}
		if !foundErr {
			t.Fatalf("expected closed Error in complete scope a, got %v", rep["diagnostics"])
		}
	})
}

func TestInheritanceDAGAndAggregateBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", nil)

	// 1. DAG AnySucceeded / AllFailed requires producer loop (WF_DEPENDENCY_LOOP_REQUIRED).
	t.Run("dag-loop-required-and-positive", func(t *testing.T) {
		noLoop := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: dag-loop}\nspec:\n  entrypoint: main\n  templates:\n    - name: work\n      container: {image: alpine}\n    - name: main\n      dag:\n        tasks:\n          - name: prod\n            template: work\n          - name: cons\n            template: work\n            depends: prod.AnySucceeded\n"
		withLoop := strings.Replace(noLoop, "template: work\n          - name: cons", "template: work\n            withParam: '[\"a\", \"b\"]'\n          - name: cons", 1)

		ws1 := realTempDir(t)
		writeFile(t, ws1, "case.yaml", noLoop)
		ec, stdout, _ := runCLIInProc("check", "--root", ws1, "--target-version", "3.6.0", "--format", "json")
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		if ec != 1 || !hasDiagCode(mapSlice(rep["diagnostics"]), "WF_DEPENDENCY_LOOP_REQUIRED") {
			t.Fatalf("expected WF_DEPENDENCY_LOOP_REQUIRED, got exit=%d diags=%v", ec, rep["diagnostics"])
		}

		ws2 := realTempDir(t)
		writeFile(t, ws2, "case.yaml", withLoop)
		ec, stdout, _ = runCLIInProc("check", "--root", ws2, "--target-version", "3.6.0", "--format", "json")
		if ec != 0 {
			t.Fatalf("withItems producer should satisfy AnySucceeded, got exit=%d stdout=%s", ec, string(stdout))
		}
	})

	// 2. Whole-workflow inheritance: caller-winning arguments, base entrypoint, and inherited onExit.
	t.Run("whole-workflow-inheritance", func(t *testing.T) {
		lib := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: base, namespace: argo}\nspec:\n  entrypoint: run\n  onExit: cleanup\n  arguments:\n    parameters:\n      - name: msg\n        value: default-msg\n  templates:\n    - name: run\n      inputs:\n        parameters: [{name: msg}]\n      container: {image: alpine, args: [\"{{inputs.parameters.msg}}\"]}\n    - name: cleanup\n      container: {image: alpine, args: [\"{{workflow.parameters.msg}}\"]}\n"
		caller := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: caller, namespace: argo}\nspec:\n  workflowTemplateRef: {name: base}\n  arguments:\n    parameters:\n      - name: msg\n        value: override-msg\n"

		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\nreferencePolicy: closed\n")
		writeFile(t, ws, "lib.yaml", lib)
		writeFile(t, ws, "caller.yaml", caller)
		ec, stdout, _ := runCLIInProc("check", "--root", ws, "--format", "json")
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		if ec != 0 || len(mapSlice(rep["diagnostics"])) != 0 {
			t.Fatalf("inherited workflow expected clean pass, got exit=%d diags=%v", ec, rep["diagnostics"])
		}
	})

	// 3. Expr syntax error with multibyte UTF-8 text retains exact message without quadratic blowup (wf-expr-error-text).
	t.Run("expr-multibyte-error-text", func(t *testing.T) {
		ws := realTempDir(t)
		wf := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: expr}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container:\n        image: alpine\n        args: [\"{{= '\u4e2d\u6587\U0001f680' + }}\"]\n"
		writeFile(t, ws, "expr.yaml", wf)
		ec, stdout, _ := runCLIInProc("check", "--root", ws, "--target-version", "3.6.0", "--format", "json")
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		if ec != 2 {
			t.Fatalf("expr check unexpected exit=%d want=2 stdout=%s", ec, string(stdout))
		}
		if rep["analysisComplete"] != false {
			t.Fatalf("invalid expr check must report analysisComplete=false: %v", rep)
		}
		ds := mapSlice(rep["diagnostics"])
		if len(ds) != 1 || ds[0]["code"] != "WF_REFERENCE_INCOMPLETE" ||
			!strings.Contains(fmt.Sprint(ds[0]["message"]), "unexpected token EOF (1:9)") ||
			!strings.Contains(fmt.Sprint(ds[0]["message"]), "'\u4e2d\u6587\U0001f680' + ") {
			t.Fatalf("invalid expr check unexpected diagnostics: %v", ds)
		}
	})
}
