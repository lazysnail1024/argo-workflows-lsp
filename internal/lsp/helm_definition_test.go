package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func helmPosAt(t *testing.T, text, needle string, delta int) analysis.Position {
	t.Helper()
	idx := strings.Index(text, needle)
	assertL(t, idx >= 0, "needle %q not found", needle)
	snap := lmust(source.New("file:///pos.yaml", 1, text))
	pos := lmust(snap.Position(idx + delta))
	return analysis.Position{Line: pos.Line, Character: pos.UTF16Column}
}

func runHelmDefinition(t *testing.T, s *session, ctx context.Context, uri string, pos analysis.Position) []analysis.Location {
	t.Helper()
	var out bytes.Buffer
	worker := *s
	worker.out = &out
	worker.ctx = ctx
	worker.method = "textDocument/definition"
	worker.focus = uri
	worker.proofs = nil
	params := lmust(json.Marshal(M{
		"textDocument": M{"uri": uri},
		"position":     M{"line": pos.Line, "character": pos.Character},
	}))
	handled, err := worker.helmQuery(message{ID: json.RawMessage("1"), Method: "textDocument/definition", Params: params})
	assertL(t, handled && err == nil, "helmQuery failed: handled=%v err=%v", handled, err)
	raw := out.Bytes()
	idx := bytes.Index(raw, []byte("\r\n\r\n"))
	assertL(t, idx >= 0, "missing LSP response framing: %q", string(raw))
	var resp struct {
		Result []analysis.Location `json:"result"`
		Error  any                 `json:"error"`
	}
	okL(t, json.Unmarshal(raw[idx+4:], &resp))
	assertL(t, resp.Error == nil, "unexpected RPC error: %v", resp.Error)
	if worker.catalog != nil && len(worker.proofs) > 0 {
		assertL(t, worker.catalog.valid(worker.proofs), "helmQuery proofs invalidated unexpectedly")
	}
	return resp.Result
}

func indexDiskFile(t *testing.T, c *catalog, uri string) {
	t.Helper()
	c.locked(func() { c.diskEvent(source.URI(uri), false) })
	drainCatalog(t, c)
}

func TestHelmDefinitionResolvesChartLocalAndWorkspaceExternalTargets(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")

	// Platform base outside the business chart.
	extWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: platform-common",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: notify",
		"      inputs:",
		"        parameters:",
		"          - name: channel",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	extCWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: ClusterWorkflowTemplate",
		"metadata:",
		"  name: cluster-global",
		"spec:",
		"  entrypoint: audit",
		"  templates:",
		"    - name: audit",
		"      container:",
		"        image: alpine",
		"",
	}, "\n")
	_, extWTURI := writeURIL(t, root, "platform/common.yaml", extWT)
	_, extCWTURI := writeURIL(t, root, "platform/cluster.yaml", extCWT)
	indexDiskFile(t, c, extWTURI)
	indexDiskFile(t, c, extCWTURI)

	// Business chart without values.yaml, containing a Helm-templated local WorkflowTemplate.
	writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")
	chartWT := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: WorkflowTemplate",
		"metadata:",
		"  name: chart-local-tpl",
		"  namespace: argo",
		"spec:",
		"  templates:",
		"    - name: render",
		"      inputs:",
		"        parameters:",
		"          - name: message",
		"      container:",
		`        image: {{ .Values.image | default "alpine:3.19" | quote }}`,
		`        args: ["{{ ` + "`{{inputs.parameters.message}}`" + ` }}"]`,
		"",
	}, "\n")
	_, chartWTURI := writeURIL(t, root, "charts/biz/templates/local-tpl.yaml", chartWT)

	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		`  name: {{ printf "%s-nightly" .Release.Name | quote }}`,
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  arguments:",
		"    parameters:",
		"      - name: msg",
		`        value: {{ .Values.msg | default "hello" | trunc 32 | trimSuffix "-" | quote }}`,
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: s-local",
		"            template: leaf",
		"        - - name: s-chart",
		"            templateRef:",
		"              name: chart-local-tpl",
		"              template: render",
		"            arguments:",
		"              parameters:",
		"                - name: message",
		`                  value: "{{ ` + "`{{workflow.parameters.msg}}`" + ` }}"`,
		"        - - name: s-ext",
		"            templateRef:",
		"              name: platform-common",
		"              template: notify",
		"            arguments:",
		"              parameters:",
		"                - name: channel",
		`                  value: {{ required "channel required" .Values.channel }}`,
		"        - - name: s-cluster",
		"            templateRef:",
		"              name: cluster-global",
		"              template: audit",
		"              clusterScope: true",
		"    - name: leaf",
		"      container:",
		`        image: {{ include "biz.image" . }}`,
		"",
	}, "\n")
	_, wfURI := writeURIL(t, root, "charts/biz/templates/workflow.yaml", wfText)
	openDocL(t, &s, wfURI, wfText)

	cronText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: CronWorkflow",
		"metadata:",
		`  name: {{ printf "%s-cron" .Release.Name | quote }}`,
		"  namespace: argo",
		"spec:",
		`  schedule: {{ .Values.schedule | default "0 2 * * *" | quote }}`,
		"  workflowSpec:",
		"    workflowTemplateRef:",
		"      name: cluster-global",
		"      clusterScope: true",
		"    entrypoint: audit",
		"",
	}, "\n")
	_, cronURI := writeURIL(t, root, "charts/biz/templates/cronworkflow.yaml", cronText)
	openDocL(t, &s, cronURI, cronText)

	ctx := context.Background()
	// 1. Local template definition inside Workflow.
	locs := runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "template: leaf", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == wfURI && locs[0].Range.Start.Line == 37, "local template jump failed: %+v", locs)

	// 2. Escaped Argo workflow parameter definition inside Workflow.
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "workflow.parameters.msg", 20))
	assertL(t, len(locs) == 1 && locs[0].URI == wfURI && locs[0].Range.Start.Line == 9, "escaped Argo expression jump failed: %+v", locs)

	// 3. Chart-local Helm WorkflowTemplate (resource name + template name + input parameter).
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: chart-local-tpl", 6))
	assertL(t, len(locs) == 1 && locs[0].URI == chartWTURI && locs[0].Range.Start.Line == 3, "chart WT name jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "template: render", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == chartWTURI && locs[0].Range.Start.Line == 7, "chart WT template jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "- name: message", 8))
	assertL(t, len(locs) == 1 && locs[0].URI == chartWTURI && locs[0].Range.Start.Line == 10, "chart WT input param jump failed: %+v", locs)

	// 4. External plain YAML WorkflowTemplate from workspace index.
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: platform-common", 6))
	assertL(t, len(locs) == 1 && locs[0].URI == extWTURI && locs[0].Range.Start.Line == 3, "external WT name jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "template: notify", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == extWTURI && locs[0].Range.Start.Line == 7, "external WT template jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "- name: channel", 8))
	assertL(t, len(locs) == 1 && locs[0].URI == extWTURI && locs[0].Range.Start.Line == 10, "external WT input param jump failed: %+v", locs)

	// 5. External plain YAML ClusterWorkflowTemplate from workspace index (Workflow + CronWorkflow).
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: cluster-global", 6))
	assertL(t, len(locs) == 1 && locs[0].URI == extCWTURI && locs[0].Range.Start.Line == 3, "external CWT name jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "template: audit", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == extCWTURI && locs[0].Range.Start.Line == 7, "external CWT template jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, cronURI, helmPosAt(t, cronText, "name: cluster-global", 6))
	assertL(t, len(locs) == 1 && locs[0].URI == extCWTURI && locs[0].Range.Start.Line == 3, "CronWorkflow external CWT jump failed: %+v", locs)
	locs = runHelmDefinition(t, &s, ctx, cronURI, helmPosAt(t, cronText, "entrypoint: audit", 12))
	assertL(t, len(locs) == 1 && locs[0].URI == extCWTURI && locs[0].Range.Start.Line == 7, "CronWorkflow entrypoint jump failed: %+v", locs)

	// 6. Unsaved editor buffer edit on external WorkflowTemplate moves line number immediately (even before worker drain).
	editedExtWT := "# line 0\n# line 1\n" + extWT
	openDocL(t, &s, extWTURI, editedExtWT)
	locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "template: notify", 10))
	assertL(t, len(locs) == 1 && locs[0].URI == extWTURI && locs[0].Range.Start.Line == 9, "open buffer edit on external WT not respected: %+v", locs)
}

func TestHelmDefinitionSingleFileFaultToleranceAndZeroParsePreFilter(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	writeURIL(t, root, "chart/Chart.yaml", "apiVersion: v2\nname: noisy\nversion: 0.1.0\n")

	// No values.yaml in chart; add _helpers.tpl, complex if/range templates, dynamic ConfigMap & Argo CD Application,
	// broken YAML, and an unsafe WorkflowTemplate with dynamic metadata.name.
	writeURIL(t, root, "chart/templates/_helpers.tpl", `{{- define "noisy.fullname" -}}{{ .Release.Name }}{{- end -}}`+"\n")
	writeURIL(t, root, "chart/templates/complex-if-range.yaml", "{{ if .Values.enabled }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-cm\ndata:\n  {{- range $k, $v := .Values.data }}\n  {{ $k }}: {{ $v }}\n  {{- end }}\n{{ end }}\n")
	writeURIL(t, root, "chart/templates/complex-wt-guarded.yaml", "{{ if .Values.includeExtra }}\napiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: guarded\n  namespace: argo\nspec: {templates: []}\n{{ end }}\n")
	writeURIL(t, root, "chart/templates/configmap.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ printf \"%s-cfg\" .Release.Name | quote }}\n  namespace: {{ .Release.Namespace }}\ndata:\n  note: mentions WorkflowTemplate in plain data\n")
	writeURIL(t, root, "chart/templates/argocd-app.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Values.appName }}\n  namespace: {{ .Values.argocdNamespace }}\nspec:\n  ignoreDifferences:\n    - kind: WorkflowTemplate\n")
	writeURIL(t, root, "chart/templates/dynamic-target-wt.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: {{ .Values.dynamicName }}\n  namespace: argo\nspec:\n  templates:\n    - name: bad\n      container: {image: alpine}\n")
	writeURIL(t, root, "chart/templates/deployment.yaml", "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: {{ .Release.Name }}-web\n")
	writeURIL(t, root, "chart/templates/service.yaml", "apiVersion: v1\nkind: Service\nmetadata:\n  name: {{ .Release.Name }}-svc\n")

	// Valid chart-local WorkflowTemplate and valid external WorkflowTemplate.
	goodWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: good-local\n  namespace: argo\nspec:\n  templates:\n    - name: run\n      container:\n        image: {{ .Values.image | default \"alpine\" }}\n"
	_, goodWTURI := writeURIL(t, root, "chart/templates/good-local.yaml", goodWT)
	extWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: good-ext\n  namespace: argo\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
	_, extWTURI := writeURIL(t, root, "shared/good-ext.yaml", extWT)
	indexDiskFile(t, c, extWTURI)

	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		`  name: {{ printf "%s-nightly" .Release.Name | quote }}`,
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: a",
		"            templateRef: {name: good-local, template: run}",
		"        - - name: b",
		"            templateRef: {name: good-ext, template: run}",
		"",
	}, "\n")
	_, wfURI := writeURIL(t, root, "chart/templates/workflow.yaml", wfText)
	openDocL(t, &s, wfURI, wfText)

	// Verify values.yaml is absent.
	_, statErr := os.Stat(filepath.Join(root, "chart", "values.yaml"))
	assertL(t, os.IsNotExist(statErr), "expected no values.yaml in chart")

	// Capture worktrace to confirm non-WorkflowTemplate files (complex-if-range, deployment, service) are skipped before YAML parsing.
	var traceBuf bytes.Buffer
	tracer, closeTrace := worktrace.NewEnabled(&traceBuf)
	span := tracer.Begin("request", "textDocument/definition", json.RawMessage("1"))
	span.Start()
	ctx := span.Context(context.Background())

	locsLocal := runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: good-local", 6))
	locsExt := runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: good-ext", 6))
	span.Done()
	span.Finish("delivered")
	closeTrace()

	assertL(t, len(locsLocal) == 1 && locsLocal[0].URI == goodWTURI, "sibling faults broke local WT jump: %+v", locsLocal)
	assertL(t, len(locsExt) == 1 && locsExt[0].URI == extWTURI, "sibling faults broke external WT jump: %+v", locsExt)

	// Confirm pre-filter skips deployment.yaml, service.yaml, complex-if-range.yaml (no WorkflowTemplate text).
	// For each runHelmDefinition call, ParseHelmCalls only parses:
	// - caller (Project + callerView = 2)
	// - configmap (Project + view = 2, because it explicitly mentions WorkflowTemplate)
	// - argocd-app (Project + view = 2, mentions WorkflowTemplate)
	// - dynamic-target-wt (Project + view = 2, mentions WorkflowTemplate)
	// - good-local (Project + view = 2, mentions WorkflowTemplate)
	// complex-wt-guarded fails Project before yamlview.Parse (0).
	// deployment.yaml, service.yaml, complex-if-range.yaml are skipped by pre-filter (0).
	// Total per call = 10, across 2 calls = 20. Add 20 extra ConfigMaps without "WorkflowTemplate" and confirm count stays unchanged!
	firstCalls := extractParseHelmCalls(t, traceBuf.String())
	for i := range 20 {
		writeURIL(t, root, "chart/templates/extra-cm-"+string(rune('a'+i))+".yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-extra\n")
	}
	var traceBuf2 bytes.Buffer
	tracer2, closeTrace2 := worktrace.NewEnabled(&traceBuf2)
	span2 := tracer2.Begin("request", "textDocument/definition", json.RawMessage("2"))
	span2.Start()
	ctx2 := span2.Context(context.Background())
	locsLocal2 := runHelmDefinition(t, &s, ctx2, wfURI, helmPosAt(t, wfText, "name: good-local", 6))
	locsExt2 := runHelmDefinition(t, &s, ctx2, wfURI, helmPosAt(t, wfText, "name: good-ext", 6))
	span2.Done()
	span2.Finish("delivered")
	closeTrace2()
	assertL(t, len(locsLocal2) == 1 && len(locsExt2) == 1, "extra ConfigMaps affected results")
	secondCalls := extractParseHelmCalls(t, traceBuf2.String())
	assertL(t, secondCalls == firstCalls, "pre-filter failed to skip non-WorkflowTemplate files: before=%d after=%d", firstCalls, secondCalls)
}

func extractParseHelmCalls(t *testing.T, logText string) int {
	t.Helper()
	var rec struct {
		Work struct {
			ParseHelmCalls int `json:"parseHelmCalls"`
		} `json:"work"`
	}
	for _, line := range strings.Split(strings.TrimSpace(logText), "\n") {
		if strings.Contains(line, `"event":"finish"`) {
			okL(t, json.Unmarshal([]byte(line), &rec))
			return rec.Work.ParseHelmCalls
		}
	}
	t.Fatalf("missing worktrace finish summary in %q", logText)
	return 0
}

func TestHelmDefinitionBoundariesScopesNamespacesAndDedup(t *testing.T) {
	t.Run("dynamic-refs-scope-isolation-and-missing-namespace", func(t *testing.T) {
		cfg := strings.Join([]string{
			"schemaVersion: 1",
			"targetVersion: '3.6.0'",
			"scopes:",
			"  - name: team-a",
			"    include: ['team-a/**']",
			"  - name: team-b",
			"    include: ['team-b/**']",
			"",
		}, "\n")
		c, root, s := newReadyCatalog(t, cfg)

		// External templates in team-a and team-b.
		wtA := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: shared-tpl\n  namespace: argo\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
		wtB := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: other-scope-tpl\n  namespace: argo\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
		cwtA := "apiVersion: argoproj.io/v1alpha1\nkind: ClusterWorkflowTemplate\nmetadata:\n  name: cluster-a\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
		_, wtAURI := writeURIL(t, root, "team-a/platform/shared.yaml", wtA)
		_, wtBURI := writeURIL(t, root, "team-b/platform/other.yaml", wtB)
		_, cwtAURI := writeURIL(t, root, "team-a/platform/cluster.yaml", cwtA)
		indexDiskFile(t, c, wtAURI)
		indexDiskFile(t, c, wtBURI)
		indexDiskFile(t, c, cwtAURI)

		writeURIL(t, root, "team-a/chart/Chart.yaml", "apiVersion: v2\nname: app\nversion: 0.1.0\n")

		// Workflow with namespace: argo referencing: dynamic ref, same-scope ref, different-scope ref.
		wfWithNS := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			`  name: {{ .Release.Name | quote }}`,
			"  namespace: argo",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: dyn",
			"            templateRef:",
			"              name: {{ .Values.tpl }}",
			"              template: run",
			"        - - name: same-scope",
			"            templateRef:",
			"              name: shared-tpl",
			"              template: run",
			"        - - name: other-scope",
			"            templateRef:",
			"              name: other-scope-tpl",
			"              template: run",
			"",
		}, "\n")
		_, wfNSURI := writeURIL(t, root, "team-a/chart/templates/wf-ns.yaml", wfWithNS)
		openDocL(t, &s, wfNSURI, wfWithNS)

		ctx := context.Background()
		// Dynamic templateRef.name must not resolve.
		assertL(t, len(runHelmDefinition(t, &s, ctx, wfNSURI, helmPosAt(t, wfWithNS, "name: {{ .Values.tpl }}", 8))) == 0, "dynamic templateRef.name resolved")
		// Same-scope WorkflowTemplate resolves.
		locs := runHelmDefinition(t, &s, ctx, wfNSURI, helmPosAt(t, wfWithNS, "name: shared-tpl", 6))
		assertL(t, len(locs) == 1 && locs[0].URI == wtAURI, "same-scope WT failed: %+v", locs)
		// Different-scope WorkflowTemplate must not resolve.
		assertL(t, len(runHelmDefinition(t, &s, ctx, wfNSURI, helmPosAt(t, wfWithNS, "name: other-scope-tpl", 6))) == 0, "cross-scope WT leaked across scopes")

		// Workflow without metadata.namespace and without defaultNamespace:
		// namespace-scoped WorkflowTemplate must NOT resolve, while clusterScope: true ClusterWorkflowTemplate MUST resolve.
		wfNoNS := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			`  name: {{ .Release.Name | quote }}`,
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: ns-bound",
			"            templateRef:",
			"              name: shared-tpl",
			"              template: run",
			"        - - name: cluster-bound",
			"            templateRef:",
			"              name: cluster-a",
			"              template: run",
			"              clusterScope: true",
			"",
		}, "\n")
		_, wfNoNSURI := writeURIL(t, root, "team-a/chart/templates/wf-nons.yaml", wfNoNS)
		openDocL(t, &s, wfNoNSURI, wfNoNS)

		assertL(t, len(runHelmDefinition(t, &s, ctx, wfNoNSURI, helmPosAt(t, wfNoNS, "name: shared-tpl", 6))) == 0, "unbound namespace resolved WorkflowTemplate without defaultNamespace")
		locs = runHelmDefinition(t, &s, ctx, wfNoNSURI, helmPosAt(t, wfNoNS, "name: cluster-a", 6))
		assertL(t, len(locs) == 1 && locs[0].URI == cwtAURI, "clusterScope: true failed without caller namespace: %+v", locs)
	})

	t.Run("defaultNamespace-and-dedup-chart-first", func(t *testing.T) {
		c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\ndefaultNamespace: argo\n")
		writeURIL(t, root, "chart/Chart.yaml", "apiVersion: v2\nname: dup\nversion: 0.1.0\n")

		// Plain YAML WorkflowTemplate inside chart/templates/ (present in BOTH WalkDir and catalog index).
		chartPlain := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: plain-in-chart\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
		_, chartPlainURI := writeURIL(t, root, "chart/templates/plain.yaml", chartPlain)
		indexDiskFile(t, c, chartPlainURI)

		// Same-name WorkflowTemplate in both chart/templates/ and external a-platform/ (alphabetically before chart/).
		sharedDef := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: shadowed\nspec:\n  templates:\n    - name: run\n      container:\n        image: alpine\n"
		chartShadowed := strings.Replace(sharedDef, "image: alpine", "image: {{ .Values.image | default \"alpine\" }}", 1)
		_, chartShadowedURI := writeURIL(t, root, "chart/templates/shadowed.yaml", chartShadowed)
		_, extShadowedURI := writeURIL(t, root, "a-platform/shadowed.yaml", sharedDef)
		indexDiskFile(t, c, extShadowedURI)

		// Caller omits metadata.namespace and relies on defaultNamespace: argo.
		wfText := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			`  name: {{ printf "%s-job" .Release.Name | quote }}`,
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: one",
			"            templateRef: {name: plain-in-chart, template: run}",
			"        - - name: two",
			"            templateRef: {name: shadowed, template: run}",
			"",
		}, "\n")
		_, wfURI := writeURIL(t, root, "chart/templates/workflow.yaml", wfText)
		openDocL(t, &s, wfURI, wfText)

		ctx := context.Background()
		// Plain YAML inside chart must be deduplicated (returned exactly once).
		locs := runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: plain-in-chart", 6))
		assertL(t, len(locs) == 1 && locs[0].URI == chartPlainURI, "expected deduplicated single hit for plain chart WT, got %+v", locs)

		// Same-name target in chart/ and external a-platform/: chart hit must come first, no duplicates.
		locs = runHelmDefinition(t, &s, ctx, wfURI, helmPosAt(t, wfText, "name: shadowed", 6))
		assertL(t, len(locs) == 2 && locs[0].URI == chartShadowedURI && locs[1].URI == extShadowedURI, "expected chart hit first then external hit, got %+v", locs)
	})

	t.Run("non-definition-methods-remain-gated", func(t *testing.T) {
		_, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "chart/Chart.yaml", "apiVersion: v2\nname: gated\nversion: 0.1.0\n")
		wfText := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Release.Name | quote }}\n  namespace: argo\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		_, wfURI := writeURIL(t, root, "chart/templates/workflow.yaml", wfText)
		openDocL(t, &s, wfURI, wfText)
		pos := helmPosAt(t, wfText, "entrypoint: main", 12)
		for _, method := range []string{"textDocument/references", "textDocument/prepareRename", "textDocument/rename"} {
			var out bytes.Buffer
			w := s
			w.out = &out
			w.ctx = context.Background()
			params := lmust(json.Marshal(M{
				"textDocument": M{"uri": wfURI},
				"position":     M{"line": pos.Line, "character": pos.Character},
				"newName":      "renamed",
			}))
			handled, err := w.helmQuery(message{ID: json.RawMessage("1"), Method: method, Params: params})
			assertL(t, handled && err == nil, "%s not gated: handled=%v err=%v", method, handled, err)
			assertL(t, strings.Contains(out.String(), `"result":null`), "%s expected null result, got %s", method, out.String())
		}
	})
}
