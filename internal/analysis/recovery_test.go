package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func recPosAt(t *testing.T, text, needle string, delta int) source.Position {
	t.Helper()
	idx := strings.Index(text, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found", needle)
	}
	snap := amust(source.New("file:///rec.yaml", 1, text))
	return amust(snap.Position(idx + delta))
}

func recLineOf(t *testing.T, text, needle string) uint32 {
	t.Helper()
	delta := 0
	if strings.HasPrefix(needle, "\n") {
		delta = 1
	}
	return recPosAt(t, text, needle, delta).Line
}

func symNames(items []M) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		name, _ := it["name"].(string)
		detail, _ := it["detail"].(string)
		out = append(out, detail+":"+name)
	}
	return out
}

func TestDocumentSymbolsDamagedCSTAndBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("mid-file-damage-keeps-intact-outline-and-strict-bounded-empty", func(t *testing.T) {
		text := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: demo",
			"spec:",
			"  entrypoint: main",
			"  arguments:",
			"    parameters:",
			"      - name: env",
			"        value: prod",
			"  templates:",
			"    - name: main",
			"      inputs:",
			"        parameters:",
			"          - name: msg",
			"      dag:",
			"        tasks:",
			"          - name: build",
			"            template: worker",
			"          - name: broken",
			"            args: [a, b",
			"    - name: worker",
			"      outputs:",
			"        artifacts:",
			"          - name: report",
			"      container:",
			"        image: alpine",
			"",
		}, "\n")
		snap := amust(source.New("file:///mid.yaml", 1, text))
		// boundedDomainSymbols must stay strict (empty on damaged docs) for fixes/index.
		strict, err := boundedDomainSymbols(ctx, snap, "3.6.0", 0)
		assertT(t, err == nil && len(strict) == 0, "boundedDomainSymbols must stay strict, got %+v", strict)

		got := symNames(DocumentSymbols(ctx, snap, "3.6.0"))
		want := []string{
			"workflow.parameters:env",
			"template:main",
			"main \u00b7 inputs.parameters:msg",
			"main \u00b7 task:build",
			"main \u00b7 task:broken",
			"template:worker",
			"worker \u00b7 outputs.artifacts:report",
		}
		assertT(t, strings.Join(got, "|") == strings.Join(want, "|"), "got %v want %v", got, want)
	})

	t.Run("eof-unclosed-flow-and-bare-key-recovery", func(t *testing.T) {
		eofFlow := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: CronWorkflow",
			"metadata:",
			"  name: nightly",
			"spec:",
			"  schedule: \"0 * * * *\"",
			"  workflowSpec:",
			"    entrypoint: main",
			"    templates:",
			"      - name: main",
			"        steps:",
			"          - - name: run",
			"              template: worker",
			"      - name: worker",
			"        container:",
			"          args: [unclosed",
		}, "\n")
		gotFlow := symNames(DocumentSymbols(ctx, amust(source.New("file:///eof.yaml", 1, eofFlow)), "3.6.0"))
		wantFlow := []string{"template:main", "main \u00b7 step:run", "template:worker"}
		assertT(t, strings.Join(gotFlow, "|") == strings.Join(wantFlow, "|"), "eof flow got %v want %v", gotFlow, wantFlow)

		eofBare := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: demo",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      container:",
			"        image: alpine",
			"        com",
			"",
		}, "\n")
		gotBare := symNames(DocumentSymbols(ctx, amust(source.New("file:///bare.yaml", 1, eofBare)), "3.6.0"))
		wantBare := []string{"template:main"}
		assertT(t, strings.Join(gotBare, "|") == strings.Join(wantBare, "|"), "eof bare got %v want %v", gotBare, wantBare)
	})

	t.Run("multi-doc-merges-complete-and-damaged-in-order", func(t *testing.T) {
		text := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: WorkflowTemplate",
			"metadata:",
			"  name: lib",
			"spec:",
			"  templates:",
			"    - name: first",
			"      container:",
			"        image: alpine",
			"---",
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: caller",
			"spec:",
			"  entrypoint: second",
			"  templates:",
			"    - name: second",
			"      container:",
			"        image: alpine",
			"       bad: indent",
			"",
		}, "\n")
		got := symNames(DocumentSymbols(ctx, amust(source.New("file:///multi.yaml", 1, text)), "3.6.0"))
		want := []string{"template:first", "template:second"}
		assertT(t, strings.Join(got, "|") == strings.Join(want, "|"), "multi-doc got %v want %v", got, want)
	})

	t.Run("negative-controls-alias-merge-non-argo-schema-only", func(t *testing.T) {
		aliased := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: &nm aliased",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      container:",
			"        image: *nm",
			"       bad: indent",
			"",
		}, "\n")
		assertT(t, len(DocumentSymbols(ctx, amust(source.New("file:///alias.yaml", 1, aliased)), "3.6.0")) == 0, "aliased damaged doc must return empty symbols")

		merged := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: merged",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      <<: *defaults",
			"      container:",
			"        image: alpine",
			"       bad: indent",
			"",
		}, "\n")
		assertT(t, len(DocumentSymbols(ctx, amust(source.New("file:///merge.yaml", 1, merged)), "3.6.0")) == 0, "merged damaged doc must return empty symbols")

		nonArgo := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm\nspec:\n  templates:\n    - name: fake\n     bad: indent\n"
		assertT(t, len(DocumentSymbols(ctx, amust(source.New("file:///cm.yaml", 1, nonArgo)), "3.6.0")) == 0, "non-Argo damaged doc must return empty symbols")

		schemaOnlyDoc := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowEventBinding\nmetadata:\n  name: eb\nspec:\n  event:\n    selector: true\n   bad: indent\n"
		assertT(t, len(DocumentSymbols(ctx, amust(source.New("file:///eb.yaml", 1, schemaOnlyDoc)), "3.6.0")) == 0, "schema-only damaged doc must return empty symbols")
	})
}

func TestRecoverLocalDefinitionsDamagedCST(t *testing.T) {
	ctx := context.Background()

	t.Run("templates-hooks-dag-dependencies-depends-target-and-args", func(t *testing.T) {
		text := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: demo",
			"spec:",
			"  entrypoint: main",
			"  onExit: cleanup",
			"  arguments:",
			"    parameters:",
			"      - name: exit-reason",
			"        value: done",
			"  hooks:",
			"    exit:",
			"      template: cleanup",
			"  templates:",
			"    - name: main",
			"      dag:",
			"        target: deploy",
			"        tasks:",
			"          - name: build",
			"            template: worker",
			"            arguments:",
			"              parameters:",
			"                - name: tag",
			"                  value: v1",
			"            hooks:",
			"              running:",
			"                template: notify",
			"          - name: test",
			"            dependencies: [build]",
			"            template: worker",
			"          - name: deploy",
			"            depends: |",
			"              build.Succeeded &&",
			"              !test.Failed",
			"            template: worker",
			"          - name: broken",
			"            args: [a, b",
			"    - name: worker",
			"      inputs:",
			"        parameters:",
			"          - name: tag",
			"      container:",
			"        image: alpine",
			"    - name: cleanup",
			"      inputs:",
			"        parameters:",
			"          - name: exit-reason",
			"      container:",
			"        image: alpine",
			"    - name: notify",
			"      container:",
			"        image: alpine",
			"",
		}, "\n")
		snap := amust(source.New("file:///local.yaml", 1, text))

		checkHit := func(label, needle string, delta int, wantTarget string) {
			t.Helper()
			locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, text, needle, delta))
			assertT(t, err == nil && len(locs) == 1, "%s: expected 1 location, got err=%v locs=%+v", label, err, locs)
			assertT(t, locs[0].Range.Start.Line == recLineOf(t, text, wantTarget), "%s: line got %d want %d", label, locs[0].Range.Start.Line, recLineOf(t, text, wantTarget))
		}

		checkHit("entrypoint", "entrypoint: main", 12, "- name: main")
		checkHit("onExit", "onExit: cleanup", 8, "- name: cleanup")
		checkHit("spec-arg-onExit", "- name: exit-reason", 8, "\n          - name: exit-reason")
		checkHit("spec-hook", "template: cleanup", 10, "- name: cleanup")
		checkHit("task-template", "template: worker", 10, "- name: worker")
		checkHit("task-arg-input", "- name: tag", 8, "\n          - name: tag")
		checkHit("task-hook", "template: notify", 10, "- name: notify")
		checkHit("dag-target", "target: deploy", 8, "- name: deploy")
		checkHit("dag-dependencies", "dependencies: [build]", 15, "- name: build")
		checkHit("dag-depends-first", "build.Succeeded", 2, "- name: build")
		checkHit("dag-depends-second", "!test.Failed", 2, "- name: test")

		// Cursor on result suffix (.Succeeded) must not resolve.
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, text, "build.Succeeded", 7))
		assertT(t, err == nil && len(locs) == 0, "expected empty on .Succeeded suffix, got %+v", locs)
	})

	t.Run("cronworkflow-steps-and-eof-bare-key", func(t *testing.T) {
		text := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: CronWorkflow",
			"metadata:",
			"  name: nightly",
			"spec:",
			"  schedule: \"0 * * * *\"",
			"  workflowSpec:",
			"    entrypoint: main",
			"    templates:",
			"      - name: main",
			"        steps:",
			"          - - name: run",
			"              template: worker",
			"      - name: worker",
			"        container:",
			"          image: alpine",
			"          com",
			"",
		}, "\n")
		snap := amust(source.New("file:///cron.yaml", 1, text))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, text, "template: worker", 10))
		assertT(t, err == nil && len(locs) == 1 && locs[0].Range.Start.Line == recLineOf(t, text, "- name: worker"), "cron bare EOF got err=%v locs=%+v", err, locs)
	})

	t.Run("negative-controls-duplicate-dynamic-alias-escaped-key-and-inherited", func(t *testing.T) {
		dup := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dup",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - name: worker",
			"      container:",
			"        image: alpine",
			"    - name: worker",
			"      container:",
			"        image: busybox",
			"       bad: indent",
			"",
		}, "\n")
		locs, err := RecoverLocalDefinitions(ctx, amust(source.New("file:///dup.yaml", 1, dup)), "3.6.0", recPosAt(t, dup, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "duplicate local template must refuse, got %+v", locs)

		dyn := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dyn",
			"spec:",
			"  entrypoint: \"{{workflow.parameters.ep}}\"",
			"  templates:",
			"    - name: worker",
			"      container:",
			"        image: alpine",
			"       bad: indent",
			"",
		}, "\n")
		locs, err = RecoverLocalDefinitions(ctx, amust(source.New("file:///dyn.yaml", 1, dyn)), "3.6.0", recPosAt(t, dyn, "workflow.parameters", 2))
		assertT(t, err == nil && len(locs) == 0, "dynamic entrypoint must refuse, got %+v", locs)

		inherited := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: inh",
			"  namespace: argo",
			"spec:",
			"  workflowTemplateRef:",
			"    name: lib",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      container:",
			"        image: alpine",
			"       bad: indent",
			"",
		}, "\n")
		locs, err = RecoverLocalDefinitions(ctx, amust(source.New("file:///inh.yaml", 1, inherited)), "3.6.0", recPosAt(t, inherited, "entrypoint: main", 12))
		assertT(t, err == nil && len(locs) == 0, "inherited workflowTemplateRef must not resolve entrypoint locally, got %+v", locs)

		escapedKey := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: esc",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - \"nam\\u0065\": worker",
			"      container:",
			"        image: alpine",
			"       bad: indent",
			"",
		}, "\n")
		locs, err = RecoverLocalDefinitions(ctx, amust(source.New("file:///esc.yaml", 1, escapedKey)), "3.6.0", recPosAt(t, escapedKey, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "escaped key must not be treated as unique exact key, got %+v", locs)
	})
}

func TestRecoverExternalQueryAndResolveBoundaries(t *testing.T) {
	ctx := context.Background()

	wtYAML := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: shared-lib",
		"  namespace: argo",
		"spec:",
		"  entrypoint: default-entry",
		"  onExit: default-exit",
		"  templates:",
		"    - name: default-entry",
		"      inputs:",
		"        parameters:",
		"          - name: env",
		"      container:",
		"        image: alpine",
		"    - name: notify",
		"      inputs:",
		"        parameters:",
		"          - name: channel",
		"      container:",
		"        image: alpine",
		"    - name: default-exit",
		"      inputs:",
		"        parameters:",
		"          - name: reason",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	cwtYAML := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: ClusterWorkflowTemplate",
		"metadata:",
		"  name: shared-lib",
		"spec:",
		"  templates:",
		"    - name: notify",
		"      container:",
		"        image: busybox",
		"",
	}, "\n")

	target := workspace.Target{ID: "/ws#root", Root: "/ws", Scope: "root", Version: "3.6.0", AnalysisComplete: true}
	wtDoc := workspace.Document{Snapshot: amust(source.New("file:///ws/wt.yaml", 1, wtYAML)), Target: target}
	cwtDoc := workspace.Document{Snapshot: amust(source.New("file:///ws/cwt.yaml", 1, cwtYAML)), Target: target}
	ws := workspace.Workspace{
		Root:      "/ws",
		Config:    workspace.Config{SchemaVersion: 1, TargetVersion: "3.6.0", ReferencePolicy: "open"},
		Documents: []workspace.Document{wtDoc, cwtDoc},
		Targets:   []workspace.Target{target},
	}

	t.Run("templateRef-and-clusterScope-isolation", func(t *testing.T) {
		caller := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: caller",
			"  namespace: argo",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: ns-call",
			"            templateRef:",
			"              name: shared-lib",
			"              template: notify",
			"            arguments:",
			"              parameters:",
			"                - name: channel",
			"                  value: ops",
			"        - - name: cluster-call",
			"            templateRef:",
			"              name: shared-lib",
			"              template: notify",
			"              clusterScope: true",
			"        - - name: broken",
			"            args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/caller.yaml", 1, caller))

		// Namespaced templateRef.name -> wt.yaml metadata.name
		q, err := RecoverExternalQuery(ctx, snap, "", "", "3.6.0", recPosAt(t, caller, "name: shared-lib", 6), false)
		assertT(t, err == nil && q != nil && q.Kind == "WorkflowTemplate" && q.Namespace == "argo" && q.Select == "resource", "ns resource query: %+v err=%v", q, err)
		locs := ResolveRecoveredExternalDefinitions(ctx, q, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt.yaml" && locs[0].Range.Start.Line == recLineOf(t, wtYAML, "name: shared-lib"), "ns resource locs: %+v", locs)

		// Namespaced templateRef.template -> wt.yaml template notify
		q, err = RecoverExternalQuery(ctx, snap, "", "", "3.6.0", recPosAt(t, caller, "template: notify", 10), false)
		assertT(t, err == nil && q != nil && q.Select == "template" && q.Template == "notify", "ns tmpl query: %+v err=%v", q, err)
		locs = ResolveRecoveredExternalDefinitions(ctx, q, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt.yaml" && locs[0].Range.Start.Line == recLineOf(t, wtYAML, "- name: notify"), "ns tmpl locs: %+v", locs)

		// Sibling argument -> wt.yaml inputs.parameters.channel
		q, err = RecoverExternalQuery(ctx, snap, "", "", "3.6.0", recPosAt(t, caller, "- name: channel", 8), false)
		assertT(t, err == nil && q != nil && q.Select == "argument" && q.ArgName == "channel", "arg query: %+v err=%v", q, err)
		locs = ResolveRecoveredExternalDefinitions(ctx, q, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt.yaml" && locs[0].Range.Start.Line == recLineOf(t, wtYAML, "- name: channel"), "arg locs: %+v", locs)

		// clusterScope: true -> cwt.yaml (not wt.yaml)
		idx := strings.LastIndex(caller, "template: notify")
		cPos := amust(snap.Position(idx + 10))
		q, err = RecoverExternalQuery(ctx, snap, "", "", "3.6.0", cPos, false)
		assertT(t, err == nil && q != nil && q.Kind == "ClusterWorkflowTemplate" && q.Namespace == "", "cluster query: %+v err=%v", q, err)
		locs = ResolveRecoveredExternalDefinitions(ctx, q, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/cwt.yaml" && locs[0].Range.Start.Line == recLineOf(t, cwtYAML, "- name: notify"), "cluster locs: %+v", locs)
	})

	t.Run("workflowTemplateRef-entrypoint-onExit-version-gate-and-dynamic-entrypoint-guard", func(t *testing.T) {
		caller := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: wf-ref",
			"  namespace: argo",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"  onExit: default-exit",
			"  arguments:",
			"    parameters:",
			"      - name: env",
			"        value: staging",
			"  podGC:",
			"    strategy: [",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/wfref.yaml", 1, caller))

		// onExit resolves on 3.6.0 (externalExit enabled), not on 3.4.0 (before 3.4.6).
		q360, err := RecoverExternalQuery(ctx, snap, "", "", "3.6.0", recPosAt(t, caller, "onExit: default-exit", 8), false)
		assertT(t, err == nil && q360 != nil && q360.Select == "template" && q360.Template == "default-exit", "3.6.0 onExit query: %+v", q360)
		locs := ResolveRecoveredExternalDefinitions(ctx, q360, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt.yaml" && locs[0].Range.Start.Line == recLineOf(t, wtYAML, "- name: default-exit"), "3.6.0 onExit locs: %+v", locs)

		q340, err := RecoverExternalQuery(ctx, snap, "", "", "3.4.0", recPosAt(t, caller, "onExit: default-exit", 8), false)
		assertT(t, err == nil && q340 == nil, "3.4.0 must not resolve external onExit, got %+v", q340)

		// Omitted caller entrypoint inherits callee's default-entry for arguments.
		qArg, err := RecoverExternalQuery(ctx, snap, "", "", "3.6.0", recPosAt(t, caller, "- name: env", 8), false)
		assertT(t, err == nil && qArg != nil && !qArg.HasCallerEntrypoint, "inherited arg query: %+v", qArg)
		locs = ResolveRecoveredExternalDefinitions(ctx, qArg, ws)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt.yaml" && locs[0].Range.Start.Line == recLineOf(t, wtYAML, "- name: env"), "inherited arg locs: %+v", locs)

		// Explicit dynamic caller entrypoint must NOT fall back to callee's default entrypoint.
		dynEP := strings.Replace(caller, "  onExit: default-exit\n", "  entrypoint: \"{{workflow.parameters.ep}}\"\n", 1)
		dynSnap := amust(source.New("file:///ws/wfref-dyn.yaml", 1, dynEP))
		qDyn, err := RecoverExternalQuery(ctx, dynSnap, "", "", "3.6.0", recPosAt(t, dynEP, "- name: env", 8), false)
		assertT(t, err == nil && qDyn != nil && qDyn.HasCallerEntrypoint && qDyn.Template == "", "dyn ep query: %+v", qDyn)
		locs = ResolveRecoveredExternalDefinitions(ctx, qDyn, ws)
		assertT(t, len(locs) == 0, "dynamic caller entrypoint must not fall back to callee entrypoint, got %+v", locs)
	})

	t.Run("namespace-and-clusterScope-safety-guards", func(t *testing.T) {
		noNS := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: no-ns",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"  podGC:",
			"    strategy: [",
			"",
		}, "\n")
		snapNoNS := amust(source.New("file:///ws/nons.yaml", 1, noNS))
		// No metadata.namespace and empty defaultNamespace -> refuse (nil).
		q, err := RecoverExternalQuery(ctx, snapNoNS, "", "", "3.6.0", recPosAt(t, noNS, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "unknown namespace must not guess, got %+v", q)
		// With configured defaultNamespace -> resolves to that namespace.
		q, err = RecoverExternalQuery(ctx, snapNoNS, "argo", "", "3.6.0", recPosAt(t, noNS, "name: shared-lib", 6), false)
		assertT(t, err == nil && q != nil && q.Namespace == "argo", "defaultNamespace should apply, got %+v", q)

		// Duplicate metadata.namespace must NOT fall back to defaultNamespace.
		dupNS := strings.Replace(noNS, "  name: no-ns\n", "  name: no-ns\n  namespace: prod\n  namespace: dev\n", 1)
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/dupns.yaml", 1, dupNS)), "argo", "", "3.6.0", recPosAt(t, dupNS, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "duplicate namespace must not fall back to defaultNamespace, got %+v", q)

		// String clusterScope: "true" is invalid YAML boolean and must be rejected.
		strCluster := strings.Replace(noNS, "    name: shared-lib\n", "    name: shared-lib\n    clusterScope: \"true\"\n", 1)
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/strcl.yaml", 1, strCluster)), "argo", "", "3.6.0", recPosAt(t, strCluster, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "string clusterScope must be rejected, got %+v", q)

		// Damaged namespace line inside metadata must NOT silently fall back to defaultNamespace.
		dmgNS := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dmg-ns",
			"  namespace prod",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"",
		}, "\n")
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/dmgns.yaml", 1, dmgNS)), "argo", "", "3.6.0", recPosAt(t, dmgNS, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "damaged metadata.namespace must not fall back to defaultNamespace, got %+v", q)

		// Damaged metadata key at root must NOT silently fall back to defaultNamespace.
		dmgMeta := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata",
			"  name: dmg-meta",
			"  namespace: prod",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"",
		}, "\n")
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/dmgmeta.yaml", 1, dmgMeta)), "argo", "", "3.6.0", recPosAt(t, dmgMeta, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "damaged metadata block must not fall back to defaultNamespace, got %+v", q)

		// Damaged clusterScope line inside templateRef must NOT default to clusterScope=false.
		dmgCluster := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dmg-cluster",
			"  namespace: argo",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"    clusterScope true",
			"",
		}, "\n")
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/dmgcl.yaml", 1, dmgCluster)), "argo", "", "3.6.0", recPosAt(t, dmgCluster, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "damaged clusterScope inside ref must be rejected, got %+v", q)

		// Explicit YAML tag !!str on clusterScope must be rejected (must not decode as bool true).
		taggedCluster := strings.Replace(noNS, "    name: shared-lib\n", "    name: shared-lib\n    clusterScope: !!str true\n", 1)
		q, err = RecoverExternalQuery(ctx, amust(source.New("file:///ws/tagcl.yaml", 1, taggedCluster)), "argo", "", "3.6.0", recPosAt(t, taggedCluster, "name: shared-lib", 6), false)
		assertT(t, err == nil && q == nil, "explicit !!str tag on clusterScope must be rejected, got %+v", q)
	})

	t.Run("target-scope-isolation-in-ResolveRecoveredExternalDefinitions", func(t *testing.T) {
		wsTwoTargets := workspace.Workspace{
			Config: workspace.Config{DefaultNamespace: "argo"},
			Documents: []workspace.Document{
				{
					Target:   workspace.Target{ID: "scope-a", Version: "3.6.0"},
					Snapshot: amust(source.New("file:///ws/wt-a.yaml", 1, wtYAML)),
				},
				{
					Target:   workspace.Target{ID: "scope-b", Version: "3.6.0"},
					Snapshot: amust(source.New("file:///ws/wt-b.yaml", 1, wtYAML)),
				},
			},
		}
		q := &ExternalRecoveryQuery{
			Key:      resourceIndexKey("WorkflowTemplate", "argo", "shared-lib"),
			TargetID: "scope-a",
			Kind:     "WorkflowTemplate",
			Namespace: "argo",
			Name:     "shared-lib",
			Template: "notify",
			Select:   "template",
		}
		locs := ResolveRecoveredExternalDefinitions(ctx, q, wsTwoTargets)
		assertT(t, len(locs) == 1 && locs[0].URI == "file:///ws/wt-a.yaml", "must isolate to query.TargetID, got %+v", locs)
	})
}

func TestRecoveryReviewEdgeCases(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects-explicit-tags-and-anchors-even-with-alias-inside-error", func(t *testing.T) {
		tagged := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: tagged-wf",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - name: !!str worker",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/tagged.yaml", 1, tagged))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, tagged, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "explicit tag in damaged doc must be rejected, got %+v", locs)
		syms := DocumentSymbols(ctx, snap, "3.6.0")
		assertT(t, len(syms) == 0, "explicit tag doc must yield no recovered symbols, got %+v", syms)

		anchored := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: anchored-wf",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - name: &nm worker",
			"      container:",
			"        image: alpine",
			"        args: [*nm, b",
			"",
		}, "\n")
		aSnap := amust(source.New("file:///ws/anchored.yaml", 1, anchored))
		locs, err = RecoverLocalDefinitions(ctx, aSnap, "3.6.0", recPosAt(t, anchored, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "anchored doc with alias in Error must be rejected, got %+v", locs)
	})

	t.Run("allows-bang-and-ampersand-inside-scalars-scripts-and-comments", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: expr-wf",
			"spec: # comment with !tag and &anchor",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      dag:",
			"        tasks:",
			"          - name: build",
			"            template: run",
			"          - name: deploy",
			"            template: run",
			"            depends: build.Succeeded && !build.Failed",
			"    - name: run",
			"      script:",
			"        image: alpine",
			"        command: [sh]",
			"        source: |",
			"          if [ ! -f /tmp/x ] && true; then echo ok; fi",
			"    - name: broken",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/expr.yaml", 1, doc))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, doc, "depends: build.Succeeded", 9))
		assertT(t, err == nil && len(locs) == 1 && locs[0].Range.Start.Line == recLineOf(t, doc, "- name: build"), "depends && ! and script | must not trigger tag/anchor false positive, got %+v", locs)
	})

	t.Run("rejects-invalid-apiVersion-via-schema-check", func(t *testing.T) {
		badAPI := strings.Join([]string{
			"apiVersion: argoproj.io/v999",
			"kind: Workflow",
			"metadata:",
			"  name: bad-api",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - name: worker",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/badapi.yaml", 1, badAPI))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, badAPI, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "invalid apiVersion must not recover definitions, got %+v", locs)
		syms := DocumentSymbols(ctx, snap, "3.6.0")
		assertT(t, len(syms) == 0, "invalid apiVersion must not recover symbols, got %+v", syms)
	})

	t.Run("refuses-escaped-duplicate-template-declaration", func(t *testing.T) {
		dupEsc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dup-esc",
			"spec:",
			"  entrypoint: worker",
			"  templates:",
			"    - name: \"work\\u0065r\"",
			"      container:",
			"        image: alpine",
			"    - name: worker",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/dupesc.yaml", 1, dupEsc))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, dupEsc, "entrypoint: worker", 12))
		assertT(t, err == nil && len(locs) == 0, "escaped duplicate template must be refused, got %+v", locs)
	})

	t.Run("exact-eof-cursor-without-trailing-newline", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: eof-cursor",
			"  namespace: argo",
			"spec:",
			"  templates:",
			"    - name: broken",
			"      container:",
			"        args: [a, b",
			"        image: alpine",
			"    - name: main",
			"      steps:",
			"        - - name: call",
			"            templateRef:",
			"              name: shared-lib",
			"              template: notify",
		}, "\n") // intentionally no trailing newline
		snap := amust(source.New("file:///ws/eofcur.yaml", 1, doc))
		eofPos := amust(snap.Position(len(doc)))
		q, err := RecoverExternalQuery(ctx, snap, "argo", "", "3.6.0", eofPos, false)
		assertT(t, err == nil && q != nil && q.Select == "template" && q.Template == "notify", "exact EOF cursor must resolve query, got %+v err=%v", q, err)
	})

	t.Run("pre-3.4.6-workflowTemplateRef-resolves-local-onExit", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: pre346",
			"  namespace: argo",
			"spec:",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"  onExit: local-exit",
			"  templates:",
			"    - name: local-exit",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/pre346.yaml", 1, doc))
		locs, err := RecoverLocalDefinitions(ctx, snap, "3.4.5", recPosAt(t, doc, "onExit: local-exit", 8))
		assertT(t, err == nil && len(locs) == 1 && locs[0].Range.Start.Line == recLineOf(t, doc, "- name: local-exit"), "pre-3.4.6 local onExit must resolve, got %+v", locs)
		locs360, err := RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, doc, "onExit: local-exit", 8))
		assertT(t, err == nil && len(locs360) == 0, "3.6.0 workflowTemplateRef onExit must not resolve local template, got %+v", locs360)
	})

	t.Run("complete-doc-failing-projection-never-bypasses-strict-project", func(t *testing.T) {
		dupKeyDoc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: dup-key",
			"  namespace: argo",
			"spec:",
			"  entrypoint: main",
			"  entrypoint: main",
			"  workflowTemplateRef:",
			"    name: shared-lib",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/dupkey.yaml", 1, dupKeyDoc))
		q, err := RecoverExternalQuery(ctx, snap, "argo", "", "3.6.0", recPosAt(t, dupKeyDoc, "name: shared-lib", 6), true)
		assertT(t, err == nil && q == nil, "complete doc failing strict projection must not recover external query, got %+v", q)
	})
}

func extractRecoveryWorkCounters(t *testing.T, logText string) (recoveryCalls, sourceCalls int) {
	t.Helper()
	var rec struct {
		Work struct {
			ParseRecoveryCalls int `json:"parseRecoveryCalls"`
			ParseSourceCalls   int `json:"parseSourceCalls"`
		} `json:"work"`
	}
	for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
		if strings.Contains(line, `"event":"finish"`) {
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("unmarshal worktrace: %v", err)
			}
			return rec.Work.ParseRecoveryCalls, rec.Work.ParseSourceCalls
		}
	}
	t.Fatalf("missing worktrace finish line in %q", logText)
	return 0, 0
}

func TestRecoveryWorktraceParseBudget(t *testing.T) {
	measure := func(t *testing.T, fn func(ctx context.Context)) (int, int) {
		t.Helper()
		var buf bytes.Buffer
		tracer, closeTrace := worktrace.NewEnabled(&buf)
		span := tracer.Begin("request", "recovery", json.RawMessage("1"))
		span.Start()
		fn(WithInvocation(span.Context(context.Background())))
		span.Done()
		span.Finish("delivered")
		closeTrace()
		return extractRecoveryWorkCounters(t, buf.String())
	}

	t.Run("eof-bare-key-after-block-scalar-script-uses-single-recovery-parse", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: bare-key-script",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      script:",
			"        image: alpine",
			"        command: [sh]",
			"        source: |",
			"          if [ -f /tmp/x ]; then echo \"{don't\"; fi",
			"    - name: next",
			"      container:",
			"        image: alpine",
			"        workingDir",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/bare.yaml", 1, doc))
		var syms []M
		recCalls, srcCalls := measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snap, "3.6.0")
		})
		assertT(t, len(syms) == 2, "expected 2 recovered templates, got %+v", syms)
		assertT(t, srcCalls == 1 && recCalls == 1, "bare key EOF must use 1 source + 1 recovery parse (no 6 wasted flow parses), got src=%d rec=%d", srcCalls, recCalls)
	})

	t.Run("eof-nested-flow-depth2-uses-single-recovery-parse", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: flow-d2",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      container:",
			"        image: alpine",
			"        env: [{name: A",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/flow2.yaml", 1, doc))
		var locs []Location
		recCalls, srcCalls := measure(t, func(ctx context.Context) {
			var err error
			locs, err = RecoverLocalDefinitions(ctx, snap, "3.6.0", recPosAt(t, doc, "entrypoint: run", 12))
			assertT(t, err == nil, "err=%v", err)
		})
		assertT(t, len(locs) == 1 && locs[0].Range.Start.Line == recLineOf(t, doc, "- name: run"), "locs=%+v", locs)
		assertT(t, srcCalls == 1 && recCalls == 1, "depth-2 flow EOF must use exact 1 recovery parse, got src=%d rec=%d", srcCalls, recCalls)
	})

	t.Run("eof-multiline-flow-ending-in-plain-word-uses-flow-closer-not-bare-key", func(t *testing.T) {
		doc := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: multi-flow",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      container:",
			"        image: alpine",
			"        args: [",
			"          hello",
		}, "\n")
		snap := amust(source.New("file:///ws/multiflow.yaml", 1, doc))
		var syms []M
		recCalls, _ := measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snap, "3.6.0")
		})
		assertT(t, len(syms) == 1 && syms[0]["name"] == "run", "multiline flow EOF must recover template, got %+v", syms)
		assertT(t, recCalls == 1, "multiline flow EOF must take 1 recovery parse, got %d", recCalls)
	})

	t.Run("unrecoverable-eof-depth3-and-unclosed-quote-do-zero-recovery-parses", func(t *testing.T) {
		depth3 := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: d3\nspec:\n  entrypoint: run\n  templates:\n    - name: run\n      container:\n        args: [[[a\n"
		snapD3 := amust(source.New("file:///ws/d3.yaml", 1, depth3))
		recCalls, _ := measure(t, func(ctx context.Context) {
			syms := DocumentSymbols(ctx, snapD3, "3.6.0")
			assertT(t, len(syms) == 0, "depth 3 must refuse, got %+v", syms)
		})
		assertT(t, recCalls == 0, "depth-3 flow must do 0 recovery parses, got %d", recCalls)

		unclosedQuote := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: q\nspec:\n  entrypoint: run\n  templates:\n    - name: run\n      container:\n        image: \"alpine\n"
		snapQ := amust(source.New("file:///ws/q.yaml", 1, unclosedQuote))
		recCalls, _ = measure(t, func(ctx context.Context) {
			syms := DocumentSymbols(ctx, snapQ, "3.6.0")
			assertT(t, len(syms) == 0, "unclosed quote must refuse, got %+v", syms)
		})
		assertT(t, recCalls == 0, "unclosed quote must do 0 recovery parses, got %d", recCalls)
	})

	t.Run("quoted-keys-in-damaged-doc-still-recover-cleanly", func(t *testing.T) {
		doc := strings.Join([]string{
			"\"apiVersion\": argoproj.io/v1alpha1",
			"'kind': Workflow",
			"metadata:",
			"  \"name\": quoted-keys",
			"spec:",
			"  'entrypoint': worker",
			"  \"templates\":",
			"    - 'name': worker",
			"      container:",
			"        image: alpine",
			"        args: [a, b",
			"",
		}, "\n")
		snap := amust(source.New("file:///ws/quotedkeys.yaml", 1, doc))
		syms := DocumentSymbols(context.Background(), snap, "3.6.0")
		assertT(t, len(syms) == 1 && syms[0]["name"] == "worker", "quoted keys must recover symbols, got %+v", syms)
		locs, err := RecoverLocalDefinitions(context.Background(), snap, "3.6.0", recPosAt(t, doc, "'entrypoint': worker", 14))
		assertT(t, err == nil && len(locs) == 1 && locs[0].Range.Start.Line == recLineOf(t, doc, "'name': worker"), "quoted keys must recover def, got %+v", locs)
	})

	t.Run("midfile-closed-depth3-flow-and-plain-scalar-quotes-brackets-and-compact-block-scalars", func(t *testing.T) {
		// 1. Mid-file closed depth-3 flow collections followed by EOF bare key and EOF unclosed flow.
		depth3Closed := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: nested-flow",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      container:",
			"        image: alpine",
			"        env: [{name: A, valueFrom: {configMapKeyRef: {name: cm, key: k}}}]",
			"        workingDir",
			"",
		}, "\n")
		snapD3Closed := amust(source.New("file:///ws/d3closed.yaml", 1, depth3Closed))
		var syms []M
		recCalls, _ := measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snapD3Closed, "3.6.0")
		})
		assertT(t, len(syms) == 1 && syms[0]["name"] == "run" && recCalls == 1, "closed depth-3 flow + bare key must recover in 1 parse, syms=%+v rec=%d", syms, recCalls)

		// 2. Plain scalars containing Argo {{=...[0]}}, unmatched quotes, and unmatched/mismatched brackets.
		plainTricky := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: plain-tricky",
			"  annotations:",
			"    note: say \"hello",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      container:",
			"        image: my-repo/app:{{=inputs.parameters.tags[0]}}",
			"        args:",
			"          - echo [unclosed",
			"          - echo {a]",
			"        command: [echo \"hi, bye]",
			"        workingDir",
			"",
		}, "\n")
		snapPlain := amust(source.New("file:///ws/plaintricky.yaml", 1, plainTricky))
		recCalls, _ = measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snapPlain, "3.6.0")
		})
		assertT(t, len(syms) == 1 && syms[0]["name"] == "run" && recCalls == 1, "plain scalar quotes/brackets/expr must recover in 1 parse, syms=%+v rec=%d", syms, recCalls)

		// 3. Compact sequence mapping block scalar (- key: |2 and empty - key: |) followed by sibling keys and EOF unclosed flow.
		compactExplicit := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: compact-block-scalar",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      inputs:",
			"        parameters:",
			"          - description: |2",
			"              hello [not-a-flow",
			"            name: p1",
			"            enum: [a, b",
			"",
		}, "\n")
		snapCompact1 := amust(source.New("file:///ws/compact1.yaml", 1, compactExplicit))
		recCalls, _ = measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snapCompact1, "3.6.0")
		})
		assertT(t, len(syms) == 2 && recCalls == 1, "compact - key: |2 must not swallow sibling enum: [a, b, syms=%+v rec=%d", syms, recCalls)

		compactEmpty := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: compact-block-empty",
			"spec:",
			"  entrypoint: run",
			"  templates:",
			"    - name: run",
			"      inputs:",
			"        parameters:",
			"          - description: |",
			"            name: p1",
			"            enum: [a, b",
			"",
		}, "\n")
		snapCompact2 := amust(source.New("file:///ws/compact2.yaml", 1, compactEmpty))
		recCalls, _ = measure(t, func(ctx context.Context) {
			syms = DocumentSymbols(ctx, snapCompact2, "3.6.0")
		})
		assertT(t, len(syms) == 2 && recCalls == 1, "compact empty - key: | must not swallow sibling enum: [a, b, syms=%+v rec=%d", syms, recCalls)
	})
}

func makeLargeDamagedWorkflow(templates int, tail string) string {
	var b strings.Builder
	b.WriteString("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: large-wf\n  namespace: argo\nspec:\n  entrypoint: tmpl-0\n  templates:\n")
	for i := range templates {
		fmt.Fprintf(&b, "    - name: tmpl-%d\n      inputs:\n        parameters:\n          - name: p-%d\n      container:\n        image: alpine\n        args: [\"echo\", \"{{inputs.parameters.p-%d}}\"]\n", i, i, i)
	}
	b.WriteString(tail)
	return b.String()
}

func BenchmarkDamagedRecovery(b *testing.B) {
	bareText := makeLargeDamagedWorkflow(200, "    - name: tail\n      container:\n        image: alpine\n        workingDir\n")
	bareSnap := amust(source.New("file:///bench/bare.yaml", 1, bareText))
	barePos := amust(bareSnap.Position(strings.Index(bareText, "entrypoint: tmpl-0") + 12))

	flow2Text := makeLargeDamagedWorkflow(200, "    - name: tail\n      container:\n        image: alpine\n        env: [{name: X\n")
	flow2Snap := amust(source.New("file:///bench/flow2.yaml", 1, flow2Text))

	midText := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: large-mid\nspec:\n  entrypoint: tmpl-0\n  templates:\n    - name: broken\n      container:\n        args: [a, b\n        image: alpine\n" +
		strings.TrimPrefix(makeLargeDamagedWorkflow(200, ""), "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: large-wf\n  namespace: argo\nspec:\n  entrypoint: tmpl-0\n  templates:\n")
	midSnap := amust(source.New("file:///bench/mid.yaml", 1, midText))

	b.Run("DocumentSymbols/eof-bare-key-200t", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			syms := DocumentSymbols(WithInvocation(context.Background()), bareSnap, "3.6.0")
			if len(syms) < 400 {
				b.Fatalf("unexpected symbol count %d", len(syms))
			}
		}
	})
	b.Run("DocumentSymbols/eof-flow-depth2-200t", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			syms := DocumentSymbols(WithInvocation(context.Background()), flow2Snap, "3.6.0")
			if len(syms) < 400 {
				b.Fatalf("unexpected symbol count %d", len(syms))
			}
		}
	})
	b.Run("DocumentSymbols/midfile-200t", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			syms := DocumentSymbols(WithInvocation(context.Background()), midSnap, "3.6.0")
			if len(syms) < 400 {
				b.Fatalf("unexpected symbol count %d", len(syms))
			}
		}
	})
	b.Run("RecoverLocalDefinitions/eof-bare-key-200t", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			locs, err := RecoverLocalDefinitions(WithInvocation(context.Background()), bareSnap, "3.6.0", barePos)
			if err != nil || len(locs) != 1 {
				b.Fatalf("unexpected result locs=%+v err=%v", locs, err)
			}
		}
	})
}
