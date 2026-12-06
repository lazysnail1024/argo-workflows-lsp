package helmsource

import (
	"context"
	"strings"
	"testing"

	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

func TestProjectAllowsSingleLineScalarFunctionsAndPreservesLayout(t *testing.T) {
	text := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		`  name: {{ printf "%s-nightly" .Release.Name | quote }}`,
		`  generateName: {{ .Release.Name | trunc 63 | trimSuffix "-" }}-`,
		"  namespace: argo",
		"  labels:",
		`    app: {{ include "mychart.fullname" . | trunc 63 | trimSuffix "-" | quote }}`,
		`    env: {{ .Values.env | default "prod" }}`,
		`    owner: {{ required "owner is required" .Values.owner }}`,
		`    tag: {{- .Values.tag | default "v1" | quote -}}`,
		`    rootRef: {{ $.Values.rootVal }}`,
		"spec:",
		"  entrypoint: main",
		"  arguments:",
		"    parameters:",
		"      - name: message",
		`        value: {{ printf "%s:%s" .Values.repo (.Values.tag | default .Chart.AppVersion) }}`,
		"  templates:",
		"    - name: main",
		"      inputs:",
		"        parameters:",
		"          - name: message",
		"      container:",
		`        image: {{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}`,
		`        command: [echo]`,
		`        args:`,
		`          - "{{ ` + "`{{inputs.parameters.message}}`" + ` }}"`,
		`          - "{{ ` + "`{{=inputs.parameters.message}}`" + ` }}"`,
		`          - '{{ .Values.prefix | default "hi" }}-{{ .Values.suffix }}'`,
		"",
	}, "\n")

	snap, err := source.New("file:///chart/templates/workflow.yaml", 1, text)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	if !HasActions(text) {
		t.Fatal("expected HasActions to be true")
	}
	proj, ok := Project(context.Background(), snap)
	if !ok {
		t.Fatal("expected Project to accept single-line scalar functions and pipelines")
	}
	got := proj.Text()
	if len(got) != len(text) {
		t.Fatalf("byte length changed: got %d want %d", len(got), len(text))
	}
	origLines := strings.Split(text, "\n")
	projLines := strings.Split(got, "\n")
	if len(projLines) != len(origLines) {
		t.Fatalf("line count changed: got %d want %d", len(projLines), len(origLines))
	}
	for i := range origLines {
		if len(projLines[i]) != len(origLines[i]) {
			t.Fatalf("line %d length changed: got %d want %d (%q -> %q)", i+1, len(projLines[i]), len(origLines[i]), origLines[i], projLines[i])
		}
	}

	// Escaped Argo expressions must keep their exact byte offsets.
	for _, needle := range []string{"{{inputs.parameters.message}}", "{{=inputs.parameters.message}}"} {
		wantIdx := strings.Index(text, needle)
		gotIdx := strings.Index(got, needle)
		if wantIdx < 0 || gotIdx != wantIdx {
			t.Fatalf("escaped Argo expression %q offset changed: got %d want %d", needle, gotIdx, wantIdx)
		}
	}

	// Projected YAML must parse cleanly and retain dynamic markers on projected scalar fields.
	view, err := yamlview.Parse(context.Background(), proj)
	if err != nil {
		t.Fatalf("yamlview.Parse(projected): %v", err)
	}
	if len(view.Documents()) != 1 || !view.Documents()[0].Complete() {
		t.Fatalf("expected 1 complete projected YAML document")
	}
}

func TestProjectRejectsForbiddenConstructs(t *testing.T) {
	base := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\n  namespace: argo\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container:\n        image: alpine\n"
	cases := []struct {
		name string
		text string
	}{
		{
			name: "multiline-action",
			text: strings.Replace(base, "image: alpine", "image: {{\n          .Values.image\n        }}", 1),
		},
		{
			name: "if-control-flow-block",
			text: "{{ if .Values.enabled }}\n" + base + "{{ end }}\n",
		},
		{
			name: "if-control-flow-inline",
			text: strings.Replace(base, "image: alpine", "image: {{ if .Values.prod }}prod:1{{ else }}dev:1{{ end }}", 1),
		},
		{
			name: "range-control-flow",
			text: base + "{{ range .Values.extra }}\n{{ end }}\n",
		},
		{
			name: "with-control-flow",
			text: base + "{{ with .Values.extra }}\n{{ end }}\n",
		},
		{
			name: "toYaml-with-nindent",
			text: base + "        resources: {{ toYaml .Values.resources | nindent 10 }}\n",
		},
		{
			name: "toYaml-alone",
			text: base + "        resources: {{ toYaml .Values.resources }}\n",
		},
		{
			name: "include-with-nindent",
			text: strings.Replace(base, "namespace: argo", "namespace: argo\n  labels: {{ include \"mychart.labels\" . | nindent 4 }}", 1),
		},
		{
			name: "include-with-indent",
			text: strings.Replace(base, "namespace: argo", "namespace: argo\n  labels: {{ include \"mychart.labels\" . | indent 4 }}", 1),
		},
		{
			name: "include-standalone-line",
			text: strings.Replace(base, "namespace: argo", "namespace: argo\n  labels:\n    {{ include \"mychart.labels\" . }}", 1),
		},
		{
			name: "tpl-function",
			text: strings.Replace(base, "image: alpine", "image: {{ tpl .Values.image . }}", 1),
		},
		{
			name: "dynamic-mapping-key",
			text: strings.Replace(base, "namespace: argo", "namespace: argo\n  labels:\n    {{ .Values.labelKey }}: val", 1),
		},
		{
			name: "dynamic-sequence-mapping-key",
			text: base + "        env:\n          - {{ .Values.key }}: val\n",
		},
		{
			name: "dynamic-flow-mapping-key",
			text: strings.Replace(base, "namespace: argo", "namespace: argo\n  labels: { {{ .Values.k }}: val }", 1),
		},
		{
			name: "variable-declaration",
			text: strings.Replace(base, "image: alpine", "image: {{ $img := .Values.image }}", 1),
		},
		{
			name: "template-comment",
			text: strings.Replace(base, "image: alpine", "image: {{/* comment */}}", 1),
		},
		{
			name: "bare-dot-value",
			text: strings.Replace(base, "image: alpine", "image: {{ . }}", 1),
		},
		{
			name: "bare-values-map",
			text: strings.Replace(base, "image: alpine", "image: {{ .Values }}", 1),
		},
		{
			name: "files-root-rejected",
			text: strings.Replace(base, "image: alpine", `image: {{ .Files.Get "image.txt" }}`, 1),
		},
		{
			name: "template-action-rejected",
			text: strings.Replace(base, "image: alpine", `image: {{ template "mychart.image" . }}`, 1),
		},
		{
			name: "unclosed-action",
			text: strings.Replace(base, "image: alpine", "image: {{ .Values.image", 1),
		},
		{
			name: "printf-embedded-newline",
			text: strings.Replace(base, "image: alpine", `image: {{ printf "%s\n%s" .Values.a .Values.b }}`, 1),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := source.New("file:///chart/templates/wf.yaml", 1, tc.text)
			if err != nil {
				t.Fatalf("source.New: %v", err)
			}
			if _, ok := Project(context.Background(), snap); ok {
				t.Fatalf("expected Project to reject %s", tc.name)
			}
		})
	}
}

func TestProjectMarksDynamicFieldsWithBraces(t *testing.T) {
	text := strings.Join([]string{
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
		"        - - name: call",
		"            templateRef:",
		`              name: {{ .Values.tpl | default "lib" }}`,
		"              template: {{ .Values.step }}",
		"",
	}, "\n")
	snap, err := source.New("file:///chart/templates/wf.yaml", 1, text)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	proj, ok := Project(context.Background(), snap)
	if !ok {
		t.Fatal("expected Project to succeed")
	}
	for _, line := range strings.Split(proj.Text(), "\n") {
		if strings.Contains(line, "template:") && !strings.Contains(line, "{{") {
			t.Fatalf("expected dynamic templateRef.template to retain {{ marker, got %q", line)
		}
		if strings.HasPrefix(strings.TrimSpace(line), "name:") && !strings.Contains(line, "main") && !strings.Contains(line, "call") {
			if !strings.Contains(line, "{{") {
				t.Fatalf("expected dynamic name field to retain {{ marker, got %q", line)
			}
		}
	}
}
