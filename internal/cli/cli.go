package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/analysis"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/lsp"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

func Run(args []string, stdout, stderr io.Writer) int {
	return RunContext(context.Background(), args, stdout, stderr)
}

func RunContext(parent context.Context, args []string, stdout, stderr io.Writer) (code int) {
	var outputErr error
	defer func() {
		if outputErr != nil {
			code = 2
		}
	}()
	emit := func(v any) {
		if err := json.NewEncoder(stdout).Encode(v); err != nil {
			outputErr = err
			fmt.Fprintln(stderr, err)
		}
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: argo-workflows-ls <version --json | check | explain-config | serve --stdio | render-check | render-cache | lint-official | help>")
		return 2
	}
	switch args[0] {
	case "help", "--help", "-h":
		if len(args) != 1 {
			return 2
		}
		if _, err := fmt.Fprintln(stdout, "argo-workflows-ls commands:\n  version --json\n  check [--root <dir>] [--scope <name>] [--file <path>] [--target-version <auto|x.y.z>] [--format human|json] [--warnings-as-errors]\n  explain-config [--root <dir>] [--file <path>]\n  serve --stdio\n  render-check [--root <dir>] [--scope <name>] [--profile <name>] [--chart <dir>] [--file <path>] [--target-version <x.y.z>] [--helm-binary <path>] [--output <dir>]\n  render-cache [--remove <dir>]\n  lint-official --argo-binary <abs-path> [--root <dir>] [--scope <name>] [--target-version <x.y.z>]\n  help\n\nAutomatic compatibility across the embedded supported releases is enabled by default; exact version pins remain available."); err != nil {
			outputErr = err
			fmt.Fprintln(stderr, err)
		}
		return 0
	case "version":
		if len(args) != 2 || args[1] != "--json" {
			fmt.Fprintln(stderr, "usage: version --json")
			return 2
		}
		emit(map[string]any{"product": "argo-workflows", "serverVersion": buildinfo.ServerVersion, "adapterContractVersion": 1, "analysisReady": true, "defaultTargetVersion": compat.DefaultVersion, "acceptedTargetVersions": compat.SupportedVersions(), "supportedTargetVersions": compat.SupportedVersions(), "supportedMajors": compat.SupportedMajors(), "supportedVersionRange": compat.SupportedRange(), "automaticVersionSupport": true, "configSchemaVersions": []int{1, 2}, "reportSchemaVersions": []int{1}, "toolkitVersion": buildinfo.ToolkitVersion(), "catalogHash": compat.Hash(), "sourceCommit": buildinfo.Commit(), "dirty": buildinfo.IsDirty(), "buildMode": buildinfo.BuildMode})
		return 0
	case "check":
		flags := flag.NewFlagSet("check", flag.ContinueOnError)
		flags.SetOutput(stderr)
		root := flags.String("root", ".", "workspace root")
		format := flags.String("format", "human", "json or human")
		scope := flags.String("scope", "", "scope")
		file := flags.String("file", "", "output file filter")
		target := flags.String("target-version", "", "auto or exact supported release")
		warningsAsErrors := flags.Bool("warnings-as-errors", false, "fail on warnings")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
			return 2
		}
		if *format != "json" && *format != "human" {
			fmt.Fprintf(stderr, "invalid format %q: expected \"json\" or \"human\"\n", *format)
			return 2
		}
		started := time.Now()
		configurationErrors := []string{}
		notEvaluated := []string{}
		diagnostics := []analysis.Diagnostic{}
		filesAnalyzed, resourcesAnalyzed := 0, 0
		targets := []workspace.Target{}
		var filter string
		if *file != "" {
			absolute, err := filepath.Abs(*file)
			if err != nil {
				configurationErrors = append(configurationErrors, err.Error())
			} else {
				filter, err = fileuri.FromPath(absolute)
				if err != nil {
					configurationErrors = append(configurationErrors, err.Error())
				}
			}
		}
		signalContext, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(signalContext, 5*time.Second)
		defer cancel()
		ctx = analysis.WithInvocation(ctx)
		input, err := workspace.LoadContext(ctx, *root, *scope, *target)
		var analysisErr error
		if err != nil {
			analysisErr = ctx.Err()
			configurationErrors = append(configurationErrors, err.Error())
		} else {
			for _, t := range input.Targets {
				targets = append(targets, t)
				if t.Experimental {
					notEvaluated = append(notEvaluated, compat.ExperimentalReason(t.Version))
				}
			}
			// An empty input does not turn an explicitly selected experimental
			// target into an accepted check.
			if len(input.Targets) == 0 {
				version := input.Config.TargetVersion
				for _, configured := range input.Config.Scopes {
					if configured.Name == *scope && configured.TargetVersion != "" {
						version = configured.TargetVersion
					}
				}
				if *target != "" {
					version = *target
				}
				if !compat.Accepted(version) {
					notEvaluated = append(notEvaluated, compat.ExperimentalReason(version))
				}
			}
			notEvaluated = append(notEvaluated, input.NotEvaluated...)
			localResults := map[source.URI]analysis.Result{}
			incompleteTargets := map[string]bool{}
			matched := filter == ""
			analysis.VisitPreparsedDocuments(ctx, input.Documents, func(document workspace.Document) {
				result := analysis.AnalyzeSchema(ctx, document.Snapshot, document.Target.Version)
				localResults[document.Snapshot.URI()] = result
				if !result.Completed {
					incompleteTargets[document.Target.ID] = true
				}
				notEvaluated = append(notEvaluated, result.NotEvaluated...)
				if filter == "" || filter == string(document.Snapshot.URI()) {
					for i := range result.Diagnostics {
						result.Diagnostics[i].TargetID = document.Target.ID
					}
					diagnostics = append(diagnostics, result.Diagnostics...)
					matched = true
				}
			})
			externalDiagnostics, completion := analysis.ExternalDiagnostics(ctx, input)
			// Freeze the terminal analysis state before assembling and publishing
			// its report. Output backpressure must not change a completed result.
			analysisErr = ctx.Err()
			for _, document := range input.Documents {
				if !completion[document.Snapshot.URI()].Completed {
					incompleteTargets[document.Target.ID] = true
					if localResults[document.Snapshot.URI()].Completed {
						notEvaluated = append(notEvaluated, "external analysis incomplete: "+string(document.Snapshot.URI()))
					}
				}
			}
			for i := range targets {
				targets[i].AnalysisComplete = !targets[i].Experimental && !incompleteTargets[targets[i].ID] && !input.IncompleteScopes[targets[i].ID] && len(input.NotEvaluated) == 0 && analysisErr == nil
			}
			for uri, local := range localResults {
				done := completion[uri]
				if local.Completed && done.Completed {
					filesAnalyzed++
				}
				for _, span := range local.Resources {
					if done.Resources[span] {
						resourcesAnalyzed++
					}
				}
			}
			for _, d := range externalDiagnostics {
				if filter == "" || filter == d.URI {
					diagnostics = append(diagnostics, d)
				}
			}
			if !matched {
				configurationErrors = append(configurationErrors, "file is not part of the selected scope")
			}
		}
		if analysisErr != nil {
			notEvaluated = append(notEvaluated, analysisErr.Error())
		}
		complete := len(configurationErrors) == 0 && len(notEvaluated) == 0 && analysisErr == nil
		if *format == "json" {
			emit(map[string]any{"reportSchemaVersion": 1, "product": "argo-workflows", "toolVersion": buildinfo.ServerVersion, "catalogHash": compat.Hash(), "inputSource": "disk", "validationScope": "local-editing-contract", "analysisComplete": complete, "notEvaluated": notEvaluated, "filesAnalyzed": filesAnalyzed, "resourcesAnalyzed": resourcesAnalyzed, "targets": targets, "diagnostics": diagnostics, "configurationErrors": configurationErrors, "elapsedMilliseconds": time.Since(started).Milliseconds()})
		} else {
			for _, d := range diagnostics {
				if _, err := fmt.Fprintf(stdout, "%s:%d:%d: %s %s\n", d.URI, d.Range.Start.Line+1, d.Range.Start.Character+1, d.Code, d.Message); err != nil {
					outputErr = err
					fmt.Fprintln(stderr, err)
					break
				}
			}
			if !complete {
				fmt.Fprintln(stderr, "analysis incomplete:", notEvaluated, configurationErrors)
			}
		}
		if analysisErr != nil {
			return 3
		}
		if !complete {
			return 2
		}
		for _, diagnostic := range diagnostics {
			if diagnostic.Severity == "Error" || *warningsAsErrors && diagnostic.Severity == "Warning" {
				return 1
			}
		}
		return 0
	case "serve":
		if len(args) != 2 || args[1] != "--stdio" {
			fmt.Fprintln(stderr, "usage: serve --stdio")
			return 2
		}
		return lsp.Serve(os.Stdin, stdout, stderr, RenderForEditor)
	case "render-check":
		ctx, cancel := commandContext(parent)
		defer cancel()
		return renderCheckContext(ctx, args[1:], stdout, stderr)
	case "render-cache":
		return renderCache(args[1:], stdout, stderr)
	case "lint-official":
		ctx, cancel := commandContext(parent)
		defer cancel()
		return lintOfficialContext(ctx, args[1:], stdout, stderr)
	case "explain-config":
		flags := flag.NewFlagSet("explain-config", flag.ContinueOnError)
		flags.SetOutput(stderr)
		root := flags.String("root", ".", "workspace root")
		file := flags.String("file", "", "explain one file from disk (editor buffers are not read)")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
			return 2
		}
		ctx, cancel := context.WithTimeout(analysis.WithInvocation(parent), 5*time.Second)
		defer cancel()
		input, err := workspace.LoadContext(ctx, *root, "", "")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		result := map[string]any{"product": "argo-workflows", "schemaVersion": 1, "root": input.Root, "inputSource": "disk", "configuration": input.Config, "targets": input.Targets, "analysisReady": true, "notEvaluated": input.NotEvaluated}
		if *file != "" {
			name := *file
			if !filepath.IsAbs(name) {
				name = filepath.Join(input.Root, name)
			}
			uri, err := fileuri.FromPath(name)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
			found := false
			for _, document := range input.Documents {
				if string(document.Snapshot.URI()) == uri {
					status := analysis.ExplainDocument(ctx, document, "disk", nil, !input.IncompleteScopes[document.Target.ID])
					status.ExplainCompatibility(ctx, document, input)
					result["analysis"] = status
					found = true
					break
				}
			}
			if !found {
				fmt.Fprintln(stderr, "file is not part of the selected disk workspace")
				return 2
			}
		}
		emit(result)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command: %s (run \"argo-workflows-ls help\" for available commands)\n", args[0])
		return 2
	}
}
