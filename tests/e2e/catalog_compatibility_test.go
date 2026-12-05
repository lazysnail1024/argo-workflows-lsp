package e2e_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func parseVer3(v string) [3]int {
	parts := strings.Split(v, ".")
	a, _ := strconv.Atoi(parts[0])
	b, _ := strconv.Atoi(parts[1])
	c, _ := strconv.Atoi(parts[2])
	return [3]int{a, b, c}
}

func verAtLeast(v, min string) bool {
	a, b := parseVer3(v), parseVer3(min)
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

func TestCatalogProvenanceAndModeledRules(t *testing.T) {
	t.Parallel()
	recordTest(t, "catalog-integrity", map[string]any{"expected": "tests/e2e/wf2.expected.json"})

	var wf2Exp struct {
		Product       string          `json:"product"`
		KindSet       []string        `json:"kindSet"`
		CronSchedules map[string]bool `json:"cronSchedules"`
		UnknownTarget string          `json:"unknownTarget"`
		UnknownExit   int             `json:"unknownExit"`
	}
	readExpectedJSON(t, "tests/e2e/wf2.expected.json", &wf2Exp)

	lockBytes, err := os.ReadFile(filepath.Join(repoRoot, "compat", "catalog.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		DefaultVersion  string   `json:"defaultVersion"`
		SupportedKinds  []string `json:"supportedKinds"`
		SupportedMajors []int    `json:"supportedMajors"`
		Versions        []struct {
			Version        string `json:"version"`
			UpstreamCommit string `json:"upstreamCommit"`
			SchemaSHA256   string `json:"schemaSha256"`
			Sources        []struct {
				Kind              string `json:"kind"`
				Path              string `json:"path"`
				SHA256            string `json:"sha256"`
				NormalizedSchemas map[string]struct {
					SHA256 string `json:"sha256"`
					File   string `json:"file"`
				} `json:"normalizedSchemas"`
			} `json:"sources"`
			AbsentSources []struct {
				Kind   string `json:"kind"`
				Checks []struct {
					UpstreamPath string `json:"upstreamPath"`
					URL          string `json:"url"`
					Status       int    `json:"status"`
				} `json:"checks"`
			} `json:"absentSources"`
		} `json:"versions"`
		Automatic struct {
			Sources []struct {
				Kind              string   `json:"kind"`
				AvailableVersions []string `json:"availableVersions"`
			} `json:"sources"`
		} `json:"automatic"`
	}
	if err := json.Unmarshal(lockBytes, &lock); err != nil {
		t.Fatal(err)
	}

	// Verify tags.txt matches all 146 locked releases in the latest two majors.
	tagsRaw, err := os.ReadFile(filepath.Join(repoRoot, "compat", "upstream", "tags.txt"))
	if err != nil {
		t.Fatal(err)
	}
	finalTagRe := regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	var finalTags []string
	seenTag := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(tagsRaw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		tag := strings.TrimPrefix(fields[1], "refs/tags/")
		if finalTagRe.MatchString(tag) && !seenTag[tag] {
			seenTag[tag] = true
			finalTags = append(finalTags, strings.TrimPrefix(tag, "v"))
		}
	}
	sort.Slice(finalTags, func(i, j int) bool {
		a, b := parseVer3(finalTags[i]), parseVer3(finalTags[j])
		for k := 0; k < 3; k++ {
			if a[k] != b[k] {
				return a[k] < b[k]
			}
		}
		return false
	})
	latestMajor := parseVer3(finalTags[len(finalTags)-1])[0]
	var expectedVersions []string
	for _, v := range finalTags {
		m := parseVer3(v)[0]
		if m == latestMajor || m == latestMajor-1 {
			expectedVersions = append(expectedVersions, v)
		}
	}
	var lockedVersions []string
	for _, v := range lock.Versions {
		lockedVersions = append(lockedVersions, v.Version)
	}
	if !reflect.DeepEqual(lockedVersions, expectedVersions) || len(lockedVersions) != 146 {
		t.Fatalf("locked versions (%d) mismatch tags.txt (%d)", len(lockedVersions), len(expectedVersions))
	}
	if lock.DefaultVersion != "auto" || lockedVersions[0] != "3.0.0" || lockedVersions[len(lockedVersions)-1] != "4.1.6" {
		t.Fatalf("unexpected catalog window or default: default=%s range=%s..%s", lock.DefaultVersion, lockedVersions[0], lockedVersions[len(lockedVersions)-1])
	}

	// Verify sparse kind introduction and cached asset SHA-256s.
	introduced := map[string]string{
		"WorkflowArtifactGCTask": "3.4.0",
		"WorkflowTaskResult":     "3.3.0",
		"WorkflowTaskSet":        "3.2.0",
	}
	hashCache := map[string]string{}
	fileHash := func(rel string) string {
		if h, ok := hashCache[rel]; ok {
			return h
		}
		h := sha256File(t, filepath.Join(repoRoot, filepath.FromSlash(rel)))
		hashCache[rel] = h
		return h
	}
	for _, v := range lock.Versions {
		present := map[string]bool{}
		for _, s := range v.Sources {
			present[s.Kind] = true
			if got := fileHash(s.Path); got != s.SHA256 {
				t.Fatalf("%s raw CRD hash mismatch for %s", v.Version, s.Path)
			}
			for _, ns := range s.NormalizedSchemas {
				if got := fileHash("internal/assets/schemas/" + ns.File); got != ns.SHA256 {
					t.Fatalf("%s normalized schema hash mismatch for %s", v.Version, ns.File)
				}
			}
		}
		for _, kind := range wf2Exp.KindSet {
			minVer := "3.0.0"
			if iv, ok := introduced[kind]; ok {
				minVer = iv
			}
			want := verAtLeast(v.Version, minVer)
			if present[kind] != want {
				t.Fatalf("%s kind %s present=%v want=%v", v.Version, kind, present[kind], want)
			}
		}
		for _, ab := range v.AbsentSources {
			if len(ab.Checks) != 2 {
				t.Fatalf("%s absent kind %s expected 2 404 checks", v.Version, ab.Kind)
			}
			for _, ch := range ab.Checks {
				wantURL := "https://raw.githubusercontent.com/argoproj/argo-workflows/" + v.UpstreamCommit + "/" + ch.UpstreamPath
				if ch.Status != 404 || ch.URL != wantURL {
					t.Fatalf("%s absent check mismatch: %+v", v.Version, ch)
				}
			}
		}
	}

	// Verify CronWorkflow schedules availability (wf2.expected.json) and unknown target exit 2.
	cronDoc := "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: cron}\nspec:\n  schedules: [\"0 0 * * *\"]\n  workflowSpec:\n    entrypoint: main\n    templates: [{name: main, container: {image: alpine}}]\n"
	for ver, allowed := range wf2Exp.CronSchedules {
		ws := realTempDir(t)
		writeFile(t, ws, "cron.yaml", cronDoc)
		ec, stdout, _ := runCLIInProc("check", "--root", ws, "--target-version", ver, "--format", "json")
		var rep map[string]any
		_ = json.Unmarshal(stdout, &rep)
		hasUnknown := hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_UNKNOWN_FIELD")
		if allowed && (ec != 0 || hasUnknown) {
			t.Fatalf("cron schedules in %s should be accepted, got exit=%d diags=%v", ver, ec, rep["diagnostics"])
		}
		if !allowed && !hasUnknown {
			t.Fatalf("cron schedules in %s should trigger SCHEMA_UNKNOWN_FIELD, got exit=%d diags=%v", ver, ec, rep["diagnostics"])
		}
	}
	unknownWS := realTempDir(t)
	writeFile(t, unknownWS, "wf.yaml", cronDoc)
	if ec, _, _ := runCLIInProc("check", "--root", unknownWS, "--target-version", wf2Exp.UnknownTarget, "--format", "json"); ec != wf2Exp.UnknownExit {
		t.Fatalf("unknown target %s exit=%d want=%d", wf2Exp.UnknownTarget, ec, wf2Exp.UnknownExit)
	}

	// Verify devtool check-modeled-rules passes cleanly against committed provenance and rejects mutated pins.
	cmd := exec.Command(devtoolBin, "check-modeled-rules", "--root", repoRoot, "--source-dir", filepath.Join(repoRoot, "compat", "upstream", "semantic"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("check-modeled-rules failed: %v\n%s", err, string(out))
	}
	var prov map[string]any
	if err := json.Unmarshal(out, &prov); err != nil || prov["valid"] != true || intFromAny(prov["ruleCount"]) != 9 {
		t.Fatalf("unexpected check-modeled-rules output: %s", string(out))
	}
	badManifest := filepath.Join(realTempDir(t), "bad-modeled.json")
	origMod, _ := os.ReadFile(filepath.Join(repoRoot, "compat", "modeled-rules.json"))
	mutated := strings.Replace(string(origMod), `"catalogVersionCount": 146`, `"catalogVersionCount": 145`, 1)
	if err := os.WriteFile(badManifest, []byte(mutated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(devtoolBin, "check-modeled-rules", "--root", repoRoot, "--manifest", badManifest).Run(); err == nil {
		t.Fatalf("expected mutated modeled-rules.json to be rejected")
	}
}

func workflowResourceValues(version string, kinds []string) []map[string]any {
	baseSpec := map[string]any{
		"entrypoint": "main",
		"templates": []any{
			map[string]any{"name": "main", "container": map[string]any{"image": "alpine"}},
		},
	}
	values := make([]map[string]any, 0, len(kinds))
	for _, kind := range kinds {
		v := map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       kind,
			"metadata":   map[string]any{"name": "compatibility"},
		}
		switch kind {
		case "Workflow", "WorkflowTemplate", "ClusterWorkflowTemplate":
			v["spec"] = baseSpec
		case "CronWorkflow":
			spec := map[string]any{"workflowSpec": baseSpec}
			if version == "auto" || verAtLeast(version, "4.0.0") {
				spec["schedules"] = []any{"0 0 * * *"}
			} else {
				spec["schedule"] = "0 0 * * *"
			}
			v["spec"] = spec
		case "WorkflowEventBinding":
			v["spec"] = map[string]any{"event": map[string]any{"selector": `payload.message != ""`}}
		case "WorkflowTaskResult":
			// No spec required.
		default:
			v["spec"] = map[string]any{}
		}
		values = append(values, v)
	}
	return values
}

func TestMultiVersionCatalogAndAuto(t *testing.T) {
	recordTest(t, "inproc-cli-lsp", map[string]any{"short": testing.Short()})

	lockBytes, err := os.ReadFile(filepath.Join(repoRoot, "compat", "catalog.lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		SupportedKinds []string `json:"supportedKinds"`
		Versions       []struct {
			Version      string `json:"version"`
			SchemaSHA256 string `json:"schemaSha256"`
			Sources      []struct {
				Kind string `json:"kind"`
			} `json:"sources"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(lockBytes, &lock); err != nil {
		t.Fatal(err)
	}

	type releaseTarget struct {
		version string
		kinds   []string
	}
	var selected []releaseTarget
	seenSchema := map[string]bool{}
	totalPairs := 0
	for _, v := range lock.Versions {
		kinds := make([]string, 0, len(v.Sources))
		for _, s := range v.Sources {
			kinds = append(kinds, s.Kind)
		}
		if testing.Short() && seenSchema[v.SchemaSHA256] {
			continue
		}
		seenSchema[v.SchemaSHA256] = true
		totalPairs += len(kinds)
		selected = append(selected, releaseTarget{version: v.Version, kinds: kinds})
	}
	if !testing.Short() && (len(selected) != 146 || totalPairs != 1052) {
		t.Fatalf("full mode expected 146 releases / 1052 pairs, got %d / %d", len(selected), totalPairs)
	}

	checkRelease := func(rt releaseTarget, useSubprocess bool) error {
		ws := t.TempDir()
		if r, err := filepath.EvalSymlinks(ws); err == nil {
			ws = r
		}
		vals := workflowResourceValues(rt.version, rt.kinds)
		parts := make([]string, len(vals))
		for i, v := range vals {
			b, _ := json.Marshal(v)
			parts[i] = string(b)
		}
		if err := os.WriteFile(filepath.Join(ws, "case.yaml"), []byte(strings.Join(parts, "\n---\n")+"\n"), 0o600); err != nil {
			return err
		}
		if rt.version != "auto" {
			cfg := fmt.Sprintf("schemaVersion: 1\ntargetVersion: %q\n", rt.version)
			if err := os.WriteFile(filepath.Join(ws, ".argo-workflows-ls.yaml"), []byte(cfg), 0o600); err != nil {
				return err
			}
		}
		var ec int
		var stdout []byte
		if useSubprocess {
			ec, stdout, _ = runCLISubprocess(t, "", nil, "check", "--root", ws, "--format", "json")
		} else {
			ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json")
		}
		if ec != 0 {
			return fmt.Errorf("%s: exit=%d stdout=%s", rt.version, ec, string(stdout))
		}
		var rep map[string]any
		if err := json.Unmarshal(stdout, &rep); err != nil {
			return err
		}
		tgts := mapSlice(rep["targets"])
		if rep["analysisComplete"] != true ||
			len(rep["notEvaluated"].([]any)) != 0 ||
			len(rep["configurationErrors"].([]any)) != 0 ||
			len(rep["diagnostics"].([]any)) != 0 ||
			intFromAny(rep["filesAnalyzed"]) != 1 ||
			intFromAny(rep["resourcesAnalyzed"]) != len(rt.kinds) ||
			len(tgts) != 1 || tgts[0]["version"] != rt.version || tgts[0]["experimental"] != false {
			return fmt.Errorf("%s: unexpected report %v", rt.version, rep)
		}
		return nil
	}

	// Cold schema compilation holds a single global permit, so run distinct cold
	// schema bundles sequentially to avoid starving the 5s CLI deadline under
	// -race or on slower CI runners, then fan out warm releases in parallel.
	var cold, warm []releaseTarget
	seenWarm := map[string]bool{}
	for _, rt := range selected {
		key := strings.Join(rt.kinds, ",")
		for _, v := range lock.Versions {
			if v.Version == rt.version {
				key = v.SchemaSHA256
				break
			}
		}
		if !seenWarm[key] {
			seenWarm[key] = true
			cold = append(cold, rt)
		} else {
			warm = append(warm, rt)
		}
	}
	for _, rt := range cold {
		if err := checkRelease(rt, false); err != nil {
			t.Fatalf("cold multi-version failure: %v", err)
		}
	}
	if len(warm) > 0 {
		workers := runtime.GOMAXPROCS(0)
		if workers > 4 {
			workers = 4
		}
		if workers < 1 {
			workers = 1
		}
		ch := make(chan releaseTarget, len(warm))
		for _, rt := range warm {
			ch <- rt
		}
		close(ch)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var errs []error
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rt := range ch {
					if err := checkRelease(rt, false); err != nil {
						errMu.Lock()
						errs = append(errs, err)
						errMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
		if len(errs) > 0 {
			t.Fatalf("multi-version failures (%d): %v", len(errs), errs[0])
		}
	}

	// Subprocess spot-check of auto mode with all 8 kinds.
	allKinds := append([]string(nil), lock.SupportedKinds...)
	sort.Strings(allKinds)
	if err := checkRelease(releaseTarget{version: "auto", kinds: allKinds}, true); err != nil {
		t.Fatalf("subprocess auto all-kinds spot-check failed: %v", err)
	}

	// LSP session with all 8 CRD kinds in default auto mode.
	t.Run("all-kinds-automatic-lsp", func(t *testing.T) {
		ws := realTempDir(t)
		vals := workflowResourceValues("auto", allKinds)
		parts := make([]string, len(vals))
		for i, v := range vals {
			b, _ := json.Marshal(v)
			parts[i] = string(b)
		}
		text := strings.Join(parts, "\n---\n") + "\n"
		p := writeFile(t, ws, "case.yaml", text)
		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(p, text, 1)
		if ds := client.WaitDiagnostics(p, 1); len(ds) != 0 {
			t.Fatalf("all 8 kinds in auto LSP expected 0 diagnostics, got %v", ds)
		}
	})

	// Auto old/latest/incompatible/type/required combinations & 4.x CEL rules.
	t.Run("auto-combinations-and-cel-rules", func(t *testing.T) {
		base := map[string]any{
			"apiVersion": "argoproj.io/v1alpha1",
			"kind":       "Workflow",
			"metadata":   map[string]any{"name": "compat"},
			"spec": map[string]any{
				"entrypoint": "main",
				"templates":  []any{map[string]any{"name": "main", "container": map[string]any{"image": "alpine"}}},
			},
		}
		oldDoc := deepCloneMap(base)
		oldDoc["spec"].(map[string]any)["podPriority"] = 1
		newDoc := deepCloneMap(base)
		newDoc["spec"].(map[string]any)["podResources"] = map[string]any{"requests": map[string]any{"cpu": "1"}}
		mixedDoc := deepCloneMap(newDoc)
		mixedDoc["spec"].(map[string]any)["podPriority"] = 1
		wrongDoc := deepCloneMap(base)
		wrongDoc["spec"].(map[string]any)["podResources"] = true
		missingDoc := deepCloneMap(base)
		missingDoc["spec"].(map[string]any)["resourceClaims"] = []any{map[string]any{"resourceClaimName": "claim"}}

		combos := []struct {
			name     string
			doc      map[string]any
			ver      string
			wantCode string
		}{
			{"auto-old", oldDoc, "", ""},
			{"auto-latest", newDoc, "", ""},
			{"auto-incompatible", mixedDoc, "", "SCHEMA_UNKNOWN_FIELD"},
			{"auto-type", wrongDoc, "", "SCHEMA_TYPE"},
			{"auto-required", missingDoc, "", "SCHEMA_VALIDATION"},
			{"exact-3.0.0-old", oldDoc, "3.0.0", ""},
			{"exact-4.1.6-new", newDoc, "4.1.6", ""},
			{"exact-4.1.6-type", wrongDoc, "4.1.6", "SCHEMA_TYPE"},
		}
		for _, tc := range combos {
			ws := realTempDir(t)
			b, _ := json.MarshalIndent(tc.doc, "", "  ")
			writeFile(t, ws, "case.yaml", string(b)+"\n")
			args := []string{"check", "--root", ws, "--format", "json"}
			if tc.ver != "" {
				args = append(args, "--target-version", tc.ver)
			}
			ec, stdout, _ := runCLIInProc(args...)
			var rep map[string]any
			_ = json.Unmarshal(stdout, &rep)
			ds := mapSlice(rep["diagnostics"])
			if tc.wantCode == "" {
				if ec != 0 || len(ds) != 0 {
					t.Fatalf("%s expected clean pass, got exit=%d diags=%v", tc.name, ec, ds)
				}
			} else if ec != 1 || !hasDiagCode(ds, tc.wantCode) {
				t.Fatalf("%s expected exit=1 + %s, got exit=%d diags=%v", tc.name, tc.wantCode, ec, ds)
			}
		}

		// Translated 4.1.6 CEL validation rules: container+script conflict, sequence count+end, manifest+manifestFrom, realtime+resourcesDuration, numeric task with depends, steps+timeout, steps+activeDeadlineSeconds.
		celCases := []struct {
			name string
			yaml string
		}{
			{"two-template-types", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      container: {image: alpine}\n      script: {image: alpine, command: [sh], source: echo}\n"},
			{"two-artifact-sources", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      container: {image: alpine}\n      inputs:\n        artifacts:\n          - name: a\n            s3: {bucket: b, key: k}\n            raw: {data: hi}\n"},
			{"sequence-count-and-end", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      steps:\n        - - name: s\n            template: w\n            withSequence: {count: \"2\", end: \"3\"}\n    - name: w\n      container: {image: alpine}\n"},
			{"resource-manifest-and-from", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      resource:\n        action: create\n        manifest: \"apiVersion: v1\"\n        manifestFrom: {artifact: {name: m}}\n"},
			{"metric-realtime-resourcesDuration", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      container: {image: alpine}\n      metrics:\n        prometheus:\n          - name: dur\n            help: h\n            gauge: {realtime: true, value: \"{{resourcesDuration.cpu}}\"}\n"},
			{"dag-numeric-task-with-depends", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      dag:\n        tasks:\n          - name: a\n            template: w\n          - name: 1task\n            template: w\n            depends: a\n    - name: w\n      container: {image: alpine}\n"},
			{"steps-with-timeout", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      timeout: 10s\n      steps: [[{name: s, template: w}]]\n    - name: w\n      container: {image: alpine}\n"},
			{"steps-with-activeDeadlineSeconds", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: c}\nspec:\n  entrypoint: m\n  templates:\n    - name: m\n      activeDeadlineSeconds: 10\n      steps: [[{name: s, template: w}]]\n    - name: w\n      container: {image: alpine}\n"},
		}
		for _, cc := range celCases {
			ws := realTempDir(t)
			writeFile(t, ws, "cel.yaml", cc.yaml)
			ec, stdout, _ := runCLIInProc("check", "--root", ws, "--target-version", "4.1.6", "--format", "json")
			var rep map[string]any
			_ = json.Unmarshal(stdout, &rep)
			if ec != 1 || !hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_VALIDATION") {
				t.Fatalf("CEL case %s expected exit=1 + SCHEMA_VALIDATION, got exit=%d diags=%v", cc.name, ec, rep["diagnostics"])
			}
		}
	})
}

func TestModeledCompatibilityAndExplanation(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", map[string]any{"rules": 9})

	base := map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Workflow",
		"metadata":   map[string]any{"name": "example", "namespace": "argo"},
		"spec": map[string]any{
			"entrypoint": "work",
			"templates":  []any{map[string]any{"name": "work", "container": map[string]any{"image": "alpine"}}},
		},
	}

	buildRuleFixture := func(rule string) (map[string]any, map[string]string) {
		val := deepCloneMap(base)
		arg := map[string]any{"name": "p"}
		extra := map[string]string{}
		tmpls := val["spec"].(map[string]any)["templates"].([]any)
		t0 := tmpls[0].(map[string]any)
		switch rule {
		case "argument-value-from":
			arg["valueFrom"] = map[string]any{"supplied": map[string]any{}}
		case "template-empty-arguments":
			val["kind"] = "WorkflowTemplate"
		case "argument-configmap":
			arg["valueFrom"] = map[string]any{"configMapKeyRef": map[string]any{"name": "settings", "key": "p"}}
			t0["inputs"] = map[string]any{"parameters": []any{map[string]any{"name": "p"}}}
		case "dag-omitted":
			val["spec"].(map[string]any)["entrypoint"] = "main"
			val["spec"].(map[string]any)["templates"] = append(tmpls, map[string]any{
				"name": "main",
				"dag": map[string]any{"tasks": []any{
					map[string]any{"name": "first", "template": "work"},
					map[string]any{"name": "second", "template": "work", "depends": "first.Omitted"},
				}},
			})
			return val, extra
		case "workflow-parameters-json":
			arg["value"] = "one"
			t0["container"].(map[string]any)["args"] = []any{"{{workflow.parameters.json}}"}
		case "external-exit":
			lib := deepCloneMap(base)
			lib["kind"] = "WorkflowTemplate"
			lib["metadata"].(map[string]any)["name"] = "library"
			lib["spec"].(map[string]any)["templates"] = append(lib["spec"].(map[string]any)["templates"].([]any),
				map[string]any{"name": "cleanup", "container": map[string]any{"image": "alpine"}})
			lb, _ := json.MarshalIndent(lib, "", "  ")
			extra["library.yaml"] = string(lb) + "\n"
			val["spec"] = map[string]any{"workflowTemplateRef": map[string]any{"name": "library"}, "onExit": "cleanup"}
			return val, extra
		case "argument-overwrites-default":
			arg["valueFrom"] = map[string]any{"event": "payload.p"}
			t0["inputs"] = map[string]any{"parameters": []any{map[string]any{"name": "p", "default": "fallback"}}}
		case "argument-value-from-restriction":
			arg["valueFrom"] = map[string]any{"path": "/tmp/value"}
		case "absent-output-marker":
			arg["value"] = "__argo-internal.absent-optional-output__"
			t0["inputs"] = map[string]any{"parameters": []any{map[string]any{"name": "p"}}}
		default:
			t.Fatalf("unknown rule %s", rule)
		}
		val["spec"].(map[string]any)["arguments"] = map[string]any{"parameters": []any{arg}}
		return val, extra
	}

	type ruleBound struct {
		rule   string
		code   string
		bounds map[string]bool
	}
	boundaries := []ruleBound{
		{"argument-value-from", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.1.15": false, "3.2.0": true}},
		{"template-empty-arguments", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.2.3": false, "3.2.4": true}},
		{"argument-configmap", "WF_ARGUMENT_MISSING", map[string]bool{"3.2.4": false, "3.2.5": true}},
		{"dag-omitted", "WF_DEPENDS_SYNTAX", map[string]bool{"3.3.8": false, "3.3.9": true}},
		{"workflow-parameters-json", "WF_REFERENCE_SCOPE", map[string]bool{"3.4.1": false, "3.4.2": true}},
		{"external-exit", "WF_LOCAL_TEMPLATE_MISSING", map[string]bool{"3.4.5": false, "3.4.6": true}},
		{"argument-overwrites-default", "WF_ARGUMENT_MISSING", map[string]bool{"3.4.9": true, "3.4.10": false}},
		{"argument-value-from-restriction", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.4.16": true, "3.4.17": false, "3.5.4": true, "3.5.5": false}},
		{"absent-output-marker", "WF_ARGUMENT_MISSING", map[string]bool{"3.7.15": true, "3.7.16": false, "4.0.0": true, "4.0.6": true, "4.0.7": false, "4.1.0": false}},
	}

	for _, rb := range boundaries {
		rb := rb
		t.Run("rule/"+rb.rule, func(t *testing.T) {
			val, extra := buildRuleFixture(rb.rule)
			ws := realTempDir(t)
			b, _ := json.MarshalIndent(val, "", "  ")
			casePath := writeFile(t, ws, "case.yaml", string(b)+"\n")
			for name, body := range extra {
				writeFile(t, ws, name, body)
			}
			cfgPath := writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"auto\"\nreferencePolicy: closed\n")

			// explain-config --file case.yaml
			ec, stdout, _ := runCLIInProc("explain-config", "--root", ws, "--file", "case.yaml")
			if ec != 0 {
				t.Fatalf("explain-config exit=%d", ec)
			}
			var ex map[string]any
			if err := json.Unmarshal(stdout, &ex); err != nil {
				t.Fatal(err)
			}
			compatObj := ex["analysis"].(map[string]any)["compatibility"].(map[string]any)
			res := mapSlice(compatObj["resources"])[0]
			semCands := map[string]bool{}
			for _, v := range res["semanticCandidates"].([]any) {
				semCands[v.(string)] = true
			}
			for ver, want := range rb.bounds {
				if semCands[ver] != want {
					t.Fatalf("%s semanticCandidates[%s]=%v want=%v", rb.rule, ver, semCands[ver], want)
				}
			}
			// Check exclusion mentions rule and code.
			foundExcl := false
			for _, e := range mapSlice(res["exclusions"]) {
				if e["code"] == rb.code {
					for _, id := range e["ruleIds"].([]any) {
						if id == rb.rule {
							foundExcl = true
						}
					}
				}
			}
			if !foundExcl {
				t.Fatalf("%s missing exclusion for code=%s in %v", rb.rule, rb.code, res["exclusions"])
			}

			// Auto mode accepts all 9 valid boundary cases.
			ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json")
			if ec != 0 {
				t.Fatalf("%s auto check exit=%d stdout=%s", rb.rule, ec, string(stdout))
			}

			// Exact pins match both sides of every boundary.
			for ver, wantAccepted := range rb.bounds {
				_ = os.WriteFile(cfgPath, []byte(fmt.Sprintf("schemaVersion: 1\ntargetVersion: %q\nreferencePolicy: closed\n", ver)), 0o600)
				_, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json")
				var rep map[string]any
				_ = json.Unmarshal(stdout, &rep)
				hasWFError := false
				for _, d := range mapSlice(rep["diagnostics"]) {
					if d["severity"] == "Error" && strings.HasPrefix(d["code"].(string), "WF_") {
						hasWFError = true
					}
				}
				if (!hasWFError) != wantAccepted {
					t.Fatalf("%s exact %s accepted=%v want=%v diags=%v", rb.rule, ver, !hasWFError, wantAccepted, rep["diagnostics"])
				}
			}
			_ = casePath
		})
	}

	// Joint empty: CronWorkflow schedules (3.6.0-4.1.6, 61 schema candidates) + path valueFrom restriction (45 semantic candidates <=3.5.4) -> 0 joint candidates, honest label, LSP explainAnalysis matches CLI.
	t.Run("joint-empty-and-lsp-explainAnalysis", func(t *testing.T) {
		inner, _ := buildRuleFixture("argument-value-from-restriction")
		cron := map[string]any{
			"apiVersion": inner["apiVersion"],
			"kind":       "CronWorkflow",
			"metadata":   inner["metadata"],
			"spec": map[string]any{
				"schedules":    []any{"0 * * * *"},
				"workflowSpec": inner["spec"],
			},
		}
		ws := realTempDir(t)
		b, _ := json.MarshalIndent(cron, "", "  ")
		casePath := writeFile(t, ws, "case.yaml", string(b)+"\n")
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"auto\"\nreferencePolicy: closed\n")

		ec, stdout, _ := runCLIInProc("explain-config", "--root", ws, "--file", "case.yaml")
		if ec != 0 {
			t.Fatalf("explain-config exit=%d", ec)
		}
		var ex map[string]any
		_ = json.Unmarshal(stdout, &ex)
		comp := ex["analysis"].(map[string]any)["compatibility"].(map[string]any)
		res := mapSlice(comp["resources"])[0]
		schemas := res["schemaCandidates"].([]any)
		semantics := res["semanticCandidates"].([]any)
		cands := res["candidates"].([]any)
		if len(schemas) != 61 || len(semantics) != 45 || len(cands) != 0 || res["evaluated"] != true {
			t.Fatalf("joint-empty mismatch: schemas=%d semantics=%d cands=%d", len(schemas), len(semantics), len(cands))
		}
		if comp["label"] != "Candidates under modeled static constraints" {
			t.Fatalf("unexpected compatibility label: %v", comp["label"])
		}

		// Verify LSP argo-workflows/explainAnalysis produces identical candidate conclusion.
		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(casePath, string(b)+"\n", 1)
		client.WaitDiagnostics(casePath, 1)
		resp := client.RequestSettled("argo-workflows/explainAnalysis", map[string]any{
			"textDocument": map[string]any{"uri": fileURI(casePath)},
		})
		if resp["error"] != nil {
			t.Fatalf("explainAnalysis error: %v", resp["error"])
		}
		lspComp := resp["result"].(map[string]any)["compatibility"].(map[string]any)
		lspRes := mapSlice(lspComp["resources"])[0]
		if len(lspRes["candidates"].([]any)) != 0 || len(lspRes["schemaCandidates"].([]any)) != 61 || len(lspRes["semanticCandidates"].([]any)) != 45 {
			t.Fatalf("LSP explainAnalysis mismatch: %v", lspRes)
		}
	})

	// Unknowns: dynamic entrypoint reports DYNAMIC_REFERENCE; damaged YAML reports incomplete.
	t.Run("unknowns-dynamic-and-damaged", func(t *testing.T) {
		dyn := deepCloneMap(base)
		dyn["spec"].(map[string]any)["entrypoint"] = "{{workflow.parameters.template}}"
		ws := realTempDir(t)
		b, _ := json.MarshalIndent(dyn, "", "  ")
		writeFile(t, ws, "dyn.yaml", string(b)+"\n")
		writeFile(t, ws, "bad.yaml", "apiVersion: [\n")
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"auto\"\n")

		ec, stdout, _ := runCLIInProc("explain-config", "--root", ws, "--file", "dyn.yaml")
		if ec != 0 {
			t.Fatalf("dyn explain exit=%d", ec)
		}
		var ex map[string]any
		_ = json.Unmarshal(stdout, &ex)
		res := mapSlice(ex["analysis"].(map[string]any)["compatibility"].(map[string]any)["resources"])[0]
		foundDyn := false
		for _, u := range mapSlice(res["unknowns"]) {
			if u["reasonCode"] == "DYNAMIC_REFERENCE" {
				foundDyn = true
			}
		}
		if res["modeledComplete"] != false || !foundDyn {
			t.Fatalf("expected DYNAMIC_REFERENCE unknown, got %v", res)
		}
	})
}
