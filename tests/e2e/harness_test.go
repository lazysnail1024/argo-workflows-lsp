package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/cli"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/lsp"
)

var (
	repoRoot        string
	e2eBinary       string
	e2eBinarySHA256 string
	toolHelperBin   string
	devtoolBin      string
	suiteStartTime  time.Time

	reportMu      sync.Mutex
	recordedTests []testRecord
)

type testRecord struct {
	Name       string         `json:"name"`
	Transport  string         `json:"transport"`
	DurationMs int64          `json:"durationMs"`
	Passed     bool           `json:"passed"`
	Details    map[string]any `json:"details,omitempty"`
}

type e2eReport struct {
	SchemaVersion int          `json:"schemaVersion"`
	Product       string       `json:"product"`
	Platform      string       `json:"platform"`
	GoVersion     string       `json:"goVersion"`
	BinaryPath    string       `json:"binaryPath"`
	BinarySHA256  string       `json:"binarySHA256"`
	ShortMode     bool         `json:"shortMode"`
	ElapsedMs     int64        `json:"elapsedMs"`
	TestCount     int          `json:"testCount"`
	PassedCount   int          `json:"passedCount"`
	FailedCount   int          `json:"failedCount"`
	Passed        bool         `json:"passed"`
	Tests         []testRecord `json:"tests"`
}

func recordTest(t *testing.T, transport string, details map[string]any) {
	t.Helper()
	started := time.Now()
	t.Cleanup(func() {
		reportMu.Lock()
		defer reportMu.Unlock()
		recordedTests = append(recordedTests, testRecord{
			Name:       t.Name(),
			Transport:  transport,
			DurationMs: time.Since(started).Milliseconds(),
			Passed:     !t.Failed(),
			Details:    details,
		})
	})
}

func TestMain(m *testing.M) {
	suiteStartTime = time.Now()
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "getwd:", err)
		os.Exit(2)
	}
	repoRoot, err = locateRepoRoot(wd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	tmpDir, err := os.MkdirTemp("", "workflows-e2e-bins-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkdirtemp:", err)
		os.Exit(2)
	}
	defer os.RemoveAll(tmpDir)

	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}

	if envBin := os.Getenv("ARGO_WORKFLOWS_E2E_BINARY"); envBin != "" {
		abs, err := filepath.Abs(envBin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "resolve ARGO_WORKFLOWS_E2E_BINARY:", err)
			os.Exit(2)
		}
		e2eBinary = abs
	} else {
		e2eBinary = filepath.Join(tmpDir, "argo-workflows-ls"+exeSuffix)
		if err := buildGoBinary(repoRoot, e2eBinary, "./cmd/argo-workflows-ls"); err != nil {
			fmt.Fprintln(os.Stderr, "build argo-workflows-ls:", err)
			os.Exit(2)
		}
	}
	binBytes, err := os.ReadFile(e2eBinary)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read e2e binary:", err)
		os.Exit(2)
	}
	e2eBinarySHA256 = sha256Hex(binBytes)

	fmt.Fprintf(os.Stderr, "[e2e-main +%s] starting (binary=%s)\n", time.Since(suiteStartTime).Round(time.Millisecond), e2eBinary)

	if envHelper := os.Getenv("ARGO_WORKFLOWS_TOOLHELPER_BIN"); envHelper != "" {
		abs, err := filepath.Abs(envHelper)
		if err != nil {
			fmt.Fprintln(os.Stderr, "resolve ARGO_WORKFLOWS_TOOLHELPER_BIN:", err)
			os.Exit(2)
		}
		toolHelperBin = abs
	} else {
		toolHelperBin = filepath.Join(tmpDir, "toolhelper"+exeSuffix)
		if err := buildGoBinary(repoRoot, toolHelperBin, "./tools/toolhelper"); err != nil {
			fmt.Fprintln(os.Stderr, "build toolhelper:", err)
			os.Exit(2)
		}
	}
	fmt.Fprintf(os.Stderr, "[e2e-main +%s] toolhelper ready (%s)\n", time.Since(suiteStartTime).Round(time.Millisecond), toolHelperBin)

	if envDevtool := os.Getenv("ARGO_WORKFLOWS_DEVTOOL_BIN"); envDevtool != "" {
		abs, err := filepath.Abs(envDevtool)
		if err != nil {
			fmt.Fprintln(os.Stderr, "resolve ARGO_WORKFLOWS_DEVTOOL_BIN:", err)
			os.Exit(2)
		}
		devtoolBin = abs
	} else {
		devtoolBin = filepath.Join(tmpDir, "devtool"+exeSuffix)
		if err := buildGoBinary(repoRoot, devtoolBin, "./tools/devtool"); err != nil {
			fmt.Fprintln(os.Stderr, "build devtool:", err)
			os.Exit(2)
		}
	}
	fmt.Fprintf(os.Stderr, "[e2e-main +%s] devtool ready (%s); entering m.Run\n", time.Since(suiteStartTime).Round(time.Millisecond), devtoolBin)

	code := m.Run()
	fmt.Fprintf(os.Stderr, "[e2e-main +%s] m.Run finished code=%d\n", time.Since(suiteStartTime).Round(time.Millisecond), code)
	writeReport(code)
	os.Exit(code)
}

func locateRepoRoot(start string) (string, error) {
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "VERSION")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("repository root with go.mod and VERSION not found from %s", start)
		}
		dir = parent
	}
}

func buildGoBinary(root, output, pkg string) error {
	cmd := exec.Command("go", "build", "-mod=vendor", "-buildvcs=false", "-trimpath", "-o", output, pkg)
	cmd.Dir = root
	env := append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
	if pkg == "./tools/toolhelper" || pkg == "./tools/devtool" {
		env = append(env, "CGO_ENABLED=0")
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, string(out))
	}
	return nil
}

func writeReport(exitCode int) {
	reportPath := os.Getenv("ARGO_WORKFLOWS_E2E_REPORT")
	if reportPath == "" {
		return
	}
	reportMu.Lock()
	currentTests := append([]testRecord(nil), recordedTests...)
	reportMu.Unlock()

	elapsedMs := time.Since(suiteStartTime).Milliseconds()
	prevPassed := true
	byName := map[string]testRecord{}
	if existingBytes, err := os.ReadFile(reportPath); err == nil {
		var prev e2eReport
		if json.Unmarshal(existingBytes, &prev) == nil && prev.BinarySHA256 == e2eBinarySHA256 && prev.Platform == runtime.GOOS+"/"+runtime.GOARCH {
			for _, r := range prev.Tests {
				byName[r.Name] = r
			}
			elapsedMs += prev.ElapsedMs
			prevPassed = prev.Passed
		}
	}
	for _, r := range currentTests {
		byName[r.Name] = r
	}
	tests := make([]testRecord, 0, len(byName))
	for _, r := range byName {
		tests = append(tests, r)
	}
	sort.Slice(tests, func(i, j int) bool { return tests[i].Name < tests[j].Name })
	passedCount := 0
	failedCount := 0
	for _, r := range tests {
		if r.Passed {
			passedCount++
		} else {
			failedCount++
		}
	}
	rep := e2eReport{
		SchemaVersion: 1,
		Product:       "argo-workflows",
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		GoVersion:     runtime.Version(),
		BinaryPath:    e2eBinary,
		BinarySHA256:  e2eBinarySHA256,
		ShortMode:     testing.Short(),
		ElapsedMs:     elapsedMs,
		TestCount:     len(tests),
		PassedCount:   passedCount,
		FailedCount:   failedCount,
		Passed:        prevPassed && exitCode == 0 && len(tests) > 0 && failedCount == 0,
		Tests:         tests,
	}
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "mkdir report dir:", err)
		return
	}
	data, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		fmt.Fprintln(os.Stderr, "marshal report:", err)
		return
	}
	data = append(data, '\n')
	if err := os.WriteFile(reportPath, data, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, "write report:", err)
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return sha256Hex(b)
}

func realTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

func writeFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func fileURI(path string) string {
	u, err := fileuri.FromPath(path)
	if err != nil {
		panic(fmt.Sprintf("fileuri.FromPath(%s): %v", path, err))
	}
	return u
}

func runCLISubprocess(t *testing.T, cwd string, envExtra []string, args ...string) (int, []byte, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e2eBinary, args...)
	cmd.WaitDelay = 2 * time.Second
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = append(os.Environ(), envExtra...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("run %v failed: %v (stderr=%s)", args, err, stderr.String())
		}
	}
	return exitCode, stdout.Bytes(), stderr.Bytes()
}

func runCLIInProc(args ...string) (int, []byte, []byte) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(args, &stdout, &stderr)
	return code, stdout.Bytes(), stderr.Bytes()
}

func runCLIInProcContext(ctx context.Context, args ...string) (int, []byte, []byte) {
	var stdout, stderr bytes.Buffer
	code := cli.RunContext(ctx, args, &stdout, &stderr)
	return code, stdout.Bytes(), stderr.Bytes()
}

type lspClientOpts struct {
	Snippets        *bool
	DocumentChanges *bool
	ShowDocument    *bool
	TargetVersion   string
	Trace           bool
	Render          lsp.RenderCommand
	ServerRequest   func(msg map[string]any) (any, error)
}

type lspClient struct {
	t          *testing.T
	inWriter   io.WriteCloser
	outReader  io.ReadCloser
	stderrBuf  *lockedBuffer
	proc       *exec.Cmd
	inprocDone chan int
	mu         sync.Mutex
	writeMu    sync.Mutex
	seq        int
	incoming   chan map[string]any
	pending    []map[string]any
	allMsgs    []map[string]any
	hostReqs   []map[string]any
	readerDone chan struct{}
	closed     bool
	exitCode   int
	killProc   func()
	serverReq  func(msg map[string]any) (any, error)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func boolPtr(v bool) *bool { return &v }

func newInProcLSP(t *testing.T, roots []string, opts lspClientOpts) *lspClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stderrBuf := &lockedBuffer{}
	done := make(chan int, 1)
	renderFn := opts.Render
	if renderFn == nil {
		renderFn = cli.RenderForEditor
	}
	go func() {
		defer outW.Close()
		defer inR.Close()
		code := lsp.ServeWithOptions(inR, outW, stderrBuf, lsp.Options{
			Render:    renderFn,
			Trace:     opts.Trace,
			InProcess: true,
		})
		done <- code
	}()

	c := &lspClient{
		t:          t,
		inWriter:   inW,
		outReader:  outR,
		stderrBuf:  stderrBuf,
		inprocDone: done,
		seq:        1,
		incoming:   make(chan map[string]any, 512),
		readerDone: make(chan struct{}),
		serverReq:  opts.ServerRequest,
	}
	go c.readLoop()
	t.Cleanup(func() {
		if !c.closed {
			_ = c.Close()
		}
	})
	c.initialize(roots, opts)
	return c
}

func newSubprocessLSP(t *testing.T, roots []string, opts lspClientOpts) *lspClient {
	t.Helper()
	cmd := exec.Command(e2eBinary, "serve", "--stdio")
	cmd.WaitDelay = 2 * time.Second
	env := os.Environ()
	if opts.Trace {
		env = append(env, "ARGO_WORKFLOWS_LS_TRACE=1")
	}
	cmd.Env = env
	inW, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	outR, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderrBuf := &lockedBuffer{}
	cmd.Stderr = stderrBuf
	killFn, err := startOwnedLSPProcess(cmd)
	if err != nil {
		t.Fatalf("start %s: %v", e2eBinary, err)
	}
	c := &lspClient{
		t:          t,
		inWriter:   inW,
		outReader:  outR,
		stderrBuf:  stderrBuf,
		proc:       cmd,
		killProc:   killFn,
		seq:        1,
		incoming:   make(chan map[string]any, 512),
		readerDone: make(chan struct{}),
		serverReq:  opts.ServerRequest,
	}
	go c.readLoop()
	t.Cleanup(func() {
		if !c.closed {
			_ = c.Close()
		}
	})
	c.initialize(roots, opts)
	return c
}

func (c *lspClient) initialize(roots []string, opts lspClientOpts) {
	snippets := true
	if opts.Snippets != nil {
		snippets = *opts.Snippets
	}
	docChanges := true
	if opts.DocumentChanges != nil {
		docChanges = *opts.DocumentChanges
	}
	showDoc := true
	if opts.ShowDocument != nil {
		showDoc = *opts.ShowDocument
	}
	caps := map[string]any{
		"textDocument": map[string]any{
			"completion": map[string]any{
				"completionItem": map[string]any{"snippetSupport": snippets},
			},
		},
		"workspace": map[string]any{
			"workspaceEdit": map[string]any{"documentChanges": docChanges},
		},
		"window": map[string]any{
			"showDocument": map[string]any{"support": showDoc},
		},
	}
	folders := make([]map[string]any, 0, len(roots))
	for _, r := range roots {
		folders = append(folders, map[string]any{"uri": fileURI(r), "name": filepath.Base(r)})
	}
	params := map[string]any{
		"processId":        nil,
		"workspaceFolders": folders,
		"capabilities":     caps,
	}
	if len(roots) > 0 {
		params["rootUri"] = fileURI(roots[0])
	}
	if opts.TargetVersion != "" {
		params["initializationOptions"] = map[string]any{"targetVersion": opts.TargetVersion}
	}
	c.sendRaw("initialize", params, 1)
	resp, err := c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], 1) }, 15*time.Second)
	if err != nil {
		c.t.Fatalf("initialize failed: %v (stderr=%s)", err, c.stderrBuf.String())
	}
	if resp["error"] != nil {
		c.t.Fatalf("initialize error: %v", resp["error"])
	}
	c.Notify("initialized", map[string]any{})
}

func (c *lspClient) readLoop() {
	defer close(c.readerDone)
	br := bufio.NewReader(c.outReader)
	for {
		contentLength := -1
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				if !errors.Is(err, io.EOF) {
					c.incoming <- map[string]any{"_readerError": err.Error()}
				}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			k, v, ok := strings.Cut(line, ":")
			if ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil {
					c.incoming <- map[string]any{"_readerError": err.Error()}
					return
				}
				contentLength = n
			}
		}
		if contentLength < 0 {
			c.incoming <- map[string]any{"_readerError": "missing Content-Length"}
			return
		}
		body := make([]byte, contentLength)
		if _, err := io.ReadFull(br, body); err != nil {
			c.incoming <- map[string]any{"_readerError": err.Error()}
			return
		}
		var msg map[string]any
		if err := json.Unmarshal(body, &msg); err != nil {
			c.incoming <- map[string]any{"_readerError": err.Error()}
			return
		}
		c.mu.Lock()
		c.allMsgs = append(c.allMsgs, msg)
		c.mu.Unlock()

		// Auto-reply to server-initiated requests (e.g. window/showDocument).
		if _, hasID := msg["id"]; hasID {
			if method, _ := msg["method"].(string); method != "" {
				c.mu.Lock()
				c.hostReqs = append(c.hostReqs, msg)
				c.mu.Unlock()
				var result any = map[string]any{"success": true}
				var reqErr error
				if c.serverReq != nil {
					result, reqErr = c.serverReq(msg)
				}
				reply := map[string]any{"jsonrpc": "2.0", "id": msg["id"]}
				if reqErr != nil {
					reply["error"] = map[string]any{"code": -32000, "message": reqErr.Error()}
				} else {
					reply["result"] = result
				}
				_ = c.writeFrame(reply)
				continue
			}
		}
		c.incoming <- msg
	}
}

func (c *lspClient) writeFrame(msg map[string]any) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	frame := fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = io.WriteString(c.inWriter, frame)
	return err
}

func (c *lspClient) sendRaw(method string, params any, id any) {
	if method == "textDocument/didOpen" || method == "textDocument/didChange" || method == "textDocument/didClose" ||
		method == "workspace/didChangeConfiguration" || method == "workspace/didChangeWatchedFiles" || method == "workspace/didChangeWorkspaceFolders" {
		c.pruneStaleDiagnostics(params)
	}
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	if id != nil {
		msg["id"] = id
	}
	if err := c.writeFrame(msg); err != nil {
		c.t.Fatalf("write LSP frame %s: %v", method, err)
	}
}

func (c *lspClient) pruneStaleDiagnostics(params any) {
	for {
		select {
		case m := <-c.incoming:
			c.pending = append(c.pending, m)
		default:
			goto drained
		}
	}
drained:
	var targetURI string
	if pm, ok := params.(map[string]any); ok {
		if td, ok := pm["textDocument"].(map[string]any); ok {
			targetURI, _ = td["uri"].(string)
		}
	}
	kept := c.pending[:0]
	for _, m := range c.pending {
		if m["method"] == "textDocument/publishDiagnostics" {
			if targetURI == "" {
				continue
			}
			if p, ok := m["params"].(map[string]any); ok && p["uri"] == targetURI {
				continue
			}
		}
		kept = append(kept, m)
	}
	c.pending = kept
}

func (c *lspClient) Notify(method string, params any) {
	c.sendRaw(method, params, nil)
}

func (c *lspClient) Request(method string, params any) map[string]any {
	c.t.Helper()
	c.seq++
	id := c.seq
	c.sendRaw(method, params, id)
	resp, err := c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], id) }, 15*time.Second)
	if err != nil {
		c.t.Fatalf("LSP request %s (id=%d): %v (stderr=%s)", method, id, err, c.stderrBuf.String())
	}
	return resp
}

func (c *lspClient) RequestSettled(method string, params any) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		resp := c.Request(method, params)
		errObj, _ := resp["error"].(map[string]any)
		if errObj == nil || time.Now().After(deadline) {
			return resp
		}
		code := intFromAny(errObj["code"])
		msg, _ := errObj["message"].(string)
		if code != -32801 && code != -32803 && !strings.Contains(strings.ToLower(msg), "incomplete") {
			return resp
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (c *lspClient) Open(path, text string, version int) {
	c.OpenLang(path, text, version, "yaml")
}

func (c *lspClient) OpenLang(path, text string, version int, lang string) {
	c.Notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        fileURI(path),
			"languageId": lang,
			"version":    version,
			"text":       text,
		},
	})
}

func (c *lspClient) Change(path, text string, version int) {
	c.Notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": fileURI(path), "version": version},
		"contentChanges": []map[string]any{{"text": text}},
	})
}

func (c *lspClient) ChangeRange(path string, version int, rng map[string]any, text string) {
	c.Notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": fileURI(path), "version": version},
		"contentChanges": []map[string]any{{"range": rng, "text": text}},
	})
}

func (c *lspClient) CloseDoc(path string) {
	c.Notify("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": fileURI(path)},
	})
}

func (c *lspClient) Wait(pred func(map[string]any) bool, timeout time.Duration) (map[string]any, error) {
	for i, m := range c.pending {
		if pred(m) {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			return m, nil
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case m := <-c.incoming:
			if re, ok := m["_readerError"]; ok {
				return nil, fmt.Errorf("LSP reader error: %v", re)
			}
			if pred(m) {
				return m, nil
			}
			c.pending = append(c.pending, m)
		case <-c.readerDone:
			return nil, io.EOF
		case <-timer.C:
			return nil, fmt.Errorf("timeout waiting for LSP message after %s", timeout)
		}
	}
}

func (c *lspClient) WaitDiagnostics(path string, version int) []map[string]any {
	c.t.Helper()
	uri := fileURI(path)
	msg, err := c.Wait(func(m map[string]any) bool {
		if m["method"] != "textDocument/publishDiagnostics" {
			return false
		}
		p, ok := m["params"].(map[string]any)
		if !ok || p["uri"] != uri {
			return false
		}
		if version >= 0 {
			v, hasV := p["version"]
			if !hasV || intFromAny(v) != version {
				return false
			}
		} else {
			if _, hasV := p["version"]; hasV {
				return false
			}
		}
		return true
	}, 15*time.Second)
	if err != nil {
		c.t.Fatalf("WaitDiagnostics(%s, v=%d): %v (stderr=%s)", path, version, err, c.stderrBuf.String())
	}
	p := msg["params"].(map[string]any)
	return mapSlice(p["diagnostics"])
}

func (c *lspClient) WaitDiagnosticsMatching(path string, version int, pred func([]map[string]any) bool, timeout time.Duration) ([]map[string]any, error) {
	uri := fileURI(path)
	var last []map[string]any
	msg, err := c.Wait(func(m map[string]any) bool {
		if m["method"] != "textDocument/publishDiagnostics" {
			return false
		}
		p, ok := m["params"].(map[string]any)
		if !ok || p["uri"] != uri {
			return false
		}
		if version >= 0 && intFromAny(p["version"]) != version {
			return false
		}
		ds := mapSlice(p["diagnostics"])
		last = ds
		return pred(ds)
	}, timeout)
	if err != nil {
		return last, err
	}
	return mapSlice(msg["params"].(map[string]any)["diagnostics"]), nil
}

func (c *lspClient) HostRequests() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]map[string]any, len(c.hostReqs))
	copy(out, c.hostReqs)
	return out
}

func (c *lspClient) WaitHostRequests(minCount int, timeout time.Duration) []map[string]any {
	deadline := time.Now().Add(timeout)
	for {
		reqs := c.HostRequests()
		if len(reqs) >= minCount || time.Now().After(deadline) {
			return reqs
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *lspClient) WorkRecords() []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(c.stderrBuf.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil && m["phase"] == "work" {
			out = append(out, m)
		}
	}
	return out
}

func (c *lspClient) Close() int {
	if c.closed {
		return c.exitCode
	}
	c.closed = true
	if c.killProc != nil {
		defer c.killProc()
	}
	if c.inprocDone != nil {
		select {
		case code := <-c.inprocDone:
			_ = c.inWriter.Close()
			select {
			case <-c.readerDone:
			case <-time.After(2 * time.Second):
			}
			c.exitCode = code
			return code
		default:
		}
	}
	c.seq++
	id := c.seq
	guard := time.AfterFunc(3*time.Second, func() {
		_ = c.inWriter.Close()
		if c.killProc != nil {
			c.killProc()
		}
	})
	_ = c.writeFrame(map[string]any{"jsonrpc": "2.0", "id": id, "method": "shutdown", "params": map[string]any{}})
	guard.Stop()
	_, _ = c.Wait(func(m map[string]any) bool { return jsonIDEquals(m["id"], id) }, 5*time.Second)
	guardExit := time.AfterFunc(3*time.Second, func() {
		_ = c.inWriter.Close()
		if c.killProc != nil {
			c.killProc()
		}
	})
	_ = c.writeFrame(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	guardExit.Stop()
	_ = c.inWriter.Close()
	if c.proc != nil {
		done := make(chan error, 1)
		go func() { done <- c.proc.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					c.exitCode = ee.ExitCode()
				} else {
					c.exitCode = -1
				}
			} else {
				c.exitCode = 0
			}
		case <-time.After(5 * time.Second):
			if c.killProc != nil {
				c.killProc()
			} else {
				_ = c.proc.Process.Kill()
			}
			<-done
			c.exitCode = -1
		}
	} else {
		select {
		case code := <-c.inprocDone:
			c.exitCode = code
		case <-time.After(5 * time.Second):
			c.exitCode = -1
		}
	}
	select {
	case <-c.readerDone:
	case <-time.After(2 * time.Second):
	}
	return c.exitCode
}

func jsonIDEquals(raw any, want int) bool {
	if raw == nil {
		return false
	}
	switch v := raw.(type) {
	case float64:
		return int(v) == want
	case int:
		return v == want
	case json.Number:
		n, err := v.Int64()
		return err == nil && int(n) == want
	}
	return false
}

func intFromAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func mapSlice(v any) []map[string]any {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func hasDiagCode(diags []map[string]any, code string) bool {
	for _, d := range diags {
		if d["code"] == code {
			return true
		}
	}
	return false
}

func positionUTF16(text string, byteOffset int) map[string]any {
	head := text[:byteOffset]
	line := strings.Count(head, "\n")
	lastNL := strings.LastIndexByte(head, '\n')
	linePrefix := head[lastNL+1:]
	col := len(utf16.Encode([]rune(linePrefix)))
	return map[string]any{"line": line, "character": col}
}

func posOf(t *testing.T, text, needle string, offset int) map[string]any {
	t.Helper()
	idx := strings.Index(text, needle)
	if idx < 0 {
		t.Fatalf("needle %q not found in text:\n%s", needle, text)
	}
	return positionUTF16(text, idx+offset)
}

func offsetFromUTF16(text string, line, char int) (int, error) {
	lines := strings.SplitAfter(text, "\n")
	if line == len(lines) && char == 0 {
		return len(text), nil
	}
	if line < 0 || line >= len(lines) {
		return 0, fmt.Errorf("line %d out of range (lines=%d)", line, len(lines))
	}
	byteOff := 0
	for i := 0; i < line; i++ {
		byteOff += len(lines[i])
	}
	units := 0
	for idx, r := range lines[line] {
		if units == char {
			return byteOff + idx, nil
		}
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
		if units > char {
			return 0, fmt.Errorf("UTF-16 column %d splits surrogate pair", char)
		}
	}
	if units == char {
		return byteOff + len(lines[line]), nil
	}
	return 0, fmt.Errorf("UTF-16 column %d exceeds line length %d", char, units)
}

func applyTextEdits(t *testing.T, text string, edits []map[string]any) string {
	t.Helper()
	type repl struct {
		start, end int
		newText    string
	}
	repls := make([]repl, 0, len(edits))
	for _, e := range edits {
		rng := e["range"].(map[string]any)
		st := rng["start"].(map[string]any)
		en := rng["end"].(map[string]any)
		sOff, err := offsetFromUTF16(text, intFromAny(st["line"]), intFromAny(st["character"]))
		if err != nil {
			t.Fatalf("start offset: %v", err)
		}
		eOff, err := offsetFromUTF16(text, intFromAny(en["line"]), intFromAny(en["character"]))
		if err != nil {
			t.Fatalf("end offset: %v", err)
		}
		repls = append(repls, repl{start: sOff, end: eOff, newText: e["newText"].(string)})
	}
	sort.Slice(repls, func(i, j int) bool {
		if repls[i].start != repls[j].start {
			return repls[i].start > repls[j].start
		}
		return repls[i].end > repls[j].end
	})
	cur := text
	for _, r := range repls {
		cur = cur[:r.start] + r.newText + cur[r.end:]
	}
	return cur
}

func applyWorkspaceEdit(t *testing.T, wsEdit map[string]any, texts map[string]string, versions map[string]int) map[string]string {
	t.Helper()
	out := make(map[string]string, len(texts))
	for k, v := range texts {
		out[k] = v
	}
	docChanges := mapSlice(wsEdit["documentChanges"])
	if len(docChanges) == 0 {
		t.Fatalf("workspaceEdit has no documentChanges: %v", wsEdit)
	}
	for _, dc := range docChanges {
		td := dc["textDocument"].(map[string]any)
		uri := td["uri"].(string)
		wantVer, ok := versions[uri]
		if !ok {
			t.Fatalf("unexpected edited URI %s", uri)
		}
		if intFromAny(td["version"]) != wantVer {
			t.Fatalf("edited URI %s version=%v want=%d", uri, td["version"], wantVer)
		}
		out[uri] = applyTextEdits(t, out[uri], mapSlice(dc["edits"]))
	}
	return out
}

func deepCloneMap(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func readExpectedJSON(t *testing.T, rel string, dst any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read expected %s: %v", rel, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("unmarshal expected %s: %v", rel, err)
	}
}
