package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

func TestRealCRDSchemaQueries(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp-cli", map[string]any{"target": "3.6.0"})

	const (
		mark = "<CURSOR>"
		head = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: query}\n"
		base = head + "spec:\n"
	)
	enumLabels := []string{`""`, `"Never"`, `"OnWorkflowCompletion"`, `"OnWorkflowDeletion"`}

	type compCase struct {
		name     string
		marked   string
		label    string
		oldText  string
		newText  string
		errors   []string
		excluded []string
		enumSet  []string
	}
	cases := []compCase{
		{"partial-key-existing-value", base + "  par" + mark + ": 2 # keep\n", "parallelism", "par:", "parallelism:", nil, nil, nil},
		{"quoted-key", base + "  'par" + mark + "': 2 # keep\n", "parallelism", "'par':", "'parallelism':", nil, nil, nil},
		{"blank-key", base + "  " + mark + "\n", "parallelism", "  \n", "  parallelism: \n", []string{"SCHEMA_TYPE"}, nil, nil},
		{"first-sequence-partial", base + "  templates:\n    - na" + mark + "\n", "name", "na\n", "name: \n", []string{"SCHEMA_TYPE"}, nil, nil},
		{"first-sequence-blank", base + "  templates:\n    - " + mark + "\n", "name", "- \n", "- name: \n", []string{"SCHEMA_TYPE"}, nil, nil},
		{"existing-key-excluded", base + "  parallelism: 2\n  " + mark + "\n", "entrypoint", "  \n", "  entrypoint: \n", []string{"SCHEMA_TYPE"}, []string{"parallelism"}, nil},
		{"typed-hook-map", base + "  hooks:\n    exit:\n      tem" + mark + ": main\n  templates:\n    - name: main\n      container: {image: alpine}\n", "template", "tem:", "template:", nil, nil, nil},
		{"utf16-flow-key", "{apiVersion: argoproj.io/v1alpha1, kind: Workflow, metadata: {name: \"\U0001f600\"}, spec: {par" + mark + ": 2}}\n", "parallelism", "par:", "parallelism:", nil, nil, nil},
		{"enum-empty", base + "  artifactGC:\n    strategy: " + mark + "\n", `"Never"`, "strategy: ", `strategy: "Never"`, nil, nil, enumLabels},
		{"enum-empty-colon", base + "  artifactGC:\n    strategy:" + mark + "\n", `"Never"`, "strategy:", `strategy: "Never"`, nil, nil, enumLabels},
		{"enum-partial", base + "  artifactGC:\n    strategy: Ne" + mark + "\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, nil, nil, enumLabels},
		{"enum-quoted", base + "  artifactGC:\n    strategy: \"Ne" + mark + "\"\n", `"Never"`, `strategy: "Ne"`, `strategy: "Never"`, nil, nil, enumLabels},
		{"enum-comment", base + "  artifactGC:\n    strategy: " + mark + "# keep\n", `"Never"`, "strategy: # keep", `strategy: "Never" # keep`, nil, nil, enumLabels},
		{"enum-colon-comment", base + "  artifactGC:\n    strategy:" + mark + "# keep\n", `"Never"`, "strategy:# keep", `strategy: "Never" # keep`, nil, nil, enumLabels},
		{"enum-flow", head + "spec: {artifactGC: {strategy: Ne" + mark + "}, parallelism: 2}\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, nil, nil, enumLabels},
		{"enum-empty-string", base + "  artifactGC:\n    strategy: " + mark + "\n", `""`, "strategy: ", `strategy: ""`, nil, nil, enumLabels},
		{"crlf-comment", strings.ReplaceAll(base+"  artifactGC:\n    strategy: Ne"+mark+" # keep\n", "\n", "\r\n"), `"Never"`, "strategy: Ne", `strategy: "Never"`, nil, nil, enumLabels},
		{"existing-annotation-key", strings.Replace(head, "metadata: {name: query}", "metadata: {name: query, annotations: {__argo_query_key__: kept}}", 1) + "spec:\n  par" + mark + ": 2\n", "parallelism", "par:", "parallelism:", nil, nil, nil},
		{"existing-annotation-value", strings.Replace(head, "metadata: {name: query}", "metadata: {name: query, annotations: {note: __argo_query_value__}}", 1) + "spec:\n  artifactGC:\n    strategy: Ne" + mark + "\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, nil, nil, enumLabels},
	}

	for _, snippets := range []bool{false, true} {
		snippets := snippets
		modeName := "plain"
		if snippets {
			modeName = "snippets"
		}
		t.Run("completions-"+modeName, func(t *testing.T) {
			t.Parallel()
			ws := realTempDir(t)
			writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
			p := writeFile(t, ws, "case.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: init}\nspec: {}\n")
			client := newInProcLSP(t, []string{ws}, lspClientOpts{Snippets: boolPtr(snippets)})
			client.Open(p, "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: init}\nspec: {}\n", 1)
			client.WaitDiagnostics(p, 1)

			ver := 1
			for _, tc := range cases {
				ver++
				text := strings.Replace(tc.marked, mark, "", 1)
				client.Change(p, text, ver)
				pos := posOf(t, tc.marked, mark, 0)
				resp := client.RequestSettled("textDocument/completion", map[string]any{
					"textDocument": map[string]any{"uri": fileURI(p)},
					"position":     pos,
				})
				items := mapSlice(resp["result"])
				labels := []string{}
				var matched []map[string]any
				for _, it := range items {
					lbl := it["label"].(string)
					labels = append(labels, lbl)
					if lbl == tc.label {
						matched = append(matched, it)
					}
				}
				if len(matched) != 1 {
					t.Fatalf("%s (%s): expected 1 candidate %q, got labels=%v", tc.name, modeName, tc.label, labels)
				}
				for _, ex := range tc.excluded {
					for _, lbl := range labels {
						if lbl == ex {
							t.Fatalf("%s (%s): excluded label %q appeared", tc.name, modeName, ex)
						}
					}
				}
				if len(tc.enumSet) > 0 {
					gotSort := append([]string{}, labels...)
					wantSort := append([]string{}, tc.enumSet...)
					sort.Strings(gotSort)
					sort.Strings(wantSort)
					if !reflect.DeepEqual(gotSort, wantSort) {
						t.Fatalf("%s (%s): enum labels=%v want=%v", tc.name, modeName, gotSort, wantSort)
					}
				}
				edit, ok := matched[0]["textEdit"].(map[string]any)
				if !ok {
					t.Fatalf("%s (%s): missing textEdit on %v", tc.name, modeName, matched[0])
				}
				actual := applyTextEdits(t, text, []map[string]any{edit})
				expected := strings.Replace(text, tc.oldText, tc.newText, 1)
				if actual != expected {
					t.Fatalf("%s (%s): applied bytes mismatch:\ngot:\n%q\nwant:\n%q", tc.name, modeName, actual, expected)
				}
				checkWS := realTempDir(t)
				writeFile(t, checkWS, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
				writeFile(t, checkWS, "case.yaml", actual)
				ec, stdout, _ := runCLIInProc("check", "--root", checkWS, "--format", "json")
				wantExit := 0
				if len(tc.errors) > 0 {
					wantExit = 1
				}
				if ec != wantExit {
					t.Fatalf("%s (%s): post-edit CLI exit=%d want=%d stdout=%s", tc.name, modeName, ec, wantExit, string(stdout))
				}
				var rep map[string]any
				_ = json.Unmarshal(stdout, &rep)
				if rep["analysisComplete"] != true || intFromAny(rep["resourcesAnalyzed"]) != 1 {
					t.Fatalf("%s (%s): post-edit report incomplete: %v", tc.name, modeName, rep)
				}
			}
		})
	}

	// Hover provenance & filtered comments/foreign/unknown GVK.
	t.Run("hovers-and-filtering", func(t *testing.T) {
		ws := realTempDir(t)
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		p := writeFile(t, ws, "hover.yaml", head+"spec: {}\n")
		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(p, head+"spec: {}\n", 1)
		client.WaitDiagnostics(p, 1)

		hovers := []struct {
			name    string
			marked  string
			needles []string
		}{
			{"integer", base + "  parallel" + mark + "ism: 2\n", []string{"integer"}},
			{"quantity-union", base + "  templates:\n    - name: main\n      container:\n        image: alpine\n        resources:\n          limits:\n            cp" + mark + "u: \"1\"\n", []string{"integer", "string"}},
			{"protocol-default", base + "  templates:\n    - name: main\n      container:\n        image: alpine\n        ports:\n          - containerPort: 80\n            proto" + mark + "col: TCP\n", []string{"string", "Default", "TCP"}},
			{"typed-hook", base + "  hooks:\n    exit:\n      tem" + mark + "plate: main\n", []string{"string"}},
			{"plain-colon-block", base + "  templates:\n    - name: main\n      container:\n        image: alpine:3" + mark + "\n", []string{"Type: `string`"}},
			{"plain-colon-value", base + "  templates:\n    - name: main\n      container: {image: alpine:3" + mark + "}\n", []string{"Type: `string`"}},
			{"api-version-key", strings.Replace(head, "apiVersion", "apiVer"+mark+"sion", 1) + "spec: {}\n", []string{"string"}},
			{"kind-value", strings.Replace(head, "kind: Workflow", "kind: Work"+mark+"flow", 1) + "spec: {}\n", []string{"string"}},
		}
		ver := 1
		for _, hc := range hovers {
			ver++
			text := strings.Replace(hc.marked, mark, "", 1)
			client.Change(p, text, ver)
			resp := client.RequestSettled("textDocument/hover", map[string]any{
				"textDocument": map[string]any{"uri": fileURI(p)},
				"position":     posOf(t, hc.marked, mark, 0),
			})
			resObj, _ := resp["result"].(map[string]any)
			if resObj == nil || resObj["range"] == nil {
				t.Fatalf("hover/%s expected hover with range, got %v", hc.name, resp)
			}
			val := resObj["contents"].(map[string]any)["value"].(string)
			if strings.Contains(val, "<nil>") || !strings.Contains(val, "3.6.0") || !strings.Contains(val, "b26ed4aa4dee395844531efa4a76a022183bec22") {
				t.Fatalf("hover/%s missing provenance or has <nil>: %s", hc.name, val)
			}
			for _, n := range hc.needles {
				if !strings.Contains(val, n) {
					t.Fatalf("hover/%s missing %q in %s", hc.name, n, val)
				}
			}
		}

		filtered := []struct {
			name   string
			marked string
		}{
			{"comment", base + "  # par" + mark + " comment\n"},
			{"foreign", head + "spec: {}\n---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nspec:\n  par" + mark + "\n"},
			{"unknown-gvk", "apiVersion: argoproj.io/v1alpha1\nkind: Unknown\nspec:\n  par" + mark + "\n"},
		}
		for _, fc := range filtered {
			ver++
			text := strings.Replace(fc.marked, mark, "", 1)
			client.Change(p, text, ver)
			params := map[string]any{
				"textDocument": map[string]any{"uri": fileURI(p)},
				"position":     posOf(t, fc.marked, mark, 0),
			}
			cResp := client.RequestSettled("textDocument/completion", params)
			hResp := client.RequestSettled("textDocument/hover", params)
			if len(mapSlice(cResp["result"])) != 0 || hResp["result"] != nil {
				t.Fatalf("filtered/%s expected empty completion and nil hover, got comp=%v hover=%v", fc.name, cResp, hResp)
			}
		}
	})
}

func TestSyntheticSchemaQueryContract(t *testing.T) {
	t.Parallel()
	recordTest(t, "schemaquery-contract", map[string]any{"fixture": "tests/fixtures/schema-query/contract.json"})

	raw, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "schema-query", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	const schemaURL = "https://local.invalid/contract.json"
	if err := compiler.AddResource(schemaURL, doc); err != nil {
		t.Fatal(err)
	}
	rootSchema, err := compiler.Compile(schemaURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	limits := schemaquery.Limits{Work: 4096, Depth: 64}

	// 1. Finite value queries across $ref, allOf, anyOf, oneOf, duplicate oneOf/anyOf, ref siblings.
	valCases := []struct {
		name string
		path []string
		want []string
	}{
		{"via-ref", []string{"spec", "viaRef", "leaf"}, []string{"x", "y"}},
		{"conjunction", []string{"spec", "conjunction", "choice"}, []string{"b"}},
		{"alternative", []string{"spec", "alternative", "choice"}, []string{"b", "d"}},
		{"combined", []string{"spec", "combined", "choice"}, []string{"b", "c"}},
		{"inclusive", []string{"spec", "inclusiveChoice"}, []string{"a", "b", "c"}},
		{"exclusive", []string{"spec", "exclusiveChoice"}, []string{"a", "c"}},
		{"duplicate-exclusive", []string{"spec", "duplicateExclusive"}, []string{}},
		{"duplicate-inclusive", []string{"spec", "duplicateInclusive"}, []string{"a", "b"}},
		{"referenced-exclusive", []string{"spec", "referencedExclusive"}, []string{"a", "c"}},
		{"ref-sibling", []string{"spec", "refSibling"}, []string{"b"}},
		{"default-not-enum", []string{"spec", "defaultOnly"}, []string{}},
		{"object-exclusive", []string{"spec", "objectExclusive", "choice"}, []string{"a", "c"}},
		{"object-duplicate-exclusive", []string{"spec", "objectDuplicateExclusive", "choice"}, []string{}},
		{"object-duplicate-inclusive", []string{"spec", "objectDuplicateInclusive", "choice"}, []string{"a", "b"}},
	}
	for _, vc := range valCases {
		vals, err := schemaquery.Values(ctx, rootSchema, vc.path, nil, limits)
		if err != nil {
			t.Fatalf("%s Values error: %v", vc.name, err)
		}
		got := []string{}
		for _, v := range vals {
			got = append(got, v.(string))
		}
		sort.Strings(got)
		want := append([]string{}, vc.want...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s Values=%v want=%v", vc.name, got, want)
		}
	}

	// 2. Closed conjunctions, closed union, and branch selection with sibling discriminator.
	if ok, err := schemaquery.AllowsKey(ctx, rootSchema, []string{"spec", "closedConjunction", "shared"}, nil, limits); err != nil || !ok {
		t.Fatalf("closedConjunction.shared should be allowed: ok=%v err=%v", ok, err)
	}
	if ok, err := schemaquery.AllowsKey(ctx, rootSchema, []string{"spec", "closedConjunction", "blocked"}, nil, limits); err != nil || ok {
		t.Fatalf("closedConjunction.blocked must be disallowed: ok=%v err=%v", ok, err)
	}
	if ok, err := schemaquery.AllowsKey(ctx, rootSchema, []string{"spec", "closedRefConjunction", "blocked"}, nil, limits); err != nil || ok {
		t.Fatalf("closedRefConjunction.blocked must be disallowed: ok=%v err=%v", ok, err)
	}
	gitVal := map[string]any{"spec": map[string]any{
		"branch":         map[string]any{"mode": "git"},
		"closedBranches": map[string]any{"mode": "git"},
	}}
	if ok, err := schemaquery.AllowsKey(ctx, rootSchema, []string{"spec", "closedBranches", "repo"}, gitVal, limits); err != nil || !ok {
		t.Fatalf("closedBranches.repo with mode=git should be allowed: ok=%v err=%v", ok, err)
	}
	if ok, err := schemaquery.AllowsKey(ctx, rootSchema, []string{"spec", "closedBranches", "chart"}, gitVal, limits); err != nil || ok {
		t.Fatalf("closedBranches.chart with mode=git must be disallowed: ok=%v err=%v", ok, err)
	}
	branchRes, err := schemaquery.Lookup(ctx, rootSchema, []string{"spec", "branch"}, gitVal, limits)
	if err != nil {
		t.Fatalf("Lookup(spec.branch) error: %v", err)
	}
	hasRepo, hasChart := false, false
	for _, s := range branchRes.Nodes {
		if _, ok := s.Properties["repo"]; ok {
			hasRepo = true
		}
		if _, ok := s.Properties["chart"]; ok {
			hasChart = true
		}
	}
	if !hasRepo || hasChart {
		t.Fatalf("Lookup(spec.branch) with mode=git expected repo without chart: hasRepo=%v hasChart=%v", hasRepo, hasChart)
	}

	// 3. Type intersection, union, and contradiction.
	for _, tc := range []struct {
		path []string
		want string
	}{
		{[]string{"spec", "typeIntersection"}, "string"},
		{[]string{"spec", "typeUnion"}, "integer | string"},
		{[]string{"spec", "typeContradiction"}, "never"},
	} {
		got, err := schemaquery.Type(ctx, rootSchema, tc.path, nil, limits)
		if err != nil || got != tc.want {
			t.Fatalf("Type(%v)=%q (err=%v) want %q", tc.path, got, err, tc.want)
		}
	}
}
