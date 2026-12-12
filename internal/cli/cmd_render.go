package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/rendercache"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
)

type (
	outputBudget struct {
		mu       sync.Mutex
		bytes    int
		overflow bool
		cancel   context.CancelFunc
	}
	boundedOutput struct {
		buffer bytes.Buffer
		budget *outputBudget
	}
	customRenderOutput struct {
		root       *os.Root
		path, real string
		identity   os.FileInfo
	}
)

func (b *boundedOutput) Write(p []byte) (int, error) {
	total := len(p)
	b.budget.mu.Lock()
	defer b.budget.mu.Unlock()
	if b.budget.overflow {
		return total, nil
	}
	if rem := 10*1024*1024 - b.budget.bytes; len(p) > rem {
		b.budget.overflow, p = true, p[:rem]
		b.budget.cancel()
	}
	n, _ := b.buffer.Write(p)
	b.budget.bytes += n
	return total, nil
}

func baseToolEnv(kubeconfig string) []string {
	env := []string{"PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8", "KUBECONFIG=" + kubeconfig}
	if runtime.GOOS == "windows" {
		for _, k := range strings.Fields("SYSTEMROOT SYSTEMDRIVE WINDIR PATHEXT TEMP TMP USERPROFILE LOCALAPPDATA APPDATA COMSPEC") {
			if val := os.Getenv(k); val != "" {
				env = append(env, k+"="+val)
			}
		}
	}
	return env
}

func tempKubeconfig(prefix string) (string, string, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", "", err
	}
	kc := filepath.Join(dir, "kubeconfig")
	if wErr := os.WriteFile(kc, []byte("apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n"), 0o600); wErr != nil {
		_ = os.RemoveAll(dir)
		return "", "", wErr
	}
	return dir, kc, nil
}

func toolRun(parent context.Context, path string, args, env []string) ([]byte, []byte, int, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, nil, 2, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		closeAll(outR, outW)
		return nil, nil, 2, err
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd, budget := exec.CommandContext(ctx, path, args...), &outputBudget{cancel: cancel}
	cmd.Env, cmd.WaitDelay, cmd.Stdout, cmd.Stderr = env, 500*time.Millisecond, outW, errW
	stdout, stderr := boundedOutput{budget: budget}, boundedOutput{budget: budget}
	cleanup, err := startTool(cmd)
	closeAll(outW, errW)
	if err != nil {
		closeAll(outR, errR)
		return nil, nil, 2, cmp.Or(parent.Err(), err)
	}
	defer cleanup()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(&stdout, outR) }()
	go func() { defer wg.Done(); _, _ = io.Copy(&stderr, errR) }()
	wgDone := make(chan struct{})
	go func() { wg.Wait(); close(wgDone) }()
	err, grace := cmd.Wait(), time.NewTimer(100*time.Millisecond)
	select {
	case <-wgDone:
		grace.Stop()
		cleanup()
	case <-grace.C:
		cleanup()
		<-wgDone
		err = fmt.Errorf("subprocess left open stdio descriptors after exit")
	}
	closeAll(outR, errR)
	code := 0
	if err != nil {
		code = 2
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
	}
	if budget.overflow {
		err = fmt.Errorf("combined command output exceeds 10 MiB")
	}
	if parent.Err() != nil {
		err = parent.Err()
	}
	return stdout.buffer.Bytes(), stderr.buffer.Bytes(), code, err
}

func renderCheckContext(ctx context.Context, args []string, outW, errW io.Writer) int {
	var opt workspace.RenderOptions
	var helm, output, conflict string
	var values, apiVersions arguments
	var diag diagFlags
	fs, ok := parseFlags("render-check", args, errW, []strFlag{
		{&opt.Root, "root", "."},
		{&opt.Scope, "scope", ""},
		{&opt.TargetVersion, "target-version", ""},
		{&opt.Profile, "profile", ""},
		{&opt.Chart, "chart", ""},
		{&opt.File, "file", ""},
		{&opt.ReleaseName, "release-name", "argo-ls"},
		{&opt.Namespace, "namespace", "default"},
		{&opt.KubeVersion, "kube-version", "1.31.0"},
		{&helm, "helm-binary", ""},
		{&output, "output", ""},
	}, func(fs *flag.FlagSet) {
		fs.Var(&values, "values", "")
		fs.Var(&apiVersions, "api-version", "")
		diag.register(fs)
	})
	if !ok {
		return 2
	}
	ctx, cleanup, diagErr := diag.setup(ctx, errW)
	if diagErr != nil {
		fmt.Fprintln(errW, diagErr)
		return 2
	}
	defer cleanup()
	opt.Values, opt.APIVersions = values, apiVersions
	fs.Visit(func(f *flag.Flag) {
		if slices.Contains(strings.Fields("chart values release-name namespace kube-version api-version"), f.Name) {
			conflict = f.Name
		}
	})
	if opt.Profile != "" && conflict != "" {
		fmt.Fprintln(errW, "--profile cannot be combined with --"+conflict)
		return 2
	}
	req, err := workspace.ResolveRenderRequest(ctx, opt)
	if err != nil {
		return commandFailure(ctx, outW, errW, "render-check", err, nil, nil, 0)
	}
	code, _, _ := renderResolved(ctx, req, helm, output, outW, errW)
	return code
}

func renderOutputOutsideChart(chart, output string) error {
	for current, suffix := output, []string{}; ; {
		if realPath, err := filepath.EvalSymlinks(current); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				realPath = filepath.Join(realPath, suffix[i])
			}
			if rel, e := filepath.Rel(chart, realPath); e != nil || rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
				return fmt.Errorf("output directory must be outside the chart input directory")
			}
			return nil
		} else if !os.IsNotExist(err) || filepath.Dir(current) == current {
			return err
		}
		if _, exists := os.Lstat(current); exists == nil {
			return fmt.Errorf("output ancestor is an unresolved symlink: %s", current)
		}
		suffix, current = append(suffix, filepath.Base(current)), filepath.Dir(current)
	}
}

func openCustomRenderOutput(path string) (*customRenderOutput, error) {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(realPath)
	if err != nil {
		return nil, err
	}
	f, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	info, se := f.Stat()
	entries, re := f.ReadDir(1)
	_ = f.Close()
	if se != nil {
		_ = root.Close()
		return nil, se
	}
	if re != nil && !errors.Is(re, io.EOF) {
		_ = root.Close()
		return nil, re
	}
	if len(entries) != 0 {
		_ = root.Close()
		return nil, errors.New("output directory must be empty")
	}
	out := &customRenderOutput{root: root, path: path, real: realPath, identity: info}
	if err := out.check(); err != nil {
		_ = root.Close()
		return nil, err
	}
	return out, nil
}

func (o *customRenderOutput) check() error {
	realPath, err := filepath.EvalSymlinks(o.path)
	info, se := os.Stat(o.path)
	if err != nil || se != nil || realPath != o.real || !info.IsDir() || !os.SameFile(info, o.identity) {
		return fmt.Errorf("custom output directory changed during render; refusing redirected writes or publication")
	}
	return nil
}

func (o *customRenderOutput) write(name string, data []byte) error {
	if err := o.check(); err != nil {
		return err
	}
	f, err := o.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	n, wErr := f.Write(data)
	if err := cmp.Or(wErr, f.Close()); err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return o.check()
}

func (o *customRenderOutput) readVerified(name string, expected [32]byte, expectedLen int) ([]byte, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	before, err := o.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 || before.Size() != int64(expectedLen) {
		return nil, fmt.Errorf("rendered output file changed or is not regular: %s", name)
	}
	f, err := openRootRegular(o.root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() != int64(expectedLen) {
		return nil, fmt.Errorf("rendered output file changed or is not regular: %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(expectedLen)+1))
	if err != nil {
		return nil, err
	}
	if len(data) != expectedLen || sha256.Sum256(data) != expected {
		return nil, fmt.Errorf("rendered output file content changed before check: %s", name)
	}
	after, err := o.root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(info, after) {
		return nil, fmt.Errorf("rendered output file changed before check: %s", name)
	}
	if err := o.check(); err != nil {
		return nil, err
	}
	return data, nil
}

func renderResolved(ctx context.Context, req workspace.RenderRequest, helm, output string, outW, errW io.Writer) (int, string, error) {
	var rawOut, rawErr []byte
	var rawExit int
	var store *rendercache.Store
	var custom *customRenderOutput
	var saveReport func() error
	var report *RenderReport

	defer func() {
		if store != nil {
			_ = store.Close()
		}
		if custom != nil {
			_ = custom.root.Close()
		}
	}()

	fail := func(err error, preserveReport bool) (int, string, error) {
		if preserveReport && saveReport != nil && report != nil {
			report.Error = err.Error()
			if ctx.Err() != nil {
				report.Cancelled = true
				report.Error = ctx.Err().Error()
			}
			if sErr := saveReport(); sErr != nil {
				err = fmt.Errorf("%w; preserving render report: %v", err, sErr)
			}
		}
		if store != nil {
			if sErr := store.Seal(); sErr != nil {
				err = fmt.Errorf("%w; sealing render evidence: %v", err, sErr)
			}
		}
		return commandFailure(ctx, outW, errW, "render-check", err, rawOut, rawErr, rawExit), "", err
	}

	if !req.Current(ctx) {
		return fail(workspace.ErrRenderInputsChanged, false)
	}
	if helm == "" {
		resolved, err := exec.LookPath("helm")
		if err != nil {
			return fail(fmt.Errorf("Helm not found on PATH: %w", err), false)
		}
		absHelm, err := filepath.Abs(resolved)
		if err != nil {
			return fail(err, false)
		}
		helm = absHelm
	}
	if !filepath.IsAbs(helm) {
		return fail(errors.New("--helm-binary must be absolute"), false)
	}
	inputs, realPaths, err := req.Inputs(ctx, helm)
	if err != nil {
		return fail(err, false)
	}
	placement := output
	if output != "" {
		absOut, err := filepath.Abs(output)
		if err != nil {
			return fail(err, false)
		}
		output = absOut
		placement = output
		entries, e := os.ReadDir(output)
		if e == nil && len(entries) != 0 {
			return fail(errors.New("output directory must be empty"), false)
		}
		if e != nil && !os.IsNotExist(e) {
			return fail(e, false)
		}
	} else {
		cacheDir, err := os.UserCacheDir()
		if err != nil {
			return fail(err, false)
		}
		placement, err = filepath.Abs(filepath.Join(cacheDir, "argo-workflows-ls", "render"))
		if err != nil {
			return fail(err, false)
		}
	}
	if err := renderOutputOutsideChart(req.ChartRealPath, placement); err != nil {
		return fail(err, false)
	}
	temp, kubeconfig, err := tempKubeconfig("argo-workflows-helm-")
	if err != nil {
		return fail(err, false)
	}
	defer os.RemoveAll(temp)

	env := append(baseToolEnv(kubeconfig),
		"HELM_PLUGINS="+filepath.Join(temp, "plugins"),
		"HELM_CACHE_HOME="+filepath.Join(temp, "cache"),
		"HELM_CONFIG_HOME="+filepath.Join(temp, "config"),
		"HELM_DATA_HOME="+filepath.Join(temp, "data"),
	)
	rawOut, rawErr, rawExit, err = toolRun(ctx, helm, []string{"version", "--short"}, env)
	toolVersion := strings.TrimSpace(string(rawOut))
	if err != nil {
		return fail(fmt.Errorf("Helm version failed (%d): %s: %w", rawExit, rawErr, err), false)
	}
	if !strings.HasPrefix(toolVersion, "v3.") && !strings.HasPrefix(toolVersion, "v4.") {
		return fail(fmt.Errorf("Helm 3 or 4 is required; got %s", toolVersion), false)
	}
	if !req.InputsEqual(ctx, helm, inputs, realPaths) {
		return fail(workspace.ErrRenderInputsChanged, false)
	}

	var writeFn func(string, []byte) error
	var verifyOut func() error
	if output == "" {
		s, err := rendercache.Create()
		if err != nil {
			return fail(err, false)
		}
		store = s
		output, writeFn, verifyOut = store.Directory, store.Write, store.Seal
		if err := renderOutputOutsideChart(req.ChartRealPath, store.Directory); err != nil {
			return fail(err, false)
		}
	} else {
		if err := os.MkdirAll(output, 0o755); err != nil {
			return fail(err, false)
		}
		c, err := openCustomRenderOutput(output)
		if err != nil {
			return fail(err, false)
		}
		custom = c
		writeFn, verifyOut = custom.write, custom.check
		if err := renderOutputOutsideChart(req.ChartRealPath, custom.real); err != nil {
			return fail(err, false)
		}
		if err := custom.check(); err != nil {
			return fail(err, false)
		}
	}

	command := req.Arguments()
	stdout, stderr, toolExit, execErr := toolRun(ctx, helm, command, env)
	rawOut, rawErr, rawExit = stdout, stderr, toolExit
	generated := filepath.Join(output, "rendered.yaml")
	inputsUnchanged, sum := req.InputsEqual(ctx, helm, inputs, realPaths), sha256.Sum256(stdout)
	if err := writeFn("helm.stdout", stdout); err != nil {
		return fail(err, false)
	}
	if err := writeFn("helm.stderr", stderr); err != nil {
		return fail(err, false)
	}

	report = &RenderReport{
		Command:         append([]string{helm}, command...),
		ToolVersion:     toolVersion,
		ExitCode:        toolExit,
		TargetVersion:   req.TargetVersion,
		Scope:           req.Scope,
		Root:            req.Root,
		SelectedFile:    req.SelectedFile,
		Profile:         req.Profile,
		Values:          req.Values,
		RequestIdentity: req.RequestIdentity,
		ReleaseName:     req.ReleaseName,
		Namespace:       req.Namespace,
		KubeVersion:     req.KubeVersion,
		APIVersions:     req.APIVersions,
		HelmIdentity:    map[string]string{"path": helm, "sha256": inputs[helm], "version": toolVersion},
		StdoutSHA256:    hex.EncodeToString(sum[:]),
		GeneratedFile:   generated,
		Chart:           req.Chart,
		InputSHA256:     inputs,
		InputRealPaths:  realPaths,
		InputsUnchanged: inputsUnchanged,
	}
	if execErr != nil {
		report.Error = execErr.Error()
	} else if !inputsUnchanged {
		report.Error = workspace.ErrRenderInputsChanged.Error()
	}
	if ctx.Err() != nil {
		report.Cancelled = true
		report.Error = ctx.Err().Error()
	}
	saveReport = func() error {
		data, e := json.MarshalIndent(report, "", "  ")
		if e != nil {
			return e
		}
		return writeFn("render-report.json", append(data, '\n'))
	}
	if execErr != nil {
		return fail(fmt.Errorf("Helm exited %d: %s: %w", toolExit, stderr, execErr), true)
	}
	if !inputsUnchanged {
		return fail(workspace.ErrRenderInputsChanged, true)
	}
	if err := writeFn("rendered.yaml", stdout); err != nil {
		return fail(err, true)
	}
	var verifiedRendered []byte
	if store != nil {
		var rErr error
		verifiedRendered, rErr = store.Read("rendered.yaml")
		if rErr != nil {
			return fail(rErr, true)
		}
	} else {
		var rErr error
		verifiedRendered, rErr = custom.readVerified("rendered.yaml", sum, len(stdout))
		if rErr != nil {
			return fail(rErr, true)
		}
	}

	var checked bytes.Buffer
	code := checkRenderedDocument(ctx, output, generated, req.TargetVersion, verifiedRendered, &checked, errW)
	report.CheckExitCode = code
	if !req.InputsEqual(ctx, helm, inputs, realPaths) {
		report.InputsUnchanged = false
		return fail(workspace.ErrRenderInputsChanged, true)
	}
	if err := saveReport(); err != nil {
		return fail(err, false)
	}
	if err := verifyOut(); err != nil {
		return fail(err, false)
	}
	if err := ctx.Err(); err != nil {
		return fail(err, false)
	}
	fmt.Fprintln(errW, "Generated YAML:", generated)
	if _, wErr := io.Copy(outW, &checked); wErr != nil {
		return 2, "", wErr
	}
	return code, generated, nil
}

func RenderForEditor(ctx context.Context, req workspace.RenderRequest) (M, error) {
	var stdout, stderr bytes.Buffer
	code, generated, rErr := renderResolved(ctx, req, "", "", &stdout, &stderr)
	if err := cmp.Or(ctx.Err(), rErr); err != nil {
		return nil, err
	}
	if code != 0 && code != 1 {
		return nil, fmt.Errorf("render-check failed: %s %s", stdout.String(), stderr.String())
	}
	var report M
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		return nil, err
	}
	return M{"exitCode": code, "generatedFile": generated, "report": report}, nil
}

func renderCache(args []string, outW, errW io.Writer) int {
	remove := ""
	if _, ok := parseFlags("render-cache", args, errW, []strFlag{{&remove, "remove", ""}}, nil); !ok {
		return 2
	}
	if remove != "" {
		if err := rendercache.Remove(remove); err != nil {
			_ = json.NewEncoder(outW).Encode(RenderCacheRemoveReport{Removed: false, Directory: remove, Error: err.Error()})
			return 2
		}
		return writeJSON(outW, errW, RenderCacheRemoveReport{Removed: true, Directory: remove}, 0)
	}
	entries, err := rendercache.List()
	if err != nil {
		fmt.Fprintln(errW, err)
		return 2
	}
	return writeJSON(outW, errW, RenderCacheListReport{Entries: entries}, 0)
}
