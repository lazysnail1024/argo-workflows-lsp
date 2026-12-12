package rendercache

import (
	"encoding/json"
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

func TestAuditBug7RenderCacheCrashOrphansRecoverable(t *testing.T) {
	t.Run("orphan verified manifest temp file cleaned up while unowned temp file preserved", func(t *testing.T) {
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

		// Simulate crash leaving behind a verified manifest temp file from atomic marker update.
		markerBytes, err := os.ReadFile(filepath.Join(dir, MarkerName))
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		orphanTemp := filepath.Join(dir, ".write-0123456789abcdef0123456789abcdef")
		if err := os.WriteFile(orphanTemp, markerBytes, 0o600); err != nil {
			t.Fatalf("write orphan temp: %v", err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove refused directory with verified orphan manifest temp file: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected dir removed, stat err=%v", err)
		}

		// Contrast: unowned user file named .write-<32hex> with arbitrary content MUST still be refused and preserved.
		store2, err := Create()
		if err != nil {
			t.Fatalf("Create2: %v", err)
		}
		dir2 := store2.Directory
		if err := store2.Write("rendered.yaml", []byte("kind: Workflow\n")); err != nil {
			t.Fatalf("Write2: %v", err)
		}
		if err := store2.Seal(); err != nil {
			t.Fatalf("Seal2: %v", err)
		}
		if err := store2.Close(); err != nil {
			t.Fatalf("Close2: %v", err)
		}
		fakeTemp := filepath.Join(dir2, ".write-fedcba9876543210fedcba9876543210")
		if err := os.WriteFile(fakeTemp, []byte("precious user file"), 0o600); err != nil {
			t.Fatalf("write fake temp: %v", err)
		}
		if err := Remove(dir2); err == nil {
			t.Fatalf("expected Remove to refuse unowned .write-* file")
		}
		if data, err := os.ReadFile(fakeTemp); err != nil || string(data) != "precious user file" {
			t.Fatalf("unowned .write-* file was not preserved: data=%q err=%v", string(data), err)
		}
	})

	t.Run("deleting=true manifest with all artifacts already unlinked is recoverable while manifest-less empty dir fails closed", func(t *testing.T) {
		setTempCacheEnv(t)
		store, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := store.Directory
		if err := store.Write("helm.stdout", []byte("a\n")); err != nil {
			t.Fatalf("Write1: %v", err)
		}
		if err := store.Write("rendered.yaml", []byte("kind: Workflow\n")); err != nil {
			t.Fatalf("Write2: %v", err)
		}
		if err := store.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Simulate crash after Deleting=true was committed and all listed artifacts were unlinked,
		// while cache-manifest.json is still intact: Remove MUST recover and finish cleanup.
		markerPath := filepath.Join(dir, MarkerName)
		raw, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		var m manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal marker: %v", err)
		}
		m.Deleting = true
		updated, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal marker: %v", err)
		}
		if err := os.WriteFile(markerPath, append(updated, '\n'), 0o600); err != nil {
			t.Fatalf("write deleting marker: %v", err)
		}
		if err := os.Remove(filepath.Join(dir, "helm.stdout")); err != nil {
			t.Fatalf("remove helm.stdout: %v", err)
		}
		if err := os.Remove(filepath.Join(dir, "rendered.yaml")); err != nil {
			t.Fatalf("remove rendered.yaml: %v", err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove refused deleting=true entry with intact manifest: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected dir removed, stat err=%v", err)
		}
	})

	t.Run("mid-delete crash with deleting=true manifest recovers remaining intact files and rejects tamper", func(t *testing.T) {
		setTempCacheEnv(t)
		store, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		dir := store.Directory
		if err := store.Write("helm.stdout", []byte("a\n")); err != nil {
			t.Fatalf("Write1: %v", err)
		}
		if err := store.Write("rendered.yaml", []byte("kind: Workflow\n")); err != nil {
			t.Fatalf("Write2: %v", err)
		}
		if err := store.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// Simulate Remove crashing right after setting deleting=true and unlinking helm.stdout.
		markerPath := filepath.Join(dir, MarkerName)
		raw, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read marker: %v", err)
		}
		var m manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("unmarshal marker: %v", err)
		}
		m.Deleting = true
		updated, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal marker: %v", err)
		}
		if err := os.WriteFile(markerPath, append(updated, '\n'), 0o600); err != nil {
			t.Fatalf("write deleting marker: %v", err)
		}
		if err := os.Remove(filepath.Join(dir, "helm.stdout")); err != nil {
			t.Fatalf("remove helm.stdout: %v", err)
		}

		// If remaining artifact was tampered, Remove MUST still refuse.
		if err := os.WriteFile(filepath.Join(dir, "rendered.yaml"), []byte("tampered\n"), 0o600); err != nil {
			t.Fatalf("tamper remaining: %v", err)
		}
		if err := Remove(dir); err == nil {
			t.Fatalf("expected Remove to refuse tampered remaining artifact during deleting recovery")
		}

		// Restore intact remaining artifact -> Remove MUST complete cleanup cleanly.
		if err := os.WriteFile(filepath.Join(dir, "rendered.yaml"), []byte("kind: Workflow\n"), 0o600); err != nil {
			t.Fatalf("restore remaining: %v", err)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove failed to recover mid-delete crash: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected mid-delete dir removed, stat err=%v", err)
		}
	})
}

func TestAuditRound2Defect3EmptyDirUnownedAndAtomicCreate(t *testing.T) {
	t.Run("manifest-less empty chart directory is never reported Owned or deleted", func(t *testing.T) {
		cacheRoot := setTempCacheEnv(t)
		renderDir := filepath.Join(cacheRoot, product, "render")
		emptyChart := filepath.Join(renderDir, "chart-0123456789abcdef0123456789abcdef")
		if err := os.MkdirAll(emptyChart, 0o700); err != nil {
			t.Fatalf("mkdir empty chart: %v", err)
		}

		entries, err := List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(entries) != 1 {
			t.Fatalf("expected 1 entry, got %+v", entries)
		}
		if entries[0].Owned {
			t.Fatalf("List reported manifest-less empty chart directory as Owned=true: %+v", entries[0])
		}
		if err := Remove(emptyChart); err == nil {
			t.Fatalf("Remove deleted manifest-less empty chart directory without manifest ownership proof")
		}
		if _, err := os.Stat(emptyChart); err != nil {
			t.Fatalf("expected manifest-less empty chart directory to be preserved, stat err=%v", err)
		}
	})

	t.Run("staging directory is unowned and Create atomically publishes manifest-bearing chart dir", func(t *testing.T) {
		cacheRoot := setTempCacheEnv(t)
		renderDir := filepath.Join(cacheRoot, product, "render")
		stageDir := filepath.Join(renderDir, ".stage-0123456789abcdef0123456789abcdef")
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			t.Fatalf("mkdir stage: %v", err)
		}
		entries, err := List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(entries) != 1 || entries[0].Owned {
			t.Fatalf("expected .stage-* dir Owned=false, got %+v", entries)
		}
		if err := Remove(stageDir); err == nil {
			t.Fatalf("expected Remove to refuse .stage-* dir")
		}
		if err := os.Remove(stageDir); err != nil {
			t.Fatalf("cleanup stageDir: %v", err)
		}

		// Create -> Seal -> List -> Remove verifies atomic rename preserves DirectoryIdentity.
		store, err := Create()
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := os.Stat(filepath.Join(store.Directory, MarkerName)); err != nil {
			t.Fatalf("expected cache-manifest.json present immediately after Create: %v", err)
		}
		if err := store.Write("rendered.yaml", []byte("kind: Workflow\n")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := store.Seal(); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		dir := store.Directory
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		entries, err = List()
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(entries) != 1 || !entries[0].Owned || entries[0].Directory != dir {
			t.Fatalf("expected single owned entry after atomic Create+Seal, got %+v", entries)
		}
		if err := Remove(dir); err != nil {
			t.Fatalf("Remove: %v", err)
		}
	})
}
