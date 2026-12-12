package analysis

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func TestPropertyVersionRuleBoundariesAndAutoUnionSound(t *testing.T) {
	boundaryChecks := []struct {
		ver  string
		feat semanticFeature
		want bool
	}{
		{"3.1.15", argumentValueFrom, false},
		{"3.2.0", argumentValueFrom, true},
		{"3.2.3", templateEmptyArguments, false},
		{"3.2.4", templateEmptyArguments, true},
		{"3.2.4", argumentConfigMap, false},
		{"3.2.5", argumentConfigMap, true},
		{"3.3.8", dagOmitted, false},
		{"3.3.9", dagOmitted, true},
		{"3.4.1", workflowParametersJSON, false},
		{"3.4.2", workflowParametersJSON, true},
		{"3.4.5", externalExit, false},
		{"3.4.6", externalExit, true},
		{"3.4.9", argumentOverwritesDefault, false},
		{"3.4.10", argumentOverwritesDefault, true},
		{"3.4.16", argumentValueFromRestriction, false},
		{"3.4.17", argumentValueFromRestriction, true},
		{"3.5.4", argumentValueFromRestriction, false},
		{"3.5.5", argumentValueFromRestriction, true},
		{"3.7.15", absentOutputMarker, false},
		{"3.7.16", absentOutputMarker, true},
		{"4.0.0", absentOutputMarker, false},
		{"4.0.6", absentOutputMarker, false},
		{"4.0.7", absentOutputMarker, true},
	}
	for _, tc := range boundaryChecks {
		got := wfFeat(tc.ver, tc.feat)
		if got != tc.want {
			t.Fatalf("wfFeat(%q, %d) = %v, want %v", tc.ver, tc.feat, got, tc.want)
		}
	}

	concreteVersions := []string{
		"3.1.15", "3.2.0", "3.2.3", "3.2.4", "3.2.5",
		"3.3.8", "3.3.9", "3.4.1", "3.4.2", "3.4.5",
		"3.4.6", "3.4.9", "3.4.10", "3.4.16", "3.4.17",
		"3.5.4", "3.5.5", "3.6.0", "3.7.15", "3.7.16",
		"4.0.0", "4.0.6", "4.0.7", "4.1.0",
	}

	// Exhaustively check argumentValueDecision auto-union soundness across all argument shapes.
	argShapes := []M{
		{"name": "p"},
		{"name": "p", "value": "v"},
		{"name": "p", "valueFrom": M{"configMapKeyRef": M{"name": "cm", "key": "k"}}},
		{"name": "p", "valueFrom": M{"supplied": M{}}},
		{"name": "p", "valueFrom": M{"event": "true"}},
		{"name": "p", "valueFrom": M{"path": "/tmp/x"}},
		{"name": "p", "valueFrom": M{"jsonPath": "$.x"}},
		{"name": "p", "valueFrom": M{"parameter": "x"}},
		{"name": "p", "valueFrom": M{"expression": "1+1"}},
		{"name": "p", "value": "v", "valueFrom": M{"path": "/tmp/x"}},
	}
	for _, ver := range concreteVersions {
		for _, tmplKind := range []bool{false, true} {
			for _, arg := range argShapes {
				msgV, _, _ := argumentValueDecision(arg, ver, tmplKind)
				msgAuto, _, _ := argumentValueDecision(arg, compat.DefaultVersion, tmplKind)
				if msgV == "" && msgAuto != "" {
					t.Fatalf("auto soundness violated for argumentValueDecision: ver=%s tmpl=%v arg=%v accepted, auto rejected (%s)", ver, tmplKind, arg, msgAuto)
				}
			}
		}
	}

	// Exhaustively check missingArguments auto-union soundness across parameter shapes.
	callees := []M{
		{"inputs": M{"parameters": []any{M{"name": "p"}}}},
		{"inputs": M{"parameters": []any{M{"name": "p", "default": "d"}}}},
		{"inputs": M{"parameters": []any{M{"name": "p", "value": "v"}}}},
	}
	suppliedArgs := []M{
		{},
		{"parameters": []any{M{"name": "p"}}},
		{"parameters": []any{M{"name": "p", "value": "x"}}},
		{"parameters": []any{M{"name": "p", "value": "__argo-internal.absent-optional-output__"}}},
		{"parameters": []any{M{"name": "p", "valueFrom": M{"configMapKeyRef": M{"name": "cm", "key": "k"}}}}},
	}
	for _, ver := range concreteVersions {
		for _, callee := range callees {
			for _, sup := range suppliedArgs {
				missV := missingArguments(ver, callee, sup)
				missAuto := missingArguments(compat.DefaultVersion, callee, sup)
				if len(missV) == 0 && len(missAuto) != 0 {
					t.Fatalf("auto soundness violated for missingArguments: ver=%s callee=%v sup=%v accepted, auto rejected (%+v)", ver, callee, sup, missAuto)
				}
			}
		}
	}
}

func TestDifferentialSemanticsVsRenameDAGVisibility(t *testing.T) {
	// Differential property test comparing real semantics.go (AnalyzeSchema)
	// against real rename.go (collectLocalBindings readOnly=true) across random
	// acyclic, cyclic, and duplicate-task DAGs in body, hooks (tagged & bare expression),
	// and template outputs contexts.
	rng := rand.New(rand.NewSource(20261212))
	ctx := context.Background()

	for trial := range 60 {
		nTasks := 2 + rng.Intn(4) // 2..5 task entries
		names := make([]string, nTasks)
		namePool := []string{"t0", "t1", "t2", "t3"}
		for i := range nTasks {
			if trial%3 == 0 && i == nTasks-1 {
				// Deliberately create duplicate task name on 1/3 of trials.
				names[i] = names[0]
			} else {
				names[i] = namePool[i%len(namePool)]
			}
		}

		// Build random dependency edges (sometimes acyclic, sometimes cyclic).
		deps := make([][]string, nTasks)
		for i := range nTasks {
			for j := range nTasks {
				if trial%2 == 0 && j >= i {
					continue // acyclic on even trials
				}
				if rng.Intn(3) == 0 {
					deps[i] = append(deps[i], names[j])
				}
			}
		}

		// Pick a probe target task name to reference from every task body, hook, and outputs.
		probe := names[rng.Intn(nTasks)]

		var sb strings.Builder
		sb.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: diff-dag\nspec:\n  entrypoint: main\n  templates:\n")
		sb.WriteString("    - name: worker\n      outputs:\n        parameters:\n          - name: out\n            valueFrom:\n              path: /tmp/out\n      container:\n        image: alpine\n")
		sb.WriteString("    - name: consumer\n      inputs:\n        parameters:\n          - name: val\n      container:\n        image: alpine\n")
		sb.WriteString("    - name: main\n      outputs:\n        parameters:\n          - name: final\n            valueFrom:\n              parameter: \"{{tasks." + probe + ".outputs.parameters.out}}\"\n")
		sb.WriteString("      dag:\n        tasks:\n")

		type probeSite struct {
			label string
			line  uint32
			off   int
		}
		var sites []probeSite
		currentLine := func() uint32 {
			return uint32(strings.Count(sb.String(), "\n"))
		}

		for i := range nTasks {
			fmt.Fprintf(&sb, "          - name: %s\n", names[i])
			if len(deps[i]) > 0 {
				fmt.Fprintf(&sb, "            dependencies: [%s]\n", strings.Join(deps[i], ", "))
			}
			sb.WriteString("            template: consumer\n")
			sb.WriteString("            arguments:\n              parameters:\n                - name: val\n")
			bodyLine := currentLine()
			bodyPrefix := "                  value: \"{{tasks."
			sb.WriteString(bodyPrefix)
			bodyOff := sb.Len()
			fmt.Fprintf(&sb, "%s.outputs.parameters.out}}\"\n", probe)
			sites = append(sites, probeSite{fmt.Sprintf("trial=%d task[%d]=%s body", trial, i, names[i]), bodyLine, bodyOff})

			sb.WriteString("            hooks:\n              done:\n")
			hookExprLine := currentLine()
			hookExprPrefix := "                expression: tasks."
			sb.WriteString(hookExprPrefix)
			hookExprOff := sb.Len()
			fmt.Fprintf(&sb, "%s.status == \"Succeeded\"\n", probe)
			sites = append(sites, probeSite{fmt.Sprintf("trial=%d task[%d]=%s hook-expr", trial, i, names[i]), hookExprLine, hookExprOff})

			sb.WriteString("                template: consumer\n")
			sb.WriteString("                arguments:\n                  parameters:\n                    - name: val\n")
			hookArgLine := currentLine()
			hookArgPrefix := "                      value: \"{{tasks."
			sb.WriteString(hookArgPrefix)
			hookArgOff := sb.Len()
			fmt.Fprintf(&sb, "%s.outputs.parameters.out}}\"\n", probe)
			sites = append(sites, probeSite{fmt.Sprintf("trial=%d task[%d]=%s hook-arg", trial, i, names[i]), hookArgLine, hookArgOff})
		}

		yamlText := sb.String()
		snap, err := source.New("file:///diff/wf.yaml", 1, yamlText)
		if err != nil {
			t.Fatalf("trial %d source.New: %v", trial, err)
		}
		res := AnalyzeSchema(ctx, snap, "3.6.0")
		if !res.Completed {
			t.Fatalf("trial %d AnalyzeSchema incomplete: %+v", trial, res)
		}
		scopeErrLines := map[uint32]bool{}
		for _, d := range res.Diagnostics {
			if d.Code == "WF_REFERENCE_SCOPE" {
				scopeErrLines[d.Range.Start.Line] = true
			}
		}

		b, err := collectLocalBindings(ctx, snap, "3.6.0", 0, true)
		if err != nil {
			t.Fatalf("trial %d collectLocalBindings: %v", trial, err)
		}
		for _, site := range sites {
			span := source.Span{Start: site.off, End: site.off + len(probe)}
			vis, hasVis := b.visibility[span]
			if !hasVis {
				t.Fatalf("%s: rename.go missing visibility entry for span %+v", site.label, span)
			}
			// Find the template index of "main" (index 2).
			renameVisible := vis.has(renameKey{2, "task", probe})
			semVisible := !scopeErrLines[site.line]
			if renameVisible != semVisible {
				t.Fatalf("%s: visibility mismatch: semantics=%v rename=%v\nYAML:\n%s", site.label, semVisible, renameVisible, yamlText)
			}
		}
	}
}

func TestDifferentialSemanticsVsRenameSpecLevelExpressions(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		yaml string
	}{
		{
			name: "Workflow spec-level hooks, labelsFrom, and retryStrategy expressions",
			yaml: strings.Join([]string{
				"apiVersion: argoproj.io/v1alpha1",
				"kind: Workflow",
				"metadata:",
				"  name: spec-expr-diff",
				"spec:",
				"  entrypoint: main",
				"  arguments:",
				"    parameters:",
				"      - name: env",
				"        value: prod",
				"  workflowMetadata:",
				"    labelsFrom:",
				"      validLabel:",
				`        expression: workflow.parameters.env`,
				"      missingLabel:",
				`        expression: workflow.parameters.missing_label`,
				"      dynLabel:",
				`        expression: workflow.parameters[k]`,
				"  retryStrategy:",
				`    expression: workflow.parameters.env == "prod" && workflow.parameters.missing_retry == "yes"`,
				"  hooks:",
				"    exit:",
				`      expression: workflow.parameters.missing_hook == "true"`,
				"      template: main",
				"    dynHook:",
				`      expression: workflow.parameters[k] == "true"`,
				"      template: main",
				"  templates:",
				"    - name: main",
				"      container:",
				"        image: alpine",
				"",
			}, "\n"),
		},
		{
			name: "CronWorkflow workflowSpec-level hooks, labelsFrom, and retryStrategy expressions",
			yaml: strings.Join([]string{
				"apiVersion: argoproj.io/v1alpha1",
				"kind: CronWorkflow",
				"metadata:",
				"  name: cron-spec-expr-diff",
				"spec:",
				`  schedule: "0 * * * *"`,
				"  workflowSpec:",
				"    entrypoint: main",
				"    arguments:",
				"      parameters:",
				"        - name: env",
				"          value: prod",
				"    workflowMetadata:",
				"      labelsFrom:",
				"        validLabel:",
				`          expression: workflow.parameters.env`,
				"        missingLabel:",
				`          expression: workflow.parameters.missing_label`,
				"    retryStrategy:",
				`      expression: workflow.parameters.missing_retry == "yes"`,
				"    hooks:",
				"      exit:",
				`        expression: workflow.parameters.missing_hook == "true"`,
				"        template: main",
				"      dynHook:",
				`        expression: workflow.parameters[k] == "true"`,
				"        template: main",
				"    templates:",
				"      - name: main",
				"        container:",
				"          image: alpine",
				"",
			}, "\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := source.New("file:///diff/spec-expr.yaml", 1, tc.yaml)
			if err != nil {
				t.Fatalf("source.New: %v", err)
			}
			res := AnalyzeSchema(ctx, snap, "3.6.0")
			if !res.Completed {
				t.Fatalf("AnalyzeSchema incomplete: %+v", res)
			}
			b, err := collectLocalBindings(ctx, snap, "3.6.0", 0, true)
			if err != nil {
				t.Fatalf("collectLocalBindings: %v", err)
			}

			// Verify rename.go collected the valid workflow.parameters.env occurrences and blocked on dynamic access.
			envKey := renameKey{-1, "workflow.parameters", "env"}
			if len(b.symbols[envKey]) < 2 {
				t.Fatalf("rename.go expected >=2 occurrences for workflow.parameters.env (decl + spec expr), got %d", len(b.symbols[envKey]))
			}
			if !b.blocked[envKey] {
				t.Fatalf("rename.go expected workflow.parameters.env blocked by dynamic spec-level expression")
			}

			// Verify semantics.go reported every undeclared spec-level workflow parameter and dynamic access.
			var scopeMsgs []string
			dynCount := 0
			for _, d := range res.Diagnostics {
				switch d.Code {
				case "WF_REFERENCE_SCOPE":
					scopeMsgs = append(scopeMsgs, d.Message)
				case "WF_DYNAMIC_REFERENCE":
					dynCount++
				}
			}
			for _, want := range []string{"missing_label", "missing_retry", "missing_hook"} {
				found := false
				for _, m := range scopeMsgs {
					if strings.Contains(m, want) {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("semantics.go missed spec-level WF_REFERENCE_SCOPE for %q; got scope=%v dyn=%d", want, scopeMsgs, dynCount)
				}
			}
			for _, m := range scopeMsgs {
				if strings.Contains(m, ": env") {
					t.Fatalf("semantics.go false positive WF_REFERENCE_SCOPE for declared workflow.parameters.env: %s", m)
				}
			}
			if dynCount == 0 {
				t.Fatalf("semantics.go missed spec-level WF_DYNAMIC_REFERENCE (rename.go blocked=%v)", b.blocked[envKey])
			}
		})
	}
}
