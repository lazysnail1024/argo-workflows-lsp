package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
)

func lintOfficialContext(ctx context.Context, args []string, outW, errW io.Writer) int {
	var root, scope, target, argo string
	var diag diagFlags
	if _, ok := parseFlags("lint-official", args, errW, []strFlag{
		{&root, "root", "."},
		{&scope, "scope", ""},
		{&target, "target-version", ""},
		{&argo, "argo-binary", ""},
	}, diag.register); !ok {
		return 2
	}
	ctx, cleanup, diagErr := diag.setup(ctx, errW)
	if diagErr != nil {
		fmt.Fprintln(errW, diagErr)
		return 2
	}
	defer cleanup()

	var rawOut, rawErr []byte
	var rawExit int
	fail := func(err error) int {
		return commandFailure(ctx, outW, errW, "lint-official", err, rawOut, rawErr, rawExit)
	}

	if !filepath.IsAbs(argo) {
		return fail(errors.New("--argo-binary must be an absolute path"))
	}
	w, err := workspace.LoadContext(ctx, root, scope, target)
	if err != nil {
		return fail(err)
	}
	if len(w.Config.Scopes) > 1 && scope == "" {
		return fail(errors.New("multiple scopes require explicit --scope"))
	}
	version := w.Config.TargetVersion
	for _, s := range w.Config.Scopes {
		if (s.Name == scope || (scope == "" && len(w.Config.Scopes) == 1)) && s.TargetVersion != "" {
			version = s.TargetVersion
		}
	}
	version = cmp.Or(target, version)
	if err := compat.Resolve(version); err != nil {
		return fail(err)
	}
	if len(w.Documents) == 0 {
		return fail(errors.New("no YAML input in selected scope"))
	}
	temp, kubeconfig, kErr := tempKubeconfig("argo-workflows-lint-")
	if kErr != nil {
		return fail(kErr)
	}
	defer os.RemoveAll(temp)

	env := baseToolEnv(kubeconfig)
	rawOut, rawErr, rawExit, kErr = toolRun(ctx, argo, []string{"version", "--short"}, env)
	toolVersion := strings.TrimSpace(string(rawOut))
	if kErr != nil {
		return fail(fmt.Errorf("Argo version failed (%d): %s: %w", rawExit, rawErr, kErr))
	}
	if toolVersion != "argo: v"+version {
		return fail(fmt.Errorf("Argo CLI version %q does not match exact target %s", toolVersion, version))
	}
	rawOut, rawErr, rawExit, kErr = toolRun(ctx, argo, []string{"lint", "--help"}, env)
	if kErr != nil || !bytes.Contains(rawOut, []byte("--offline")) {
		return fail(fmt.Errorf("official offline lint is unavailable: %s", rawErr))
	}

	cmd := []string{"lint", "--offline", "--no-color", "--output", "simple", "--kubeconfig", kubeconfig}
	inputHashes := map[string]string{}
	for _, doc := range w.Documents {
		p, err := fileuri.Path(string(doc.Snapshot.URI()))
		if err != nil {
			return fail(err)
		}
		sum := sha256.Sum256([]byte(doc.Snapshot.Text()))
		cmd = append(cmd, p)
		inputHashes[p] = hex.EncodeToString(sum[:])
	}
	stdout, stderr, code, execErr := toolRun(ctx, argo, cmd, env)
	report := LintOfficialReport{
		Operation:        "lint-official",
		Product:          "argo-workflows",
		ToolVersion:      toolVersion,
		TargetVersion:    version,
		Command:          append([]string{argo}, cmd...),
		ToolExitCode:     code,
		Stdout:           string(stdout),
		Stderr:           string(stderr),
		InputHashes:      inputHashes,
		AnalysisComplete: false,
	}
	finish := func(res string, rc int) int {
		report.OfficialResult = res
		return writeJSON(outW, errW, report, rc)
	}
	if ctx.Err() != nil {
		report.Error = ctx.Err().Error()
		return finish("", 3)
	}
	if execErr != nil {
		report.Error = execErr.Error()
	}
	if code == 0 && execErr == nil && strings.TrimSpace(string(stdout)) == "no linting errors found!" {
		return finish("passed", 0)
	}
	var ee *exec.ExitError
	if errors.As(execErr, &ee) && code == 1 {
		return finish("failed", 1)
	}
	if code == 0 {
		report.Error = "unrecognized official lint success output"
	}
	return finish("unavailable", 2)
}
