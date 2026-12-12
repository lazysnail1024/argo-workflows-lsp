package rendercache

import (
	"os"
	"path/filepath"
	"testing"
)

func setTempCacheEnv(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("HOME", dir)
	return dir
}

func TestStoreLifecycleListAndRemove(t *testing.T) {
	setTempCacheEnv(t)

	store, err := Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir := store.Directory

	// Unsealed store must not report Owned=true via List.
	entries, err := List()
	if err != nil {
		t.Fatalf("List (unsealed): %v", err)
	}
	if len(entries) != 1 || entries[0].Owned {
		t.Fatalf("expected 1 unowned entry before Seal, got %+v", entries)
	}

	if err := store.Write("helm.stdout", []byte("apiVersion: argoproj.io/v1alpha1\n")); err != nil {
		t.Fatalf("Write helm.stdout: %v", err)
	}
	if err := store.Write("helm.stderr", []byte("")); err != nil {
		t.Fatalf("Write helm.stderr: %v", err)
	}
	// Overwrite path (previous != nil) verifies both previous and temp before Rename.
	if err := store.Write("helm.stdout", []byte("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\n")); err != nil {
		t.Fatalf("overwrite helm.stdout: %v", err)
	}
	if err := store.Write("invalid.txt", []byte("nope")); err == nil {
		t.Fatalf("expected invalid artifact name to fail")
	}
	if err := store.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// Idempotent second Seal succeeds; subsequent Write fails.
	if err := store.Seal(); err != nil {
		t.Fatalf("second Seal: %v", err)
	}
	if err := store.Write("rendered.yaml", []byte("late")); err == nil {
		t.Fatalf("expected Write after Seal to fail")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries, err = List()
	if err != nil {
		t.Fatalf("List (sealed): %v", err)
	}
	if len(entries) != 1 || !entries[0].Owned || entries[0].Directory != dir || len(entries[0].Files) != 2 {
		t.Fatalf("unexpected sealed entries: %+v", entries)
	}

	if err := Remove(dir); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	entries, err = List()
	if err != nil {
		t.Fatalf("List (after remove): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty list after Remove, got %+v", entries)
	}
}

func TestStoreRefusesUnownedFileAndTampering(t *testing.T) {
	setTempCacheEnv(t)

	store, err := Create()
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	dir := store.Directory
	if err := store.Write("rendered.yaml", []byte("kind: Workflow\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := store.Seal(); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Inject an unowned user file: List must mark Owned=false and Remove must refuse while preserving it.
	unowned := filepath.Join(dir, "keep-me.txt")
	if err := os.WriteFile(unowned, []byte("precious"), 0o600); err != nil {
		t.Fatalf("write unowned: %v", err)
	}
	entries, err := List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Owned {
		t.Fatalf("expected Owned=false when unowned file present, got %+v", entries)
	}
	if err := Remove(dir); err == nil {
		t.Fatalf("expected Remove to refuse directory with unowned file")
	}
	if data, err := os.ReadFile(unowned); err != nil || string(data) != "precious" {
		t.Fatalf("unowned file was not preserved: data=%q err=%v", string(data), err)
	}
	if err := os.Remove(unowned); err != nil {
		t.Fatalf("remove unowned: %v", err)
	}

	// Tamper with a sealed artifact: List must mark Owned=false and Remove must refuse.
	if err := os.WriteFile(filepath.Join(dir, "rendered.yaml"), []byte("tampered\n"), 0o600); err != nil {
		t.Fatalf("tamper rendered.yaml: %v", err)
	}
	entries, err = List()
	if err != nil {
		t.Fatalf("List after tamper: %v", err)
	}
	if len(entries) != 1 || entries[0].Owned {
		t.Fatalf("expected Owned=false after artifact tamper, got %+v", entries)
	}
	if err := Remove(dir); err == nil {
		t.Fatalf("expected Remove to refuse tampered directory")
	}

	// Refusal for outside-cache or non-absolute paths.
	if err := Remove("relative/path"); err == nil {
		t.Fatalf("expected Remove to reject relative path")
	}
	if err := Remove(t.TempDir()); err == nil {
		t.Fatalf("expected Remove to reject directory outside default cache")
	}
}
