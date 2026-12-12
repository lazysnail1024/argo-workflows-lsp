package cli

import (
	"bytes"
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
