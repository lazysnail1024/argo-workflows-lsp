package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestTLARenderRequestInputsProvenanceAndRejection(t *testing.T) {
	root := t.TempDir()
	chartDir := filepath.Join(root, "chart")
	if err := os.MkdirAll(filepath.Join(chartDir, "templates"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chartDir, "Chart.yaml"), []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wfPath := filepath.Join(chartDir, "templates", "wf.yaml")
	if err := os.WriteFile(wfPath, []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req, err := ResolveRenderRequest(context.Background(), RenderOptions{Root: root, Chart: chartDir})
	if err != nil {
		t.Fatalf("ResolveRenderRequest: %v", err)
	}
	hashes, reals, err := req.Inputs(context.Background(), "")
	if err != nil {
		t.Fatalf("Inputs: %v", err)
	}
	if !req.InputsEqual(context.Background(), "", hashes, reals) {
		t.Fatal("expected InputsEqual to return true for unchanged inputs")
	}
	// Mutating chart template invalidates InputsEqual.
	if err := os.WriteFile(wfPath, []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: mutated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if req.InputsEqual(context.Background(), "", hashes, reals) {
		t.Fatal("expected InputsEqual to return false after chart file mutation")
	}
	// Symlink inside chart must be refused.
	if err := os.Symlink(filepath.Join(chartDir, "Chart.yaml"), filepath.Join(chartDir, "templates", "link.yaml")); err == nil {
		if _, _, err := req.Inputs(context.Background(), ""); err == nil {
			t.Fatal("expected Inputs to reject symlink inside chart")
		}
	}
}
