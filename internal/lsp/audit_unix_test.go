//go:build unix

package lsp

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAuditRound2Defect2FIFONonBlockingAndSymlinkNoFollow(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "pipe.yaml")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	// Verify openRegularDiskFile never hangs on a writerless FIFO (O_NONBLOCK).
	done := make(chan error, 1)
	go func() {
		f, err := openRegularDiskFile(fifoPath)
		if err == nil {
			_ = f.Close()
		}
		done <- err
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("openRegularDiskFile blocked on writerless FIFO (missing O_NONBLOCK)")
	}

	// Verify openRegularDiskFile refuses symlinks (O_NOFOLLOW).
	target := filepath.Join(dir, "real.yaml")
	if err := os.WriteFile(target, []byte("kind: Workflow\n"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	linkPath := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if f, err := openRegularDiskFile(linkPath); err == nil {
		_ = f.Close()
		t.Fatal("openRegularDiskFile followed symlink (missing O_NOFOLLOW)")
	}

	// Verify diskFileUnchanged returns false immediately when a regular file is replaced with a FIFO or ctx is canceled.
	data := []byte("kind: Workflow\n")
	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	dp := diskFileProof{exists: true, info: info, size: int64(len(data)), hash: sha256.Sum256(data)}
	if !diskFileUnchanged(context.Background(), target, dp) {
		t.Fatal("expected unchanged regular file to pass diskFileUnchanged")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if diskFileUnchanged(canceled, target, dp) {
		t.Fatal("expected canceled context to fail closed in diskFileUnchanged")
	}

	if err := os.Remove(target); err != nil {
		t.Fatalf("remove target: %v", err)
	}
	if err := syscall.Mkfifo(target, 0o600); err != nil {
		t.Fatalf("replace with fifo: %v", err)
	}
	chkDone := make(chan bool, 1)
	go func() {
		chkDone <- diskFileUnchanged(context.Background(), target, dp)
	}()
	select {
	case unchanged := <-chkDone:
		if unchanged {
			t.Fatal("expected diskFileUnchanged to reject regular file replaced by FIFO")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("diskFileUnchanged blocked on FIFO replacement")
	}
}
