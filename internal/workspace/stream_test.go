package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func wmust[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func wsAssert(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func TestDescribeDoesNotAcquireResourceDirectory(t *testing.T) {
	root, cfg := filepath.Join(t.TempDir(), "not-created"), "schemaVersion: 1\ntargetVersion: '3.6.0'\nreferencePolicy: closed\n"
	w, bad := wmust(Describe(context.Background(), root, "", &cfg)), cfg+"scopes:\n- name: unused\n  include: ['unused/**']\n  targetVersion: '9.9.9'\n"
	_, err := os.Stat(root)
	_, badErr := Describe(context.Background(), root, "", &bad)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, cErr := Describe(ctx, root, "", &cfg)
	wsAssert(t, len(w.Documents) == 0 && len(w.Targets) == 1 && !w.Targets[0].AnalysisComplete && w.Root == root && os.IsNotExist(err) && badErr != nil && errors.Is(cErr, context.Canceled), "describe invariants failed")
}
func TestStreamTargetsMatchCLIAndConfigurationChanges(t *testing.T) {
	root, cfg := t.TempDir(), "schemaVersion: 1\ntargetVersion: '3.6.0'\nreferencePolicy: closed\ndefaultNamespace: team-a\nexclude: ['excluded/**']\nscopes:\n- name: examples\n  include: ['workflow.yaml']\n"
	filename, text := filepath.Join(root, "workflow.yaml"), "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: demo}\nspec: {}\n"
	wsAssert(t, os.WriteFile(filepath.Join(root, ".argo-workflows-ls.yaml"), []byte(cfg), 0o600) == nil && os.WriteFile(filename, []byte(text), 0o600) == nil, "write fixture")
	snap := func(p string) source.Snapshot {
		return wmust(source.New(source.URI(wmust(fileuri.FromPath(p))), 1, text))
	}
	header, changed := wmust(Describe(context.Background(), root, "", nil)), strings.Replace(cfg, "team-a", "team-b", 1)
	doc, cli, newHeader := wmust(OpenDocument(header, snap(filename), "")), wmust(LoadContext(context.Background(), root, "", "")), wmust(Describe(context.Background(), root, "", &changed))
	newDoc, uSnap := wmust(OpenDocument(newHeader, snap(filename), "")), snap(filepath.Join(root, "unassigned.yaml"))
	u1, u2 := wmust(OpenDocument(header, uSnap, "")), wmust(OpenDocument(newHeader, uSnap, ""))
	wsAssert(t, len(cli.Documents) == 1 && reflect.DeepEqual(doc.Target, cli.Documents[0].Target) && newDoc.Target.ID == doc.Target.ID && newDoc.Target.ConfigHash != doc.Target.ConfigHash && u1.Target.Scope == "unassigned" && u1.Target.ConfigHash != u2.Target.ConfigHash, "stream target mismatch")
	for _, name := range []string{"workflow.yaml", "excluded/workflow.yaml"} {
		in := snap(filepath.Join(root, filepath.FromSlash(name)))
		b, a := wmust(OpenBuffer(context.Background(), root, "", &cfg, in)), wmust(OpenBuffer(context.Background(), root, "", &changed, in))
		wsAssert(t, b.Target.ConfigHash != a.Target.ConfigHash && b.Target.ID == a.Target.ID, "%s: buffer config identity", name)
		if strings.HasPrefix(name, "excluded/") {
			b, a = wmust(OpenDocument(header, in, "")), wmust(OpenDocument(newHeader, in, ""))
			wsAssert(t, strings.HasPrefix(b.Target.Scope, "opened:") && b.Target.ConfigHash != a.Target.ConfigHash, "isolated editor scope config identity")
		}
	}
}
func TestCandidatePreservesDiskMembership(t *testing.T) {
	root, cfg := t.TempDir(), "schemaVersion: 1\nexclude: ['out/**']\n"
	w, nested := wmust(Describe(context.Background(), root, "", &cfg)), filepath.Join(root, "child")
	for name, want := range map[string]bool{"workflow.yaml": true, "workflow.yml": true, "WORKFLOW.YAML": false, "ordinary.txt": false, ".argo-workflows-ls.yaml": false, "vendor/workflow.yaml": false, "nested/.git/workflow.yaml": false, "node_modules/workflow.yaml": false, ".argo-ls/workflow.yaml": false, "out/workflow.yaml": false, "child/workflow.yaml": false, "child-other/workflow.yaml": true, "templates/plain.yaml": true} {
		got, err := Candidate(w, filepath.Join(root, filepath.FromSlash(name)), []string{root, nested})
		wsAssert(t, err == nil && got == want, "%s: candidate=%v want=%v err=%v", name, got, want, err)
	}
	ok, err := Candidate(w, filepath.Join(filepath.Dir(root), "outside.yaml"), nil)
	wsAssert(t, err == nil && !ok, "outside root admitted")
	t.Run("symlinked-directory-watch", func(t *testing.T) {
		link := filepath.Join(root, "linked")
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Skipf("host cannot create symlinks: %v", err)
		}
		ok, err := Candidate(w, filepath.Join(link, "workflow.yaml"), nil)
		wsAssert(t, err == nil && !ok, "watch bypassed child symlink policy: %v %v", ok, err)
	})
}
func TestReadTextBoundsAndFreshBytes(t *testing.T) {
	root := t.TempDir()
	fn := filepath.Join(root, "workflow.yaml")
	wsAssert(t, os.WriteFile(fn, []byte("before"), 0o600) == nil, "write")
	info := wmust(os.Stat(fn))
	wsAssert(t, wmust(ReadText(context.Background(), fn)) == "before" && os.WriteFile(fn, []byte("after!"), 0o600) == nil && os.Chtimes(fn, info.ModTime(), info.ModTime()) == nil && wmust(ReadText(context.Background(), fn)) == "after!", "read/chtimes failed")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, cErr := ReadText(ctx, fn)
	_, dErr := ReadText(context.Background(), filepath.Join(root, "deleted.yaml"))
	_, dirErr := ReadText(context.Background(), root)
	wsAssert(t, errors.Is(cErr, context.Canceled) && os.IsNotExist(dErr) && dirErr != nil, "cancel/del/dir failed")
	wsAssert(t, os.WriteFile(fn, []byte(strings.Repeat("x", 5*1024*1024)), 0o600) == nil && len(wmust(ReadText(context.Background(), fn))) == 5*1024*1024 && os.WriteFile(fn, []byte(strings.Repeat("x", 5*1024*1024+1)), 0o600) == nil, "limit write failed")
	_, overErr := ReadText(context.Background(), fn)
	wsAssert(t, overErr != nil && strings.Contains(overErr.Error(), "5 MiB"), "oversized accepted: %v", overErr)
	t.Run("symlink-file", func(t *testing.T) {
		link := filepath.Join(root, "symlink.yaml")
		if err := os.Symlink(fn, link); err != nil {
			t.Skipf("host cannot create symlinks: %v", err)
		}
		_, err := ReadText(context.Background(), link)
		wsAssert(t, err != nil && strings.Contains(err.Error(), "regular"), "symlink accepted: %v", err)
	})
}
func TestCLISelectionDefersUnassignedTarget(t *testing.T) {
	root, cfg := t.TempDir(), "schemaVersion: 1\ntargetVersion: '9.9.9'\nscopes:\n- name: selected\n  include: ['selected.yaml']\n  targetVersion: '3.6.0'\n"
	for name, text := range map[string]string{".argo-workflows-ls.yaml": cfg, "selected.yaml": "selected: true\n", "unassigned.yaml": "outside: true\n"} {
		wsAssert(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0o600) == nil, "write %s", name)
	}
	sel := wmust(LoadContext(context.Background(), root, "selected", ""))
	_, err := LoadContext(context.Background(), root, "", "")
	wsAssert(t, len(sel.Documents) == 1 && len(sel.Targets) == 1 && sel.Targets[0].Version == "3.6.0" && err != nil, "selection target mismatch")
}
