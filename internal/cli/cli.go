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
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/lsp"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/rendercache"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

type (
	M            = map[string]any
	arguments    []string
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
	cliErr struct {
		err    error
		report bool
	}
	strFlag struct {
		dst       *string
		name, def string
	}
)

func (a *arguments) String() string        { return strings.Join(*a, ",") }
func (a *arguments) Set(v string) error    { *a = append(*a, v); return nil }
func pick[T any](c bool, a, b T) T         { return map[bool]T{true: a, false: b}[c] }
func cmust[T any](v T, err error) T        { ccheck(err); return v }
func addIf[T any](s *[]T, ok bool, v ...T) { doIf(ok, func() { *s = append(*s, v...) }) }
func setIf[T any](p *T, ok bool, v T)      { doIf(ok, func() { *p = v }) }
func closeAll(files ...io.Closer) {
	each(files, func(f io.Closer) { doIf(f != nil, func() { _ = f.Close() }) })
}
func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func each[T any](s []T, fn func(T)) {
	for _, x := range s {
		fn(x)
	}
}
func ccheck(err error)                   { doIf(err != nil, func() { panic(cliErr{err: err}) }) }
func creq(ok bool, f string, a ...any)   { doIf(!ok, func() { panic(cliErr{err: fmt.Errorf(f, a...)}) }) }
func Run(a []string, o, e io.Writer) int { return RunContext(context.Background(), a, o, e) }
func ccatch(errp *error) {
	if r := recover(); r != nil {
		ce, ok := r.(cliErr)
		doIf(!ok, func() { panic(r) })
		*errp = ce.err
	}
}
func writeJSON(w, errW io.Writer, v any, okCode int) int {
	err := json.NewEncoder(w).Encode(v)
	doIf(err != nil, func() { fmt.Fprintln(errW, err) })
	return pick(err != nil, 2, okCode)
}
func commandContext(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(sigCtx, d)
	return ctx, func() { cancel(); stop() }
}
func parseFlags(name string, args []string, errW io.Writer, strs []strFlag, extra func(*flag.FlagSet)) (*flag.FlagSet, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errW)
	each(strs, func(f strFlag) { fs.StringVar(f.dst, f.name, f.def, "") })
	doIf(extra != nil, func() { extra(fs) })
	return fs, fs.Parse(args) == nil && fs.NArg() == 0
}
func RunContext(parent context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: argo-workflows-ls <version --json | check | explain-config | serve --stdio | render-check | render-cache | lint-official | help>")
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		if len(args) != 1 {
			return 2
		}
		_, err := fmt.Fprintln(stdout, "argo-workflows-ls commands:\n  version --json\n  check [--root <dir>] [--scope <name>] [--file <path>] [--target-version <auto|x.y.z>] [--format human|json] [--warnings-as-errors]\n  explain-config [--root <dir>] [--file <path>]\n  serve --stdio\n  render-check [--root <dir>] [--scope <name>] [--profile <name>] [--chart <dir>] [--file <path>] [--target-version <x.y.z>] [--helm-binary <path>] [--output <dir>]\n  render-cache [--remove <dir>]\n  lint-official --argo-binary <abs-path> [--root <dir>] [--scope <name>] [--target-version <x.y.z>]\n  help\n\nAutomatic compatibility across the embedded supported releases is enabled by default; exact version pins remain available.")
		doIf(err != nil, func() { fmt.Fprintln(stderr, err) })
		return pick(err != nil, 2, 0)
	case "version", "serve":
		want := pick(args[0] == "version", "--json", "--stdio")
		if len(args) != 2 || args[1] != want {
			fmt.Fprintln(stderr, "usage: "+args[0]+" "+want)
			return 2
		}
		if args[0] == "serve" {
			return lsp.Serve(os.Stdin, stdout, stderr, RenderForEditor)
		}
		return writeJSON(stdout, stderr, M{"product": "argo-workflows", "serverVersion": buildinfo.ServerVersion, "adapterContractVersion": 1, "analysisReady": true, "defaultTargetVersion": compat.DefaultVersion, "acceptedTargetVersions": compat.SupportedVersions(), "supportedTargetVersions": compat.SupportedVersions(), "supportedMajors": compat.SupportedMajors(), "supportedVersionRange": compat.SupportedRange(), "automaticVersionSupport": true, "configSchemaVersions": []int{1, 2}, "reportSchemaVersions": []int{1}, "toolkitVersion": buildinfo.ToolkitVersion(), "catalogHash": compat.Hash(), "sourceCommit": buildinfo.Commit(), "dirty": buildinfo.IsDirty(), "buildMode": buildinfo.BuildMode}, 0)
	case "check":
		return runCheck(parent, args[1:], stdout, stderr)
	case "render-check", "lint-official":
		ctx, cancel := commandContext(parent, 30*time.Second)
		defer cancel()
		return pick(args[0] == "render-check", renderCheckContext, lintOfficialContext)(ctx, args[1:], stdout, stderr)
	case "render-cache":
		return renderCache(args[1:], stdout, stderr)
	case "explain-config":
		return runExplainConfig(parent, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command: %s (run \"argo-workflows-ls help\" for available commands)\n", args[0])
		return 2
	}
}
func runCheck(parent context.Context, args []string, stdout, stderr io.Writer) int {
	root, format, scope, file, target, warnErr := "", "", "", "", "", false
	if _, ok := parseFlags("check", args, stderr, []strFlag{{&root, "root", "."}, {&format, "format", "human"}, {&scope, "scope", ""}, {&file, "file", ""}, {&target, "target-version", ""}}, func(fs *flag.FlagSet) { fs.BoolVar(&warnErr, "warnings-as-errors", false, "") }); !ok {
		return 2
	}
	if format != "json" && format != "human" {
		fmt.Fprintf(stderr, "invalid format %q: expected \"json\" or \"human\"\n", format)
		return 2
	}
	started, configErrors, notEvaluated, diagnostics, targets, filesAnalyzed, resourcesAnalyzed, filter, analysisErr := time.Now(), []string{}, []string{}, []analysis.Diagnostic{}, []workspace.Target{}, 0, 0, "", error(nil)
	doIf(file != "", func() {
		abs, err := filepath.Abs(file)
		doIf(err == nil, func() { filter, err = fileuri.FromPath(abs) })
		addIf(&configErrors, err != nil, fmt.Sprint(err))
	})
	ctx, cancel := commandContext(parent, 5*time.Second)
	defer cancel()
	ctx = analysis.WithInvocation(ctx)
	if input, err := workspace.LoadContext(ctx, root, scope, target); err != nil {
		analysisErr, configErrors = ctx.Err(), append(configErrors, err.Error())
	} else {
		targets, notEvaluated = append(targets, input.Targets...), append(notEvaluated, input.NotEvaluated...)
		each(input.Targets, func(t workspace.Target) { addIf(&notEvaluated, t.Experimental, compat.ExperimentalReason(t.Version)) })
		if len(input.Targets) == 0 {
			ver := input.Config.TargetVersion
			each(input.Config.Scopes, func(cfg workspace.Scope) {
				setIf(&ver, cfg.Name == scope && cfg.TargetVersion != "", cfg.TargetVersion)
			})
			ver = cmp.Or(target, ver)
			addIf(&notEvaluated, !compat.Accepted(ver), compat.ExperimentalReason(ver))
		}
		localResults, incompleteTargets, matched := map[source.URI]analysis.Result{}, map[string]bool{}, filter == ""
		for i := 0; i < len(input.Documents) && ctx.Err() == nil; i++ {
			doc := input.Documents[i]
			res := analysis.AnalyzeSchema(ctx, doc.Snapshot, doc.Target.Version)
			localResults[doc.Snapshot.URI()], notEvaluated = res, append(notEvaluated, res.NotEvaluated...)
			doIf(!res.Completed, func() { incompleteTargets[doc.Target.ID] = true })
			if filter == "" || filter == string(doc.Snapshot.URI()) {
				for i := range res.Diagnostics {
					res.Diagnostics[i].TargetID = doc.Target.ID
				}
				diagnostics, matched = append(diagnostics, res.Diagnostics...), true
			}
		}
		extDiags, completion := analysis.ExternalDiagnostics(ctx, input)
		analysisErr = ctx.Err()
		each(input.Documents, func(doc workspace.Document) {
			doIf(!completion[doc.Snapshot.URI()].Completed, func() {
				incompleteTargets[doc.Target.ID] = true
				addIf(&notEvaluated, localResults[doc.Snapshot.URI()].Completed, "external analysis incomplete: "+string(doc.Snapshot.URI()))
			})
		})
		for i := range targets {
			targets[i].AnalysisComplete = !targets[i].Experimental && !incompleteTargets[targets[i].ID] && !input.IncompleteScopes[targets[i].ID] && len(input.NotEvaluated) == 0 && analysisErr == nil
		}
		for uri, local := range localResults {
			doIf(completion[uri].Completed && local.Completed, func() { filesAnalyzed++ })
			each(local.Resources, func(sp source.Span) { doIf(completion[uri].Resources[sp], func() { resourcesAnalyzed++ }) })
		}
		each(extDiags, func(d analysis.Diagnostic) { addIf(&diagnostics, filter == "" || filter == d.URI, d) })
		addIf(&configErrors, !matched, "file is not part of the selected scope")
	}
	addIf(&notEvaluated, analysisErr != nil, fmt.Sprint(analysisErr))
	complete, hasErr := len(configErrors) == 0 && len(notEvaluated) == 0 && analysisErr == nil, slices.ContainsFunc(diagnostics, func(d analysis.Diagnostic) bool { return d.Severity == "Error" || warnErr && d.Severity == "Warning" })
	exitCode := pick(analysisErr != nil, 3, pick(!complete, 2, pick(hasErr, 1, 0)))
	if format == "json" {
		return writeJSON(stdout, stderr, M{"reportSchemaVersion": 1, "product": "argo-workflows", "toolVersion": buildinfo.ServerVersion, "catalogHash": compat.Hash(), "inputSource": "disk", "validationScope": "local-editing-contract", "analysisComplete": complete, "notEvaluated": notEvaluated, "filesAnalyzed": filesAnalyzed, "resourcesAnalyzed": resourcesAnalyzed, "targets": targets, "diagnostics": diagnostics, "configurationErrors": configErrors, "elapsedMilliseconds": time.Since(started).Milliseconds()}, exitCode)
	}
	for _, d := range diagnostics {
		if _, err := fmt.Fprintf(stdout, "%s:%d:%d: %s %s\n", d.URI, d.Range.Start.Line+1, d.Range.Start.Character+1, d.Code, d.Message); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	doIf(!complete, func() { fmt.Fprintln(stderr, "analysis incomplete:", notEvaluated, configErrors) })
	return exitCode
}
func runExplainConfig(parent context.Context, args []string, stdout, stderr io.Writer) (rc int) {
	root, file, err := "", "", error(nil)
	if _, ok := parseFlags("explain-config", args, stderr, []strFlag{{&root, "root", "."}, {&file, "file", ""}}, nil); !ok {
		return 2
	}
	defer func() { doIf(err != nil, func() { fmt.Fprintln(stderr, err); rc = 2 }) }()
	defer ccatch(&err)
	ctx, cancel := context.WithTimeout(analysis.WithInvocation(parent), 5*time.Second)
	defer cancel()
	input := cmust(workspace.LoadContext(ctx, root, "", ""))
	result := M{"product": "argo-workflows", "schemaVersion": 1, "root": input.Root, "inputSource": "disk", "configuration": input.Config, "targets": input.Targets, "analysisReady": true, "notEvaluated": input.NotEvaluated}
	if file != "" {
		uri := cmust(fileuri.FromPath(pick(filepath.IsAbs(file), file, filepath.Join(input.Root, file))))
		idx := slices.IndexFunc(input.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri })
		creq(idx >= 0, "file is not part of the selected disk workspace")
		doc := input.Documents[idx]
		status := analysis.ExplainDocument(ctx, doc, "disk", nil, !input.IncompleteScopes[doc.Target.ID])
		status.ExplainCompatibility(ctx, doc, input)
		result["analysis"] = status
	}
	return writeJSON(stdout, stderr, result, 0)
}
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
	doIf(runtime.GOOS == "windows", func() {
		each(strings.Fields("SYSTEMROOT SYSTEMDRIVE WINDIR PATHEXT TEMP TMP USERPROFILE LOCALAPPDATA APPDATA COMSPEC"), func(k string) { addIf(&env, os.Getenv(k) != "", k+"="+os.Getenv(k)) })
	})
	return env
}
func tempKubeconfig(prefix string) (dir, kc string, err error) {
	defer ccatch(&err)
	dir = cmust(os.MkdirTemp("", prefix))
	kc = filepath.Join(dir, "kubeconfig")
	if wErr := os.WriteFile(kc, []byte("apiVersion: v1\nkind: Config\nclusters: []\ncontexts: []\nusers: []\n"), 0o600); wErr != nil {
		os.RemoveAll(dir)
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
	doIf(err != nil, func() { code = 2; doIf(cmd.ProcessState != nil, func() { code = cmd.ProcessState.ExitCode() }) })
	setIf(&err, budget.overflow, fmt.Errorf("combined command output exceeds 10 MiB"))
	setIf(&err, parent.Err() != nil, parent.Err())
	return stdout.buffer.Bytes(), stderr.buffer.Bytes(), code, err
}
func commandFailure(ctx context.Context, outW, errW io.Writer, op string, err error, stdout, stderr []byte, code int) int {
	doIf(ctx.Err() != nil, func() { err = ctx.Err() })
	return writeJSON(outW, errW, M{"operation": op, "product": "argo-workflows", "analysisComplete": false, "error": err.Error(), "toolExitCode": code, "stdout": string(stdout), "stderr": string(stderr)}, pick(ctx.Err() != nil, 3, 2))
}
func renderCheckContext(ctx context.Context, args []string, outW, errW io.Writer) int {
	opt, helm, output, values, apiVersions, conflict := workspace.RenderOptions{}, "", "", arguments(nil), arguments(nil), ""
	fs, ok := parseFlags("render-check", args, errW, []strFlag{{&opt.Root, "root", "."}, {&opt.Scope, "scope", ""}, {&opt.TargetVersion, "target-version", ""}, {&opt.Profile, "profile", ""}, {&opt.Chart, "chart", ""}, {&opt.File, "file", ""}, {&opt.ReleaseName, "release-name", "argo-ls"}, {&opt.Namespace, "namespace", "default"}, {&opt.KubeVersion, "kube-version", "1.31.0"}, {&helm, "helm-binary", ""}, {&output, "output", ""}}, func(fs *flag.FlagSet) { fs.Var(&values, "values", ""); fs.Var(&apiVersions, "api-version", "") })
	if !ok {
		return 2
	}
	opt.Values, opt.APIVersions = values, apiVersions
	fs.Visit(func(f *flag.Flag) {
		setIf(&conflict, slices.Contains(strings.Fields("chart values release-name namespace kube-version api-version"), f.Name), f.Name)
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
		if real, err := filepath.EvalSymlinks(current); err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			if rel, e := filepath.Rel(chart, real); e != nil || rel == "." || rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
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
func openCustomRenderOutput(path string) (out *customRenderOutput, err error) {
	var root *os.Root
	defer func() { doIf(err != nil && root != nil, func() { root.Close(); out = nil }) }()
	defer ccatch(&err)
	real := cmust(filepath.EvalSymlinks(path))
	root = cmust(os.OpenRoot(real))
	f := cmust(root.Open("."))
	info, se := f.Stat()
	f.Close()
	ccheck(se)
	out = &customRenderOutput{root, path, real, info}
	ccheck(out.check())
	return out, nil
}
func (o *customRenderOutput) check() error {
	real, err := filepath.EvalSymlinks(o.path)
	info, se := os.Stat(o.path)
	if err != nil || se != nil || real != o.real || !info.IsDir() || !os.SameFile(info, o.identity) {
		return fmt.Errorf("custom output directory changed during render; refusing redirected writes or publication")
	}
	return nil
}
func (o *customRenderOutput) write(name string, data []byte) (err error) {
	defer ccatch(&err)
	ccheck(o.check())
	f := cmust(o.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644))
	n, wErr := f.Write(data)
	ccheck(cmp.Or(wErr, f.Close()))
	creq(n == len(data), "%v", io.ErrShortWrite)
	return o.check()
}
func renderResolved(ctx context.Context, req workspace.RenderRequest, helm, output string, outW, errW io.Writer) (exitCode int, generated string, retErr error) {
	rawOut, rawErr, rawExit, store, custom, saveReport, report := []byte(nil), []byte(nil), 0, (*rendercache.Store)(nil), (*customRenderOutput)(nil), (func() error)(nil), M(nil)
	defer func() {
		if r := recover(); r != nil {
			ce, ok := r.(cliErr)
			doIf(!ok, func() { panic(r) })
			err := ce.err
			if ce.report && saveReport != nil {
				report["error"] = err.Error()
				doIf(ctx.Err() != nil, func() { report["cancelled"], report["error"] = true, ctx.Err().Error() })
				if sErr := saveReport(); sErr != nil {
					err = fmt.Errorf("%w; preserving render report: %v", err, sErr)
				}
			}
			if store != nil {
				if sErr := store.Seal(); sErr != nil {
					err = fmt.Errorf("%w; sealing render evidence: %v", err, sErr)
				}
			}
			exitCode, generated, retErr = commandFailure(ctx, outW, errW, "render-check", err, rawOut, rawErr, rawExit), "", err
		}
		doIf(store != nil, func() { _ = store.Close() })
		doIf(custom != nil, func() { _ = custom.root.Close() })
	}()
	failRep := func(err error) { doIf(err != nil, func() { panic(cliErr{err: err, report: true}) }) }
	ccheck(pick(req.Current(ctx), nil, workspace.ErrRenderInputsChanged))
	if helm == "" {
		resolved, err := exec.LookPath("helm")
		creq(err == nil, "Helm not found on PATH: %v", err)
		helm = cmust(filepath.Abs(resolved))
	}
	creq(filepath.IsAbs(helm), "--helm-binary must be absolute")
	inputs, realPaths, err := req.Inputs(ctx, helm)
	ccheck(err)
	placement := output
	if output != "" {
		output = cmust(filepath.Abs(output))
		placement = output
		entries, e := os.ReadDir(output)
		creq(e == nil && len(entries) == 0 || os.IsNotExist(e), "%v", pick(e == nil, errors.New("output directory must be empty"), e))
	} else {
		placement = cmust(filepath.Abs(filepath.Join(cmust(os.UserCacheDir()), "argo-workflows-ls", "render")))
	}
	ccheck(renderOutputOutsideChart(req.ChartRealPath, placement))
	temp, kubeconfig, err := tempKubeconfig("argo-workflows-helm-")
	ccheck(err)
	defer os.RemoveAll(temp)
	env := append(baseToolEnv(kubeconfig), "HELM_PLUGINS="+filepath.Join(temp, "plugins"), "HELM_CACHE_HOME="+filepath.Join(temp, "cache"), "HELM_CONFIG_HOME="+filepath.Join(temp, "config"), "HELM_DATA_HOME="+filepath.Join(temp, "data"))
	rawOut, rawErr, rawExit, err = toolRun(ctx, helm, []string{"version", "--short"}, env)
	toolVersion := strings.TrimSpace(string(rawOut))
	creq(err == nil, "Helm version failed (%d): %s: %v", rawExit, rawErr, err)
	creq(strings.HasPrefix(toolVersion, "v3.") || strings.HasPrefix(toolVersion, "v4."), "Helm 3 or 4 is required; got %s", toolVersion)
	ccheck(pick(req.InputsEqual(ctx, helm, inputs, realPaths), nil, workspace.ErrRenderInputsChanged))
	write, verifyOut := (func(string, []byte) error)(nil), (func() error)(nil)
	if output == "" {
		store = cmust(rendercache.Create())
		output, write, verifyOut = store.Directory, store.Write, store.Seal
	} else {
		ccheck(os.MkdirAll(output, 0o755))
		custom = cmust(openCustomRenderOutput(output))
		write, verifyOut = custom.write, custom.check
	}
	ccheck(renderOutputOutsideChart(req.ChartRealPath, output))
	command := req.Arguments()
	stdout, stderr, toolExit, execErr := toolRun(ctx, helm, command, env)
	rawOut, rawErr, rawExit, generated = stdout, stderr, toolExit, filepath.Join(output, "rendered.yaml")
	inputsUnchanged, sum := req.InputsEqual(ctx, helm, inputs, realPaths), sha256.Sum256(stdout)
	ccheck(write("helm.stdout", stdout))
	ccheck(write("helm.stderr", stderr))
	report = M{"command": append([]string{helm}, command...), "toolVersion": toolVersion, "exitCode": toolExit, "targetVersion": req.TargetVersion, "scope": req.Scope, "root": req.Root, "selectedFile": req.SelectedFile, "profile": req.Profile, "values": req.Values, "requestIdentity": req.RequestIdentity, "releaseName": req.ReleaseName, "namespace": req.Namespace, "kubeVersion": req.KubeVersion, "apiVersions": req.APIVersions, "helmIdentity": map[string]string{"path": helm, "sha256": inputs[helm], "version": toolVersion}, "stdoutSha256": hex.EncodeToString(sum[:]), "generatedFile": generated, "chart": req.Chart, "inputSha256": inputs, "inputRealPaths": realPaths, "inputsUnchanged": inputsUnchanged}
	doIf(execErr != nil, func() { report["error"] = execErr.Error() })
	doIf(execErr == nil && !inputsUnchanged, func() { report["error"] = workspace.ErrRenderInputsChanged.Error() })
	doIf(ctx.Err() != nil, func() { report["cancelled"], report["error"] = true, ctx.Err().Error() })
	saveReport = func() error {
		data, e := json.MarshalIndent(report, "", "  ")
		if e != nil {
			return e
		}
		return write("render-report.json", append(data, '\n'))
	}
	doIf(execErr != nil, func() { failRep(fmt.Errorf("Helm exited %d: %s: %w", toolExit, stderr, execErr)) })
	failRep(pick(inputsUnchanged, nil, workspace.ErrRenderInputsChanged))
	failRep(write("rendered.yaml", stdout))
	doIf(custom != nil, func() { failRep(custom.check()) })
	var checked bytes.Buffer
	code := RunContext(ctx, []string{"check", "--root", output, "--target-version", req.TargetVersion, "--format", "json"}, &checked, errW)
	report["checkExitCode"] = code
	doIf(!req.InputsEqual(ctx, helm, inputs, realPaths), func() { report["inputsUnchanged"] = false; failRep(workspace.ErrRenderInputsChanged) })
	ccheck(saveReport())
	ccheck(verifyOut())
	ccheck(ctx.Err())
	fmt.Fprintln(errW, "Generated YAML:", generated)
	_, wErr := io.Copy(outW, &checked)
	return pick(wErr != nil, 2, code), pick(wErr != nil, "", generated), wErr
}
func lintOfficialContext(ctx context.Context, args []string, outW, errW io.Writer) (exitCode int) {
	root, scope, target, argo, rawOut, rawErr, rawExit, err := "", "", "", "", []byte(nil), []byte(nil), 0, error(nil)
	if _, ok := parseFlags("lint-official", args, errW, []strFlag{{&root, "root", "."}, {&scope, "scope", ""}, {&target, "target-version", ""}, {&argo, "argo-binary", ""}}, nil); !ok {
		return 2
	}
	defer func() {
		doIf(err != nil, func() { exitCode = commandFailure(ctx, outW, errW, "lint-official", err, rawOut, rawErr, rawExit) })
	}()
	defer ccatch(&err)
	creq(filepath.IsAbs(argo), "--argo-binary must be an absolute path")
	w := cmust(workspace.LoadContext(ctx, root, scope, target))
	creq(len(w.Config.Scopes) <= 1 || scope != "", "multiple scopes require explicit --scope")
	version := w.Config.TargetVersion
	each(w.Config.Scopes, func(s workspace.Scope) {
		setIf(&version, (s.Name == scope || scope == "" && len(w.Config.Scopes) == 1) && s.TargetVersion != "", s.TargetVersion)
	})
	version = cmp.Or(target, version)
	ccheck(compat.Resolve(version))
	creq(len(w.Documents) > 0, "no YAML input in selected scope")
	temp, kubeconfig, kErr := tempKubeconfig("argo-workflows-lint-")
	ccheck(kErr)
	defer os.RemoveAll(temp)
	env := baseToolEnv(kubeconfig)
	rawOut, rawErr, rawExit, kErr = toolRun(ctx, argo, []string{"version", "--short"}, env)
	toolVersion := strings.TrimSpace(string(rawOut))
	creq(kErr == nil, "Argo version failed (%d): %s: %v", rawExit, rawErr, kErr)
	creq(toolVersion == "argo: v"+version, "Argo CLI version %q does not match exact target %s", toolVersion, version)
	rawOut, rawErr, rawExit, kErr = toolRun(ctx, argo, []string{"lint", "--help"}, env)
	creq(kErr == nil && bytes.Contains(rawOut, []byte("--offline")), "official offline lint is unavailable: %s", rawErr)
	cmd, inputHashes := []string{"lint", "--offline", "--no-color", "--output", "simple", "--kubeconfig", kubeconfig}, map[string]string{}
	each(w.Documents, func(doc workspace.Document) {
		p, sum := cmust(fileuri.Path(string(doc.Snapshot.URI()))), sha256.Sum256([]byte(doc.Snapshot.Text()))
		cmd, inputHashes[p] = append(cmd, p), hex.EncodeToString(sum[:])
	})
	stdout, stderr, code, execErr := toolRun(ctx, argo, cmd, env)
	report := M{"operation": "lint-official", "product": "argo-workflows", "toolVersion": toolVersion, "targetVersion": version, "command": append([]string{argo}, cmd...), "toolExitCode": code, "stdout": string(stdout), "stderr": string(stderr), "inputHashes": inputHashes, "analysisComplete": false}
	finish := func(res string, rc int) int {
		doIf(res != "", func() { report["officialResult"] = res })
		return writeJSON(outW, errW, report, rc)
	}
	if ctx.Err() != nil {
		report["error"] = ctx.Err().Error()
		return finish("", 3)
	}
	doIf(execErr != nil, func() { report["error"] = execErr.Error() })
	if code == 0 && execErr == nil && strings.TrimSpace(string(stdout)) == "no linting errors found!" {
		return finish("passed", 0)
	}
	if _, ok := execErr.(*exec.ExitError); ok && code == 1 {
		return finish("failed", 1)
	}
	doIf(code == 0, func() { report["error"] = "unrecognized official lint success output" })
	return finish("unavailable", 2)
}
func RenderForEditor(ctx context.Context, req workspace.RenderRequest) (res M, err error) {
	defer ccatch(&err)
	var stdout, stderr bytes.Buffer
	code, generated, rErr := renderResolved(ctx, req, "", "", &stdout, &stderr)
	ccheck(cmp.Or(ctx.Err(), rErr))
	creq(code == 0 || code == 1, "render-check failed: %s %s", stdout.String(), stderr.String())
	var report M
	ccheck(json.Unmarshal(stdout.Bytes(), &report))
	return M{"exitCode": code, "generatedFile": generated, "report": report}, nil
}
func renderCache(args []string, outW, errW io.Writer) int {
	remove := ""
	if _, ok := parseFlags("render-cache", args, errW, []strFlag{{&remove, "remove", ""}}, nil); !ok {
		return 2
	}
	if remove != "" {
		if err := rendercache.Remove(remove); err != nil {
			_ = json.NewEncoder(outW).Encode(M{"removed": false, "directory": remove, "error": err.Error()})
			return 2
		}
		return writeJSON(outW, errW, M{"removed": true, "directory": remove}, 0)
	}
	entries, err := rendercache.List()
	if err != nil {
		fmt.Fprintln(errW, err)
		return 2
	}
	return writeJSON(outW, errW, M{"entries": entries}, 0)
}
