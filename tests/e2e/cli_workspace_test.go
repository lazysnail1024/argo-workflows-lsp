package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/cli"
)

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated stdout write error")
}

func TestCLISmokeAndOutputDelivery(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", map[string]any{"expected": "tests/e2e/wf1.expected.json"})

	var expected struct {
		Product                string `json:"product"`
		AdapterContractVersion int    `json:"adapterContractVersion"`
		AnalysisReady          bool   `json:"analysisReady"`
		ReportSchemaVersion    int    `json:"reportSchemaVersion"`
		ValidationScope        string `json:"validationScope"`
	}
	readExpectedJSON(t, "tests/e2e/wf1.expected.json", &expected)

	smokeDir := realTempDir(t)
	writeFile(t, smokeDir, "case.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: smoke}\nspec: {entrypoint: main, templates: [{name: main, container: {image: alpine}}]}\n")

	t.Run("version-json", func(t *testing.T) {
		ec, stdout, stderr := runCLISubprocess(t, "", nil, "version", "--json")
		if ec != 0 || len(stderr) != 0 {
			t.Fatalf("version exit=%d stderr=%s", ec, string(stderr))
		}
		var v map[string]any
		if err := json.Unmarshal(stdout, &v); err != nil {
			t.Fatal(err)
		}
		if v["product"] != expected.Product || intFromAny(v["adapterContractVersion"]) != expected.AdapterContractVersion || v["analysisReady"] != expected.AnalysisReady {
			t.Fatalf("identity mismatch: %v", v)
		}
		for _, k := range []string{"serverVersion", "configSchemaVersions", "reportSchemaVersions", "toolkitVersion", "catalogHash", "sourceCommit", "dirty", "buildMode"} {
			if _, ok := v[k]; !ok {
				t.Fatalf("missing version field %q", k)
			}
		}
	})

	t.Run("help-and-check", func(t *testing.T) {
		ec, stdout, _ := runCLISubprocess(t, "", nil, "help")
		if ec != 0 || !strings.Contains(string(stdout), "argo-workflows-ls commands:") {
			t.Fatalf("help failed: exit=%d stdout=%s", ec, string(stdout))
		}
		ec, stdout, _ = runCLISubprocess(t, "", nil, "check", "--root", smokeDir, "--format", "json")
		if ec != 0 {
			t.Fatalf("smoke check exit=%d stdout=%s", ec, string(stdout))
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout, &rep); err != nil {
			t.Fatal(err)
		}
		if rep["analysisComplete"] != true || len(rep["notEvaluated"].([]any)) != 0 || len(rep["diagnostics"].([]any)) != 0 ||
			rep["product"] != expected.Product || intFromAny(rep["reportSchemaVersion"]) != expected.ReportSchemaVersion || rep["validationScope"] != expected.ValidationScope {
			t.Fatalf("unexpected smoke check report: %v", rep)
		}
	})

	t.Run("invalid-cli-args", func(t *testing.T) {
		for _, args := range [][]string{{"bogus"}, {"version", "--json", "bogus"}, {"serve"}, {"check", "--format", "xml"}} {
			ec, _, stderr := runCLISubprocess(t, "", nil, args...)
			if ec != 2 || len(stderr) == 0 {
				t.Fatalf("args %v expected exit 2 + stderr, got exit=%d stderr=%q", args, ec, string(stderr))
			}
		}
	})

	t.Run("stdout-write-failure-exit-2", func(t *testing.T) {
		var errBuf bytes.Buffer
		ec := cli.Run([]string{"version", "--json"}, errWriter{}, &errBuf)
		if ec != 2 || !strings.Contains(errBuf.String(), "simulated stdout write error") {
			t.Fatalf("inproc stdout write failure expected exit 2, got exit=%d stderr=%s", ec, errBuf.String())
		}
		if runtime.GOOS == "linux" {
			devFull, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
			if err != nil {
				t.Fatalf("open /dev/full: %v", err)
			}
			defer devFull.Close()
			cmd := exec.Command(e2eBinary, "version", "--json")
			cmd.Stdout = devFull
			var se bytes.Buffer
			cmd.Stderr = &se
			err = cmd.Run()
			ee, ok := err.(*exec.ExitError)
			if !ok || ee.ExitCode() != 2 || !strings.Contains(strings.ToLower(se.String()), "no space left on device") {
				t.Fatalf("/dev/full expected exit 2, got err=%v stderr=%s", err, se.String())
			}
		}
	})

	t.Run("cancelled-context-exit-3", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ec, stdout, _ := runCLIInProcContext(ctx, "check", "--root", smokeDir, "--format", "json")
		if ec != 3 {
			t.Fatalf("cancelled check expected exit 3, got %d stdout=%s", ec, string(stdout))
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout, &rep); err != nil {
			t.Fatal(err)
		}
		if rep["analysisComplete"] != false {
			t.Fatalf("cancelled check must be incomplete: %v", rep)
		}
	})
}

func TestWorkspaceConfigAndYAMLProjection(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"fixtures": []string{"wf3-schema", "wf3-workspace", "wf3-yaml"}})

	// 1. wf3-schema: tests/fixtures/schema/{mixed,valid,duplicate}.yaml
	t.Run("wf3-schema", func(t *testing.T) {
		var exp struct {
			Mixed struct {
				ResourcesAnalyzed int `json:"resourcesAnalyzed"`
				TypeErrorLine     int `json:"typeErrorLine"`
				TypeErrorColumn   int `json:"typeErrorColumn"`
			} `json:"mixed"`
			TargetVersion string `json:"targetVersion"`
			ExitCode      int    `json:"exitCode"`
		}
		readExpectedJSON(t, "tests/e2e/wf3-schema.expected.json", &exp)
		schemaDir := filepath.Join(repoRoot, "tests", "fixtures", "schema")
		for _, name := range []string{"mixed", "valid", "duplicate"} {
			ec, stdout, _ := runCLIInProc("check", "--root", schemaDir, "--file", filepath.Join(schemaDir, name+".yaml"), "--target-version", exp.TargetVersion, "--format", "json")
			if ec != exp.ExitCode {
				t.Fatalf("wf3-schema/%s exit=%d want=%d stdout=%s", name, ec, exp.ExitCode, string(stdout))
			}
			var rep map[string]any
			if err := json.Unmarshal(stdout, &rep); err != nil {
				t.Fatal(err)
			}
			if rep["analysisComplete"] != false {
				t.Fatalf("wf3-schema/%s expected partial analysisComplete=false", name)
			}
			diags := mapSlice(rep["diagnostics"])
			typeErrs := []map[string]any{}
			for _, d := range diags {
				if d["code"] == "SCHEMA_TYPE" {
					typeErrs = append(typeErrs, d)
				}
			}
			if name == "mixed" {
				if len(typeErrs) != 1 {
					t.Fatalf("mixed expected 1 SCHEMA_TYPE, got %v", typeErrs)
				}
				st := typeErrs[0]["range"].(map[string]any)["start"].(map[string]any)
				if intFromAny(st["line"]) != exp.Mixed.TypeErrorLine || intFromAny(st["character"]) != exp.Mixed.TypeErrorColumn {
					t.Fatalf("mixed position=%v want line=%d col=%d", st, exp.Mixed.TypeErrorLine, exp.Mixed.TypeErrorColumn)
				}
			} else if len(typeErrs) != 0 {
				t.Fatalf("%s unexpected SCHEMA_TYPE: %v", name, typeErrs)
			}
			if name == "duplicate" {
				foundDup := false
				for _, item := range rep["notEvaluated"].([]any) {
					if strings.Contains(strings.ToLower(item.(string)), "duplicate") {
						foundDup = true
					}
				}
				if !foundDup {
					t.Fatalf("duplicate expected duplicate reason in notEvaluated: %v", rep["notEvaluated"])
				}
			}
		}
	})

	// 2. wf3-workspace: multi-scope config, override, --file filter, and invalid configs.
	t.Run("wf3-workspace", func(t *testing.T) {
		var exp struct {
			ScopeVersions       map[string]string `json:"scopeVersions"`
			OverrideVersion     string            `json:"overrideVersion"`
			SelectedScopeFiles  int               `json:"selectedScopeFiles"`
			SelectedDiagnostics int               `json:"selectedDiagnostics"`
			ExitCode            int               `json:"exitCode"`
		}
		readExpectedJSON(t, "tests/e2e/wf3-workspace.expected.json", &exp)
		ws := realTempDir(t)
		mixedBytes, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "schema", "mixed.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"dev/a.yaml", "dev/b.yaml", "prod/c.yaml"} {
			writeFile(t, ws, rel, string(mixedBytes))
		}
		cfg := "schemaVersion: 1\ntargetVersion: \"3.6.0\"\nscopes:\n  - name: dev\n    include: [\"dev/**/*.yaml\"]\n    targetVersion: \"3.6.0\"\n  - name: prod\n    include: [\"prod/**/*.yaml\"]\n    targetVersion: \"3.5.0\"\n"
		cfgPath := writeFile(t, ws, ".argo-workflows-ls.yaml", cfg)

		// explain-config
		ec, stdout, _ := runCLIInProc("explain-config", "--root", ws)
		if ec != 0 {
			t.Fatalf("explain-config exit=%d", ec)
		}
		var ex map[string]any
		if err := json.Unmarshal(stdout, &ex); err != nil {
			t.Fatal(err)
		}
		gotScopeVers := map[string]string{}
		for _, tg := range mapSlice(ex["targets"]) {
			gotScopeVers[tg["scope"].(string)] = tg["version"].(string)
		}
		if !reflect.DeepEqual(gotScopeVers, exp.ScopeVersions) || ex["analysisReady"] != true {
			t.Fatalf("explain-config targets=%v want=%v", gotScopeVers, exp.ScopeVersions)
		}

		// scopes check
		ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json")
		if ec != 1 {
			t.Fatalf("scopes check exit=%d want=1", ec)
		}
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		if rep["analysisComplete"] != true || len(rep["configurationErrors"].([]any)) != 0 {
			t.Fatalf("scopes check unexpected report: %v", rep)
		}

		// override
		ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json", "--target-version", exp.OverrideVersion)
		if ec != 1 {
			t.Fatalf("override check exit=%d", ec)
		}
		_ = json.Unmarshal(stdout, &rep)
		for _, tg := range mapSlice(rep["targets"]) {
			if tg["version"] != exp.OverrideVersion || tg["source"] != "cli" {
				t.Fatalf("override target mismatch: %v", tg)
			}
		}

		// --scope dev --file dev/a.yaml
		ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json", "--scope", "dev", "--file", filepath.Join(ws, "dev", "a.yaml"))
		if ec != 1 {
			t.Fatalf("file filter exit=%d", ec)
		}
		_ = json.Unmarshal(stdout, &rep)
		diags := mapSlice(rep["diagnostics"])
		if intFromAny(rep["filesAnalyzed"]) != exp.SelectedScopeFiles || len(diags) != exp.SelectedDiagnostics {
			t.Fatalf("file filter mismatch: files=%v diags=%v", rep["filesAnalyzed"], diags)
		}

		// Invalid configs
		invalids := []struct {
			name string
			cfg  string
			args []string
		}{
			{"unknownField", cfg + "typo: true\n", nil},
			{"overlap", strings.Replace(cfg, "prod/**/*.yaml", "dev/**/*.yaml", 1), nil},
			{"unknownVersion", strings.Replace(cfg, "3.5.0", "99.0.0", 1), nil},
			{"duplicateScope", strings.Replace(cfg, "name: prod", "name: dev", 1), nil},
			{"missingScope", cfg, []string{"--scope", "missing"}},
			{"outsideFile", cfg, []string{"--scope", "dev", "--file", filepath.Join(ws, "prod", "c.yaml")}},
		}
		for _, inv := range invalids {
			if err := os.WriteFile(cfgPath, []byte(inv.cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"check", "--root", ws, "--format", "json"}, inv.args...)
			ec, stdout, _ = runCLIInProc(args...)
			if ec != exp.ExitCode {
				t.Fatalf("invalid/%s exit=%d want=%d", inv.name, ec, exp.ExitCode)
			}
			var r map[string]any
			_ = json.Unmarshal(stdout, &r)
			if r["analysisComplete"] != false || len(r["configurationErrors"].([]any)) == 0 {
				t.Fatalf("invalid/%s must report configurationErrors: %v", inv.name, r)
			}
		}
	})

	// 3. wf3-yaml: strict YAML projection, derived positions, custom tags, cycles, and input budgets.
	t.Run("wf3-yaml-and-budgets", func(t *testing.T) {
		var exp struct {
			OldVersion  string         `json:"oldVersion"`
			NewVersion  string         `json:"newVersion"`
			UnknownCode string         `json:"unknownCode"`
			AliasLine   int            `json:"aliasLine"`
			AliasColumn int            `json:"aliasColumn"`
			ExitCodes   map[string]int `json:"exitCodes"`
		}
		readExpectedJSON(t, "tests/e2e/wf3-yaml.expected.json", &exp)

		cron := "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: demo}\nspec:\n  schedules: [\"* * * * *\"]\n  workflowSpec:\n    entrypoint: main\n    templates: [{name: main, container: {image: alpine}}]\n"
		alias := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\n  annotations:\n    value: &limit wrong\nspec:\n  parallelism: *limit\n"
		base := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: demo}\n"
		scalarBig, _ := json.Marshal(strings.Repeat("x", 1048577))

		cases := []struct {
			name, text, ver string
		}{
			{"old", cron, exp.OldVersion},
			{"new", cron, exp.NewVersion},
			{"alias", alias, exp.NewVersion},
			{"tag", base + "spec: !custom {entrypoint: 123}\n", exp.NewVersion},
			{"merge", base + "spec: {<<: {entrypoint: 123}}\n", exp.NewVersion},
			{"cycle", base + "spec: &loop {arguments: *loop}\n", exp.NewVersion},
			{"scalarBudget", base + "spec: {entrypoint: " + string(scalarBig) + "}\n", exp.NewVersion},
		}
		for _, tc := range cases {
			ws := realTempDir(t)
			writeFile(t, ws, "case.yaml", tc.text)
			ec, stdout, _ := runCLIInProc("check", "--root", ws, "--target-version", tc.ver, "--format", "json")
			wantExit := exp.ExitCodes[tc.name]
			if ec != wantExit {
				t.Fatalf("wf3-yaml/%s exit=%d want=%d stdout=%s", tc.name, ec, wantExit, string(stdout))
			}
			var rep map[string]any
			if err := json.Unmarshal(stdout, &rep); err != nil {
				t.Fatal(err)
			}
			if rep["analysisComplete"] != (wantExit != 2) {
				t.Fatalf("wf3-yaml/%s complete=%v want=%v", tc.name, rep["analysisComplete"], wantExit != 2)
			}
			ds := mapSlice(rep["diagnostics"])
			switch tc.name {
			case "old":
				if !hasDiagCode(ds, exp.UnknownCode) {
					t.Fatalf("old expected %s, got %v", exp.UnknownCode, ds)
				}
			case "new":
				if hasDiagCode(ds, exp.UnknownCode) {
					t.Fatalf("new unexpected %s: %v", exp.UnknownCode, ds)
				}
			case "alias":
				if len(ds) != 1 || ds[0]["code"] != "SCHEMA_TYPE" || ds[0]["positionKind"] != "derived" {
					t.Fatalf("alias unexpected diags: %v", ds)
				}
				st := ds[0]["range"].(map[string]any)["start"].(map[string]any)
				if intFromAny(st["line"]) != exp.AliasLine || intFromAny(st["character"]) != exp.AliasColumn {
					t.Fatalf("alias position=%v want %d:%d", st, exp.AliasLine, exp.AliasColumn)
				}
			case "merge":
				if len(ds) != 1 || ds[0]["positionKind"] != "derived" {
					t.Fatalf("merge unexpected diags: %v", ds)
				}
			}
		}

		// Oversized >5 MiB file budget refusal on CLI + LSP recovery on full replacement.
		const fileLimit = 5 * 1024 * 1024
		good := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: ok}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		oversized := good + "#" + strings.Repeat("x", fileLimit-len(good)+64) + "\n"

		cliWS := realTempDir(t)
		writeFile(t, cliWS, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		writeFile(t, cliWS, "big.yaml", oversized)
		ec, stdout, _ := runCLIInProc("check", "--root", cliWS, "--format", "json")
		if ec != 2 {
			t.Fatalf("oversized CLI expected exit 2, got %d stdout=%s", ec, string(stdout))
		}
		var bigRep map[string]any
		_ = json.Unmarshal(stdout, &bigRep)
		if bigRep["analysisComplete"] != false {
			t.Fatalf("oversized CLI must be incomplete: %v", bigRep)
		}

		lspWS := realTempDir(t)
		writeFile(t, lspWS, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		appPath := writeFile(t, lspWS, "app.yaml", good)
		client := newInProcLSP(t, []string{lspWS}, lspClientOpts{})
		client.Open(appPath, good, 1)
		if ds := client.WaitDiagnostics(appPath, 1); len(ds) != 0 {
			t.Fatalf("initial good workflow expected 0 diags, got %v", ds)
		}
		client.Change(appPath, oversized, 2)
		if ds := client.WaitDiagnostics(appPath, 2); !hasDiagCode(ds, "WF_ANALYSIS_UNAVAILABLE") {
			t.Fatalf("oversized buffer expected WF_ANALYSIS_UNAVAILABLE, got %v", ds)
		}
		client.Change(appPath, good, 3)
		if ds := client.WaitDiagnostics(appPath, 3); len(ds) != 0 {
			t.Fatalf("full replacement did not recover: %v", ds)
		}
	})
}
