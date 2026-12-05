package e2e_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func pidAlive(pid int) bool {
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	s := strings.TrimSpace(string(out))
	return s != "" && !strings.HasPrefix(s, "Z")
}

func TestSubprocessToolProcessBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-process", nil)

	type procCase struct {
		tool     string
		mode     string
		wantExit int
	}
	cases := []procCase{
		{"helm", "nonzero", 2},
		{"helm", "inherited-pipe", 2},
		{"helm", "flood", 2},
		{"argo", "nonzero", 2},
		{"argo", "inherited-pipe", 2},
		{"argo", "flood", 2},
	}
	if !testing.Short() {
		cases = append(cases, procCase{"helm", "sleep", 3})
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.tool+"-"+tc.mode, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			ws := filepath.Join(dir, "workspace")
			writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
			writeFile(t, ws, "case.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: sample}\nspec: {entrypoint: main, templates: [{name: main, container: {image: alpine}}]}\n")
			chart := filepath.Join(dir, "chart")
			writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n")

			marker := filepath.Join(dir, "child-heartbeat")
			pidsFile := filepath.Join(dir, "pids.json")
			stopFile := filepath.Join(dir, "stop")
			defer func() { _ = os.WriteFile(stopFile, []byte("stop"), 0o600) }()

			helperPath := stageToolHelper(t, dir, map[string]string{
				"tool":        tc.tool,
				"mode":        tc.mode,
				"pidsFile":    pidsFile,
				"childMarker": marker,
				"stopFile":    stopFile,
			})
			var args []string
			genDir := filepath.Join(dir, "generated")
			if tc.tool == "helm" {
				args = []string{"render-check", "--root", ws, "--chart", chart, "--helm-binary", helperPath, "--output", genDir}
			} else {
				args = []string{"lint-official", "--root", ws, "--argo-binary", helperPath}
			}
			ec, stdout, _ := runCLISubprocess(t, "", nil, args...)
			if ec != tc.wantExit {
				t.Fatalf("%s-%s exit=%d want=%d stdout=%s", tc.tool, tc.mode, ec, tc.wantExit, string(stdout))
			}
			var rep map[string]any
			if err := json.Unmarshal(stdout, &rep); err != nil {
				t.Fatalf("%s-%s invalid JSON stdout=%s: %v", tc.tool, tc.mode, string(stdout), err)
			}
			if rep["analysisComplete"] != false || fmt.Sprint(rep["error"]) == "" {
				t.Fatalf("%s-%s expected incomplete error JSON: %v", tc.tool, tc.mode, rep)
			}
			rawOut, _ := rep["stdout"].(string)
			rawErr, _ := rep["stderr"].(string)
			if !strings.Contains(rawOut, "raw-start") || !strings.Contains(rawErr, "raw-error") {
				t.Fatalf("%s-%s missing raw tool output: out=%q err=%q", tc.tool, tc.mode, rawOut, rawErr)
			}
			if len(rawOut)+len(rawErr) > 10*1024*1024 {
				t.Fatalf("%s-%s exceeded 10 MiB combined output bound", tc.tool, tc.mode)
			}
			if tc.mode == "nonzero" && intFromAny(rep["toolExitCode"]) != 7 {
				t.Fatalf("%s-nonzero toolExitCode=%v want=7", tc.tool, rep["toolExitCode"])
			}
			if _, err := os.Stat(filepath.Join(genDir, "rendered.yaml")); err == nil {
				t.Fatalf("%s-%s must not publish rendered.yaml on failure", tc.tool, tc.mode)
			}
			before, _ := os.ReadFile(marker)
			time.Sleep(200 * time.Millisecond)
			after, _ := os.ReadFile(marker)
			if !bytes.Equal(before, after) {
				t.Fatalf("%s-%s child worker kept writing after return", tc.tool, tc.mode)
			}
			if tc.mode != "nonzero" {
				rawPids, err := os.ReadFile(pidsFile)
				if err != nil {
					t.Fatalf("%s-%s missing pids.json: %v", tc.tool, tc.mode, err)
				}
				var pids []int
				if err := json.Unmarshal(rawPids, &pids); err != nil || len(pids) != 2 {
					t.Fatalf("%s-%s invalid pids: %s", tc.tool, tc.mode, string(rawPids))
				}
				for _, pid := range pids {
					if pidAlive(pid) {
						t.Fatalf("%s-%s descendant pid %d still alive", tc.tool, tc.mode, pid)
					}
				}
			}
		})
	}

	// Render output inside chart directory must be refused cleanly.
	t.Run("render-output-inside-chart-refused", func(t *testing.T) {
		dir := realTempDir(t)
		ws := filepath.Join(dir, "workspace")
		writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
		chart := filepath.Join(ws, "chart")
		writeFile(t, chart, "Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n")
		helperPath := stageToolHelper(t, dir, map[string]string{"tool": "helm", "mode": "render-valid"})
		ec, stdout, _ := runCLISubprocess(t, "", nil,
			"render-check", "--root", ws, "--chart", chart, "--helm-binary", helperPath, "--output", filepath.Join(chart, "out"))
		if ec != 2 || !strings.Contains(strings.ToLower(string(stdout)), "outside") {
			t.Fatalf("output inside chart must fail with exit 2: exit=%d stdout=%s", ec, string(stdout))
		}
	})
}

func stageToolHelper(t *testing.T, dir string, cfg map[string]string) string {
	t.Helper()
	name := "fake-tool"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst := filepath.Join(dir, name)
	raw, rerr := os.ReadFile(toolHelperBin)
	if rerr != nil {
		t.Fatalf("read toolhelper binary: %v", rerr)
	}
	if werr := os.WriteFile(dst, raw, 0o755); werr != nil {
		t.Fatalf("copy toolhelper binary: %v", werr)
	}
	_ = os.Chmod(dst, 0o755)
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal helper config: %v", err)
	}
	if err := os.WriteFile(dst+".json", cfgBytes, 0o600); err != nil {
		t.Fatalf("write helper config: %v", err)
	}
	return dst
}

func TestRealArgoAndHelmIntegration(t *testing.T) {
	argoBin := os.Getenv("ARGO_WORKFLOWS_TEST_ARGO")
	helm3Bin := os.Getenv("ARGO_WORKFLOWS_TEST_HELM3")
	helm4Bin := os.Getenv("ARGO_WORKFLOWS_TEST_HELM4")
	required := os.Getenv("ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED") == "1"

	if argoBin == "" && helm3Bin == "" && helm4Bin == "" {
		if required {
			t.Fatal("ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 but tool env vars are unset")
		}
		t.Skip("real argo/helm binaries not provided")
	}
	if required && (argoBin == "" || helm3Bin == "" || helm4Bin == "") {
		t.Fatalf("ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 requires ARGO (%q), HELM3 (%q), and HELM4 (%q)", argoBin, helm3Bin, helm4Bin)
	}
	recordTest(t, "subprocess-tools", map[string]any{"argo": argoBin != "", "helm3": helm3Bin != "", "helm4": helm4Bin != ""})

	// 1. Official argo 3.6.0 offline lint (wf5-official).
	if argoBin != "" {
		t.Run("official-argo-3.6.0-lint", func(t *testing.T) {
			poisonEnv := []string{
				"ARGO_SERVER=127.0.0.1:1",
				"ARGO_TOKEN=test-not-a-real-token",
				"KUBECONFIG=/missing-fixture-config",
			}
			for _, tc := range []struct {
				name     string
				fixture  string
				extra    []string
				wantExit int
			}{
				{"valid", "valid.yaml", nil, 0},
				{"missing", "missing.yaml", nil, 1},
				{"mismatch", "valid.yaml", []string{"--target-version", "3.5.0"}, 2},
			} {
				ws := realTempDir(t)
				writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
				src, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "domain", tc.fixture))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, ws, "case.yaml", string(src))
				args := append([]string{"lint-official", "--root", ws, "--argo-binary", argoBin}, tc.extra...)
				ec, stdout, stderr := runCLISubprocess(t, "", poisonEnv, args...)
				if ec != tc.wantExit {
					t.Fatalf("argo/%s exit=%d want=%d stderr=%s stdout=%s", tc.name, ec, tc.wantExit, string(stderr), string(stdout))
				}
				var rep map[string]any
				if err := json.Unmarshal(stdout, &rep); err != nil {
					t.Fatalf("argo/%s invalid JSON: %v", tc.name, err)
				}
				if tc.name == "mismatch" {
					if !strings.Contains(strings.ToLower(fmt.Sprint(rep["error"])), "version") {
						t.Fatalf("argo/mismatch missing version error: %v", rep)
					}
				} else {
					if intFromAny(rep["toolExitCode"]) != tc.wantExit || rep["targetVersion"] != "3.6.0" || rep["toolVersion"] != "argo: v3.6.0" {
						t.Fatalf("argo/%s unexpected report: %v", tc.name, rep)
					}
				}
			}
		})
	}

	// 2. Real Helm 3 and Helm 4 rendering (wf5-render + render profiles).
	for _, ht := range []struct {
		label     string
		bin       string
		verPrefix string
	}{
		{"helm3", helm3Bin, "v3."},
		{"helm4", helm4Bin, "v4."},
	} {
		if ht.bin == "" {
			continue
		}
		ht := ht
		t.Run(ht.label, func(t *testing.T) {
			ws := realTempDir(t)
			chartDst := filepath.Join(ws, "chart")
			for _, rel := range []string{"Chart.yaml", "values.yaml", "templates/workflow.yaml"} {
				b, err := os.ReadFile(filepath.Join(repoRoot, "tests", "fixtures", "chart", filepath.FromSlash(rel)))
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, chartDst, rel, string(b))
			}
			writeFile(t, ws, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n")
			genDir := filepath.Join(realTempDir(t), "generated")

			ec, stdout, stderr := runCLISubprocess(t, "", []string{"XDG_CACHE_HOME=" + realTempDir(t)},
				"render-check", "--root", ws, "--chart", chartDst, "--helm-binary", ht.bin, "--output", genDir)
			if ec != 1 {
				t.Fatalf("%s render-check exit=%d want=1 stderr=%s stdout=%s", ht.label, ec, string(stderr), string(stdout))
			}
			var rep map[string]any
			if err := json.Unmarshal(stdout, &rep); err != nil {
				t.Fatal(err)
			}
			ds := mapSlice(rep["diagnostics"])
			if rep["analysisComplete"] != true || len(ds) != 1 || ds[0]["code"] != "SCHEMA_TYPE" || ds[0]["uri"] != fileURI(filepath.Join(genDir, "rendered.yaml")) {
				t.Fatalf("%s unexpected render diagnostics: %v", ht.label, rep)
			}
			rrBytes, err := os.ReadFile(filepath.Join(genDir, "render-report.json"))
			if err != nil {
				t.Fatal(err)
			}
			var rr map[string]any
			_ = json.Unmarshal(rrBytes, &rr)
			if !strings.HasPrefix(fmt.Sprint(rr["toolVersion"]), ht.verPrefix) || intFromAny(rr["exitCode"]) != 0 ||
				rr["releaseName"] != "argo-ls" || rr["namespace"] != "default" || rr["kubeVersion"] != "1.31.0" {
				t.Fatalf("%s unexpected render-report.json: %v", ht.label, rr)
			}
			renderedBytes, err := os.ReadFile(filepath.Join(genDir, "rendered.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(renderedBytes), `kube-version: "v1.31.0"`) || !strings.Contains(string(renderedBytes), "# Source: workflow-fixture/templates/workflow.yaml") {
				t.Fatalf("%s missing expected rendered markers:\n%s", ht.label, string(renderedBytes))
			}

			// Missing helm binary must exit 2 with JSON error.
			ecMiss, missOut, _ := runCLISubprocess(t, "", nil,
				"render-check", "--root", ws, "--chart", chartDst, "--helm-binary", filepath.Join(ws, "missing-helm"), "--output", filepath.Join(realTempDir(t), "miss"))
			if ecMiss != 2 || !strings.Contains(string(missOut), `"error"`) {
				t.Fatalf("%s missing helm expected exit 2 + JSON error, got exit=%d out=%s", ht.label, ecMiss, string(missOut))
			}
		})
	}
}

func canReuseCleanE2EBinary(binPath, wantHead string) bool {
	if !testing.Short() || os.Getenv("ARGO_WORKFLOWS_E2E_BINARY") == "" || wantHead == "" {
		return false
	}
	out, err := exec.Command("go", "version", "-m", binPath).Output()
	if err != nil {
		return false
	}
	settings := map[string]string{}
	for _, rawLine := range strings.Split(string(out), "\n") {
		line := strings.TrimRight(rawLine, "\r")
		fields := strings.Split(line, "\t")
		if len(fields) >= 3 && fields[1] == "build" {
			if k, v, ok := strings.Cut(fields[2], "="); ok {
				settings[k] = v
			}
		}
	}
	return settings["vcs"] == "git" && settings["vcs.revision"] == wantHead && settings["vcs.modified"] == "false"
}

func TestNativeBuildPackageAndRelease(t *testing.T) {
	if os.Getenv("ARGO_WORKFLOWS_TEST_PACKAGING") != "1" {
		t.Skip("set ARGO_WORKFLOWS_TEST_PACKAGING=1 to run native build/packaging verification")
	}
	recordTest(t, "subprocess-packaging", map[string]any{"platform": runtime.GOOS + "/" + runtime.GOARCH})

	workDir := realTempDir(t)
	buildDir := filepath.Join(workDir, "build")
	pkgDir := filepath.Join(workDir, "package")
	srcTar := filepath.Join(workDir, "source.tar")

	headCmd := exec.Command("git", "rev-parse", "HEAD")
	headCmd.Dir = repoRoot
	headBytes, err := headCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD failed: %v", err)
	}
	headCommit := strings.TrimSpace(string(headBytes))

	builtBin := e2eBinary
	builtSHA := e2eBinarySHA256
	if !canReuseCleanE2EBinary(e2eBinary, headCommit) {
		// Always build in an isolated detached worktree so Windows linker maps never dirty repoRoot.
		cleanTree := filepath.Join(workDir, "clean-head")
		wtAdd := exec.Command("git", "worktree", "add", "--detach", cleanTree, "HEAD")
		wtAdd.Dir = repoRoot
		if out, err := wtAdd.CombinedOutput(); err != nil {
			t.Fatalf("git worktree add failed: %v\n%s", err, string(out))
		}
		t.Cleanup(func() {
			wtRm := exec.Command("git", "worktree", "remove", "--force", cleanTree)
			wtRm.Dir = repoRoot
			_, _ = wtRm.CombinedOutput()
		})

		// 1. devtool native-build (development mode for host platform).
		bCmd := exec.Command(devtoolBin, "native-build", "--root", cleanTree, "--output", buildDir, "--platform", runtime.GOOS+"/"+runtime.GOARCH)
		bOut, err := bCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("devtool native-build failed: %v\n%s", err, string(bOut))
		}
		var bRec struct {
			Binary       string `json:"binary"`
			BinarySHA256 string `json:"binarySha256"`
		}
		if err := json.Unmarshal(bOut, &bRec); err != nil || bRec.Binary == "" {
			t.Fatalf("decode native-build output: %v (%s)", err, string(bOut))
		}
		builtBin = bRec.Binary
		builtSHA = bRec.BinarySHA256
	}

	// 2. git archive HEAD + devtool package-native.
	archCmd := exec.Command("git", "archive", "--format=tar", "--output", srcTar, "HEAD")
	archCmd.Dir = repoRoot
	if out, err := archCmd.CombinedOutput(); err != nil {
		t.Fatalf("git archive failed: %v\n%s", err, string(out))
	}
	srcSha := sha256File(t, srcTar)
	pCmd := exec.Command(devtoolBin, "package-native",
		"--binary", builtBin,
		"--sha256", builtSHA,
		"--platform", runtime.GOOS+"/"+runtime.GOARCH,
		"--source-archive", srcTar,
		"--source-sha256", srcSha,
		"--output", pkgDir)
	pOut, err := pCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("devtool package-native failed: %v\n%s", err, string(pOut))
	}
	var pRec struct {
		Folder       string `json:"folder"`
		Binary       string `json:"binary"`
		Zip          string `json:"zip"`
		ZipSHA256    string `json:"zipSha256"`
		BinarySHA256 string `json:"binarySha256"`
	}
	if err := json.Unmarshal(pOut, &pRec); err != nil || pRec.Zip == "" {
		t.Fatalf("decode package-native output: %v (%s)", err, string(pOut))
	}
	if sha256File(t, pRec.Zip) != pRec.ZipSHA256 {
		t.Fatalf("packaged zip SHA-256 mismatch")
	}

	// Verify zip archive contains required legal, provenance, and executable members.
	zr, err := zip.OpenReader(pRec.Zip)
	if err != nil {
		t.Fatalf("open packaged zip: %v", err)
	}
	defer zr.Close()
	members := map[string]bool{}
	rootPrefix := filepath.Base(pRec.Folder) + "/"
	for _, f := range zr.File {
		if !strings.HasPrefix(f.Name, rootPrefix) {
			t.Fatalf("unexpected zip root member: %s", f.Name)
		}
		members[strings.TrimPrefix(f.Name, rootPrefix)] = true
	}
	execName := "argo-workflows-ls"
	if runtime.GOOS == "windows" {
		execName += ".exe"
	}
	for _, req := range []string{execName, "LICENSE", "README.txt", "native/manifest.json", "licenses/go/LICENSE", "licenses/go/PATENTS", "licenses/schemas/LICENSE", "provenance/native-build.txt", "provenance/scripts/windows-runtime.json", "provenance/compat/catalog.lock.json"} {
		if !members[req] {
			t.Fatalf("packaged zip missing required member %q", req)
		}
	}

	// 3. Negative tamper control: wrong binary SHA-256 must be rejected by package-native.
	badCmd := exec.Command(devtoolBin, "package-native",
		"--binary", builtBin,
		"--sha256", strings.Repeat("0", 64),
		"--platform", runtime.GOOS+"/"+runtime.GOARCH,
		"--source-archive", srcTar,
		"--source-sha256", srcSha,
		"--output", filepath.Join(workDir, "bad-pkg"))
	if err := badCmd.Run(); err == nil {
		t.Fatalf("package-native must reject mismatched binary SHA-256")
	}
}
