package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLintRepo(t *testing.T) {
	root := findRepoRoot("")
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("skipping lint-repo outside git checkout")
	}
	defer func() {
		if r := recover(); r != nil {
			if te, ok := r.(toolErr); ok {
				t.Fatal(te.err)
			}
			panic(r)
		}
	}()
	cmdLintRepo([]string{"--root", root})
}
