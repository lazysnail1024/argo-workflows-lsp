package analysis

import (
	"context"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func safetyDoc(t *testing.T, y string) (workspace.Workspace, workspace.Document) {
	t.Helper()
	snap, err := source.New("file:///safety/wf.yaml", 1, y)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	target := workspace.Target{
		ID:               "root:default",
		Root:             "/safety",
		Scope:            "default",
		Version:          "3.6.0",
		AnalysisComplete: true,
	}
	doc := workspace.Document{Snapshot: snap, Target: target}
	ws := workspace.Workspace{
		Root:      "/safety",
		Config:    workspace.Config{SchemaVersion: 1, TargetVersion: "3.6.0", ReferencePolicy: "closed"},
		Documents: []workspace.Document{doc},
		Targets:   []workspace.Target{target},
	}
	return ws, doc
}

func TestAnalysisAPIsSafeWithPlainContext(t *testing.T) {
	y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: plain-ctx
spec:
  entrypoint: miss
  templates:
    - name: main
      container:
        image: alpine
        imagePullPolcy: Always
`
	ws, doc := safetyDoc(t, y)
	full := Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 20, Character: 0}}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"background", context.Background()},
		{"logical-without-invocation", WithLogicalResult(context.Background())},
		{"reset-invocation", resetInv(context.Background())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeSchema(tc.ctx, doc.Snapshot, "3.6.0")
			if !res.Completed {
				t.Fatalf("AnalyzeSchema incomplete: %+v", res)
			}
			hasMissing := false
			for _, d := range res.Diagnostics {
				if d.Code == "WF_LOCAL_TEMPLATE_MISSING" {
					hasMissing = true
				}
			}
			if !hasMissing {
				t.Fatalf("expected WF_LOCAL_TEMPLATE_MISSING in AnalyzeSchema diagnostics, got %+v", res.Diagnostics)
			}
			_, _ = ExternalDiagnostics(tc.ctx, ws)
			vfixes := ValueFixes(tc.ctx, ws, doc, full)
			if len(vfixes) == 0 {
				t.Fatal("expected ValueFixes candidate for missing local template")
			}
			for _, f := range vfixes {
				next, err := edit.Apply(doc.Snapshot, doc.Snapshot.Revision()+1, f.Plan)
				if err != nil {
					t.Fatalf("edit.Apply(%q): %v", f.Title, err)
				}
				after := AnalyzeSchema(tc.ctx, next, "3.6.0")
				for _, d := range after.Diagnostics {
					if d.Severity == "Error" {
						t.Fatalf("fix %q introduced Error %s: %s", f.Title, d.Code, d.Message)
					}
				}
			}
			if ffixes := FieldFixes(tc.ctx, doc.Snapshot, "3.6.0", full); len(ffixes) == 0 {
				t.Fatal("expected FieldFixes candidate for imagePullPolcy typo")
			}
		})
	}
}

func TestValueFixesRefusesSharedAliasOrigins(t *testing.T) {
	y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: shared-anchor
spec:
  entrypoint: &ep missing-tmpl
  onExit: *ep
  templates:
    - name: ok-tmpl
      container:
        image: alpine
`
	ws, doc := safetyDoc(t, y)
	full := Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: uint32(strings.Count(y, "\n") + 1), Character: 0}}
	fixes := ValueFixes(context.Background(), ws, doc, full)
	for _, f := range fixes {
		if f.Code == "FIX_REFERENCE_CANDIDATE" {
			t.Fatalf("offered unsafe edit on aliased/anchored scalar: %+v", f)
		}
	}
}

// TestTLALifecycleHooksSelfVisibilityMatchesRename reproduces the counterexample
// discovered by TLC on MC_Phase3_ArgoSemantics (Inv_SemanticsMatchesRenameVisibility):
// rename.go grants task/step lifecycle hooks visibility to self (vis.withExtra),
// whereas semantics.go omitted self visibility on hooks, causing false-positive
// WF_REFERENCE_SCOPE diagnostics and blocking SafeScopePlan during local rename.
func TestTLALifecycleHooksSelfVisibilityMatchesRename(t *testing.T) {
	y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: hooks-self
spec:
  entrypoint: dag-main
  templates:
    - name: worker
      outputs:
        parameters:
          - name: art
            valueFrom:
              path: /tmp/art
      container:
        image: alpine
    - name: notify
      inputs:
        parameters:
          - name: val
      container:
        image: alpine
    - name: dag-main
      dag:
        tasks:
          - name: build
            template: worker
            hooks:
              done:
                expression: tasks.build.status == "Succeeded"
                template: notify
                arguments:
                  parameters:
                    - name: val
                      value: "{{tasks.build.outputs.parameters.art}}"
    - name: steps-main
      steps:
        - - name: compile
            template: worker
            hooks:
              done:
                expression: steps.compile.status == "Succeeded"
                template: notify
                arguments:
                  parameters:
                    - name: val
                      value: "{{steps.compile.outputs.parameters.art}}"
`
	ws, doc := safetyDoc(t, y)
	res := AnalyzeSchema(context.Background(), doc.Snapshot, "3.6.0")
	if !res.Completed {
		t.Fatalf("AnalyzeSchema incomplete: %+v", res)
	}
	for _, d := range res.Diagnostics {
		if d.Code == "WF_REFERENCE_SCOPE" {
			t.Fatalf("false-positive WF_REFERENCE_SCOPE on lifecycle hook self-reference: %+v", d)
		}
	}
	// Also verify local rename of task "build" passes SafeScopePlan end-to-end.
	idx := strings.Index(y, "name: build")
	pos, err := doc.Snapshot.Position(idx + len("name: "))
	if err != nil {
		t.Fatalf("Position: %v", err)
	}
	plan, err := RenameLocal(context.Background(), doc.Snapshot, "3.6.0", pos, "build-v2")
	if err != nil {
		t.Fatalf("RenameLocal failed: %v", err)
	}
	if err := SafeScopePlan(context.Background(), ws, doc, plan); err != nil {
		t.Fatalf("SafeScopePlan rejected valid hook self-reference rename: %v", err)
	}

	// Negative check: self-reference outside hooks (in task arguments) MUST still
	// produce WF_REFERENCE_SCOPE.
	badY := strings.Replace(y, "template: worker\n            hooks:", "template: notify\n            arguments:\n              parameters:\n                - name: val\n                  value: \"{{tasks.build.status}}\"\n            hooks:", 1)
	_, badDoc := safetyDoc(t, badY)
	badRes := AnalyzeSchema(context.Background(), badDoc.Snapshot, "3.6.0")
	foundScopeErr := false
	for _, d := range badRes.Diagnostics {
		if d.Code == "WF_REFERENCE_SCOPE" {
			foundScopeErr = true
		}
	}
	if !foundScopeErr {
		t.Fatalf("expected WF_REFERENCE_SCOPE for self-reference outside hooks, got %+v", badRes.Diagnostics)
	}
}

func TestTLARenameLocalRefusesTemplateDefaultsBindings(t *testing.T) {
	// Bug #5: spec.templateDefaults is a full Template whose binding-bearing fields
	// (dag, steps, inputs, outputs, hooks, onExit, inline, templateRef) are inherited
	// by templates. RenameLocal must refuse rather than leave dangling references.
	cases := []struct {
		name string
		td   string
		want bool // true = must refuse
	}{
		{
			name: "templateDefaults dag task calls local template",
			td: `  templateDefaults:
    dag:
      tasks:
        - name: def-task
          template: worker
`,
			want: true,
		},
		{
			name: "templateDefaults exports globalName output",
			td: `  templateDefaults:
    outputs:
      parameters:
        - name: p
          globalName: exported-global
          value: ok
`,
			want: true,
		},
		{
			name: "templateDefaults defines inherited inputs",
			td: `  templateDefaults:
    inputs:
      parameters:
        - name: shared-in
          value: "1"
`,
			want: true,
		},
		{
			name: "benign templateDefaults activeDeadlineSeconds remains renamable",
			td: `  templateDefaults:
    activeDeadlineSeconds: 60
`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: td-demo\nspec:\n  entrypoint: main\n" +
				tc.td +
				"  templates:\n    - name: main\n      container:\n        image: alpine\n    - name: worker\n      container:\n        image: alpine\n"
			_, doc := safetyDoc(t, y)
			idx := strings.Index(y, "name: worker")
			pos, err := doc.Snapshot.Position(idx + len("name: "))
			if err != nil {
				t.Fatalf("Position: %v", err)
			}
			_, err = RenameLocal(context.Background(), doc.Snapshot, "3.6.0", pos, "worker-v2")
			if tc.want {
				if err == nil {
					t.Fatalf("expected RenameLocal to refuse %s, but it succeeded", tc.name)
				}
				ref, ok := err.(*Refusal)
				if !ok || ref.ReasonCode != "UNMODELED_BINDING" {
					t.Fatalf("expected UNMODELED_BINDING refusal, got %T %v", err, err)
				}
			} else if err != nil {
				t.Fatalf("expected RenameLocal to succeed for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestTLARenameResourceRefusesUnknownNamespaceSameNameWT(t *testing.T) {
	// Bug #6: in a closed scope without defaultNamespace, an un-namespaced
	// WorkflowTemplate with the old or target name could belong to the renamed
	// resource's namespace at deployment time.
	target := workspace.Target{
		ID:               "root:default",
		Root:             "/safety",
		Scope:            "default",
		Version:          "3.6.0",
		AnalysisComplete: true,
	}
	mkDoc := func(uri, text string) workspace.Document {
		snap, err := source.New(source.URI(uri), 1, text)
		if err != nil {
			t.Fatalf("source.New(%s): %v", uri, err)
		}
		return workspace.Document{Snapshot: snap, Target: target}
	}
	wtProd := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: shared\n  namespace: prod\nspec:\n  templates:\n    - name: run\n      container:\n        image: alpine\n"
	wfProd := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: caller\n  namespace: prod\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      steps:\n        - - name: s\n            templateRef:\n              name: shared\n              template: run\n"
	wtUnknownOld := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: shared\nspec:\n  templates:\n    - name: run\n      container:\n        image: alpine\n"
	wtUnknownNew := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: renamed\nspec:\n  templates:\n    - name: run\n      container:\n        image: alpine\n"
	wtUnknownUnrelated := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: unrelated\nspec:\n  templates:\n    - name: run\n      container:\n        image: alpine\n"

	dWT := mkDoc("file:///safety/wt-prod.yaml", wtProd)
	dWF := mkDoc("file:///safety/wf-prod.yaml", wfProd)
	idx := strings.Index(wtProd, "name: shared")
	pos, err := dWT.Snapshot.Position(idx + len("name: "))
	if err != nil {
		t.Fatalf("Position: %v", err)
	}
	mkWS := func(extra workspace.Document) workspace.Workspace {
		return workspace.Workspace{
			Root:      "/safety",
			Config:    workspace.Config{SchemaVersion: 1, TargetVersion: "3.6.0", ReferencePolicy: "closed"},
			Documents: []workspace.Document{dWT, dWF, extra},
			Targets:   []workspace.Target{target},
		}
	}

	// Case A: unknown-NS WorkflowTemplate with same old name must refuse.
	wsOld := mkWS(mkDoc("file:///safety/wt-unknown-old.yaml", wtUnknownOld))
	if _, _, err := PrepareResourceRename(context.Background(), wsOld, string(dWT.Snapshot.URI()), pos); err == nil {
		t.Fatalf("expected PrepareResourceRename to refuse when unknown-NS WorkflowTemplate shares old name")
	}
	if _, err := RenameResource(context.Background(), wsOld, string(dWT.Snapshot.URI()), pos, "renamed"); err == nil {
		t.Fatalf("expected RenameResource to refuse when unknown-NS WorkflowTemplate shares old name")
	}

	// Case B: unknown-NS WorkflowTemplate with same target newName must refuse.
	wsNew := mkWS(mkDoc("file:///safety/wt-unknown-new.yaml", wtUnknownNew))
	if _, err := RenameResource(context.Background(), wsNew, string(dWT.Snapshot.URI()), pos, "renamed"); err == nil {
		t.Fatalf("expected RenameResource to refuse when unknown-NS WorkflowTemplate shares newName")
	}

	// Case C: unknown-NS WorkflowTemplate with unrelated name still succeeds.
	wsUnrel := mkWS(mkDoc("file:///safety/wt-unknown-unrel.yaml", wtUnknownUnrelated))
	if _, err := RenameResource(context.Background(), wsUnrel, string(dWT.Snapshot.URI()), pos, "renamed"); err != nil {
		t.Fatalf("expected RenameResource to succeed with unrelated unknown-NS WorkflowTemplate, got %v", err)
	}
}

func TestAuditBug2TemplateDefaultsRenameProtection(t *testing.T) {
	cases := []struct {
		name   string
		td     string
		target string // substring to rename ("name: worker" or "name: msg")
		newNm  string
		want   string // expected refusal code ("UNMODELED_BINDING" or "DYNAMIC_REFERENCE"), "" = allow
	}{
		{
			name: "templateDefaults templateRef",
			td: `  templateDefaults:
    templateRef:
      name: ext-wt
      template: ext-run
`,
			target: "name: worker",
			newNm:  "worker-v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults container referencing template parameter",
			td: `  templateDefaults:
    container:
      image: alpine
      args: ["{{=inputs.parameters}}"]
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults script",
			td: `  templateDefaults:
    script:
      image: alpine
      command: [sh]
      source: "echo {{=inputs.parameters}}"
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults retryStrategy expression",
			td: `  templateDefaults:
    retryStrategy:
      expression: "inputs.parameters[x] == '1'"
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults data transformation",
			td: `  templateDefaults:
    data:
      transformation:
        - expression: "inputs.parameters[x]"
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults resource manifestFrom",
			td: `  templateDefaults:
    resource:
      action: create
      manifestFrom:
        artifact:
          from: "{{=inputs.artifacts}}"
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "UNMODELED_BINDING",
		},
		{
			name: "templateDefaults metadata dynamic inputs reference blocks param rename",
			td: `  templateDefaults:
    metadata:
      annotations:
        dyn: "{{=inputs.parameters}}"
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "DYNAMIC_REFERENCE",
		},
		{
			name: "benign templateDefaults activeDeadlineSeconds allows param rename",
			td: `  templateDefaults:
    activeDeadlineSeconds: 60
`,
			target: "name: msg",
			newNm:  "msg_v2",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: td-audit\nspec:\n  entrypoint: main\n" +
				tc.td +
				"  templates:\n    - name: main\n      inputs:\n        parameters:\n          - name: msg\n            value: hi\n      container:\n        image: alpine\n        args: [\"{{inputs.parameters.msg}}\"]\n    - name: worker\n      container:\n        image: alpine\n"
			_, doc := safetyDoc(t, y)
			idx := strings.Index(y, tc.target)
			if idx < 0 {
				t.Fatalf("missing target %q", tc.target)
			}
			pos, err := doc.Snapshot.Position(idx + len("name: "))
			if err != nil {
				t.Fatalf("Position: %v", err)
			}
			_, err = RenameLocal(context.Background(), doc.Snapshot, "3.6.0", pos, tc.newNm)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("expected rename to succeed, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected RenameLocal to refuse (%s), but it succeeded", tc.want)
			}
			ref, ok := err.(*Refusal)
			if !ok || ref.ReasonCode != tc.want {
				t.Fatalf("expected refusal %s, got %T %v", tc.want, err, err)
			}
		})
	}
}

func TestAuditBug3AnchorReusedSequenceElementsProvenance(t *testing.T) {
	y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: anchor-seq-elem
spec:
  entrypoint: main
  templates:
    - &shared_tpl
      name: worker
      container:
        image: alpine
    - *shared_tpl
    - name: main
      dag:
        tasks:
          - name: t1
            template: worker
            dependencies:
              - &missing_dep nonexistent
              - *missing_dep
`
	_, doc := safetyDoc(t, y)
	ctx := context.Background()

	// 1. Check forEachElement via WF_DEPENDENCY_MISSING diagnostics: both anchored & aliased
	// elements of dependencies must be marked "derived", never "exact".
	res := AnalyzeSchema(ctx, doc.Snapshot, "3.6.0")
	missingCount := 0
	for _, d := range res.Diagnostics {
		if d.Code == "WF_DEPENDENCY_MISSING" {
			missingCount++
			if d.PositionKind != "derived" {
				t.Fatalf("expected WF_DEPENDENCY_MISSING positionKind \"derived\" for reused anchor sequence element, got %q (diag=%+v)", d.PositionKind, d)
			}
		}
	}
	if missingCount != 2 {
		t.Fatalf("expected 2 WF_DEPENDENCY_MISSING diagnostics, got %d (%+v)", missingCount, res.Diagnostics)
	}

	// 2. Check Elements() directly on spec.templates where element 0 is a reused anchor.
	view, err := parseView(ctx, doc.Snapshot)
	if err != nil {
		t.Fatalf("parseView: %v", err)
	}
	d0 := view.Documents()[0]
	projected, err := project(ctx, doc.Snapshot, d0, "3.6.0")
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	shared := sharedOrigins(ctx, doc.Snapshot, d0, "3.6.0")
	effRoot := workflowValue{projected, d0.Root(), "exact", true, shared}
	spec, _ := specOf(effRoot, "Workflow")
	elems := wm(spec, "templates").Elements()
	if len(elems) != 3 {
		t.Fatalf("expected 3 template elements, got %d", len(elems))
	}
	if elems[0].origin != "derived" {
		t.Fatalf("expected anchored template element 0 origin \"derived\", got %q", elems[0].origin)
	}
	if elems[1].origin != "derived" {
		t.Fatalf("expected aliased template element 1 origin \"derived\", got %q", elems[1].origin)
	}
	if elems[2].origin != "exact" {
		t.Fatalf("expected independent template element 2 origin \"exact\", got %q", elems[2].origin)
	}
}

func TestAuditBug6DuplicateDAGTasksAndBareExpressionParity(t *testing.T) {
	t.Run("duplicate DAG task per-occurrence visibility parity", func(t *testing.T) {
		y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: dup-dag
spec:
  entrypoint: main
  templates:
    - name: worker
      outputs:
        parameters:
          - name: out
            valueFrom:
              path: /tmp/out
      container:
        image: alpine
    - name: consumer
      inputs:
        parameters:
          - name: val
      container:
        image: alpine
    - name: main
      dag:
        tasks:
          - name: a
            template: worker
          - name: dup
            dependencies: [a]
            template: consumer
            arguments:
              parameters:
                - name: val
                  value: "{{tasks.a.outputs.parameters.out}}"
          - name: dup
            template: consumer
            arguments:
              parameters:
                - name: val
                  value: "{{tasks.a.outputs.parameters.out}}"
`
		_, doc := safetyDoc(t, y)
		ctx := context.Background()

		// Semantics must report WF_REFERENCE_SCOPE on the second "dup" (which has no dependency on "a"),
		// and NOT on the first "dup" (which depends on "a").
		res := AnalyzeSchema(ctx, doc.Snapshot, "3.6.0")
		scopeLines := []uint32{}
		for _, d := range res.Diagnostics {
			if d.Code == "WF_REFERENCE_SCOPE" {
				scopeLines = append(scopeLines, d.Range.Start.Line)
			}
		}
		firstRef := strings.Index(y, "tasks.a.outputs")
		secondRef := strings.LastIndex(y, "tasks.a.outputs")
		pos1, err := doc.Snapshot.Position(firstRef + len("tasks."))
		if err != nil {
			t.Fatalf("pos1: %v", err)
		}
		pos2, err := doc.Snapshot.Position(secondRef + len("tasks."))
		if err != nil {
			t.Fatalf("pos2: %v", err)
		}
		if len(scopeLines) != 1 || scopeLines[0] != pos2.Line {
			t.Fatalf("expected WF_REFERENCE_SCOPE only on second dup line %d, got %v", pos2.Line, scopeLines)
		}

		// Go-to-definition (backed by collectLocalBindings readOnly=true) MUST match semantics:
		// resolves "tasks.a" on first dup, refuses/empty on second dup.
		defs1 := Definitions(ctx, doc.Snapshot, "3.6.0", pos1)
		if len(defs1) == 0 {
			t.Fatalf("expected definition for visible tasks.a in first dup")
		}
		defs2 := Definitions(ctx, doc.Snapshot, "3.6.0", pos2)
		if len(defs2) != 0 {
			t.Fatalf("expected no definition for non-visible tasks.a in second dup (matching semantics), got %+v", defs2)
		}
	})

	t.Run("bare expression fields without template tags checked by semantics", func(t *testing.T) {
		y := `apiVersion: argoproj.io/v1alpha1
kind: Workflow
metadata:
  name: bare-expr
spec:
  entrypoint: main
  templates:
    - name: worker
      container:
        image: alpine
    - name: notify
      container:
        image: alpine
    - name: main
      inputs:
        parameters:
          - name: ok
            value: "yes"
      retryStrategy:
        expression: inputs.parameters.missing == "yes"
      dag:
        tasks:
          - name: build
            template: worker
            hooks:
              done:
                expression: tasks.missing.status == "Succeeded"
                template: notify
              self:
                expression: tasks.build.status == "Succeeded"
                template: notify
`
		_, doc := safetyDoc(t, y)
		res := AnalyzeSchema(context.Background(), doc.Snapshot, "3.6.0")
		var msgs []string
		for _, d := range res.Diagnostics {
			if d.Code == "WF_REFERENCE_SCOPE" {
				msgs = append(msgs, d.Message)
			}
		}
		hasMissingInput := false
		hasMissingTask := false
		for _, m := range msgs {
			if strings.Contains(m, "inputs.parameters.missing") {
				hasMissingInput = true
			}
			if strings.Contains(m, "tasks.missing") {
				hasMissingTask = true
			}
			if strings.Contains(m, "tasks.build") {
				t.Fatalf("false positive WF_REFERENCE_SCOPE on valid bare hook self-reference: %s", m)
			}
		}
		if !hasMissingInput || !hasMissingTask {
			t.Fatalf("expected WF_REFERENCE_SCOPE for bare retryStrategy.expression and hooks.done.expression, got %v", msgs)
		}
	})
}
