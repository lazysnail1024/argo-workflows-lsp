//go:build unix

package cli

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAuditRound2Defect3CustomRenderOutputReadVerifiedNonBlockingFIFO(t *testing.T) {
	dir := t.TempDir()
	out, err := openCustomRenderOutput(dir)
	if err != nil {
		t.Fatalf("openCustomRenderOutput: %v", err)
	}
	defer out.root.Close()

	fifoPath := filepath.Join(dir, "rendered.yaml")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, rErr := out.readVerified("rendered.yaml", sha256.Sum256([]byte("x")), 1)
		done <- rErr
	}()

	select {
	case rErr := <-done:
		if rErr == nil {
			t.Fatal("expected readVerified to reject FIFO")
		}
	case <-time.After(1 * time.Second):
		// Unblock the leaked goroutine by opening write end so test exits cleanly.
		if wf, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = wf.Close()
		}
		t.Fatal("customRenderOutput.readVerified blocked on writerless FIFO (missing O_NONBLOCK)")
	}

	// Verify openRootRegular directly never blocks on a FIFO (covers TOCTOU after Lstat).
	openDone := make(chan error, 1)
	go func() {
		f, oErr := openRootRegular(out.root, "rendered.yaml")
		if oErr == nil {
			_ = f.Close()
		}
		openDone <- oErr
	}()
	select {
	case <-openDone:
	case <-time.After(1 * time.Second):
		t.Fatal("openRootRegular blocked on writerless FIFO (missing O_NONBLOCK)")
	}

	// Verify symlink inside output root is refused by O_NOFOLLOW and readVerified.
	realFile := filepath.Join(dir, "real.yaml")
	if err := os.WriteFile(realFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write real: %v", err)
	}
	linkFile := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if f, err := openRootRegular(out.root, "link.yaml"); err == nil {
		_ = f.Close()
		t.Fatal("openRootRegular followed symlink (missing O_NOFOLLOW)")
	}
	if _, err := out.readVerified("link.yaml", sha256.Sum256([]byte("x")), 1); err == nil {
		t.Fatal("expected readVerified to reject symlink")
	}
}
