package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func runCheck(parent context.Context, args []string, stdout, stderr io.Writer) int {
	var root, format, scope, file, target string
	var warnErr bool
	var diag diagFlags
	if _, ok := parseFlags("check", args, stderr, []strFlag{
		{&root, "root", "."},
		{&format, "format", "human"},
		{&scope, "scope", ""},
		{&file, "file", ""},
		{&target, "target-version", ""},
	}, func(fs *flag.FlagSet) {
		fs.BoolVar(&warnErr, "warnings-as-errors", false, "")
		diag.register(fs)
	}); !ok {
		return 2
	}
	if format != "json" && format != "human" {
		fmt.Fprintf(stderr, "invalid format %q: expected \"json\" or \"human\"\n", format)
		return 2
	}
	parent, cleanup, diagErr := diag.setup(parent, stderr)
	if diagErr != nil {
		fmt.Fprintln(stderr, diagErr)
		return 2
	}
	defer cleanup()

	started := time.Now()
	configErrors := []string{}
	filter := ""

	if file != "" {
		abs, err := filepath.Abs(file)
		if err == nil {
			filter, err = fileuri.FromPath(abs)
		}
		if err != nil {
			configErrors = append(configErrors, fmt.Sprint(err))
		}
	}

	ctx, cancel := commandContext(parent, 5*time.Second)
	defer cancel()
	ctx = analysis.WithInvocation(ctx)
	logger := applog.FromContext(ctx)
	logger.Debug("check started", "root", root, "scope", scope, "target", target)

	input, loadErr := workspace.LoadContext(ctx, root, scope, target)
	return checkLoadedWorkspace(ctx, input, loadErr, scope, target, filter, format, warnErr, started, configErrors, stdout, stderr)
}

func checkRenderedDocument(parent context.Context, outputRoot, generatedPath, targetVersion string, rendered []byte, stdout, stderr io.Writer) int {
	started := time.Now()
	ctx, cancel := commandContext(parent, 5*time.Second)
	defer cancel()
	ctx = analysis.WithInvocation(ctx)

	emptyCfg := ""
	header, err := workspace.Describe(ctx, outputRoot, targetVersion, &emptyCfg)
	if err != nil {
		return checkLoadedWorkspace(ctx, workspace.Workspace{}, err, "", targetVersion, "", "json", false, started, nil, stdout, stderr)
	}
	uri, err := fileuri.FromPath(generatedPath)
	if err != nil {
		return checkLoadedWorkspace(ctx, workspace.Workspace{}, err, "", targetVersion, "", "json", false, started, nil, stdout, stderr)
	}
	input := header
	if len(rendered) > 5*1024*1024 {
		input.NotEvaluated = append(input.NotEvaluated, "rendered.yaml: input exceeds 5 MiB")
		for _, t := range input.Targets {
			input.IncompleteScopes[t.ID] = true
		}
	} else if !utf8.Valid(rendered) {
		input.NotEvaluated = append(input.NotEvaluated, "rendered.yaml: source: text is not valid UTF-8")
		for _, t := range input.Targets {
			input.IncompleteScopes[t.ID] = true
		}
	} else {
		snap, sErr := source.New(source.URI(uri), 1, string(rendered))
		if sErr != nil {
			return checkLoadedWorkspace(ctx, workspace.Workspace{}, sErr, "", targetVersion, "", "json", false, started, nil, stdout, stderr)
		}
		doc, dErr := workspace.OpenDocument(header, snap, targetVersion)
		if dErr != nil {
			return checkLoadedWorkspace(ctx, workspace.Workspace{}, dErr, "", targetVersion, "", "json", false, started, nil, stdout, stderr)
		}
		input.Documents = []workspace.Document{doc}
		input.Targets = []workspace.Target{doc.Target}
	}
	return checkLoadedWorkspace(ctx, input, nil, "", targetVersion, "", "json", false, started, nil, stdout, stderr)
}

func checkLoadedWorkspace(ctx context.Context, input workspace.Workspace, loadErr error, scope, target, filter, format string, warnErr bool, started time.Time, configErrors []string, stdout, stderr io.Writer) int {
	logger := applog.FromContext(ctx)
	if configErrors == nil {
		configErrors = []string{}
	}
	notEvaluated := []string{}
	diagnostics := []analysis.Diagnostic{}
	targets := []workspace.Target{}
	filesAnalyzed, resourcesAnalyzed := 0, 0
	var analysisErr error

	if loadErr != nil {
		analysisErr = ctx.Err()
		configErrors = append(configErrors, loadErr.Error())
	} else {
		targets = append(targets, input.Targets...)
		notEvaluated = append(notEvaluated, input.NotEvaluated...)
		for _, t := range input.Targets {
			if t.Experimental {
				notEvaluated = append(notEvaluated, compat.ExperimentalReason(t.Version))
			}
		}
		if len(input.Targets) == 0 {
			ver := input.Config.TargetVersion
			for _, cfg := range input.Config.Scopes {
				if cfg.Name == scope && cfg.TargetVersion != "" {
					ver = cfg.TargetVersion
				}
			}
			ver = cmp.Or(target, ver)
			if !compat.Accepted(ver) {
				notEvaluated = append(notEvaluated, compat.ExperimentalReason(ver))
			}
		}

		localResults := make(map[source.URI]analysis.Result, len(input.Documents))
		incompleteTargets := map[string]bool{}
		matched := filter == ""

		recordLocal := func(doc workspace.Document, res analysis.Result) {
			localResults[doc.Snapshot.URI()] = res
			notEvaluated = append(notEvaluated, res.NotEvaluated...)
			if !res.Completed {
				incompleteTargets[doc.Target.ID] = true
			}
			if filter == "" || filter == string(doc.Snapshot.URI()) {
				for j := range res.Diagnostics {
					res.Diagnostics[j].TargetID = doc.Target.ID
				}
				diagnostics = append(diagnostics, res.Diagnostics...)
				matched = true
			}
		}

		if len(input.Documents) <= 1 {
			for i := 0; i < len(input.Documents) && ctx.Err() == nil; i++ {
				doc := input.Documents[i]
				recordLocal(doc, analysis.AnalyzeSchema(ctx, doc.Snapshot, doc.Target.Version))
			}
		} else {
			nDocs := len(input.Documents)
			perDoc := make([]analysis.Result, nDocs)
			doneDoc := make([]bool, nDocs)
			workers := min(nDocs, max(2, runtime.GOMAXPROCS(0)))
			workerCtxs := make([]context.Context, workers)
			jobs := make(chan int, workers*2)
			var wg sync.WaitGroup
			for w := range workers {
				wctx := analysis.NewWorkerInvocation(ctx)
				workerCtxs[w] = wctx
				wg.Add(1)
				go func(wctx context.Context) {
					defer wg.Done()
					for idx := range jobs {
						if ctx.Err() != nil {
							return
						}
						doc := input.Documents[idx]
						perDoc[idx] = analysis.AnalyzeSchema(wctx, doc.Snapshot, doc.Target.Version)
						doneDoc[idx] = true
					}
				}(wctx)
			}
		feedLoop:
			for i := range nDocs {
				select {
				case jobs <- i:
				case <-ctx.Done():
					break feedLoop
				}
			}
			close(jobs)
			wg.Wait()
			for _, wctx := range workerCtxs {
				analysis.MergeInvocation(ctx, wctx)
			}
			for i := range nDocs {
				if doneDoc[i] {
					recordLocal(input.Documents[i], perDoc[i])
				}
			}
		}

		extDiags, completion := analysis.ExternalDiagnostics(ctx, input)
		analysisErr = ctx.Err()
		for _, doc := range input.Documents {
			if !completion[doc.Snapshot.URI()].Completed {
				incompleteTargets[doc.Target.ID] = true
				if localResults[doc.Snapshot.URI()].Completed {
					notEvaluated = append(notEvaluated, "external analysis incomplete: "+string(doc.Snapshot.URI()))
				}
			}
		}
		for i := range targets {
			targets[i].AnalysisComplete = !targets[i].Experimental && !incompleteTargets[targets[i].ID] && !input.IncompleteScopes[targets[i].ID] && len(input.NotEvaluated) == 0 && analysisErr == nil
		}
		for uri, local := range localResults {
			if completion[uri].Completed && local.Completed {
				filesAnalyzed++
			}
			for _, sp := range local.Resources {
				if completion[uri].Resources[sp] {
					resourcesAnalyzed++
				}
			}
		}
		for _, d := range extDiags {
			if filter == "" || filter == d.URI {
				diagnostics = append(diagnostics, d)
			}
		}
		if !matched {
			configErrors = append(configErrors, "file is not part of the selected scope")
		}
	}

	if analysisErr != nil {
		notEvaluated = append(notEvaluated, fmt.Sprint(analysisErr))
	}
	complete := len(configErrors) == 0 && len(notEvaluated) == 0 && analysisErr == nil
	hasErr := slices.ContainsFunc(diagnostics, func(d analysis.Diagnostic) bool {
		return d.Severity == "Error" || (warnErr && d.Severity == "Warning")
	})
	exitCode := 0
	switch {
	case analysisErr != nil:
		exitCode = 3
	case !complete:
		exitCode = 2
	case hasErr:
		exitCode = 1
	}

	logger.Info("check finished", "files", filesAnalyzed, "resources", resourcesAnalyzed, "diagnostics", len(diagnostics), "exitCode", exitCode, "elapsedMs", time.Since(started).Milliseconds())

	if format == "json" {
		return writeJSON(stdout, stderr, CheckReport{
			ReportSchemaVersion: 1,
			Product:             "argo-workflows",
			ToolVersion:         buildinfo.ServerVersion,
			CatalogHash:         compat.Hash(),
			InputSource:         "disk",
			ValidationScope:     "local-editing-contract",
			AnalysisComplete:    complete,
			NotEvaluated:        notEvaluated,
			FilesAnalyzed:       filesAnalyzed,
			ResourcesAnalyzed:   resourcesAnalyzed,
			Targets:             targets,
			Diagnostics:         diagnostics,
			ConfigurationErrors: configErrors,
			ElapsedMilliseconds: time.Since(started).Milliseconds(),
		}, exitCode)
	}
	for _, d := range diagnostics {
		if _, err := fmt.Fprintf(stdout, "%s:%d:%d: %s %s\n", d.URI, d.Range.Start.Line+1, d.Range.Start.Character+1, d.Code, d.Message); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if !complete {
		fmt.Fprintln(stderr, "analysis incomplete:", notEvaluated, configErrors)
	}
	return exitCode
}

func runExplainConfig(parent context.Context, args []string, stdout, stderr io.Writer) int {
	var root, file string
	var diag diagFlags
	if _, ok := parseFlags("explain-config", args, stderr, []strFlag{
		{&root, "root", "."},
		{&file, "file", ""},
	}, diag.register); !ok {
		return 2
	}
	parent, cleanup, diagErr := diag.setup(parent, stderr)
	if diagErr != nil {
		fmt.Fprintln(stderr, diagErr)
		return 2
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(analysis.WithInvocation(parent), 5*time.Second)
	defer cancel()
	input, err := workspace.LoadContext(ctx, root, "", "")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	report := ExplainConfigReport{
		Product:       "argo-workflows",
		SchemaVersion: 1,
		Root:          input.Root,
		InputSource:   "disk",
		Configuration: input.Config,
		Targets:       input.Targets,
		AnalysisReady: true,
		NotEvaluated:  input.NotEvaluated,
		Deprecations:  input.Config.Deprecations,
	}
	if file != "" {
		targetPath := file
		if !filepath.IsAbs(file) {
			targetPath = filepath.Join(input.Root, file)
		}
		uri, err := fileuri.FromPath(targetPath)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		idx := slices.IndexFunc(input.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri })
		if idx < 0 {
			fmt.Fprintln(stderr, "file is not part of the selected disk workspace")
			return 2
		}
		doc := input.Documents[idx]
		status := analysis.ExplainDocument(ctx, doc, "disk", nil, !input.IncompleteScopes[doc.Target.ID])
		status.ExplainCompatibility(ctx, doc, input)
		report.Analysis = &status
	}
	return writeJSON(stdout, stderr, report, 0)
}
