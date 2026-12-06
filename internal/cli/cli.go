// Package cli implements the argo-workflows-ls command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/lsp"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/rendercache"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
)

type (
	M         = map[string]any
	arguments []string
	strFlag   struct {
		dst       *string
		name, def string
	}
	diagFlags struct {
		logLevel   string
		cpuProfile string
		memProfile string
	}
	VersionInfo struct {
		Product                 string            `json:"product"`
		ServerVersion           string            `json:"serverVersion"`
		AdapterContractVersion  int               `json:"adapterContractVersion"`
		AnalysisReady           bool              `json:"analysisReady"`
		DefaultTargetVersion    string            `json:"defaultTargetVersion"`
		AcceptedTargetVersions  []string          `json:"acceptedTargetVersions"`
		SupportedTargetVersions []string          `json:"supportedTargetVersions"`
		SupportedMajors         []int             `json:"supportedMajors"`
		SupportedVersionRange   map[string]string `json:"supportedVersionRange"`
		AutomaticVersionSupport bool              `json:"automaticVersionSupport"`
		ConfigSchemaVersions    []int             `json:"configSchemaVersions"`
		ReportSchemaVersions    []int             `json:"reportSchemaVersions"`
		ToolkitVersion          string            `json:"toolkitVersion"`
		CatalogHash             string            `json:"catalogHash"`
		SourceCommit            any               `json:"sourceCommit"`
		Dirty                   bool              `json:"dirty"`
		BuildMode               string            `json:"buildMode"`
		GoVersion               string            `json:"goVersion"`
		ParserBackend           string            `json:"parserBackend"`
		CGOEnabled              bool              `json:"cgoEnabled"`
		BuildTags               []string          `json:"buildTags"`
	}
	CheckReport struct {
		ReportSchemaVersion int                   `json:"reportSchemaVersion"`
		Product             string                `json:"product"`
		ToolVersion         string                `json:"toolVersion"`
		CatalogHash         string                `json:"catalogHash"`
		InputSource         string                `json:"inputSource"`
		ValidationScope     string                `json:"validationScope"`
		AnalysisComplete    bool                  `json:"analysisComplete"`
		NotEvaluated        []string              `json:"notEvaluated"`
		FilesAnalyzed       int                   `json:"filesAnalyzed"`
		ResourcesAnalyzed   int                   `json:"resourcesAnalyzed"`
		Targets             []workspace.Target    `json:"targets"`
		Diagnostics         []analysis.Diagnostic `json:"diagnostics"`
		ConfigurationErrors []string              `json:"configurationErrors"`
		ElapsedMilliseconds int64                 `json:"elapsedMilliseconds"`
	}
	ExplainConfigReport struct {
		Product       string                        `json:"product"`
		SchemaVersion int                           `json:"schemaVersion"`
		Root          string                        `json:"root"`
		InputSource   string                        `json:"inputSource"`
		Configuration workspace.Config              `json:"configuration"`
		Targets       []workspace.Target            `json:"targets"`
		AnalysisReady bool                          `json:"analysisReady"`
		NotEvaluated  []string                      `json:"notEvaluated"`
		Deprecations  []workspace.Deprecation       `json:"deprecations,omitempty"`
		Analysis      *analysis.AnalysisExplanation `json:"analysis,omitempty"`
	}
	CommandFailureReport struct {
		Operation        string `json:"operation"`
		Product          string `json:"product"`
		AnalysisComplete bool   `json:"analysisComplete"`
		Error            string `json:"error"`
		ToolExitCode     int    `json:"toolExitCode"`
		Stdout           string `json:"stdout"`
		Stderr           string `json:"stderr"`
	}
	RenderCacheListReport struct {
		Entries []rendercache.Entry `json:"entries"`
	}
	RenderCacheRemoveReport struct {
		Removed   bool   `json:"removed"`
		Directory string `json:"directory"`
		Error     string `json:"error,omitempty"`
	}
	LintOfficialReport struct {
		Operation        string            `json:"operation"`
		Product          string            `json:"product"`
		ToolVersion      string            `json:"toolVersion"`
		TargetVersion    string            `json:"targetVersion"`
		Command          []string          `json:"command"`
		ToolExitCode     int               `json:"toolExitCode"`
		Stdout           string            `json:"stdout"`
		Stderr           string            `json:"stderr"`
		InputHashes      map[string]string `json:"inputHashes"`
		AnalysisComplete bool              `json:"analysisComplete"`
		OfficialResult   string            `json:"officialResult,omitempty"`
		Error            string            `json:"error,omitempty"`
	}
	RenderReport struct {
		Command         []string                `json:"command"`
		ToolVersion     string                  `json:"toolVersion"`
		ExitCode        int                     `json:"exitCode"`
		TargetVersion   string                  `json:"targetVersion"`
		Scope           string                  `json:"scope"`
		Root            string                  `json:"root"`
		SelectedFile    string                  `json:"selectedFile"`
		Profile         string                  `json:"profile"`
		Values          []workspace.RenderValue `json:"values"`
		RequestIdentity string                  `json:"requestIdentity"`
		ReleaseName     string                  `json:"releaseName"`
		Namespace       string                  `json:"namespace"`
		KubeVersion     string                  `json:"kubeVersion"`
		APIVersions     []string                `json:"apiVersions"`
		HelmIdentity    map[string]string       `json:"helmIdentity"`
		StdoutSHA256    string                  `json:"stdoutSha256"`
		GeneratedFile   string                  `json:"generatedFile"`
		Chart           string                  `json:"chart"`
		InputSHA256     map[string]string       `json:"inputSha256"`
		InputRealPaths  map[string]string       `json:"inputRealPaths"`
		InputsUnchanged bool                    `json:"inputsUnchanged"`
		CheckExitCode   int                     `json:"checkExitCode,omitempty"`
		Cancelled       bool                    `json:"cancelled,omitempty"`
		Error           string                  `json:"error,omitempty"`
	}
)

func (a *arguments) String() string     { return strings.Join(*a, ",") }
func (a *arguments) Set(v string) error { *a = append(*a, v); return nil }

func (d *diagFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&d.logLevel, "log-level", "", "structured log level (off|error|warn|info|debug)")
	fs.StringVar(&d.cpuProfile, "cpuprofile", "", "write CPU profile to file")
	fs.StringVar(&d.memProfile, "memprofile", "", "write heap profile to file")
}

func (d diagFlags) setup(ctx context.Context, stderr io.Writer) (context.Context, func(), error) {
	logger := applog.FromEnv(stderr)
	if d.logLevel != "" {
		lvl, err := applog.ParseLevel(d.logLevel)
		if err != nil {
			return ctx, func() {}, err
		}
		logger = applog.New(stderr, lvl)
	}
	ctx = applog.WithLogger(ctx, logger)
	var cpuFile *os.File
	if d.cpuProfile != "" {
		f, err := os.Create(d.cpuProfile)
		if err != nil {
			return ctx, func() {}, fmt.Errorf("create cpuprofile: %w", err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			return ctx, func() {}, fmt.Errorf("start cpuprofile: %w", err)
		}
		cpuFile = f
	}
	cleanup := func() {
		if cpuFile != nil {
			pprof.StopCPUProfile()
			_ = cpuFile.Close()
		}
		if d.memProfile != "" {
			if f, err := os.Create(d.memProfile); err == nil {
				runtime.GC()
				_ = pprof.WriteHeapProfile(f)
				_ = f.Close()
			} else {
				logger.Error("write memprofile failed", "path", d.memProfile, "error", err)
			}
		}
	}
	return ctx, cleanup, nil
}

func closeAll(files ...io.Closer) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func Run(a []string, o, e io.Writer) int { return RunContext(context.Background(), a, o, e) }

func writeJSON(w, errW io.Writer, v any, okCode int) int {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		fmt.Fprintln(errW, err)
		return 2
	}
	return okCode
}

func commandContext(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	sigCtx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(sigCtx, d)
	return ctx, func() { cancel(); stop() }
}

func parseFlags(name string, args []string, errW io.Writer, strs []strFlag, extra func(*flag.FlagSet)) (*flag.FlagSet, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errW)
	for _, f := range strs {
		fs.StringVar(f.dst, f.name, f.def, "")
	}
	if extra != nil {
		extra(fs)
	}
	return fs, fs.Parse(args) == nil && fs.NArg() == 0
}

func commandFailure(ctx context.Context, outW, errW io.Writer, op string, err error, stdout, stderr []byte, code int) int {
	exitCode := 2
	if ctx.Err() != nil {
		err = ctx.Err()
		exitCode = 3
	}
	return writeJSON(outW, errW, CommandFailureReport{
		Operation:        op,
		Product:          "argo-workflows",
		AnalysisComplete: false,
		Error:            err.Error(),
		ToolExitCode:     code,
		Stdout:           string(stdout),
		Stderr:           string(stderr),
	}, exitCode)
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
		_, err := fmt.Fprintln(stdout, "argo-workflows-ls commands:\n  version --json\n  check [--root <dir>] [--scope <name>] [--file <path>] [--target-version <auto|x.y.z>] [--format human|json] [--warnings-as-errors] [--log-level <level>] [--cpuprofile <path>] [--memprofile <path>]\n  explain-config [--root <dir>] [--file <path>] [--log-level <level>]\n  serve --stdio [--log-level <level>] [--cpuprofile <path>] [--memprofile <path>]\n  render-check [--root <dir>] [--scope <name>] [--profile <name>] [--chart <dir>] [--file <path>] [--target-version <x.y.z>] [--helm-binary <path>] [--output <dir>] [--log-level <level>]\n  render-cache [--remove <dir>]\n  lint-official --argo-binary <abs-path> [--root <dir>] [--scope <name>] [--target-version <x.y.z>] [--log-level <level>]\n  help\n\nAutomatic compatibility across the embedded supported releases is enabled by default; exact version pins remain available.")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		return 0
	case "version":
		if len(args) != 2 || args[1] != "--json" {
			fmt.Fprintln(stderr, "usage: version --json")
			return 2
		}
		return writeJSON(stdout, stderr, VersionInfo{
			Product:                 "argo-workflows",
			ServerVersion:           buildinfo.ServerVersion,
			AdapterContractVersion:  1,
			AnalysisReady:           true,
			DefaultTargetVersion:    compat.DefaultVersion,
			AcceptedTargetVersions:  compat.SupportedVersions(),
			SupportedTargetVersions: compat.SupportedVersions(),
			SupportedMajors:         compat.SupportedMajors(),
			SupportedVersionRange:   compat.SupportedRange(),
			AutomaticVersionSupport: true,
			ConfigSchemaVersions:    []int{1, 2},
			ReportSchemaVersions:    []int{1},
			ToolkitVersion:          buildinfo.ToolkitVersion(),
			CatalogHash:             compat.Hash(),
			SourceCommit:            buildinfo.Commit(),
			Dirty:                   buildinfo.IsDirty(),
			BuildMode:               buildinfo.BuildMode,
			GoVersion:               buildinfo.GoVersion(),
			ParserBackend:           buildinfo.ParserBackend,
			CGOEnabled:              buildinfo.CGOEnabled,
			BuildTags:               buildinfo.BuildTags(),
		}, 0)
	case "serve":
		var stdio bool
		var diag diagFlags
		if _, ok := parseFlags("serve", args[1:], stderr, nil, func(fs *flag.FlagSet) {
			fs.BoolVar(&stdio, "stdio", false, "")
			diag.register(fs)
		}); !ok || !stdio {
			if !stdio {
				fmt.Fprintln(stderr, "usage: serve --stdio")
			}
			return 2
		}
		ctx, cleanup, err := diag.setup(parent, stderr)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		defer cleanup()
		return lsp.ServeWithOptions(os.Stdin, stdout, stderr, lsp.Options{
			Render: RenderForEditor,
			Logger: applog.FromContext(ctx),
		})
	case "check":
		return runCheck(parent, args[1:], stdout, stderr)
	case "render-check":
		ctx, cancel := commandContext(parent, 30*time.Second)
		defer cancel()
		return renderCheckContext(ctx, args[1:], stdout, stderr)
	case "lint-official":
		ctx, cancel := commandContext(parent, 30*time.Second)
		defer cancel()
		return lintOfficialContext(ctx, args[1:], stdout, stderr)
	case "render-cache":
		return renderCache(args[1:], stdout, stderr)
	case "explain-config":
		return runExplainConfig(parent, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command: %s (run \"argo-workflows-ls help\" for available commands)\n", args[0])
		return 2
	}
}
