package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func cmdRunE2E(args []string) error {
	fs := flag.NewFlagSet("run-e2e", flag.ContinueOnError)
	rootFlag := fs.String("root", "", "repository root")
	suiteBinFlag := fs.String("suite-binary", "", "optional pre-compiled ./tests/e2e test binary")
	runFlag := fs.String("run", "", "optional -test.run regex")
	shortFlag := fs.Bool("short", false, "pass -test.short to the E2E suite")
	timeoutFlag := fs.Duration("timeout", 3*time.Minute, "test timeout duration")
	logFlag := fs.String("log", "artifacts/e2e/test.log", "path to write full E2E log")
	appendLogFlag := fs.Bool("append-log", false, "append to --log instead of truncating")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *timeoutFlag <= 0 {
		return fmt.Errorf("--timeout must be positive")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	absLog := *logFlag
	if !filepath.IsAbs(absLog) {
		absLog = filepath.Join(root, absLog)
	}
	if err := os.MkdirAll(filepath.Dir(absLog), 0o755); err != nil {
		return err
	}

	var buildEnv []string
	if runtime.GOOS == "windows" {
		buildEnv = cleanWindowsBuildEnv()
	} else {
		buildEnv = cleanUnixBuildEnv()
	}

	suiteBin := *suiteBinFlag
	compileElapsed := time.Duration(0)
	if suiteBin != "" {
		if !filepath.IsAbs(suiteBin) {
			suiteBin = filepath.Join(root, suiteBin)
		}
	} else {
		tmpDir, err := os.MkdirTemp("", "workflows-rune2e-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)

		suiteBin = filepath.Join(tmpDir, "e2e-suite")
		if runtime.GOOS == "windows" {
			suiteBin += ".exe"
		}
		compileArgs := []string{"test", "-c", "-mod=vendor", "-buildvcs=false", "-trimpath"}
		if runtime.GOOS == "windows" {
			compileArgs = append(compileArgs, "-ldflags", `-linkmode=external -extldflags "-static"`)
		}
		compileArgs = append(compileArgs, "-o", suiteBin, "./tests/e2e")

		compileStart := time.Now()
		compileCmd := exec.Command("go", compileArgs...)
		compileCmd.Dir = root
		compileCmd.Env = buildEnv
		compileOut, compileErr := compileCmd.CombinedOutput()
		compileElapsed = time.Since(compileStart).Round(time.Millisecond)
		if compileErr != nil {
			_ = os.WriteFile(absLog, compileOut, 0o644)
			_, _ = os.Stdout.Write(compileOut)
			return fmt.Errorf("compile ./tests/e2e failed after %s: %w", compileElapsed, compileErr)
		}
	}

	runEnv := append([]string(nil), buildEnv...)
	hasDevtoolEnv := false
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "ARGO_WORKFLOWS_") || strings.HasPrefix(upper, "XDG_") {
			runEnv = append(runEnv, kv)
			if upper == "ARGO_WORKFLOWS_DEVTOOL_BIN" {
				hasDevtoolEnv = true
			}
		}
	}
	if !hasDevtoolEnv {
		if selfExe, err := os.Executable(); err == nil && selfExe != "" {
			runEnv = append(runEnv, "ARGO_WORKFLOWS_DEVTOOL_BIN="+selfExe)
		}
	}

	openFlags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	startOffset := int64(0)
	if *appendLogFlag {
		openFlags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		if info, statErr := os.Stat(absLog); statErr == nil {
			startOffset = info.Size()
		}
	}
	logFile, err := os.OpenFile(absLog, openFlags, 0o644)
	if err != nil {
		return err
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		_ = logFile.Close()
		return err
	}

	_, _ = fmt.Fprintf(logFile, "[run-e2e] starting suite (compiled=%s platform=%s short=%v timeout=%s run=%q)\n",
		compileElapsed, hostPlatform(), *shortFlag, timeoutFlag.String(), *runFlag)

	testArgs := []string{"-test.v", "-test.count=1", "-test.timeout=" + timeoutFlag.String()}
	if *shortFlag {
		testArgs = append(testArgs, "-test.short")
	}
	if *runFlag != "" {
		testArgs = append(testArgs, "-test.run="+*runFlag)
	}
	cmd := exec.Command(suiteBin, testArgs...)
	cmd.Dir = filepath.Join(root, "tests", "e2e")
	cmd.Env = runEnv
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	runStart := time.Now()
	killTree, startErr := startOwnedSuite(cmd)
	if startErr != nil {
		_ = devNull.Close()
		_ = logFile.Close()
		return fmt.Errorf("start e2e-suite: %w", startErr)
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	hardLimit := *timeoutFlag + 30*time.Second
	var waitErr error
	timedOut := false
	select {
	case waitErr = <-waitCh:
		killTree()
	case <-time.After(hardLimit):
		timedOut = true
		_, _ = fmt.Fprintf(logFile, "\n[run-e2e] hard wall-clock deadline %s exceeded; terminating process tree\n", hardLimit)
		killTree()
		select {
		case waitErr = <-waitCh:
		case <-time.After(5 * time.Second):
		}
	}
	runElapsed := time.Since(runStart).Round(time.Millisecond)
	_, _ = fmt.Fprintf(logFile, "[run-e2e] finished in %s (timedOut=%v err=%v)\n", runElapsed, timedOut, waitErr)
	_ = devNull.Close()
	_ = logFile.Close()

	if f, err := os.Open(absLog); err == nil {
		if startOffset > 0 {
			_, _ = f.Seek(startOffset, io.SeekStart)
		}
		_, _ = io.Copy(os.Stdout, f)
		_ = f.Close()
	}

	if timedOut {
		return fmt.Errorf("e2e suite exceeded hard deadline %s (log: %s)", hardLimit, absLog)
	}
	if waitErr != nil {
		return fmt.Errorf("e2e suite failed after %s: %w (log: %s)", runElapsed, waitErr, absLog)
	}
	return nil
}
