package workspace

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
)

func TestConfigSchemaV1Deprecation(t *testing.T) {
	t.Run("explicit schemaVersion 1 emits deprecation and logs warning", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, ".argo-workflows-ls.yaml")
		if err := os.WriteFile(cfgPath, []byte("schemaVersion: 1\ntargetVersion: 3.6.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logBuf bytes.Buffer
		ctx := applog.WithLogger(context.Background(), applog.New(&logBuf, applog.LevelWarn))
		w, err := Describe(ctx, root, "", nil)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		cfg := w.Config
		if len(cfg.Deprecations) != 1 {
			t.Fatalf("expected 1 deprecation, got %+v", cfg.Deprecations)
		}
		dep := cfg.Deprecations[0]
		if dep.Code != "CONFIG_SCHEMA_V1_DEPRECATED" || dep.Field != "schemaVersion" || dep.Replacement != "schemaVersion: 2" {
			t.Fatalf("unexpected deprecation entry: %+v", dep)
		}
		if !strings.Contains(logBuf.String(), "CONFIG_SCHEMA_V1_DEPRECATED") {
			t.Fatalf("expected warning log for deprecation, got %q", logBuf.String())
		}
	})

	t.Run("explicit schemaVersion 2 has zero deprecations", func(t *testing.T) {
		root := t.TempDir()
		cfgPath := filepath.Join(root, ".argo-workflows-ls.yaml")
		if err := os.WriteFile(cfgPath, []byte("schemaVersion: 2\ntargetVersion: 3.6.0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var logBuf bytes.Buffer
		ctx := applog.WithLogger(context.Background(), applog.New(&logBuf, applog.LevelWarn))
		w, err := Describe(ctx, root, "", nil)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		cfg := w.Config
		if len(cfg.Deprecations) != 0 {
			t.Fatalf("expected 0 deprecations, got %+v", cfg.Deprecations)
		}
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected log output: %q", logBuf.String())
		}
	})

	t.Run("implicit default without config file has zero deprecations", func(t *testing.T) {
		root := t.TempDir()
		var logBuf bytes.Buffer
		ctx := applog.WithLogger(context.Background(), applog.New(&logBuf, applog.LevelWarn))
		w, err := Describe(ctx, root, "", nil)
		if err != nil {
			t.Fatalf("Describe: %v", err)
		}
		cfg := w.Config
		if len(cfg.Deprecations) != 0 {
			t.Fatalf("expected 0 deprecations when config file is absent, got %+v", cfg.Deprecations)
		}
		if logBuf.Len() != 0 {
			t.Fatalf("unexpected log output: %q", logBuf.String())
		}
	})
}
