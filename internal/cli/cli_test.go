package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
)

func TestVersionJSONMetadataAndCleanStderr(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run([]string{"version", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("version --json exit=%d stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr on version --json, got %q", stderr.String())
	}
	var info VersionInfo
	if err := json.Unmarshal(stdout.Bytes(), &info); err != nil {
		t.Fatalf("decode VersionInfo: %v", err)
	}
	if !strings.HasPrefix(info.GoVersion, "go") {
		t.Fatalf("unexpected GoVersion: %q", info.GoVersion)
	}
	if info.ParserBackend != buildinfo.ParserBackend || info.CGOEnabled != buildinfo.CGOEnabled {
		t.Fatalf("backend mismatch: got (%q, %v), want (%q, %v)", info.ParserBackend, info.CGOEnabled, buildinfo.ParserBackend, buildinfo.CGOEnabled)
	}
	if info.BuildTags == nil {
		t.Fatal("BuildTags must not be nil in JSON output")
	}
}

func TestExplainConfigDeprecations(t *testing.T) {
	t.Run("v1 reports deprecations", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".argo-workflows-ls.yaml"), []byte("schemaVersion: 1\ntargetVersion: 3.6.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"explain-config", "--root", root}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("explain-config exit=%d stderr=%q", code, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("expected empty stderr when log-level is off, got %q", stderr.String())
		}
		var report ExplainConfigReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatalf("decode ExplainConfigReport: %v", err)
		}
		if len(report.Deprecations) != 1 || report.Deprecations[0].Code != "CONFIG_SCHEMA_V1_DEPRECATED" {
			t.Fatalf("expected v1 deprecation, got %+v", report.Deprecations)
		}
	})

	t.Run("v2 omits deprecations field", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, ".argo-workflows-ls.yaml"), []byte("schemaVersion: 2\ntargetVersion: 3.6.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := Run([]string{"explain-config", "--root", root}, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("explain-config exit=%d stderr=%q", code, stderr.String())
		}
		var raw map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw json: %v", err)
		}
		if _, exists := raw["deprecations"]; exists {
			t.Fatalf("expected deprecations to be omitted on v2 config, got %v", raw["deprecations"])
		}
	})
}

func TestDiagnosticFlagsLogLevelAndProfiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".argo-workflows-ls.yaml"), []byte("schemaVersion: 1\ntargetVersion: 3.6.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wf := "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container:\n        image: alpine\n"
	if err := os.WriteFile(filepath.Join(root, "workflow.yaml"), []byte(wf), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"check", "--root", root, "--format", "json", "--log-level", "bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("invalid --log-level exit=%d, want 2", code)
	}

	cpuPath := filepath.Join(t.TempDir(), "cpu.prof")
	memPath := filepath.Join(t.TempDir(), "mem.prof")
	stdout.Reset()
	stderr.Reset()
	code := Run([]string{"check", "--root", root, "--format", "json", "--log-level", "warn", "--cpuprofile", cpuPath, "--memprofile", memPath}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("check with profiles exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "CONFIG_SCHEMA_V1_DEPRECATED") {
		t.Fatalf("expected warn log on stderr, got %q", stderr.String())
	}
	for _, p := range []string{cpuPath, memPath} {
		info, err := os.Stat(p)
		if err != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty profile %s, stat=(%v, %v)", p, info, err)
		}
	}
}

func TestTLAOpenCustomRenderOutputRejectsNonEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "existing.yaml"), []byte("kind: Workflow\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := openCustomRenderOutput(dir)
	if err == nil {
		_ = out.root.Close()
		t.Fatal("expected openCustomRenderOutput to reject non-empty directory")
	}
	emptyDir := t.TempDir()
	out, err = openCustomRenderOutput(emptyDir)
	if err != nil {
		t.Fatalf("expected openCustomRenderOutput to accept empty directory, got %v", err)
	}
	_ = out.root.Close()
}

func TestAuditBug7RenderPathCheckUsesOpenedRootAndRealPath(t *testing.T) {
	// 1. Custom output symlink escaping into chart must be caught against opened custom.real.
	base := t.TempDir()
	chartDir := filepath.Join(base, "chart")
	insideDir := filepath.Join(chartDir, "nested-empty")
	if err := os.MkdirAll(insideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkOut := filepath.Join(base, "out-link")
	if err := os.Symlink(insideDir, linkOut); err != nil {
		t.Fatal(err)
	}
	chartReal, err := filepath.EvalSymlinks(chartDir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := openCustomRenderOutput(linkOut)
	if err != nil {
		t.Fatalf("openCustomRenderOutput: %v", err)
	}
	defer out.root.Close()
	if err := renderOutputOutsideChart(chartReal, out.real); err == nil {
		t.Fatal("expected renderOutputOutsideChart(chartReal, out.real) to reject symlink into chart")
	}

	// 2. Verify renderResolved validates rendered.yaml via opened os.Root rather than string path check --root.
	// Create a fake helm binary that writes a valid Workflow on template and v3.16.0 on version.
	work := t.TempDir()
	chart := filepath.Join(work, "mychart")
	if err := os.MkdirAll(filepath.Join(chart, "templates"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chart, "Chart.yaml"), []byte("apiVersion: v2\nname: mychart\nversion: 0.1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chart, "templates", "wf.yaml"), []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container:\n        image: alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeHelm := filepath.Join(work, "fake-helm")
	script := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n  echo v3.16.0\n  exit 0\nfi\ncat <<'EOF'\napiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\nspec:\n  entrypoint: missing-entrypoint\n  templates:\n    - name: main\n      container:\n        image: alpine\nEOF\n"
	if err := os.WriteFile(fakeHelm, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// Point output at a path whose parent will be checked, and verify check runs through opened os.Root.
	outDir := filepath.Join(work, "rendered-out")
	var stdout, stderr bytes.Buffer
	// Direct regression check: in cmd_render.go, renderResolved must NOT call RunContext(... "check", "--root", output ...).
	src, err := os.ReadFile("cmd_render.go")
	if err != nil {
		t.Fatalf("read cmd_render.go: %v", err)
	}
	if strings.Contains(string(src), `"check", "--root", output`) {
		t.Fatal(`renderResolved still invokes RunContext("check", "--root", output) by string path instead of checking through opened os.Root`)
	}
	code := Run([]string{"render-check", "--root", work, "--chart", chart, "--target-version", "3.6.0", "--helm-binary", fakeHelm, "--output", outDir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit code 1 for schema error in rendered.yaml, got %d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var report CheckReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode check report: %v (raw=%q)", err, stdout.String())
	}
	if report.FilesAnalyzed != 1 || len(report.Diagnostics) == 0 {
		t.Fatalf("expected 1 analyzed file with schema diagnostics, got %+v", report)
	}

	// 3. Verify customRenderOutput.readVerified detects directory swap TOCTOU before check.
	swapBase := t.TempDir()
	origDir := filepath.Join(swapBase, "out")
	decoyDir := filepath.Join(swapBase, "decoy")
	if err := os.MkdirAll(origDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(decoyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cout, err := openCustomRenderOutput(origDir)
	if err != nil {
		t.Fatalf("openCustomRenderOutput(origDir): %v", err)
	}
	defer cout.root.Close()
	payload := []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n")
	if err := cout.write("rendered.yaml", payload); err != nil {
		t.Fatalf("cout.write: %v", err)
	}
	sum := sha256.Sum256(payload)
	if got, err := cout.readVerified("rendered.yaml", sum, len(payload)); err != nil || string(got) != string(payload) {
		t.Fatalf("readVerified before swap failed: err=%v got=%q", err, string(got))
	}
	// Swap origDir with decoyDir on disk.
	movedDir := filepath.Join(swapBase, "orig-moved")
	if err := os.Rename(origDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(decoyDir, origDir); err != nil {
		t.Fatal(err)
	}
	if _, err := cout.readVerified("rendered.yaml", sum, len(payload)); err == nil {
		t.Fatal("expected readVerified to refuse after custom output directory was swapped")
	}
}
