// Command toolhelper is a portable subprocess test fixture for timeout,
// cancellation, output-budget, and process-tree reclamation tests.
package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

func waitUntil(dur time.Duration, stopFile, marker string) {
	for dl := time.Now().Add(dur); time.Now().Before(dl); time.Sleep(30 * time.Millisecond) {
		if _, err := os.Stat(stopFile); err == nil {
			return
		}
		if marker != "" && marker != os.DevNull {
			_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
		}
	}
}
func main() {
	if len(os.Args) >= 4 && os.Args[1] == "--child-worker" {
		waitUntil(35*time.Second, os.Args[3], os.Args[2])
		return
	}
	var cfg struct{ Tool, Mode, PidsFile, ChildMarker, StopFile string }
	self, selfErr := os.Executable()
	for _, p := range []string{"helper-config.json", self + ".json"} {
		if raw, err := os.ReadFile(p); err == nil && json.Unmarshal(raw, &cfg) == nil {
			break
		}
	}
	tool, mode, pidsFile, childMarker := cmp.Or(cfg.Tool, os.Getenv("WF_HELPER_TOOL"), "helm"), cmp.Or(cfg.Mode, os.Getenv("WF_HELPER_MODE"), "nonzero"), cmp.Or(cfg.PidsFile, os.Getenv("WF_HELPER_PIDS")), cmp.Or(cfg.ChildMarker, os.Getenv("WF_HELPER_CHILD"), os.DevNull)
	stopFile := cmp.Or(cfg.StopFile, os.Getenv("WF_HELPER_STOP"), childMarker+".stop")
	if len(os.Args) > 1 && os.Args[1] == "version" && mode != "version-sleep" {
		fmt.Println(map[bool]string{true: "argo: v3.6.0", false: "v3.19.0"}[tool == "argo"])
		os.Exit(0)
	}
	if mode != "help-sleep" && slices.Contains(os.Args[1:], "--help") {
		fmt.Println("Usage: argo lint --offline")
		os.Exit(0)
	}
	if out, ok := map[string]struct {
		text string
		code int
	}{
		"render-valid":   {"apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: rendered}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n", 0},
		"render-invalid": {"apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: rendered}\nspec:\n  parallelism: \"bad\"\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n", 0},
		"lint-pass":      {"no linting errors found!\n", 0},
		"lint-fail":      {"workflow error: template not found\n", 1},
	}[mode]; ok {
		fmt.Print(out.text)
		os.Exit(out.code)
	}
	_, _ = os.Stdout.WriteString("raw-start\n")
	_, _ = os.Stderr.WriteString("raw-error\n")
	if mode == "nonzero" {
		os.Exit(7)
	}
	child := exec.Command(self, "--child-worker", childMarker, stopFile)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	err := selfErr
	if err == nil {
		err = child.Start()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(9)
	}
	if pidsFile != "" {
		raw, _ := json.Marshal([]int{os.Getpid(), child.Process.Pid})
		if os.WriteFile(pidsFile+".pending", raw, 0o600) == nil {
			_ = os.Rename(pidsFile+".pending", pidsFile)
		}
	}
	switch mode {
	case "inherited-pipe":
		os.Exit(0)
	case "flood":
		co, ce := []byte(strings.Repeat("x", 65536)), []byte(strings.Repeat("y", 65536))
		for range 128 {
			_, _ = os.Stdout.Write(co)
			_, _ = os.Stderr.Write(ce)
		}
		waitUntil(15*time.Second, stopFile, "")
		os.Exit(7)
	default:
		waitUntil(35*time.Second, stopFile, "")
		os.Exit(0)
	}
}
