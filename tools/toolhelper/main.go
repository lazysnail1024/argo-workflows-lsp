// Command toolhelper is a portable controlled renderer/linter subprocess used
// by pure-Go E2E tests to verify timeout, cancellation, output-budget, and
// descendant process-tree reclamation across Linux, macOS, and Windows.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

func main() {
	if len(os.Args) >= 4 && os.Args[1] == "--child-worker" {
		runChildWorker(os.Args[2], os.Args[3])
		return
	}

	type helperConfig struct {
		Tool        string `json:"tool"`
		Mode        string `json:"mode"`
		PidsFile    string `json:"pidsFile"`
		ChildMarker string `json:"childMarker"`
		StopFile    string `json:"stopFile"`
	}
	var cfg helperConfig
	if raw, err := os.ReadFile("helper-config.json"); err == nil {
		_ = json.Unmarshal(raw, &cfg)
	} else if exe, err := os.Executable(); err == nil {
		if raw, err := os.ReadFile(exe + ".json"); err == nil {
			_ = json.Unmarshal(raw, &cfg)
		}
	}
	tool := cfg.Tool
	if tool == "" {
		tool = os.Getenv("WF_HELPER_TOOL")
	}
	if tool == "" {
		tool = "helm"
	}
	mode := cfg.Mode
	if mode == "" {
		mode = os.Getenv("WF_HELPER_MODE")
	}
	if mode == "" {
		mode = "nonzero"
	}
	pidsFile := cfg.PidsFile
	if pidsFile == "" {
		pidsFile = os.Getenv("WF_HELPER_PIDS")
	}
	childMarker := cfg.ChildMarker
	if childMarker == "" {
		childMarker = os.Getenv("WF_HELPER_CHILD")
	}
	stopFile := cfg.StopFile
	if stopFile == "" {
		stopFile = os.Getenv("WF_HELPER_STOP")
	}

	if len(os.Args) > 1 && os.Args[1] == "version" && mode != "version-sleep" {
		if tool == "argo" {
			fmt.Println("argo: v3.6.0")
		} else {
			fmt.Println("v3.19.0")
		}
		os.Exit(0)
	}
	for _, arg := range os.Args[1:] {
		if arg == "--help" && mode != "help-sleep" {
			fmt.Println("Usage: argo lint --offline")
			os.Exit(0)
		}
	}

	switch mode {
	case "render-valid":
		fmt.Print("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: rendered}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n")
		os.Exit(0)
	case "render-invalid":
		fmt.Print("apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: rendered}\nspec:\n  parallelism: \"bad\"\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n")
		os.Exit(0)
	case "lint-pass":
		fmt.Println("no linting errors found!")
		os.Exit(0)
	case "lint-fail":
		fmt.Println("workflow error: template not found")
		os.Exit(1)
	}

	_, _ = os.Stdout.WriteString("raw-start\n")
	_, _ = os.Stderr.WriteString("raw-error\n")

	if mode == "nonzero" {
		os.Exit(7)
	}

	// Spawn a descendant process that inherits stdout/stderr so process-tree
	// reclamation and inherited-pipe handling are verified on every OS.
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	if childMarker == "" {
		childMarker = os.DevNull
	}
	if stopFile == "" {
		stopFile = childMarker + ".stop"
	}
	child := exec.Command(self, "--child-worker", childMarker, stopFile)
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	if pidsFile != "" {
		raw, _ := json.Marshal([]int{os.Getpid(), child.Process.Pid})
		pending := pidsFile + ".pending"
		_ = os.WriteFile(pending, raw, 0o600)
		_ = os.Rename(pending, pidsFile)
	}

	switch mode {
	case "inherited-pipe":
		os.Exit(0)
	case "flood":
		chunkOut := []byte(strings.Repeat("x", 65536))
		chunkErr := []byte(strings.Repeat("y", 65536))
		for i := 0; i < 128; i++ {
			_, _ = os.Stdout.Write(chunkOut)
			_, _ = os.Stderr.Write(chunkErr)
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(stopFile); err == nil {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		os.Exit(7)
	default:
		// sleep / version-sleep / help-sleep / deadline
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(stopFile); err == nil {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		os.Exit(0)
	}
}

func runChildWorker(marker, stopFile string) {
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stopFile); err == nil {
			return
		}
		if marker != "" && marker != os.DevNull {
			_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
		}
		time.Sleep(30 * time.Millisecond)
	}
}
