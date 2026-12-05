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
