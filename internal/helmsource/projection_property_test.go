package helmsource

import (
	"context"
	"strings"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

func checkProjectionInvariants(t *testing.T, input string) {
	t.Helper()
	snap, err := source.New("file:///chart/templates/wf.yaml", 1, input)
	if err != nil {
		return
	}
	ctx := context.Background()
	projected, safe := Project(ctx, snap)
	if idSnap, idOK := Identity(snap); idOK {
		if len(idSnap.Text()) != len(input) {
			t.Fatalf("Identity changed byte length: got %d want %d", len(idSnap.Text()), len(input))
		}
		for i := range len(input) {
			if (input[i] == '\n') != (idSnap.Text()[i] == '\n') {
				t.Fatalf("Identity altered newline at byte %d", i)
			}
		}
	}
	if !safe {
		return
	}
	out := projected.Text()
	// 1. Exact byte length preservation.
	if len(out) != len(input) {
		t.Fatalf("Project changed byte length: got %d want %d\ninput=%q\nout=%q", len(out), len(input), input, out)
	}
	// 2. Exact newline position preservation (preserves all line/col coordinates).
	for i := range len(input) {
		if (input[i] == '\n') != (out[i] == '\n') {
			t.Fatalf("Project altered newline at byte %d\ninput=%q\nout=%q", i, input, out)
		}
	}
	// 3. Bytes outside Helm action spans must be completely untouched.
	aa, ok := actions(input)
	if !ok {
		t.Fatalf("Project returned safe=true on unparseable actions: %q", input)
	}
	inAction := make([]bool, len(input))
	for _, a := range aa {
		if !argo(a.body) {
			for i := a.start; i < a.end; i++ {
				inAction[i] = true
			}
		}
	}
	for i := range len(input) {
		if !inAction[i] && out[i] != input[i] {
			t.Fatalf("Project mutated byte %d outside Helm action span: got %q want %q", i, out[i], input[i])
		}
	}
	// 4. Projected output must parse cleanly with every YAML document complete.
	view, err := yamlview.Parse(ctx, projected)
	if err != nil {
		t.Fatalf("yamlview.Parse failed on safe projected output: %v\nout=%q", err, out)
	}
	for idx, doc := range view.Documents() {
		if !doc.Complete() {
			t.Fatalf("projected document %d is incomplete despite safe=true\nout=%q", idx, out)
		}
	}
}

func TestDifferentialHelmProjectProperties(t *testing.T) {
	mustReject := []struct {
		name string
		yaml string
	}{
		{
			name: "structural if block",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n{{- if .Values.enabled }}\nmetadata:\n  name: demo\n{{- end }}\n",
		},
		{
			name: "structural range loop",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nspec:\n  templates:\n{{- range .Values.items }}\n    - name: {{ . }}\n{{- end }}\n",
		},
		{
			name: "structural toYaml emitter",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  labels: {{ toYaml .Values.labels }}\n",
		},
		{
			name: "mapping key Helm action",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  labels:\n    {{ .Values.labelKey }}: fixed\n",
		},
		{
			name: "multiline Helm action",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Values.name |\n    default \"demo\" }}\n",
		},
		{
			name: "non-ASCII byte in Helm action",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Values.name | default \"\u00e9\" }}\n",
		},
		{
			name: "unclosed template delimiter",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Values.name\n",
		},
		{
			name: "short action cannot fit placeholder",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{.}}\n",
		},
	}
	for _, tc := range mustReject {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			snap, err := source.New("file:///chart/templates/wf.yaml", 1, tc.yaml)
			if err != nil {
				t.Fatalf("source.New: %v", err)
			}
			if _, safe := Project(context.Background(), snap); safe {
				t.Fatalf("expected Project to reject %s, but got safe=true", tc.name)
			}
		})
	}

	mustAccept := []struct {
		name string
		yaml string
	}{
		{
			name: "scalar value action with default and quote",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Values.name | default \"demo\" | quote }}\n",
		},
		{
			name: "scalar action with suffix",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Release.Name }}-wf\n",
		},
		{
			name: "quoted Helm action plus Argo template tag",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nspec:\n  templates:\n    - name: main\n      container:\n        image: '{{ .Values.image | default \"alpine\" }}'\n        args: [\"{{inputs.parameters.msg}}\"]\n",
		},
		{
			name: "sequence element scalar action",
			yaml: "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nspec:\n  templates:\n    - name: main\n      container:\n        image: alpine\n        args:\n          - {{ .Values.arg1 | quote }}\n",
		},
	}
	for _, tc := range mustAccept {
		t.Run("accept/"+tc.name, func(t *testing.T) {
			snap, err := source.New("file:///chart/templates/wf.yaml", 1, tc.yaml)
			if err != nil {
				t.Fatalf("source.New: %v", err)
			}
			projected, safe := Project(context.Background(), snap)
			if !safe {
				t.Fatalf("expected Project to accept %s", tc.name)
			}
			checkProjectionInvariants(t, tc.yaml)
			// Verify Argo template tags are preserved verbatim.
			if strings.Contains(tc.yaml, "{{inputs.parameters.msg}}") && !strings.Contains(projected.Text(), "{{inputs.parameters.msg}}") {
				t.Fatalf("Project corrupted Argo tag in %s: %q", tc.name, projected.Text())
			}
		})
	}
}

func FuzzHelmProjectSafety(f *testing.F) {
	seeds := []string{
		"apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: {{ .Release.Name }}-wf\n",
		"apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  labels:\n    {{ .Values.key }}: val\n",
		"apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n{{- if .Values.x }}\nmetadata:\n  name: a\n{{- end }}\n",
		"a: \"{{ `{{inputs.parameters.x}}` }}\"\n",
		"a: {{ .Values.x | default \"y\" }}\n",
		"a: {{ toYaml .Values.x }}\n",
		"a: {{ .Values.x\n}}\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if len(input) > 4096 {
			return
		}
		checkProjectionInvariants(t, input)
	})
}
