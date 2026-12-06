package e2e_test

import (
	"archive/zip"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/cli"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/lsp"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	cfg360       = "schemaVersion: 1\ntargetVersion: \"3.6.0\"\n"
	cfg360Closed = cfg360 + "referencePolicy: closed\n"
	wfHead       = "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata: {name: "
)

type (
	M          = map[string]any
	errWriter  struct{}
	testRecord struct {
		Name       string `json:"name"`
		Transport  string `json:"transport"`
		DurationMs int64  `json:"durationMs"`
		Passed     bool   `json:"passed"`
		Details    M      `json:"details,omitempty"`
	}
	lspClientOpts struct {
		Snippets, DocumentChanges, ShowDocument *bool
		TargetVersion                           string
		Trace                                   bool
		Render                                  lsp.RenderCommand
		ServerRequest                           func(M) (any, error)
	}
	lspClient struct {
		t                 *testing.T
		inWriter          io.WriteCloser
		outReader         io.ReadCloser
		stderrBuf         *lockedBuffer
		proc              *exec.Cmd
		inprocDone        chan int
		mu, writeMu       sync.Mutex
		seq, exitCode     int
		incoming          chan M
		pending, hostReqs []M
		readerDone        chan struct{}
		closed            bool
		killProc          func()
		serverReq         func(M) (any, error)
	}
	lockedBuffer struct {
		mu  sync.Mutex
		buf bytes.Buffer
	}
	catalogLock struct {
		DefaultVersion  string
		SupportedKinds  []string
		SupportedMajors []int
		Versions        []struct {
			Version, UpstreamCommit string
			SchemaSHA256            string `json:"schemaSha256"`
			Sources                 []struct {
				Kind, Path, SHA256 string
				NormalizedSchemas  map[string]struct{ SHA256, File string }
			}
			AbsentSources []struct {
				Kind   string
				Checks []struct {
					UpstreamPath, URL string
					Status            int
				}
			}
		}
	}
)

var (
	repoRoot, e2eBinary, e2eBinarySHA256, toolHelperBin, devtoolBin string
	suiteStartTime                                                  time.Time
	reportMu                                                        sync.Mutex
	recordedTests                                                   []testRecord
)

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("simulated stdout write error") }
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lockedBuffer) String() string         { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }
func boolPtr(v bool) *bool                     { return &v }
func pos(l, c int) M                           { return M{"line": l, "character": c} }
func sha256Hex(b []byte) string                { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func sha256File(t *testing.T, p string) string { return sha256Hex(readBytes(t, p)) }
func okE(t *testing.T, err error)              { t.Helper(); assertE(t, err == nil, "%v", err) }
func mustE[T any](v T, e error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); okE(t, e); return v }
}
func pickE[T any](c bool, a, b T) T             { return map[bool]T{true: a, false: b}[c] }
func putE(m M, k string, v any, ok bool)        { doE(ok, func() { m[k] = v }) }
func readBytes(t *testing.T, p string) []byte   { return mustE(os.ReadFile(p))(t) }
func cmdOut(t *testing.T, c *exec.Cmd) []byte   { return mustE(c.CombinedOutput())(t) }
func unmarshalMap(t *testing.T, b []byte) (m M) { okE(t, json.Unmarshal(b, &m)); return m }
func writeJSON(t *testing.T, r, p string, v any) string {
	return writeFile(t, r, p, marshalPretty(t, v))
}
func runCLIInProc(a ...string) (int, []byte, []byte) {
	return runCLIInProcContext(context.Background(), a...)
}
func jsonIDEquals(v any, want int) bool { return fmt.Sprint(v) == strconv.Itoa(want) }
func errCode(resp M) int                { e, _ := resp["error"].(M); return intFromAny(e["code"]) }
func intFromAny(v any) int              { f, _ := strconv.ParseFloat(fmt.Sprint(v), 64); return int(f) }
func deepCloneMap(m M) (o M)            { b, _ := json.Marshal(m); _ = json.Unmarshal(b, &o); return o }
func hasDiagCode(ds []M, c string) bool {
	return slices.ContainsFunc(ds, func(d M) bool { return d["code"] == c })
}
func diagAt(d M) (int, int) {
	s := d["range"].(M)["start"].(M)
	return intFromAny(s["line"]), intFromAny(s["character"])
}
func marshalPretty(t *testing.T, v any) string {
	return string(mustE(json.MarshalIndent(v, "", "  "))(t)) + "\n"
}
func readFixture(t *testing.T, parts ...string) string {
	return string(readBytes(t, filepath.Join(append([]string{repoRoot, "tests", "fixtures"}, parts...)...)))
}
func readExpectedJSON(t *testing.T, rel string, dst any) {
	okE(t, json.Unmarshal(readBytes(t, filepath.Join(repoRoot, filepath.FromSlash(rel))), dst))
}
func doE(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func eachE[T any](s []T, fn func(T)) {
	for _, x := range s {
		fn(x)
	}
}
func assertE(t *testing.T, cond bool, f string, a ...any) {
	t.Helper()
	doE(!cond, func() { t.Fatalf(f, a...) })
}
func strSet(v any) map[string]bool {
	m := map[string]bool{}
	raw, _ := v.([]any)
	eachE(raw, func(x any) { m[x.(string)] = true })
	return m
}
func realTempDir(t *testing.T) string {
	d := t.TempDir()
	r, e := filepath.EvalSymlinks(d)
	return pickE(e == nil, r, d)
}
func writeFile(t *testing.T, root, rel, content string) string {
	p := filepath.Join(root, filepath.FromSlash(rel))
	okE(t, os.MkdirAll(filepath.Dir(p), 0o755))
	okE(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}
func writeFiles(t *testing.T, root string, kv ...string) (last string) {
	for i := 0; i < len(kv); i += 2 {
		last = writeFile(t, root, kv[i], kv[i+1])
	}
	return last
}
func mkWS(t *testing.T, cfg string, kv ...string) string {
	ws := realTempDir(t)
	doE(cfg != "", func() { writeFile(t, ws, ".argo-workflows-ls.yaml", cfg) })
	writeFiles(t, ws, kv...)
	return ws
}
func fileURI(p string) string {
	u, err := fileuri.FromPath(p)
	doE(err != nil, func() { panic(fmt.Sprintf("fileuri.FromPath(%s): %v", p, err)) })
	return u
}
func runCLIInProcContext(ctx context.Context, args ...string) (int, []byte, []byte) {
	var o, e bytes.Buffer
	return cli.RunContext(ctx, args, &o, &e), o.Bytes(), e.Bytes()
}
func checkInProcJSON(t *testing.T, args ...string) (int, M) {
	ec, out, _ := runCLIInProc(args...)
	return ec, unmarshalMap(t, out)
}
func checkDoc(t *testing.T, text, cfg string, extra ...string) (int, M) {
	return checkInProcJSON(t, append([]string{"check", "--root", mkWS(t, cfg, "case.yaml", text), "--format", "json"}, extra...)...)
}
func recordTest(t *testing.T, transport string, details M) {
	started := time.Now()
	t.Cleanup(func() {
		reportMu.Lock()
		recordedTests = append(recordedTests, testRecord{t.Name(), transport, time.Since(started).Milliseconds(), !t.Failed(), details})
		reportMu.Unlock()
	})
}
func TestMain(m *testing.M) {
	suiteStartTime = time.Now()
	die := func(msg string, err error) {
		doE(err != nil, func() { fmt.Fprintln(os.Stderr, msg+":", err); os.Exit(2) })
	}
	wd, err := os.Getwd()
	die("getwd", err)
	for dir := wd; ; dir = filepath.Dir(dir) {
		_, e1 := os.Stat(filepath.Join(dir, "go.mod"))
		if _, e2 := os.Stat(filepath.Join(dir, "VERSION")); e1 == nil && e2 == nil {
			repoRoot = dir
			break
		}
		doE(filepath.Dir(dir) == dir, func() { die("repoRoot", fmt.Errorf("not found from %s", wd)) })
	}
	tmpDir, err := os.MkdirTemp("", "workflows-e2e-bins-")
	die("mkdirtemp", err)
	defer os.RemoveAll(tmpDir)
	for _, b := range []struct {
		dst            *string
		env, name, pkg string
	}{{&e2eBinary, "ARGO_WORKFLOWS_E2E_BINARY", "argo-workflows-ls", "./cmd/argo-workflows-ls"}, {&toolHelperBin, "ARGO_WORKFLOWS_TOOLHELPER_BIN", "toolhelper", "./tools/toolhelper"}, {&devtoolBin, "ARGO_WORKFLOWS_DEVTOOL_BIN", "devtool", "./tools/devtool"}} {
		if v := os.Getenv(b.env); v != "" {
			*b.dst, err = filepath.Abs(v)
		} else {
			out := filepath.Join(tmpDir, b.name+pickE(runtime.GOOS == "windows", ".exe", ""))
			cmd := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-o", out, b.pkg)
			cmd.Dir, cmd.Env = repoRoot, append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", pickE(b.pkg != "./cmd/argo-workflows-ls", "CGO_ENABLED=0", "CGO_ENABLED=1"))
			raw, bErr := cmd.CombinedOutput()
			*b.dst, err = out, pickE(bErr != nil, fmt.Errorf("%w\n%s", bErr, raw), nil)
		}
		die(b.name, err)
	}
	binBytes, err := os.ReadFile(e2eBinary)
	die("read e2e binary", err)
	e2eBinarySHA256 = sha256Hex(binBytes)
	code := m.Run()
	writeReport(code)
	os.Exit(code)
}
func writeReport(exitCode int) {
	if reportPath := os.Getenv("ARGO_WORKFLOWS_E2E_REPORT"); reportPath != "" {
		reportMu.Lock()
		cur := slices.Clone(recordedTests)
		reportMu.Unlock()
		plat, elapsedMs, prevPassed, byName := runtime.GOOS+"/"+runtime.GOARCH, time.Since(suiteStartTime).Milliseconds(), true, map[string]testRecord{}
		if raw, err := os.ReadFile(reportPath); err == nil {
			var prev struct {
				Platform, BinarySHA256 string
				ElapsedMs              int64
				Passed                 bool
				Tests                  []testRecord
			}
			if json.Unmarshal(raw, &prev) == nil && prev.BinarySHA256 == e2eBinarySHA256 && prev.Platform == plat {
				eachE(prev.Tests, func(r testRecord) { byName[r.Name] = r })
				elapsedMs, prevPassed = elapsedMs+prev.ElapsedMs, prev.Passed
			}
		}
		eachE(cur, func(r testRecord) { byName[r.Name] = r })
		tests, passed := slices.Collect(maps.Values(byName)), 0
		slices.SortFunc(tests, func(a, b testRecord) int { return strings.Compare(a.Name, b.Name) })
		eachE(tests, func(r testRecord) { passed += pickE(r.Passed, 1, 0) })
		rep := M{"schemaVersion": 1, "product": "argo-workflows", "platform": plat, "goVersion": runtime.Version(), "binaryPath": e2eBinary, "binarySHA256": e2eBinarySHA256, "shortMode": testing.Short(), "elapsedMs": elapsedMs, "testCount": len(tests), "passedCount": passed, "failedCount": len(tests) - passed, "passed": prevPassed && exitCode == 0 && len(tests) > 0 && len(tests) == passed, "tests": tests}
		data, err := json.MarshalIndent(rep, "", "  ")
		doE(err == nil, func() { err = os.MkdirAll(filepath.Dir(reportPath), 0o755) })
		doE(err == nil, func() { err = os.WriteFile(reportPath, append(data, '\n'), 0o644) })
		doE(err != nil, func() { fmt.Fprintln(os.Stderr, "write report failed:", reportPath, err) })
	}
}
func runCLISubprocess(t *testing.T, cwd string, envExtra []string, args ...string) (int, []byte, []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd, stdout, stderr := exec.CommandContext(ctx, e2eBinary, args...), bytes.Buffer{}, bytes.Buffer{}
	cmd.WaitDelay, cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = 2*time.Second, cwd, append(os.Environ(), envExtra...), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		assertE(t, ok, "run %v failed: %v (stderr=%s)", args, err, stderr.String())
		return ee.ExitCode(), stdout.Bytes(), stderr.Bytes()
	}
	return 0, stdout.Bytes(), stderr.Bytes()
}
func startLSPClient(t *testing.T, roots []string, opts lspClientOpts, c *lspClient) *lspClient {
	c.t, c.seq, c.incoming, c.readerDone, c.serverReq = t, 1, make(chan M, 512), make(chan struct{}), opts.ServerRequest
	go c.readLoop()
	t.Cleanup(func() { _ = c.Close() })
	fv, folders := func(p *bool) bool { return p == nil || *p }, make([]M, 0, len(roots))
	eachE(roots, func(r string) { folders = append(folders, M{"uri": fileURI(r), "name": filepath.Base(r)}) })
	params := M{"processId": nil, "workspaceFolders": folders, "capabilities": M{"textDocument": M{"completion": M{"completionItem": M{"snippetSupport": fv(opts.Snippets)}}}, "workspace": M{"workspaceEdit": M{"documentChanges": fv(opts.DocumentChanges)}}, "window": M{"showDocument": M{"support": fv(opts.ShowDocument)}}}}
	doE(len(roots) > 0, func() { params["rootUri"] = fileURI(roots[0]) })
	putE(params, "initializationOptions", M{"targetVersion": opts.TargetVersion}, opts.TargetVersion != "")
	c.sendRaw("initialize", params, 1)
	resp, err := c.Wait(func(m M) bool { return jsonIDEquals(m["id"], 1) }, 15*time.Second)
	assertE(t, err == nil && resp["error"] == nil, "initialize failed: err=%v resp=%v stderr=%s", err, resp, c.stderrBuf.String())
	c.Notify("initialized", M{})
	return c
}
func newInProcLSP(t *testing.T, roots []string, opts lspClientOpts) *lspClient {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stderrBuf, done, renderFn := &lockedBuffer{}, make(chan int, 1), opts.Render
	doE(renderFn == nil, func() { renderFn = cli.RenderForEditor })
	go func() {
		defer outW.Close()
		defer inR.Close()
		done <- lsp.ServeWithOptions(inR, outW, stderrBuf, lsp.Options{Render: renderFn, Trace: opts.Trace, InProcess: true})
	}()
	return startLSPClient(t, roots, opts, &lspClient{inWriter: inW, outReader: outR, stderrBuf: stderrBuf, inprocDone: done})
}
func (c *lspClient) readLoop() {
	defer close(c.readerDone)
	for br := bufio.NewReader(c.outReader); ; {
		cl, err, msg := -1, error(nil), M(nil)
		for err == nil {
			line := ""
			if line, err = br.ReadString('\n'); err != nil || strings.TrimRight(line, "\r\n") == "" {
				break
			}
			if k, v, ok := strings.Cut(strings.TrimRight(line, "\r\n"), ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
				cl, err = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		doE(err == nil && cl < 0, func() { err = errors.New("missing Content-Length") })
		if err == nil {
			body := make([]byte, cl)
			if _, err = io.ReadFull(br, body); err == nil {
				err = json.Unmarshal(body, &msg)
			}
		}
		if err != nil {
			doE(!errors.Is(err, io.EOF), func() { c.incoming <- M{"_readerError": err.Error()} })
			return
		}
		if method, _ := msg["method"].(string); msg["id"] != nil && method != "" {
			c.mu.Lock()
			c.hostReqs = append(c.hostReqs, msg)
			c.mu.Unlock()
			res, reqErr := any(M{"success": true}), error(nil)
			doE(c.serverReq != nil, func() { res, reqErr = c.serverReq(msg) })
			_ = c.writeFrame(M{"jsonrpc": "2.0", "id": msg["id"], pickE(reqErr != nil, "error", "result"): pickE[any](reqErr != nil, M{"code": -32000, "message": fmt.Sprint(reqErr)}, res)})
		} else {
			c.incoming <- msg
		}
	}
}
func (c *lspClient) writeFrame(msg M) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = fmt.Fprintf(c.inWriter, "Content-Length: %d\r\n\r\n%s", len(body), body)
	return err
}
func (c *lspClient) sendRaw(method string, params, id any) {
	if slices.Contains(strings.Fields("textDocument/didOpen textDocument/didChange textDocument/didClose workspace/didChangeConfiguration workspace/didChangeWatchedFiles workspace/didChangeWorkspaceFolders"), method) {
		for len(c.incoming) > 0 {
			c.pending = append(c.pending, <-c.incoming)
		}
		pm, _ := params.(M)
		td, _ := pm["textDocument"].(M)
		targetURI, _ := td["uri"].(string)
		c.pending = slices.DeleteFunc(c.pending, func(m M) bool {
			p, ok := m["params"].(M)
			return m["method"] == "textDocument/publishDiagnostics" && (targetURI == "" || ok && p["uri"] == targetURI)
		})
	}
	msg := M{"jsonrpc": "2.0", "method": method}
	putE(msg, "params", params, params != nil)
	putE(msg, "id", id, id != nil)
	okE(c.t, c.writeFrame(msg))
}
func (c *lspClient) Notify(m string, p any)          { c.sendRaw(m, p, nil) }
func (c *lspClient) Open(p, text string, ver int)    { c.OpenLang(p, text, ver, "yaml") }
func (c *lspClient) OpenWait(p, t string, v int) []M { c.Open(p, t, v); return c.WaitDiagnostics(p, v) }
func (c *lspClient) CloseDoc(p string) {
	c.Notify("textDocument/didClose", M{"textDocument": M{"uri": fileURI(p)}})
}
func (c *lspClient) HostRequests() []M {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.hostReqs)
}
func (c *lspClient) ReqPos(m, p string, p0 M) M {
	return c.RequestSettled(m, M{"textDocument": M{"uri": fileURI(p)}, "position": p0})
}
func (c *lspClient) ReqDoc(m, p string) M {
	return c.RequestSettled(m, M{"textDocument": M{"uri": fileURI(p)}})
}
func (c *lspClient) OpenLang(p, text string, v int, l string) {
	c.Notify("textDocument/didOpen", M{"textDocument": M{"uri": fileURI(p), "languageId": l, "version": v, "text": text}})
}
func (c *lspClient) Change(p, text string, ver int) {
	c.Notify("textDocument/didChange", M{"textDocument": M{"uri": fileURI(p), "version": ver}, "contentChanges": []M{{"text": text}}})
}
func (c *lspClient) CodeActions(p string, st, en M, ds []M, only ...string) []M {
	ctx := M{"diagnostics": pickE[any](ds == nil, []any{}, ds)}
	putE(ctx, "only", only, len(only) > 0)
	return mapSlice(c.RequestSettled("textDocument/codeAction", M{"textDocument": M{"uri": fileURI(p)}, "range": M{"start": st, "end": en}, "context": ctx})["result"])
}
func (c *lspClient) Request(method string, params any) M {
	c.seq++
	id := c.seq
	c.sendRaw(method, params, id)
	resp, err := c.Wait(func(m M) bool { return jsonIDEquals(m["id"], id) }, 15*time.Second)
	assertE(c.t, err == nil, "LSP request %s (id=%d): %v (stderr=%s)", method, id, err, c.stderrBuf.String())
	return resp
}
func (c *lspClient) RequestSettled(method string, params any) M {
	for dl := time.Now().Add(8 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		resp := c.Request(method, params)
		if e, _ := resp["error"].(M); e == nil || time.Now().After(dl) || (intFromAny(e["code"]) != -32801 && intFromAny(e["code"]) != -32803 && !strings.Contains(strings.ToLower(fmt.Sprint(e["message"])), "incomplete")) {
			return resp
		}
	}
}
func (c *lspClient) Wait(pred func(M) bool, timeout time.Duration) (M, error) {
	if i := slices.IndexFunc(c.pending, pred); i >= 0 {
		m := c.pending[i]
		c.pending = slices.Delete(c.pending, i, i+1)
		return m, nil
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
func (c *lspClient) WaitDiagnosticsMatching(p string, ver int, pred func([]M) bool, timeout time.Duration) ([]M, error) {
	uri, last := fileURI(p), []M(nil)
	_, err := c.Wait(func(m M) bool {
		pm, ok := m["params"].(M)
		v, hasV := pm["version"]
		if m["method"] != "textDocument/publishDiagnostics" || !ok || pm["uri"] != uri || (ver >= 0 && (!hasV || intFromAny(v) != ver) || ver < 0 && hasV) {
			return false
		}
		last = mapSlice(pm["diagnostics"])
		return pred == nil || pred(last)
	}, timeout)
	return last, err
}
func (c *lspClient) WaitDiagnostics(p string, ver int) []M {
	ds, err := c.WaitDiagnosticsMatching(p, ver, nil, 15*time.Second)
	assertE(c.t, err == nil, "WaitDiagnostics(%s, v=%d): %v (stderr=%s)", p, ver, err, c.stderrBuf.String())
	return ds
}
func (c *lspClient) WorkRecords() (out []M) {
	for line := range strings.SplitSeq(c.stderrBuf.String(), "\n") {
		m := M(nil)
		doE(strings.HasPrefix(strings.TrimSpace(line), "{") && json.Unmarshal([]byte(line), &m) == nil && m["phase"] == "work", func() { out = append(out, m) })
	}
	return out
}
func (c *lspClient) Close() int {
	if c.closed {
		return c.exitCode
	}
	c.closed = true
	defer func() {
		doE(c.killProc != nil, c.killProc)
		select {
		case <-c.readerDone:
		case <-time.After(2 * time.Second):
		}
	}()
	if c.inprocDone != nil {
		select {
		case c.exitCode = <-c.inprocDone:
			_ = c.inWriter.Close()
			return c.exitCode
		default:
		}
	}
	gw := func(msg M) {
		g := time.AfterFunc(3*time.Second, func() { _ = c.inWriter.Close(); doE(c.killProc != nil, c.killProc) })
		_ = c.writeFrame(msg)
		g.Stop()
	}
	c.seq++
	id := c.seq
	gw(M{"jsonrpc": "2.0", "id": id, "method": "shutdown", "params": M{}})
	_, _ = c.Wait(func(m M) bool { return jsonIDEquals(m["id"], id) }, 5*time.Second)
	gw(M{"jsonrpc": "2.0", "method": "exit"})
	_ = c.inWriter.Close()
	exitCh := c.inprocDone
	if c.proc != nil {
		exitCh = make(chan int, 1)
		go func() {
			err := c.proc.Wait()
			if ee, ok := err.(*exec.ExitError); ok {
				exitCh <- ee.ExitCode()
			} else {
				exitCh <- pickE(err != nil, -1, 0)
			}
		}()
	}
	select {
	case c.exitCode = <-exitCh:
	case <-time.After(5 * time.Second):
		doE(c.killProc != nil, func() { c.killProc() })
		doE(c.killProc == nil && c.proc != nil, func() { _ = c.proc.Process.Kill() })
		doE(c.proc != nil, func() { <-exitCh })
		c.exitCode = -1
	}
	return c.exitCode
}
func findAction(acts []M, sub string) M {
	if i := slices.IndexFunc(acts, func(a M) bool { return strings.Contains(fmt.Sprint(a["title"]), sub) }); i >= 0 {
		return acts[i]
	}
	return nil
}
func mapSlice(v any) (out []M) {
	raw, _ := v.([]any)
	eachE(raw, func(item any) { m, ok := item.(M); doE(ok, func() { out = append(out, m) }) })
	return out
}
func posOf(t *testing.T, text, needle string, offset int) M {
	idx := strings.Index(text, needle)
	assertE(t, idx >= 0, "needle %q not found", needle)
	head := text[:idx+offset]
	return pos(strings.Count(head, "\n"), len(utf16.Encode([]rune(head[strings.LastIndexByte(head, '\n')+1:]))))
}
func applyTextEdits(t *testing.T, text string, edits []M) string {
	snap := mustE(source.New("file:///e2e.yaml", 1, text))(t)
	off := func(m M) int {
		return mustE(snap.Offset(source.Position{Line: uint32(intFromAny(m["line"])), UTF16Column: uint32(intFromAny(m["character"]))}))(t)
	}
	type repl struct {
		start, end int
		newText    string
	}
	repls := make([]repl, 0, len(edits))
	eachE(edits, func(e M) {
		rng := e["range"].(M)
		repls = append(repls, repl{off(rng["start"].(M)), off(rng["end"].(M)), e["newText"].(string)})
	})
	slices.SortFunc(repls, func(a, b repl) int { return cmp.Or(cmp.Compare(b.start, a.start), cmp.Compare(b.end, a.end)) })
	eachE(repls, func(r repl) { text = text[:r.start] + r.newText + text[r.end:] })
	return text
}
func applySingle(t *testing.T, wsEdit M, path, text string, ver int) string {
	u := fileURI(path)
	return applyWorkspaceEdit(t, wsEdit, map[string]string{u: text}, map[string]int{u: ver})[u]
}
func applyWorkspaceEdit(t *testing.T, wsEdit M, docs map[string]string, vers map[string]int) map[string]string {
	out, changes := maps.Clone(docs), mapSlice(wsEdit["documentChanges"])
	assertE(t, len(changes) > 0, "workspaceEdit has no documentChanges: %v", wsEdit)
	for _, ch := range changes {
		td := ch["textDocument"].(M)
		u := td["uri"].(string)
		want, ok := vers[u]
		assertE(t, ok && intFromAny(td["version"]) == want, "edited URI %s version=%v want=%d (ok=%v)", u, td["version"], want, ok)
		out[u] = applyTextEdits(t, out[u], mapSlice(ch["edits"]))
	}
	return out
}
func parseVer3(v string) (out [3]int) {
	for i, s := range strings.Split(v, ".")[:3] {
		out[i], _ = strconv.Atoi(s)
	}
	return out
}
func cmpVer3(a, b string) int {
	pa, pb := parseVer3(a), parseVer3(b)
	return cmp.Or(cmp.Compare(pa[0], pb[0]), cmp.Compare(pa[1], pb[1]), cmp.Compare(pa[2], pb[2]))
}
func TestCLISmokeAndOutputDelivery(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-cli", M{"expected": "tests/e2e/wf1.expected.json"})
	var exp struct {
		Product, ValidationScope                    string
		AdapterContractVersion, ReportSchemaVersion int
		AnalysisReady                               bool
	}
	readExpectedJSON(t, "tests/e2e/wf1.expected.json", &exp)
	smokeDir := mkWS(t, "", "case.yaml", wfHead+"smoke}\nspec: {entrypoint: main, templates: [{name: main, container: {image: alpine}}]}\n")
	t.Run("version-json", func(t *testing.T) {
		ec, stdout, stderr := runCLISubprocess(t, "", nil, "version", "--json")
		v := unmarshalMap(t, stdout)
		assertE(t, ec == 0 && len(stderr) == 0 && v["product"] == exp.Product && intFromAny(v["adapterContractVersion"]) == exp.AdapterContractVersion && v["analysisReady"] == exp.AnalysisReady, "version: %d %s %v", ec, stderr, v)
		for _, k := range strings.Fields("serverVersion configSchemaVersions reportSchemaVersions toolkitVersion catalogHash sourceCommit dirty buildMode") {
			_, ok := v[k]
			assertE(t, ok, "missing version field %q", k)
		}
	})
	t.Run("help-and-check", func(t *testing.T) {
		ec, out, _ := runCLISubprocess(t, "", nil, "help")
		assertE(t, ec == 0 && strings.Contains(string(out), "argo-workflows-ls commands:"), "help: %d", ec)
		ec, stdout, _ := runCLISubprocess(t, "", nil, "check", "--root", smokeDir, "--format", "json")
		rep := unmarshalMap(t, stdout)
		assertE(t, ec == 0 && rep["analysisComplete"] == true && len(rep["notEvaluated"].([]any)) == 0 && len(rep["diagnostics"].([]any)) == 0 && rep["product"] == exp.Product && intFromAny(rep["reportSchemaVersion"]) == exp.ReportSchemaVersion && rep["validationScope"] == exp.ValidationScope, "smoke check: %d %v", ec, rep)
	})
	t.Run("invalid-cli-args", func(t *testing.T) {
		for _, args := range [][]string{{"bogus"}, {"version", "--json", "bogus"}, {"serve"}, {"check", "--format", "xml"}} {
			ec, _, stderr := runCLISubprocess(t, "", nil, args...)
			assertE(t, ec == 2 && len(stderr) > 0, "args %v exit=%d", args, ec)
		}
	})
	t.Run("stdout-write-failure-exit-2", func(t *testing.T) {
		var errBuf bytes.Buffer
		assertE(t, cli.Run([]string{"version", "--json"}, errWriter{}, &errBuf) == 2 && strings.Contains(errBuf.String(), "simulated stdout write error"), "stdout write failure: %s", errBuf.String())
		if runtime.GOOS == "linux" {
			devFull := mustE(os.OpenFile("/dev/full", os.O_WRONLY, 0))(t)
			defer devFull.Close()
			cmd, se := exec.Command(e2eBinary, "version", "--json"), bytes.Buffer{}
			cmd.Stdout, cmd.Stderr = devFull, &se
			ee, ok := cmd.Run().(*exec.ExitError)
			assertE(t, ok && ee.ExitCode() == 2 && strings.Contains(strings.ToLower(se.String()), "no space left on device"), "/dev/full: %s", se.String())
		}
	})
	t.Run("cancelled-context-exit-3", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ec, stdout, _ := runCLIInProcContext(ctx, "check", "--root", smokeDir, "--format", "json")
		assertE(t, ec == 3 && unmarshalMap(t, stdout)["analysisComplete"] == false, "cancelled check: %d %s", ec, stdout)
	})
}
func TestWorkspaceConfigAndYAMLProjection(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"fixtures": []string{"wf3-schema", "wf3-workspace", "wf3-yaml"}})
	t.Run("wf3-schema", func(t *testing.T) {
		var exp struct {
			Mixed         struct{ ResourcesAnalyzed, TypeErrorLine, TypeErrorColumn int }
			TargetVersion string
			ExitCode      int
		}
		readExpectedJSON(t, "tests/e2e/wf3-schema.expected.json", &exp)
		schemaDir := filepath.Join(repoRoot, "tests", "fixtures", "schema")
		for _, name := range strings.Fields("mixed valid duplicate") {
			ec, rep := checkInProcJSON(t, "check", "--root", schemaDir, "--file", filepath.Join(schemaDir, name+".yaml"), "--target-version", exp.TargetVersion, "--format", "json")
			typeErrs := slices.DeleteFunc(mapSlice(rep["diagnostics"]), func(d M) bool { return d["code"] != "SCHEMA_TYPE" })
			assertE(t, ec == exp.ExitCode && rep["analysisComplete"] == false && (name != "duplicate" || slices.ContainsFunc(rep["notEvaluated"].([]any), func(it any) bool { return strings.Contains(strings.ToLower(it.(string)), "duplicate") })), "wf3-schema/%s exit=%d", name, ec)
			if name == "mixed" {
				l, ch := diagAt(typeErrs[0])
				assertE(t, len(typeErrs) == 1 && l == exp.Mixed.TypeErrorLine && ch == exp.Mixed.TypeErrorColumn, "mixed typeErrs=%v", typeErrs)
			} else {
				assertE(t, len(typeErrs) == 0, "%s unexpected SCHEMA_TYPE: %v", name, typeErrs)
			}
		}
	})
	t.Run("wf3-workspace", func(t *testing.T) {
		var exp struct {
			ScopeVersions                                     map[string]string
			OverrideVersion                                   string
			SelectedScopeFiles, SelectedDiagnostics, ExitCode int
		}
		readExpectedJSON(t, "tests/e2e/wf3-workspace.expected.json", &exp)
		mixed, cfg := readFixture(t, "schema", "mixed.yaml"), cfg360+"scopes:\n  - name: dev\n    include: [\"dev/**/*.yaml\"]\n    targetVersion: \"3.6.0\"\n  - name: prod\n    include: [\"prod/**/*.yaml\"]\n    targetVersion: \"3.5.0\"\n"
		ws := mkWS(t, cfg, "dev/a.yaml", mixed, "dev/b.yaml", mixed, "prod/c.yaml", mixed)
		cfgPath, gotVers := filepath.Join(ws, ".argo-workflows-ls.yaml"), map[string]string{}
		ec, ex := checkInProcJSON(t, "explain-config", "--root", ws)
		eachE(mapSlice(ex["targets"]), func(tg M) { gotVers[tg["scope"].(string)] = tg["version"].(string) })
		assertE(t, ec == 0 && reflect.DeepEqual(gotVers, exp.ScopeVersions) && ex["analysisReady"] == true, "explain-config: %d %v", ec, gotVers)
		ec, rep := checkInProcJSON(t, "check", "--root", ws, "--format", "json")
		assertE(t, ec == 1 && rep["analysisComplete"] == true && len(rep["configurationErrors"].([]any)) == 0, "scopes check: %d", ec)
		ec, rep = checkInProcJSON(t, "check", "--root", ws, "--format", "json", "--target-version", exp.OverrideVersion)
		assertE(t, ec == 1 && !slices.ContainsFunc(mapSlice(rep["targets"]), func(tg M) bool { return tg["version"] != exp.OverrideVersion || tg["source"] != "cli" }), "override check: %d", ec)
		ec, rep = checkInProcJSON(t, "check", "--root", ws, "--format", "json", "--scope", "dev", "--file", filepath.Join(ws, "dev", "a.yaml"))
		assertE(t, ec == 1 && intFromAny(rep["filesAnalyzed"]) == exp.SelectedScopeFiles && len(mapSlice(rep["diagnostics"])) == exp.SelectedDiagnostics, "file filter: %d", ec)
		for _, inv := range []struct {
			name, cfg string
			args      []string
		}{{"unknownField", cfg + "typo: true\n", nil}, {"overlap", strings.Replace(cfg, "prod/**/*.yaml", "dev/**/*.yaml", 1), nil}, {"unknownVersion", strings.Replace(cfg, "3.5.0", "99.0.0", 1), nil}, {"duplicateScope", strings.Replace(cfg, "name: prod", "name: dev", 1), nil}, {"missingScope", cfg, []string{"--scope", "missing"}}, {"outsideFile", cfg, []string{"--scope", "dev", "--file", filepath.Join(ws, "prod", "c.yaml")}}} {
			okE(t, os.WriteFile(cfgPath, []byte(inv.cfg), 0o600))
			ec, r := checkInProcJSON(t, append([]string{"check", "--root", ws, "--format", "json"}, inv.args...)...)
			assertE(t, ec == exp.ExitCode && r["analysisComplete"] == false && len(r["configurationErrors"].([]any)) > 0, "invalid/%s: %d", inv.name, ec)
		}
	})
	t.Run("wf3-yaml-and-budgets", func(t *testing.T) {
		var exp struct {
			OldVersion, NewVersion, UnknownCode string
			AliasLine, AliasColumn              int
			ExitCodes                           map[string]int
		}
		readExpectedJSON(t, "tests/e2e/wf3-yaml.expected.json", &exp)
		cron, alias, base, scalarBig := "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: demo}\nspec:\n  schedules: [\"* * * * *\"]\n  workflowSpec:\n    entrypoint: main\n    templates: [{name: main, container: {image: alpine}}]\n", "apiVersion: argoproj.io/v1alpha1\nkind: Workflow\nmetadata:\n  name: demo\n  annotations:\n    value: &limit wrong\nspec:\n  parallelism: *limit\n", wfHead+"demo}\n", mustE(json.Marshal(strings.Repeat("x", 1048577)))(t)
		for _, tc := range []struct{ name, text, ver string }{{"old", cron, exp.OldVersion}, {"new", cron, exp.NewVersion}, {"alias", alias, exp.NewVersion}, {"tag", base + "spec: !custom {entrypoint: 123}\n", exp.NewVersion}, {"merge", base + "spec: {<<: {entrypoint: 123}}\n", exp.NewVersion}, {"cycle", base + "spec: &loop {arguments: *loop}\n", exp.NewVersion}, {"scalarBudget", base + "spec: {entrypoint: " + string(scalarBig) + "}\n", exp.NewVersion}} {
			ec, rep := checkDoc(t, tc.text, "", "--target-version", tc.ver)
			wantExit, ds := exp.ExitCodes[tc.name], mapSlice(rep["diagnostics"])
			assertE(t, ec == wantExit && rep["analysisComplete"] == (wantExit != 2), "wf3-yaml/%s exit=%d want=%d", tc.name, ec, wantExit)
			switch tc.name {
			case "old", "new":
				assertE(t, hasDiagCode(ds, exp.UnknownCode) == (tc.name == "old"), "%s unknownCode mismatch", tc.name)
			case "alias":
				l, ch := diagAt(ds[0])
				assertE(t, len(ds) == 1 && ds[0]["code"] == "SCHEMA_TYPE" && ds[0]["positionKind"] == "derived" && l == exp.AliasLine && ch == exp.AliasColumn, "alias: %v", ds)
			case "merge":
				assertE(t, len(ds) == 1 && ds[0]["positionKind"] == "derived", "merge: %v", ds)
			}
		}
		good := wfHead + "ok}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		oversized := good + "#" + strings.Repeat("x", 5*1024*1024-len(good)+64) + "\n"
		ec, rep := checkDoc(t, oversized, cfg360)
		assertE(t, ec == 2 && rep["analysisComplete"] == false, "oversized CLI: %d", ec)
		lspWS := mkWS(t, cfg360, "app.yaml", good)
		appPath, client := filepath.Join(lspWS, "app.yaml"), newInProcLSP(t, []string{lspWS}, lspClientOpts{})
		assertE(t, len(client.OpenWait(appPath, good, 1)) == 0, "initial good expected 0 diags")
		client.Change(appPath, oversized, 2)
		assertE(t, hasDiagCode(client.WaitDiagnostics(appPath, 2), "WF_ANALYSIS_UNAVAILABLE"), "oversized buffer expected WF_ANALYSIS_UNAVAILABLE")
		client.Change(appPath, good, 3)
		assertE(t, len(client.WaitDiagnostics(appPath, 3)) == 0, "full replacement did not recover")
	})
}
func TestCatalogProvenanceAndModeledRules(t *testing.T) {
	t.Parallel()
	recordTest(t, "catalog-integrity", M{"expected": "tests/e2e/wf2.expected.json"})
	var wf2Exp struct {
		Product, UnknownTarget string
		KindSet                []string
		CronSchedules          map[string]bool
		UnknownExit            int
	}
	var lock catalogLock
	readExpectedJSON(t, "tests/e2e/wf2.expected.json", &wf2Exp)
	readExpectedJSON(t, "compat/catalog.lock.json", &lock)
	fi, err := os.Stat(filepath.Join(repoRoot, "schemas", "LICENSE"))
	assertE(t, err == nil && fi.Size() > 0, "schemas/LICENSE is empty")
	tagsRaw, finalTagRe, seenTag := string(readBytes(t, filepath.Join(repoRoot, "compat", "upstream", "tags.txt"))), regexp.MustCompile(`^v\d+\.\d+\.\d+$`), map[string]bool{}
	var finalTags, expectedVersions, lockedVersions []string
	for line := range strings.SplitSeq(strings.TrimSpace(tagsRaw), "\n") {
		if f := strings.Fields(line); len(f) >= 2 {
			if tag := strings.TrimPrefix(f[1], "refs/tags/"); finalTagRe.MatchString(tag) && !seenTag[tag] {
				seenTag[tag], finalTags = true, append(finalTags, strings.TrimPrefix(tag, "v"))
			}
		}
	}
	slices.SortFunc(finalTags, cmpVer3)
	latestMajor := parseVer3(finalTags[len(finalTags)-1])[0]
	eachE(finalTags, func(v string) {
		doE(parseVer3(v)[0] == latestMajor || parseVer3(v)[0] == latestMajor-1, func() { expectedVersions = append(expectedVersions, v) })
	})
	for _, v := range lock.Versions {
		lockedVersions = append(lockedVersions, v.Version)
	}
	assertE(t, slices.Equal(lockedVersions, expectedVersions) && len(lockedVersions) == 146 && lock.DefaultVersion == "auto" && lockedVersions[0] == "3.0.0" && lockedVersions[len(lockedVersions)-1] == "4.1.6", "catalog mismatch")
	introduced, hashCache := map[string]string{"WorkflowArtifactGCTask": "3.4.0", "WorkflowTaskResult": "3.3.0", "WorkflowTaskSet": "3.2.0"}, map[string]string{}
	fileHash := func(rel string) string {
		doE(hashCache[rel] == "", func() { hashCache[rel] = sha256File(t, filepath.Join(repoRoot, filepath.FromSlash(rel))) })
		return hashCache[rel]
	}
	for _, v := range lock.Versions {
		present := map[string]bool{}
		for _, s := range v.Sources {
			present[s.Kind] = true
			assertE(t, s.Path != "" && s.SHA256 != "", "%s missing raw metadata", v.Version)
			if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(s.Path))); err == nil {
				assertE(t, fileHash(s.Path) == s.SHA256, "%s raw CRD hash mismatch", v.Version)
			}
			for _, ns := range s.NormalizedSchemas {
				assertE(t, fileHash("internal/assets/schemas/"+ns.File) == ns.SHA256, "%s normalized schema hash mismatch", v.Version)
			}
		}
		for _, kind := range wf2Exp.KindSet {
			assertE(t, present[kind] == (cmpVer3(v.Version, cmp.Or(introduced[kind], "3.0.0")) >= 0), "%s kind %s", v.Version, kind)
		}
		for _, ab := range v.AbsentSources {
			assertE(t, len(ab.Checks) == 2, "%s absent %s checks", v.Version, ab.Kind)
			for _, ch := range ab.Checks {
				assertE(t, ch.Status == 404 && ch.URL == "https://raw.githubusercontent.com/argoproj/argo-workflows/"+v.UpstreamCommit+"/"+ch.UpstreamPath, "%s absent check", v.Version)
			}
		}
	}
	cronDoc := "apiVersion: argoproj.io/v1alpha1\nkind: CronWorkflow\nmetadata: {name: cron}\nspec:\n  schedules: [\"0 0 * * *\"]\n  workflowSpec:\n    entrypoint: main\n    templates: [{name: main, container: {image: alpine}}]\n"
	for ver, allowed := range wf2Exp.CronSchedules {
		ec, rep := checkDoc(t, cronDoc, "", "--target-version", ver)
		hasUnknown := hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_UNKNOWN_FIELD")
		assertE(t, allowed && ec == 0 && !hasUnknown || !allowed && hasUnknown, "cron schedules %s", ver)
	}
	ec, _ := checkDoc(t, cronDoc, "", "--target-version", wf2Exp.UnknownTarget)
	out := cmdOut(t, exec.Command(devtoolBin, "check-modeled-rules", "--root", repoRoot, "--source-dir", filepath.Join(repoRoot, "compat", "upstream", "semantic")))
	prov, badManifest := unmarshalMap(t, out), writeFile(t, realTempDir(t), "bad-modeled.json", strings.Replace(string(readBytes(t, filepath.Join(repoRoot, "compat", "modeled-rules.json"))), `"catalogVersionCount": 146`, `"catalogVersionCount": 145`, 1))
	assertE(t, ec == wf2Exp.UnknownExit && prov["valid"] == true && intFromAny(prov["ruleCount"]) == 9 && exec.Command(devtoolBin, "check-modeled-rules", "--root", repoRoot, "--manifest", badManifest).Run() != nil, "unknown/modeled-rules check failed: %s", out)
}
func TestMultiVersionCatalogAndAuto(t *testing.T) {
	recordTest(t, "inproc-cli-lsp", M{"short": testing.Short()})
	var lock catalogLock
	readExpectedJSON(t, "compat/catalog.lock.json", &lock)
	multiDoc := func(version string, kinds []string) string {
		baseSpec, parts := M{"entrypoint": "main", "templates": []any{M{"name": "main", "container": M{"image": "alpine"}}}}, make([]string, len(kinds))
		specs := M{"Workflow": baseSpec, "WorkflowTemplate": baseSpec, "ClusterWorkflowTemplate": baseSpec, "CronWorkflow": pickE(version == "auto" || cmpVer3(version, "4.0.0") >= 0, M{"workflowSpec": baseSpec, "schedules": []any{"0 0 * * *"}}, M{"workflowSpec": baseSpec, "schedule": "0 0 * * *"}), "WorkflowEventBinding": M{"event": M{"selector": `payload.message != ""`}}}
		for i, kind := range kinds {
			v := M{"apiVersion": "argoproj.io/v1alpha1", "kind": kind, "metadata": M{"name": "compatibility"}}
			putE(v, "spec", pickE[any](specs[kind] != nil, specs[kind], M{}), kind != "WorkflowTaskResult")
			b, _ := json.Marshal(v)
			parts[i] = string(b)
		}
		return strings.Join(parts, "\n---\n") + "\n"
	}
	type releaseTarget struct {
		version, hash string
		kinds         []string
	}
	var cold, warm []releaseTarget
	seenSchema, totalPairs := map[string]bool{}, 0
	for _, v := range lock.Versions {
		kinds := make([]string, len(v.Sources))
		for i, s := range v.Sources {
			kinds[i] = s.Kind
		}
		rt := releaseTarget{v.Version, v.SchemaSHA256, kinds}
		if !seenSchema[v.SchemaSHA256] {
			seenSchema[v.SchemaSHA256], cold, totalPairs = true, append(cold, rt), totalPairs+len(kinds)
		} else if !testing.Short() {
			warm, totalPairs = append(warm, rt), totalPairs+len(kinds)
		}
	}
	assertE(t, testing.Short() || len(cold)+len(warm) == 146 && totalPairs == 1052, "full mode %d/%d", len(cold)+len(warm), totalPairs)
	checkRelease := func(rt releaseTarget, useSubprocess bool) error {
		ws := mkWS(t, pickE(rt.version != "auto", fmt.Sprintf("schemaVersion: 1\ntargetVersion: %q\n", rt.version), ""), "case.yaml", multiDoc(rt.version, rt.kinds))
		var ec int
		var stdout []byte
		if useSubprocess {
			ec, stdout, _ = runCLISubprocess(t, "", nil, "check", "--root", ws, "--format", "json")
		} else {
			ec, stdout, _ = runCLIInProc("check", "--root", ws, "--format", "json")
		}
		var rep M
		if ec != 0 || json.Unmarshal(stdout, &rep) != nil {
			return fmt.Errorf("%s: exit=%d stdout=%s", rt.version, ec, stdout)
		}
		if tgts := mapSlice(rep["targets"]); rep["analysisComplete"] != true || len(rep["notEvaluated"].([]any)) != 0 || len(rep["configurationErrors"].([]any)) != 0 || len(rep["diagnostics"].([]any)) != 0 || intFromAny(rep["filesAnalyzed"]) != 1 || intFromAny(rep["resourcesAnalyzed"]) != len(rt.kinds) || len(tgts) != 1 || tgts[0]["version"] != rt.version || tgts[0]["experimental"] != false {
			return fmt.Errorf("%s: unexpected report %v", rt.version, rep)
		}
		return nil
	}
	eachE(cold, func(rt releaseTarget) { okE(t, checkRelease(rt, false)) })
	if len(warm) > 0 {
		ch, wg, errMu, errs := make(chan releaseTarget, len(warm)), sync.WaitGroup{}, sync.Mutex{}, []error(nil)
		eachE(warm, func(rt releaseTarget) { ch <- rt })
		close(ch)
		for range max(1, min(4, runtime.GOMAXPROCS(0))) {
			wg.Go(func() {
				for rt := range ch {
					if err := checkRelease(rt, false); err != nil {
						errMu.Lock()
						errs = append(errs, err)
						errMu.Unlock()
					}
				}
			})
		}
		wg.Wait()
		assertE(t, len(errs) == 0, "multi-version failures (%d): %v", len(errs), errs)
	}
	allKinds := slices.Clone(lock.SupportedKinds)
	slices.Sort(allKinds)
	okE(t, checkRelease(releaseTarget{version: "auto", kinds: allKinds}, true))
	t.Run("all-kinds-automatic-lsp", func(t *testing.T) {
		text := multiDoc("auto", allKinds)
		ws := mkWS(t, "", "case.yaml", text)
		assertE(t, len(newInProcLSP(t, []string{ws}, lspClientOpts{}).OpenWait(filepath.Join(ws, "case.yaml"), text, 1)) == 0, "all 8 kinds in auto LSP expected 0 diagnostics")
	})
	t.Run("auto-combinations-and-cel-rules", func(t *testing.T) {
		base := M{"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "metadata": M{"name": "compat"}, "spec": M{"entrypoint": "main", "templates": []any{M{"name": "main", "container": M{"image": "alpine"}}}}}
		cw := func(fn func(M)) M { d := deepCloneMap(base); fn(d["spec"].(M)); return d }
		oldDoc, newDoc, mixedDoc, wrongDoc, missingDoc := cw(func(s M) { s["podPriority"] = 1 }), cw(func(s M) { s["podResources"] = M{"requests": M{"cpu": "1"}} }), cw(func(s M) { s["podPriority"] = 1; s["podResources"] = M{"requests": M{"cpu": "1"}} }), cw(func(s M) { s["podResources"] = true }), cw(func(s M) { s["resourceClaims"] = []any{M{"resourceClaimName": "claim"}} })
		for _, tc := range []struct {
			name, ver, wantCode string
			doc                 M
		}{{"auto-old", "", "", oldDoc}, {"auto-latest", "", "", newDoc}, {"auto-incompatible", "", "SCHEMA_UNKNOWN_FIELD", mixedDoc}, {"auto-type", "", "SCHEMA_TYPE", wrongDoc}, {"auto-required", "", "SCHEMA_VALIDATION", missingDoc}, {"exact-3.0.0-old", "3.0.0", "", oldDoc}, {"exact-4.1.6-new", "4.1.6", "", newDoc}, {"exact-4.1.6-type", "4.1.6", "SCHEMA_TYPE", wrongDoc}} {
			ec, rep := checkDoc(t, marshalPretty(t, tc.doc), "", pickE(tc.ver != "", []string{"--target-version", tc.ver}, nil)...)
			ds := mapSlice(rep["diagnostics"])
			assertE(t, tc.wantCode == "" && ec == 0 && len(ds) == 0 || tc.wantCode != "" && ec == 1 && hasDiagCode(ds, tc.wantCode), "%s exit=%d want=%q", tc.name, ec, tc.wantCode)
		}
		hdr := wfHead + "c}\nspec:\n  entrypoint: m\n  templates:\n"
		for _, cc := range []struct{ name, spec string }{
			{"two-template-types", "    - name: m\n      container: {image: alpine}\n      script: {image: alpine, command: [sh], source: echo}\n"},
			{"two-artifact-sources", "    - name: m\n      container: {image: alpine}\n      inputs: {artifacts: [{name: a, s3: {bucket: b, key: k}, raw: {data: hi}}]}\n"},
			{"sequence-count-and-end", "    - name: m\n      steps: [[{name: s, template: w, withSequence: {count: \"2\", end: \"3\"}}]]\n    - name: w\n      container: {image: alpine}\n"},
			{"resource-manifest-and-from", "    - name: m\n      resource: {action: create, manifest: \"apiVersion: v1\", manifestFrom: {artifact: {name: m}}}\n"},
			{"metric-realtime-resourcesDuration", "    - name: m\n      container: {image: alpine}\n      metrics: {prometheus: [{name: dur, help: h, gauge: {realtime: true, value: \"{{resourcesDuration.cpu}}\"}}]}\n"},
			{"dag-numeric-task-with-depends", "    - name: m\n      dag: {tasks: [{name: a, template: w}, {name: 1task, template: w, depends: a}]}\n    - name: w\n      container: {image: alpine}\n"},
			{"steps-with-timeout", "    - name: m\n      timeout: 10s\n      steps: [[{name: s, template: w}]]\n    - name: w\n      container: {image: alpine}\n"},
			{"steps-with-activeDeadlineSeconds", "    - name: m\n      activeDeadlineSeconds: 10\n      steps: [[{name: s, template: w}]]\n    - name: w\n      container: {image: alpine}\n"},
		} {
			ec, rep := checkDoc(t, hdr+cc.spec, "", "--target-version", "4.1.6")
			assertE(t, ec == 1 && hasDiagCode(mapSlice(rep["diagnostics"]), "SCHEMA_VALIDATION"), "CEL %s exit=%d", cc.name, ec)
		}
	})
}
func TestModeledCompatibilityAndExplanation(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"rules": 9})
	base := M{"apiVersion": "argoproj.io/v1alpha1", "kind": "Workflow", "metadata": M{"name": "example", "namespace": "argo"}, "spec": M{"entrypoint": "work", "templates": []any{M{"name": "work", "container": M{"image": "alpine"}}}}}
	buildRuleFixture := func(rule string) (M, map[string]string) {
		val, arg, extra := deepCloneMap(base), M{"name": "p"}, map[string]string{}
		spec, tmpls := val["spec"].(M), val["spec"].(M)["templates"].([]any)
		t0 := tmpls[0].(M)
		switch rule {
		case "argument-value-from":
			arg["valueFrom"] = M{"supplied": M{}}
		case "template-empty-arguments":
			val["kind"] = "WorkflowTemplate"
		case "argument-configmap":
			arg["valueFrom"], t0["inputs"] = M{"configMapKeyRef": M{"name": "settings", "key": "p"}}, M{"parameters": []any{M{"name": "p"}}}
		case "dag-omitted":
			spec["entrypoint"], spec["templates"] = "main", append(tmpls, M{"name": "main", "dag": M{"tasks": []any{M{"name": "first", "template": "work"}, M{"name": "second", "template": "work", "depends": "first.Omitted"}}}})
		case "workflow-parameters-json":
			arg["value"], t0["container"].(M)["args"] = "one", []any{"{{workflow.parameters.json}}"}
		case "external-exit":
			lib := deepCloneMap(base)
			lib["kind"], lib["metadata"].(M)["name"], lib["spec"].(M)["templates"] = "WorkflowTemplate", "library", append(lib["spec"].(M)["templates"].([]any), M{"name": "cleanup", "container": M{"image": "alpine"}})
			extra["library.yaml"], val["spec"] = marshalPretty(t, lib), M{"workflowTemplateRef": M{"name": "library"}, "onExit": "cleanup"}
		case "argument-overwrites-default":
			arg["valueFrom"], t0["inputs"] = M{"event": "payload.p"}, M{"parameters": []any{M{"name": "p", "default": "fallback"}}}
		case "argument-value-from-restriction":
			arg["valueFrom"] = M{"path": "/tmp/value"}
		case "absent-output-marker":
			arg["value"], t0["inputs"] = "__argo-internal.absent-optional-output__", M{"parameters": []any{M{"name": "p"}}}
		}
		putE(spec, "arguments", M{"parameters": []any{arg}}, rule != "dag-omitted" && rule != "external-exit")
		return val, extra
	}
	for _, rb := range []struct {
		rule, code string
		bounds     map[string]bool
	}{
		{"argument-value-from", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.1.15": false, "3.2.0": true}},
		{"template-empty-arguments", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.2.3": false, "3.2.4": true}},
		{"argument-configmap", "WF_ARGUMENT_MISSING", map[string]bool{"3.2.4": false, "3.2.5": true}},
		{"dag-omitted", "WF_DEPENDS_SYNTAX", map[string]bool{"3.3.8": false, "3.3.9": true}},
		{"workflow-parameters-json", "WF_REFERENCE_SCOPE", map[string]bool{"3.4.1": false, "3.4.2": true}},
		{"external-exit", "WF_LOCAL_TEMPLATE_MISSING", map[string]bool{"3.4.5": false, "3.4.6": true}},
		{"argument-overwrites-default", "WF_ARGUMENT_MISSING", map[string]bool{"3.4.9": true, "3.4.10": false}},
		{"argument-value-from-restriction", "WF_ARGUMENT_VALUE_INVALID", map[string]bool{"3.4.16": true, "3.4.17": false, "3.5.4": true, "3.5.5": false}},
		{"absent-output-marker", "WF_ARGUMENT_MISSING", map[string]bool{"3.7.15": true, "3.7.16": false, "4.0.0": true, "4.0.6": true, "4.0.7": false, "4.1.0": false}},
	} {
		t.Run("rule/"+rb.rule, func(t *testing.T) {
			val, extra := buildRuleFixture(rb.rule)
			ws := mkWS(t, "schemaVersion: 1\ntargetVersion: \"auto\"\nreferencePolicy: closed\n", "case.yaml", marshalPretty(t, val))
			for name, body := range extra {
				writeFile(t, ws, name, body)
			}
			ec, ex := checkInProcJSON(t, "explain-config", "--root", ws, "--file", "case.yaml")
			assertE(t, ec == 0, "explain-config exit=%d", ec)
			res := mapSlice(ex["analysis"].(M)["compatibility"].(M)["resources"])[0]
			semCands := strSet(res["semanticCandidates"])
			for ver, want := range rb.bounds {
				assertE(t, semCands[ver] == want, "%s semanticCandidates[%s]=%v want=%v", rb.rule, ver, semCands[ver], want)
			}
			ec, _, _ = runCLIInProc("check", "--root", ws, "--format", "json")
			assertE(t, ec == 0 && slices.ContainsFunc(mapSlice(res["exclusions"]), func(e M) bool { return e["code"] == rb.code && slices.Contains(e["ruleIds"].([]any), any(rb.rule)) }), "%s auto/exclusion mismatch", rb.rule)
			for ver, wantAccepted := range rb.bounds {
				writeFile(t, ws, ".argo-workflows-ls.yaml", fmt.Sprintf("schemaVersion: 1\ntargetVersion: %q\nreferencePolicy: closed\n", ver))
				_, rep := checkInProcJSON(t, "check", "--root", ws, "--format", "json")
				hasWF := slices.ContainsFunc(mapSlice(rep["diagnostics"]), func(d M) bool { return d["severity"] == "Error" && strings.HasPrefix(d["code"].(string), "WF_") })
				assertE(t, (!hasWF) == wantAccepted, "%s exact %s accepted=%v want=%v", rb.rule, ver, !hasWF, wantAccepted)
			}
		})
	}
	t.Run("joint-empty-and-lsp-explainAnalysis", func(t *testing.T) {
		inner, _ := buildRuleFixture("argument-value-from-restriction")
		text := marshalPretty(t, M{"apiVersion": inner["apiVersion"], "kind": "CronWorkflow", "metadata": inner["metadata"], "spec": M{"schedules": []any{"0 * * * *"}, "workflowSpec": inner["spec"]}})
		ws := mkWS(t, "schemaVersion: 1\ntargetVersion: \"auto\"\nreferencePolicy: closed\n", "case.yaml", text)
		ec, ex := checkInProcJSON(t, "explain-config", "--root", ws, "--file", "case.yaml")
		comp := ex["analysis"].(M)["compatibility"].(M)
		res, casePath, client := mapSlice(comp["resources"])[0], filepath.Join(ws, "case.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.OpenWait(casePath, text, 1)
		lspRes := mapSlice(client.ReqDoc("argo-workflows/explainAnalysis", casePath)["result"].(M)["compatibility"].(M)["resources"])[0]
		assertE(t, ec == 0 && len(res["schemaCandidates"].([]any)) == 61 && len(res["semanticCandidates"].([]any)) == 45 && len(res["candidates"].([]any)) == 0 && res["evaluated"] == true && comp["label"] == "Candidates under modeled static constraints" && len(lspRes["candidates"].([]any)) == 0 && len(lspRes["schemaCandidates"].([]any)) == 61 && len(lspRes["semanticCandidates"].([]any)) == 45, "joint-empty mismatch")
	})
	t.Run("unknowns-dynamic-and-damaged", func(t *testing.T) {
		dyn := deepCloneMap(base)
		dyn["spec"].(M)["entrypoint"] = "{{workflow.parameters.template}}"
		ws := mkWS(t, "schemaVersion: 1\ntargetVersion: \"auto\"\n", "dyn.yaml", marshalPretty(t, dyn), "bad.yaml", "apiVersion: [\n")
		ec, ex := checkInProcJSON(t, "explain-config", "--root", ws, "--file", "dyn.yaml")
		res := mapSlice(ex["analysis"].(M)["compatibility"].(M)["resources"])[0]
		assertE(t, ec == 0 && res["modeledComplete"] == false && slices.ContainsFunc(mapSlice(res["unknowns"]), func(u M) bool { return u["reasonCode"] == "DYNAMIC_REFERENCE" }), "expected DYNAMIC_REFERENCE unknown")
	})
}
func TestLocalDomainFixtures(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", M{"expected": "tests/e2e/wf4-local.expected.json"})
	var exp M
	readExpectedJSON(t, "tests/e2e/wf4-local.expected.json", &exp)
	targetVer, exitCodes := exp["targetVersion"].(string), exp["exitCodes"].(M)
	for _, name := range strings.Fields("missing valid duplicate dag depends arguments defaults stepduplicate inputscope outputmissing dagscope stepscope dynamicindex referencevalid publicinputs") {
		t.Run(name, func(t *testing.T) {
			ec, rep := checkDoc(t, readFixture(t, "domain", name+".yaml"), "", "--target-version", targetVer)
			assertE(t, ec == intFromAny(exitCodes[name]) && rep["analysisComplete"] == true && intFromAny(rep["filesAnalyzed"]) == 1 && intFromAny(rep["resourcesAnalyzed"]) == 1, "%s exit=%d", name, ec)
			gotSet, wfDiags := map[string]bool{}, []M{}
			eachE(mapSlice(rep["diagnostics"]), func(d M) {
				doE(strings.HasPrefix(d["code"].(string), "WF_"), func() { gotSet[d["code"].(string)], wfDiags = true, append(wfDiags, d) })
			})
			want := slices.Sorted(maps.Keys(strSet(exp[name])))
			assertE(t, slices.Equal(slices.Sorted(maps.Keys(gotSet)), want), "%s WF codes=%v want=%v", name, slices.Sorted(maps.Keys(gotSet)), want)
			doE(name == "missing", func() { l, ch := diagAt(wfDiags[0]); assertE(t, l == 4 && ch == 14, "missing start=%d:%d", l, ch) })
		})
	}
}
func TestExternalDomainResolution(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli-lsp", M{"expected": "tests/e2e/wf4-external.expected.json"})
	var exp M
	readExpectedJSON(t, "tests/e2e/wf4-external.expected.json", &exp)
	exitCodes := exp["exitCodes"].(M)
	const (
		consumer = wfHead + "consumer, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      steps:\n        - - name: invoke\n            templateRef: {name: shared, template: run}\n"
		external = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: shared, namespace: argo}\nspec:\n  templates:\n    - name: run\n      container: {image: alpine}\n"
	)
	for _, name := range strings.Fields("resolved missing-open missing-closed wrong-namespace missing-template ambiguous unknown-namespace") {
		t.Run(name, func(t *testing.T) {
			ws := mkWS(t, cfg360+"referencePolicy: "+pickE(name == "missing-closed" || name == "unknown-namespace", "closed", "open")+"\n", "consumer.yaml", pickE(name == "unknown-namespace", strings.Replace(consumer, ", namespace: argo", "", 1), consumer))
			if !strings.HasPrefix(name, "missing-") || name == "missing-template" {
				eText := external
				if r, ok := map[string][2]string{"wrong-namespace": {"namespace: argo", "namespace: elsewhere"}, "missing-template": {"name: run", "name: other"}, "unknown-namespace": {", namespace: argo", ""}}[name]; ok {
					eText = strings.Replace(external, r[0], r[1], 1)
				}
				writeFile(t, ws, "external.yaml", eText)
			}
			doE(name == "ambiguous", func() { writeFile(t, ws, "external2.yaml", external) })
			ec, rep := checkInProcJSON(t, "check", "--root", ws, "--file", filepath.Join(ws, "consumer.yaml"), "--format", "json")
			got, want := [][2]string(nil), [][2]string(nil)
			eachE(mapSlice(rep["diagnostics"]), func(d M) {
				doE(strings.HasPrefix(d["code"].(string), "WF_TEMPLATE_REF"), func() { got = append(got, [2]string{d["code"].(string), d["severity"].(string)}) })
			})
			slices.SortFunc(got, func(a, b [2]string) int { return cmp.Or(strings.Compare(a[0], b[0]), strings.Compare(a[1], b[1])) })
			eachE(exp[name].([]any), func(pair any) {
				arr := pair.([]any)
				want = append(want, [2]string{arr[0].(string), arr[1].(string)})
			})
			assertE(t, ec == intFromAny(exitCodes[name]) && slices.Equal(got, want), "%s exit=%d diags=%v want=%v", name, ec, got, want)
		})
	}
	t.Run("other-scope-damaged-isolation", func(t *testing.T) {
		ws := mkWS(t, cfg360Closed+"scopes:\n  - name: a\n    include: [\"a/**/*.yaml\"]\n  - name: b\n    include: [\"b/**/*.yaml\"]\n", "a/caller.yaml", consumer, "b/broken.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: [broken\n")
		ec, rep := checkInProcJSON(t, "check", "--root", ws, "--file", filepath.Join(ws, "a", "caller.yaml"), "--format", "json")
		assertE(t, ec == 2 && slices.ContainsFunc(mapSlice(rep["diagnostics"]), func(d M) bool { return d["code"] == "WF_TEMPLATE_REF_UNRESOLVED" && d["severity"] == "Error" }), "other-scope-damaged: %d", ec)
	})
}
func TestInheritanceDAGAndAggregateBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-cli", nil)
	t.Run("dag-loop-required-and-positive", func(t *testing.T) {
		noLoop := wfHead + "dag-loop}\nspec:\n  entrypoint: main\n  templates:\n    - name: work\n      container: {image: alpine}\n    - name: main\n      dag:\n        tasks:\n          - name: prod\n            template: work\n          - name: cons\n            template: work\n            depends: prod.AnySucceeded\n"
		ec, rep := checkDoc(t, noLoop, "", "--target-version", "3.6.0")
		ec2, _ := checkDoc(t, strings.Replace(noLoop, "template: work\n          - name: cons", "template: work\n            withParam: '[\"a\", \"b\"]'\n          - name: cons", 1), "", "--target-version", "3.6.0")
		assertE(t, ec == 1 && hasDiagCode(mapSlice(rep["diagnostics"]), "WF_DEPENDENCY_LOOP_REQUIRED") && ec2 == 0, "dag loop check failed")
	})
	t.Run("whole-workflow-inheritance", func(t *testing.T) {
		ws := mkWS(t, cfg360Closed, "lib.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: base, namespace: argo}\nspec:\n  entrypoint: run\n  onExit: cleanup\n  arguments:\n    parameters: [{name: msg, value: default-msg}]\n  templates:\n    - name: run\n      inputs: {parameters: [{name: msg}]}\n      container: {image: alpine, args: [\"{{inputs.parameters.msg}}\"]}\n    - name: cleanup\n      container: {image: alpine, args: [\"{{workflow.parameters.msg}}\"]}\n", "caller.yaml", wfHead+"caller, namespace: argo}\nspec:\n  workflowTemplateRef: {name: base}\n  arguments:\n    parameters: [{name: msg, value: override-msg}]\n")
		ec, rep := checkInProcJSON(t, "check", "--root", ws, "--format", "json")
		assertE(t, ec == 0 && len(mapSlice(rep["diagnostics"])) == 0, "inherited workflow: %d %v", ec, rep["diagnostics"])
	})
	t.Run("expr-multibyte-error-text", func(t *testing.T) {
		ec, rep := checkDoc(t, wfHead+"expr}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container:\n        image: alpine\n        args: [\"{{= '\u4e2d\u6587\U0001f680' + }}\"]\n", "", "--target-version", "3.6.0")
		ds := mapSlice(rep["diagnostics"])
		assertE(t, ec == 2 && rep["analysisComplete"] == false && len(ds) == 1 && ds[0]["code"] == "WF_REFERENCE_INCOMPLETE" && strings.Contains(fmt.Sprint(ds[0]["message"]), "unexpected token EOF (1:9)") && strings.Contains(fmt.Sprint(ds[0]["message"]), "'\u4e2d\u6587\U0001f680' + "), "invalid expr: %d %v", ec, rep)
	})
}
func TestRealCRDSchemaQueries(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp-cli", M{"target": "3.6.0"})
	const mark, head, base = "<CURSOR>", wfHead + "query}\n", wfHead + "query}\nspec:\n"
	enumLabels := []string{`""`, `"Never"`, `"OnWorkflowCompletion"`, `"OnWorkflowDeletion"`}
	cases := []struct {
		name, marked, label, oldText, newText string
		hasErr                                bool
		excluded, enumSet                     []string
	}{
		{"partial-key-existing-value", base + "  par" + mark + ": 2 # keep\n", "parallelism", "par:", "parallelism:", false, nil, nil},
		{"quoted-key", base + "  'par" + mark + "': 2 # keep\n", "parallelism", "'par':", "'parallelism':", false, nil, nil},
		{"blank-key", base + "  " + mark + "\n", "parallelism", "  \n", "  parallelism: \n", true, nil, nil},
		{"first-sequence-partial", base + "  templates:\n    - na" + mark + "\n", "name", "na\n", "name: \n", true, nil, nil},
		{"first-sequence-blank", base + "  templates:\n    - " + mark + "\n", "name", "- \n", "- name: \n", true, nil, nil},
		{"existing-key-excluded", base + "  parallelism: 2\n  " + mark + "\n", "entrypoint", "  \n", "  entrypoint: \n", true, []string{"parallelism"}, nil},
		{"typed-hook-map", base + "  hooks:\n    exit:\n      tem" + mark + ": main\n  templates:\n    - name: main\n      container: {image: alpine}\n", "template", "tem:", "template:", false, nil, nil},
		{"utf16-flow-key", "{apiVersion: argoproj.io/v1alpha1, kind: Workflow, metadata: {name: \"\U0001f600\"}, spec: {par" + mark + ": 2}}\n", "parallelism", "par:", "parallelism:", false, nil, nil},
		{"enum-empty", base + "  artifactGC:\n    strategy: " + mark + "\n", `"Never"`, "strategy: ", `strategy: "Never"`, false, nil, enumLabels},
		{"enum-empty-colon", base + "  artifactGC:\n    strategy:" + mark + "\n", `"Never"`, "strategy:", `strategy: "Never"`, false, nil, enumLabels},
		{"enum-partial", base + "  artifactGC:\n    strategy: Ne" + mark + "\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, false, nil, enumLabels},
		{"enum-quoted", base + "  artifactGC:\n    strategy: \"Ne" + mark + "\"\n", `"Never"`, `strategy: "Ne"`, `strategy: "Never"`, false, nil, enumLabels},
		{"enum-comment", base + "  artifactGC:\n    strategy: " + mark + "# keep\n", `"Never"`, "strategy: # keep", `strategy: "Never" # keep`, false, nil, enumLabels},
		{"enum-colon-comment", base + "  artifactGC:\n    strategy:" + mark + "# keep\n", `"Never"`, "strategy:# keep", `strategy: "Never" # keep`, false, nil, enumLabels},
		{"enum-flow", head + "spec: {artifactGC: {strategy: Ne" + mark + "}, parallelism: 2}\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, false, nil, enumLabels},
		{"enum-empty-string", base + "  artifactGC:\n    strategy: " + mark + "\n", `""`, "strategy: ", `strategy: ""`, false, nil, enumLabels},
		{"crlf-comment", strings.ReplaceAll(base+"  artifactGC:\n    strategy: Ne"+mark+" # keep\n", "\n", "\r\n"), `"Never"`, "strategy: Ne", `strategy: "Never"`, false, nil, enumLabels},
		{"existing-annotation-key", strings.Replace(head, "metadata: {name: query}", "metadata: {name: query, annotations: {__argo_query_key__: kept}}", 1) + "spec:\n  par" + mark + ": 2\n", "parallelism", "par:", "parallelism:", false, nil, nil},
		{"existing-annotation-value", strings.Replace(head, "metadata: {name: query}", "metadata: {name: query, annotations: {note: __argo_query_value__}}", 1) + "spec:\n  artifactGC:\n    strategy: Ne" + mark + "\n", `"Never"`, "strategy: Ne", `strategy: "Never"`, false, nil, enumLabels},
	}
	for _, snippets := range []bool{false, true} {
		mode := pickE(snippets, "snippets", "plain")
		t.Run("completions-"+mode, func(t *testing.T) {
			t.Parallel()
			initDoc := wfHead + "init}\nspec: {}\n"
			ws := mkWS(t, cfg360, "case.yaml", initDoc)
			p, client := filepath.Join(ws, "case.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{Snippets: boolPtr(snippets)})
			client.OpenWait(p, initDoc, 1)
			for i, tc := range cases {
				text := strings.Replace(tc.marked, mark, "", 1)
				client.Change(p, text, i+2)
				labels, matched := []string(nil), []M(nil)
				eachE(mapSlice(client.ReqPos("textDocument/completion", p, posOf(t, tc.marked, mark, 0))["result"]), func(it M) {
					lbl := it["label"].(string)
					labels = append(labels, lbl)
					doE(lbl == tc.label, func() { matched = append(matched, it) })
				})
				assertE(t, len(matched) == 1 && !slices.ContainsFunc(tc.excluded, func(ex string) bool { return slices.Contains(labels, ex) }), "%s (%s): labels=%v", tc.name, mode, labels)
				doE(len(tc.enumSet) > 0, func() {
					got, want := slices.Clone(labels), slices.Clone(tc.enumSet)
					slices.Sort(got)
					slices.Sort(want)
					assertE(t, slices.Equal(got, want), "%s (%s): enum=%v want=%v", tc.name, mode, got, want)
				})
				actual := applyTextEdits(t, text, []M{matched[0]["textEdit"].(M)})
				ec, rep := checkDoc(t, actual, cfg360)
				assertE(t, actual == strings.Replace(text, tc.oldText, tc.newText, 1) && ec == pickE(tc.hasErr, 1, 0) && rep["analysisComplete"] == true && intFromAny(rep["resourcesAnalyzed"]) == 1, "%s (%s): exit=%d", tc.name, mode, ec)
			}
		})
	}
	t.Run("hovers-and-filtering", func(t *testing.T) {
		ws := mkWS(t, cfg360, "hover.yaml", head+"spec: {}\n")
		p, client, ver := filepath.Join(ws, "hover.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{}), 1
		client.OpenWait(p, head+"spec: {}\n", 1)
		for _, hc := range []struct {
			name, marked string
			needles      []string
		}{
			{"integer", base + "  parallel" + mark + "ism: 2\n", []string{"integer"}},
			{"quantity-union", base + "  templates:\n    - name: main\n      container:\n        image: alpine\n        resources:\n          limits:\n            cp" + mark + "u: \"1\"\n", []string{"integer", "string"}},
			{"protocol-default", base + "  templates:\n    - name: main\n      container:\n        image: alpine\n        ports:\n          - containerPort: 80\n            proto" + mark + "col: TCP\n", []string{"string", "Default", "TCP"}},
			{"typed-hook", base + "  hooks:\n    exit:\n      tem" + mark + "plate: main\n", []string{"string"}},
			{"plain-colon-block", base + "  templates:\n    - name: main\n      container:\n        image: alpine:3" + mark + "\n", []string{"Type: `string`"}},
			{"plain-colon-value", base + "  templates:\n    - name: main\n      container: {image: alpine:3" + mark + "}\n", []string{"Type: `string`"}},
			{"api-version-key", strings.Replace(head, "apiVersion", "apiVer"+mark+"sion", 1) + "spec: {}\n", []string{"string"}},
			{"kind-value", strings.Replace(head, "kind: Workflow", "kind: Work"+mark+"flow", 1) + "spec: {}\n", []string{"string"}},
		} {
			ver++
			client.Change(p, strings.Replace(hc.marked, mark, "", 1), ver)
			resObj, _ := client.ReqPos("textDocument/hover", p, posOf(t, hc.marked, mark, 0))["result"].(M)
			assertE(t, resObj != nil && resObj["range"] != nil, "hover/%s expected range", hc.name)
			val := resObj["contents"].(M)["value"].(string)
			assertE(t, !strings.Contains(val, "<nil>") && strings.Contains(val, "3.6.0") && strings.Contains(val, "b26ed4aa4dee395844531efa4a76a022183bec22") && !slices.ContainsFunc(hc.needles, func(n string) bool { return !strings.Contains(val, n) }), "hover/%s: %s", hc.name, val)
		}
		for _, fc := range []struct{ name, marked string }{{"comment", base + "  # par" + mark + " comment\n"}, {"foreign", head + "spec: {}\n---\napiVersion: argoproj.io/v1alpha1\nkind: Application\nspec:\n  par" + mark + "\n"}, {"unknown-gvk", "apiVersion: argoproj.io/v1alpha1\nkind: Unknown\nspec:\n  par" + mark + "\n"}} {
			ver++
			client.Change(p, strings.Replace(fc.marked, mark, "", 1), ver)
			p0 := posOf(t, fc.marked, mark, 0)
			assertE(t, len(mapSlice(client.ReqPos("textDocument/completion", p, p0)["result"])) == 0 && client.ReqPos("textDocument/hover", p, p0)["result"] == nil, "filtered/%s", fc.name)
		}
	})
}
func TestSyntheticSchemaQueryContract(t *testing.T) {
	t.Parallel()
	recordTest(t, "schemaquery-contract", M{"fixture": "tests/fixtures/schema-query/contract.json"})
	doc, dec, c := any(nil), json.NewDecoder(bytes.NewReader([]byte(readFixture(t, "schema-query", "contract.json")))), jsonschema.NewCompiler()
	dec.UseNumber()
	c.DefaultDraft(jsonschema.Draft2020)
	const u = "https://local.invalid/contract.json"
	okE(t, dec.Decode(&doc))
	okE(t, c.AddResource(u, doc))
	rootSchema, ctx, limits := mustE(c.Compile(u))(t), context.Background(), schemaquery.Limits{Work: 4096, Depth: 64}
	for _, vc := range []struct {
		name       string
		path, want []string
	}{
		{"via-ref", []string{"spec", "viaRef", "leaf"}, []string{"x", "y"}}, {"conjunction", []string{"spec", "conjunction", "choice"}, []string{"b"}},
		{"alternative", []string{"spec", "alternative", "choice"}, []string{"b", "d"}}, {"combined", []string{"spec", "combined", "choice"}, []string{"b", "c"}},
		{"inclusive", []string{"spec", "inclusiveChoice"}, []string{"a", "b", "c"}}, {"exclusive", []string{"spec", "exclusiveChoice"}, []string{"a", "c"}},
		{"duplicate-exclusive", []string{"spec", "duplicateExclusive"}, nil}, {"duplicate-inclusive", []string{"spec", "duplicateInclusive"}, []string{"a", "b"}},
		{"referenced-exclusive", []string{"spec", "referencedExclusive"}, []string{"a", "c"}}, {"ref-sibling", []string{"spec", "refSibling"}, []string{"b"}},
		{"default-not-enum", []string{"spec", "defaultOnly"}, nil}, {"object-exclusive", []string{"spec", "objectExclusive", "choice"}, []string{"a", "c"}},
		{"object-duplicate-exclusive", []string{"spec", "objectDuplicateExclusive", "choice"}, nil}, {"object-duplicate-inclusive", []string{"spec", "objectDuplicateInclusive", "choice"}, []string{"a", "b"}},
	} {
		got := []string(nil)
		eachE(mustE(schemaquery.Values(ctx, rootSchema, vc.path, nil, limits))(t), func(v any) { got = append(got, v.(string)) })
		slices.Sort(got)
		assertE(t, slices.Equal(got, vc.want), "%s Values=%v want=%v", vc.name, got, vc.want)
	}
	gitVal := M{"spec": M{"branch": M{"mode": "git"}, "closedBranches": M{"mode": "git"}}}
	for _, kc := range []struct {
		path []string
		val  any
		want bool
	}{{[]string{"spec", "closedConjunction", "shared"}, nil, true}, {[]string{"spec", "closedConjunction", "blocked"}, nil, false}, {[]string{"spec", "closedRefConjunction", "blocked"}, nil, false}, {[]string{"spec", "closedBranches", "repo"}, gitVal, true}, {[]string{"spec", "closedBranches", "chart"}, gitVal, false}} {
		got, err := schemaquery.AllowsKey(ctx, rootSchema, kc.path, kc.val, limits)
		assertE(t, err == nil && got == kc.want, "AllowsKey(%v): %v", kc.path, err)
	}
	res := mustE(schemaquery.Lookup(ctx, rootSchema, []string{"spec", "branch"}, gitVal, limits))(t)
	hasProp := func(k string) bool {
		return slices.ContainsFunc(res.Nodes, func(s *jsonschema.Schema) bool { _, ok := s.Properties[k]; return ok })
	}
	assertE(t, hasProp("repo") && !hasProp("chart"), "Lookup(spec.branch) mismatch")
	for _, tc := range []struct {
		path []string
		want string
	}{{[]string{"spec", "typeIntersection"}, "string"}, {[]string{"spec", "typeUnion"}, "integer | string"}, {[]string{"spec", "typeContradiction"}, "never"}} {
		got, err := schemaquery.Type(ctx, rootSchema, tc.path, nil, limits)
		assertE(t, err == nil && got == tc.want, "Type(%v): %v", tc.path, err)
	}
}
func TestSubprocessLSPLifecycleAndShutdown(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-lsp", M{"expected": "tests/e2e/wf3-lsp.expected.json"})
	t.Run("stdio-buffer-lifecycle", func(t *testing.T) {
		var exp struct {
			PositionEncoding, Code               string
			SyncKind, Line, Character, CleanExit int
		}
		readExpectedJSON(t, "tests/e2e/wf3-lsp.expected.json", &exp)
		validText, badText := readFixture(t, "schema", "valid.yaml"), readFixture(t, "schema", "mixed.yaml")
		ws := mkWS(t, cfg360, "workflow.yaml", validText)
		wfPath, cfgPath, cmd, stderrBuf := filepath.Join(ws, "workflow.yaml"), filepath.Join(ws, ".argo-workflows-ls.yaml"), exec.Command(e2eBinary, "serve", "--stdio"), &lockedBuffer{}
		cmd.WaitDelay, cmd.Env, cmd.Stderr = 2*time.Second, append(os.Environ(), "ARGO_WORKFLOWS_LS_TRACE=0"), stderrBuf
		inW, e1 := cmd.StdinPipe()
		outR, e2 := cmd.StdoutPipe()
		kill, e3 := startOwnedLSPProcess(cmd)
		okE(t, cmp.Or(e1, e2, e3))
		client := startLSPClient(t, []string{ws}, lspClientOpts{}, &lspClient{inWriter: inW, outReader: outR, stderrBuf: stderrBuf, proc: cmd, killProc: kill})
		ds := client.OpenWait(wfPath, badText, 1)
		l, ch := diagAt(ds[0])
		assertE(t, len(ds) == 1 && ds[0]["code"] == exp.Code && ds[0]["source"] == "argo-workflows" && l == exp.Line && ch == exp.Character, "open v1 diags: %v", ds)
		client.Notify("textDocument/didChange", M{"textDocument": M{"uri": fileURI(wfPath), "version": 2}, "contentChanges": []M{{"range": M{"start": pos(6, 15), "end": pos(6, 20)}, "text": "2"}}})
		assertE(t, len(client.WaitDiagnostics(wfPath, 2)) == 0, "incremental repair expected 0 diags")
		labels := map[string]bool{}
		eachE(mapSlice(client.ReqPos("textDocument/completion", wfPath, pos(6, 2))["result"]), func(it M) { labels[it["label"].(string)] = true })
		hovVal, defLocs := client.ReqPos("textDocument/hover", wfPath, pos(6, 4))["result"].(M)["contents"].(M)["value"].(string), mapSlice(client.ReqPos("textDocument/definition", wfPath, pos(5, 15))["result"])
		dl, _ := diagAt(defLocs[0])
		assertE(t, labels["activeDeadlineSeconds"] && !labels["parallelism"] && strings.Contains(hovVal, "integer") && strings.Contains(hovVal, "3.6.0") && len(defLocs) == 1 && defLocs[0]["uri"] == fileURI(wfPath) && dl == 8, "completion/hover/def mismatch")
		var refLines []int
		eachE(mapSlice(client.RequestSettled("textDocument/references", M{"textDocument": M{"uri": fileURI(wfPath)}, "position": pos(8, 13), "context": M{"includeDeclaration": true}})["result"]), func(loc M) { rl, _ := diagAt(loc); refLines = append(refLines, rl) })
		slices.Sort(refLines)
		items := mapSlice(client.ReqDoc("textDocument/documentSymbol", wfPath)["result"])
		assertE(t, slices.Equal(refLines, []int{5, 8}) && len(items) == 1 && items[0]["name"] == "main", "refs/symbols mismatch")
		client.Change(wfPath, strings.ReplaceAll(strings.ReplaceAll(badText, "entrypoint: main", "entrypoint: obsolete"), "name: main", "name: obsolete"), 1)
		items = mapSlice(client.ReqDoc("textDocument/documentSymbol", wfPath)["result"])
		assertE(t, len(items) == 1 && items[0]["name"] == "main", "stale v1 corrupted symbols")
		client.Change(wfPath, badText, 3)
		client.WaitDiagnostics(wfPath, 3)
		client.Open(cfgPath, "schemaVersion: 1\ntargetVersion: \"99.0.0\"\n", 1)
		mustE(client.WaitDiagnosticsMatching(wfPath, 3, func(d []M) bool { return hasDiagCode(d, "WF_ANALYSIS_UNAVAILABLE") }, 10*time.Second))(t)
		client.Change(cfgPath, cfg360, 2)
		mustE(client.WaitDiagnosticsMatching(wfPath, 3, func(d []M) bool { return len(d) == 1 && d[0]["code"] == exp.Code }, 10*time.Second))(t)
		client.CloseDoc(cfgPath)
		client.CloseDoc(wfPath)
		assertE(t, len(client.WaitDiagnostics(wfPath, -1)) == 0 && client.Close() == exp.CleanExit, "close/shutdown mismatch")
	})
	t.Run("active-shutdown-and-worktrace-cancel", func(t *testing.T) {
		baseApp, docs := wfHead+"app}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n", make([]string, 300)
		for i := range docs {
			docs[i] = strings.Replace(baseApp, "name: app", fmt.Sprintf("name: heavy%d", i), 1)
		}
		heavyText := strings.Join(docs, "---\n")
		ws := mkWS(t, cfg360, "app.yaml", baseApp, "heavy.yaml", heavyText)
		appPath, heavyPath, client := filepath.Join(ws, "app.yaml"), filepath.Join(ws, "heavy.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{Trace: true})
		client.OpenWait(appPath, baseApp, 1)
		client.Open(heavyPath, heavyText, 1)
		client.sendRaw("textDocument/codeAction", M{"textDocument": M{"uri": fileURI(heavyPath)}, "range": M{"start": pos(4, 2), "end": pos(4, 15)}, "context": M{"diagnostics": []any{}}}, 700)
		waitRecord := func(event string, dur time.Duration) bool {
			for dl := time.Now().Add(dur); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
				if slices.ContainsFunc(client.WorkRecords(), func(r M) bool { return jsonIDEquals(r["requestId"], 700) && r["event"] == event }) {
					return true
				}
			}
			return false
		}
		started700 := waitRecord("start", time.Second)
		client.Notify("$/cancelRequest", M{"id": 700})
		cancelResp := mustE(client.Wait(func(m M) bool { return jsonIDEquals(m["id"], 700) }, 5*time.Second))(t)
		assertE(t, (cancelResp["error"] == nil || errCode(cancelResp) == -32800) && (!started700 || waitRecord("finish", 5*time.Second)) && client.ReqDoc("argo-workflows/explainAnalysis", appPath)["error"] == nil, "cancel/follow-up failed: %v", cancelResp)
		for i := range 6 {
			client.sendRaw("textDocument/hover", M{"textDocument": M{"uri": fileURI(appPath)}, "position": pos(4, 4)}, 900+i)
		}
		t0 := time.Now()
		assertE(t, client.Close() == 0 && time.Since(t0) <= 5*time.Second && len(client.WorkRecords()) > 0, "active shutdown failed")
	})
}
func TestQuickFixesAndLocalRename(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", M{"expected": []string{"tests/e2e/wf-quickfixes.expected.json", "tests/e2e/wf-local-rename.expected.json"}})
	t.Run("field-fix-and-local-rename", func(t *testing.T) {
		text := strings.Replace(readFixture(t, "schema", "valid.yaml"), "parallelism", "paralelism", 1)
		ws := mkWS(t, cfg360, "case.yaml", text)
		wfPath, client := filepath.Join(ws, "case.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{})
		fixAction := findAction(client.CodeActions(wfPath, pos(6, 2), pos(6, 12), client.OpenWait(wfPath, text, 1)), "parallelism")
		assertE(t, fixAction != nil, "missing field-name quickfix")
		depPath := writeFile(t, ws, "dependency.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: helper}\nspec: {templates: [{name: noop, container: {image: alpine}}]}\n")
		client.Notify("workspace/didChangeWatchedFiles", M{"changes": []M{{"uri": fileURI(depPath), "type": 1}}})
		for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
			if len(mapSlice(client.Request("workspace/symbol", M{"query": "noop"})["result"])) > 0 {
				break
			}
		}
		resolved := client.Request("codeAction/resolve", fixAction)
		assertE(t, resolved["error"] == nil, "resolve failed: %v", resolved["error"])
		fixed := applySingle(t, resolved["result"].(M)["edit"].(M), wfPath, text, 1)
		client.Change(wfPath, fixed, 2)
		assertE(t, fixed == strings.Replace(text, "paralelism", "parallelism", 1) && len(client.WaitDiagnostics(wfPath, 2)) == 0 && errCode(client.Request("codeAction/resolve", fixAction)) == -32801, "post-fix/stale failed")
		p0 := pos(5, 15)
		prep, ren := client.ReqPos("textDocument/prepareRename", wfPath, p0), client.RequestSettled("textDocument/rename", M{"textDocument": M{"uri": fileURI(wfPath)}, "position": p0, "newName": "renamed"})
		assertE(t, prep["error"] == nil && prep["result"].(M)["placeholder"] == "main" && ren["error"] == nil, "rename failed")
		renamed := applySingle(t, ren["result"].(M), wfPath, fixed, 2)
		client.Change(wfPath, renamed, 3)
		assertE(t, renamed == strings.Replace(strings.Replace(fixed, "entrypoint: main", "entrypoint: renamed", 1), "name: main", "name: renamed", 1) && len(client.WaitDiagnostics(wfPath, 3)) == 0, "after rename mismatch")
		client.Change(wfPath, strings.Replace(renamed, "kind: Workflow", "kind: WorkflowTemplate", 1), 4)
		client.WaitDiagnostics(wfPath, 4)
		assertE(t, errCode(client.Request("textDocument/prepareRename", M{"textDocument": M{"uri": fileURI(wfPath)}, "position": p0})) == -32602, "public template rename expected -32602")
	})
	t.Run("enum-and-pin-quickfixes", func(t *testing.T) {
		cfgText, wfText := "schemaVersion: 1\r\n# keep comment\r\n...\r\n", wfHead+"enum}\nspec:\n  artifactGC:\n    strategy: BadStrategy\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n"
		ws := mkWS(t, cfgText, "wf.yaml", wfText)
		cfgPath, wfPath, client := filepath.Join(ws, ".argo-workflows-ls.yaml"), filepath.Join(ws, "wf.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{TargetVersion: "3.6.0"})
		client.Open(cfgPath, cfgText, 1)
		ds, p0 := client.OpenWait(wfPath, wfText, 1), posOf(t, wfText, "BadStrategy", 1)
		neverAct, pinAct := findAction(client.CodeActions(wfPath, p0, p0, ds), "Never"), findAction(client.CodeActions(cfgPath, pos(0, 0), pos(0, 0), nil), "3.6.0")
		assertE(t, neverAct != nil && pinAct != nil, "missing enum or pin action")
		fixedWF, pinnedCfg := applySingle(t, client.Request("codeAction/resolve", neverAct)["result"].(M)["edit"].(M), wfPath, wfText, 1), applySingle(t, client.Request("codeAction/resolve", pinAct)["result"].(M)["edit"].(M), cfgPath, cfgText, 1)
		idxTarget, idxEnd := strings.Index(pinnedCfg, "targetVersion"), strings.Index(pinnedCfg, "...")
		ec, rep := checkDoc(t, fixedWF, pinnedCfg)
		assertE(t, (strings.Contains(fixedWF, `strategy: "Never"`) || strings.Contains(fixedWF, "strategy: Never")) && idxTarget >= 0 && idxEnd >= 0 && idxTarget < idxEnd && strings.Contains(pinnedCfg, "# keep comment") && strings.Contains(pinnedCfg, "\r\n") && ec == 0 && strings.Contains(fmt.Sprint(rep["targets"]), "3.6.0"), "enum/pin quickfix failed")
	})
}
func TestResourceRenameAndReferenceCandidates(t *testing.T) {
	t.Parallel()
	recordTest(t, "inproc-lsp", nil)
	const (
		libYAML   = "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata: {name: library, namespace: argo}\nspec:\n  entrypoint: work\n  templates:\n    - name: work\n      container: {image: alpine}\n"
		callerYML = wfHead + "caller, namespace: argo}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      dag:\n        tasks:\n          - name: run\n            templateRef: {name: library, template: work}\n"
		wholeYML  = wfHead + "whole, namespace: argo}\nspec:\n  workflowTemplateRef: {name: library}\n"
	)
	t.Run("cross-file-resource-rename", func(t *testing.T) {
		ws := mkWS(t, cfg360Closed, "library.yaml", libYAML, "caller.yaml", callerYML, "whole.yaml", wholeYML)
		libPath, callerPath, wholePath, client := filepath.Join(ws, "library.yaml"), filepath.Join(ws, "caller.yaml"), filepath.Join(ws, "whole.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.OpenWait(libPath, libYAML, 3)
		client.OpenWait(callerPath, callerYML, 4)
		client.OpenWait(wholePath, wholeYML, 5)
		p0 := posOf(t, libYAML, "name: library", 6)
		prep, ren := client.ReqPos("textDocument/prepareRename", libPath, p0), client.RequestSettled("textDocument/rename", M{"textDocument": M{"uri": fileURI(libPath)}, "position": p0, "newName": "renamed"})
		assertE(t, prep["error"] == nil && prep["result"].(M)["placeholder"] == "library" && ren["error"] == nil, "resource rename failed")
		updated := applyWorkspaceEdit(t, ren["result"].(M), map[string]string{fileURI(libPath): libYAML, fileURI(callerPath): callerYML, fileURI(wholePath): wholeYML}, map[string]int{fileURI(libPath): 3, fileURI(callerPath): 4, fileURI(wholePath): 5})
		ws2 := mkWS(t, cfg360Closed, "library.yaml", libYAML, "caller.yaml", callerYML)
		lib2, c2 := filepath.Join(ws2, "library.yaml"), newInProcLSP(t, []string{ws2}, lspClientOpts{})
		c2.OpenWait(lib2, libYAML, 1)
		assertE(t, updated[fileURI(libPath)] == strings.Replace(libYAML, "name: library", `name: "renamed"`, 1) && updated[fileURI(callerPath)] == strings.Replace(callerYML, "name: library", `name: "renamed"`, 1) && updated[fileURI(wholePath)] == strings.Replace(wholeYML, "name: library", `name: "renamed"`, 1) && errCode(c2.RequestSettled("textDocument/rename", M{"textDocument": M{"uri": fileURI(lib2)}, "position": p0, "newName": "renamed"})) == -32602, "cross-file/closed rename mismatch")
	})
	t.Run("eof-definition-recovery", func(t *testing.T) {
		text := wfHead + "rec}\nspec:\n  entrypoint: main\n  templates:\n    - name: main\n      container: {image: alpine}\n  arguments: [\n"
		ws := mkWS(t, cfg360Closed, "rec.yaml", text)
		p, client := filepath.Join(ws, "rec.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.Open(p, text, 1)
		locs := mapSlice(client.ReqPos("textDocument/definition", p, posOf(t, text, "entrypoint: main", 12))["result"])
		l, _ := diagAt(locs[0])
		assertE(t, len(locs) == 1 && l == 6, "EOF definition recovery failed")
	})
	t.Run("static-helm-source-navigation", func(t *testing.T) {
		helmWF := wfHead + "sample, namespace: default}\nspec:\n  entrypoint: main\n  arguments:\n    parameters:\n      - name: message\n        value: hello\n  templates:\n    - name: main\n      steps:\n        - - name: invoke\n            template: leaf\n    - name: leaf\n      container:\n        image: {{ .Values.image }}\n        args: [\"{{ `{{workflow.parameters.message}}` }}\"]\n"
		ws := mkWS(t, "", "Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n", "templates/workflow.yaml", helmWF)
		wfPath, client := filepath.Join(ws, "templates", "workflow.yaml"), newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.OpenLang(wfPath, helmWF, 1, "helm")
		assertE(t, len(client.WaitDiagnostics(wfPath, 1)) == 0, "Helm source must not emit false render diagnostics")
		locs, structText := mapSlice(client.ReqPos("textDocument/definition", wfPath, posOf(t, helmWF, "template: leaf", 10))["result"]), "{{ if .Values.enabled }}\n"+helmWF
		client.Change(wfPath, structText, 2)
		def := client.ReqPos("textDocument/definition", wfPath, posOf(t, structText, "template: leaf", 10))
		assertE(t, len(locs) > 0 && locs[0]["uri"] == fileURI(wfPath) && def["error"] == nil && len(mapSlice(def["result"])) == 0, "Helm navigation mismatch")
	})
	t.Run("helm-cross-workspace-and-fault-tolerant-definition", func(t *testing.T) {
		extWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: platform-lib\n  namespace: argo\nspec:\n  templates:\n    - name: notify\n      container: {image: alpine}\n"
		extCWT := "apiVersion: argoproj.io/v1alpha1\nkind: ClusterWorkflowTemplate\nmetadata:\n  name: cluster-lib\nspec:\n  entrypoint: audit\n  templates:\n    - name: audit\n      container: {image: alpine}\n"
		chartWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: local-lib\n  namespace: argo\nspec:\n  templates:\n    - name: render\n      container:\n        image: {{ .Values.image | default \"alpine:3.19\" | quote }}\n"
		chartPlainWT := "apiVersion: argoproj.io/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: plain-lib\n  namespace: argo\nspec:\n  templates:\n    - name: step\n      container: {image: alpine}\n"
		helmWF := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			`  name: {{ printf "%s-nightly" .Release.Name | quote }}`,
			"  namespace: argo",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: a",
			"            templateRef: {name: local-lib, template: render}",
			"        - - name: b",
			"            templateRef: {name: platform-lib, template: notify}",
			"        - - name: c",
			"            templateRef: {name: cluster-lib, template: audit, clusterScope: true}",
			"        - - name: d",
			"            templateRef: {name: plain-lib, template: step}",
			"        - - name: e",
			"            templateRef: {name: {{ .Values.dynTpl }}, template: run}",
			"",
		}, "\n")
		helmCron := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: CronWorkflow",
			"metadata:",
			`  name: {{ printf "%s-cron" .Release.Name | quote }}`,
			"  namespace: argo",
			"spec:",
			`  schedule: {{ .Values.schedule | default "0 2 * * *" | quote }}`,
			"  workflowSpec:",
			"    workflowTemplateRef: {name: cluster-lib, clusterScope: true}",
			"    entrypoint: audit",
			"",
		}, "\n")
		ws := mkWS(t, cfg360,
			"platform/lib.yaml", extWT,
			"platform/cluster.yaml", extCWT,
			"charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n",
			"charts/biz/templates/_helpers.tpl", "{{- define \"biz.name\" -}}{{ .Release.Name }}{{- end -}}\n",
			"charts/biz/templates/complex.yaml", "{{ if .Values.enabled }}\n{{- range .Values.items }}\n- {{ . }}\n{{- end }}\n{{ end }}\n",
			"charts/biz/templates/configmap.yaml", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ printf \"%s-cm\" .Release.Name | quote }}\n  namespace: {{ .Release.Namespace }}\ndata:\n  ref: WorkflowTemplate\n",
			"charts/biz/templates/argocd-app.yaml", "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: {{ .Values.app }}\n  namespace: {{ .Values.ns }}\nspec:\n  ignoreDifferences:\n    - kind: WorkflowTemplate\n",
			"charts/biz/templates/local-lib.yaml", chartWT,
			"charts/biz/templates/plain-lib.yaml", chartPlainWT,
			"charts/biz/templates/workflow.yaml", helmWF,
			"charts/biz/templates/cron.yaml", helmCron,
		)
		wfPath := filepath.Join(ws, "charts", "biz", "templates", "workflow.yaml")
		cronPath := filepath.Join(ws, "charts", "biz", "templates", "cron.yaml")
		localPath := filepath.Join(ws, "charts", "biz", "templates", "local-lib.yaml")
		plainPath := filepath.Join(ws, "charts", "biz", "templates", "plain-lib.yaml")
		extPath := filepath.Join(ws, "platform", "lib.yaml")
		cwtPath := filepath.Join(ws, "platform", "cluster.yaml")

		client := newInProcLSP(t, []string{ws}, lspClientOpts{})
		client.OpenLang(wfPath, helmWF, 1, "helm")
		client.OpenLang(cronPath, helmCron, 1, "helm")
		assertE(t, len(client.WaitDiagnostics(wfPath, 1)) == 0, "Helm Workflow emitted unexpected diagnostics")
		assertE(t, len(client.WaitDiagnostics(cronPath, 1)) == 0, "Helm CronWorkflow emitted unexpected diagnostics")

		// Wait until background catalog has indexed the closed platform templates.
		for dl := time.Now().Add(8 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
			syms := mapSlice(client.RequestSettled("workspace/symbol", M{"query": "audit"})["result"])
			if len(syms) > 0 {
				break
			}
		}

		checkDef := func(docPath, docText, needle string, delta int, wantURI string, wantLine int) {
			t.Helper()
			locs := mapSlice(client.ReqPos("textDocument/definition", docPath, posOf(t, docText, needle, delta))["result"])
			assertE(t, len(locs) == 1 && locs[0]["uri"] == wantURI, "definition(%q) got %+v want uri=%s", needle, locs, wantURI)
			line, _ := diagAt(locs[0])
			assertE(t, line == wantLine, "definition(%q) line=%d want %d", needle, line, wantLine)
		}
		checkDef(wfPath, helmWF, "name: local-lib", 6, fileURI(localPath), 3)
		checkDef(wfPath, helmWF, "template: render", 10, fileURI(localPath), 7)
		checkDef(wfPath, helmWF, "name: platform-lib", 6, fileURI(extPath), 3)
		checkDef(wfPath, helmWF, "template: notify", 10, fileURI(extPath), 7)
		checkDef(wfPath, helmWF, "name: cluster-lib", 6, fileURI(cwtPath), 3)
		checkDef(wfPath, helmWF, "template: audit", 10, fileURI(cwtPath), 7)
		checkDef(wfPath, helmWF, "name: plain-lib", 6, fileURI(plainPath), 3)
		checkDef(cronPath, helmCron, "name: cluster-lib", 6, fileURI(cwtPath), 3)
		checkDef(cronPath, helmCron, "entrypoint: audit", 12, fileURI(cwtPath), 7)

		// Dynamic templateRef.name remains conservative (no jump).
		dynLocs := mapSlice(client.ReqPos("textDocument/definition", wfPath, posOf(t, helmWF, "{{ .Values.dynTpl }}", 4))["result"])
		assertE(t, len(dynLocs) == 0, "dynamic templateRef.name resolved: %+v", dynLocs)

		// Unsaved edit in open external WorkflowTemplate buffer is reflected immediately.
		editedExt := "# shifted line 0\n# shifted line 1\n" + extWT
		client.Open(extPath, editedExt, 1)
		checkDef(wfPath, helmWF, "template: notify", 10, fileURI(extPath), 9)
	})
	t.Run("reference-candidates-showDocument-and-fallback", func(t *testing.T) {
		unboundCaller, libTeamA := wfHead+"caller}\nspec:\n  workflowTemplateRef: {name: library}\n", strings.Replace(libYAML, "namespace: argo", "namespace: team-a", 1)
		ws := mkWS(t, cfg360Closed, "caller.yaml", unboundCaller, "library.yaml", libTeamA)
		cPath, lPath, p0 := filepath.Join(ws, "caller.yaml"), filepath.Join(ws, "library.yaml"), posOf(t, unboundCaller, "name: library", 6)
		for _, showDoc := range []bool{true, false} {
			c := newInProcLSP(t, []string{ws}, lspClientOpts{ShowDocument: boolPtr(showDoc)})
			c.Open(lPath, libTeamA, 1)
			c.OpenWait(cPath, unboundCaller, 1)
			acts := c.CodeActions(cPath, p0, p0, nil, "source.openReferenceCandidate")
			assertE(t, len(acts) == 1 && c.Request("workspace/executeCommand", acts[0]["command"])["error"] == nil, "showDoc=%v candidate action failed", showDoc)
			if showDoc {
				var shown []M
				for dl := time.Now().Add(5 * time.Second); len(shown) == 0 && time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
					shown = c.HostRequests()
				}
				assertE(t, len(shown) == 1 && shown[0]["method"] == "window/showDocument" && shown[0]["params"].(M)["uri"] == fileURI(lPath), "expected window/showDocument")
			}
			assertE(t, c.ReqDoc("textDocument/documentSymbol", cPath)["error"] == nil && (showDoc || len(c.HostRequests()) == 0), "follow-up/no-showDocument failed")
		}
	})
}
func TestSubprocessToolProcessBoundaries(t *testing.T) {
	t.Parallel()
	recordTest(t, "subprocess-process", nil)
	type procCase struct {
		tool, mode string
		wantExit   int
	}
	cases := []procCase{{"helm", "nonzero", 2}, {"helm", "inherited-pipe", 2}, {"helm", "flood", 2}, {"argo", "nonzero", 2}, {"argo", "inherited-pipe", 2}, {"argo", "flood", 2}}
	doE(!testing.Short(), func() { cases = append(cases, procCase{"helm", "sleep", 3}) })
	for _, tc := range cases {
		t.Run(tc.tool+"-"+tc.mode, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			ws, chart, genDir, marker, pidsFile, stopFile := filepath.Join(dir, "workspace"), filepath.Join(dir, "chart"), filepath.Join(dir, "generated"), filepath.Join(dir, "child-heartbeat"), filepath.Join(dir, "pids.json"), filepath.Join(dir, "stop")
			writeFiles(t, dir, "workspace/.argo-workflows-ls.yaml", cfg360, "workspace/case.yaml", wfHead+"sample}\nspec: {entrypoint: main, templates: [{name: main, container: {image: alpine}}]}\n", "chart/Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n")
			defer func() { _ = os.WriteFile(stopFile, []byte("stop"), 0o600) }()
			writeJSON(t, dir, "helper-config.json", map[string]string{"tool": tc.tool, "mode": tc.mode, "pidsFile": pidsFile, "childMarker": marker, "stopFile": stopFile})
			ec, stdout, _ := runCLISubprocess(t, dir, nil, pickE(tc.tool == "helm", []string{"render-check", "--root", ws, "--chart", chart, "--helm-binary", toolHelperBin, "--output", genDir}, []string{"lint-official", "--root", ws, "--argo-binary", toolHelperBin})...)
			assertE(t, ec == tc.wantExit, "%s-%s exit=%d want=%d stdout=%s", tc.tool, tc.mode, ec, tc.wantExit, stdout[:min(len(stdout), 512)])
			rep := unmarshalMap(t, stdout)
			rawOut, rawErr := fmt.Sprint(rep["stdout"]), fmt.Sprint(rep["stderr"])
			_, statErr := os.Stat(filepath.Join(genDir, "rendered.yaml"))
			assertE(t, rep["analysisComplete"] == false && fmt.Sprint(rep["error"]) != "" && strings.Contains(rawOut, "raw-start") && strings.Contains(rawErr, "raw-error") && len(rawOut)+len(rawErr) <= 10*1024*1024 && (tc.mode != "nonzero" || intFromAny(rep["toolExitCode"]) == 7) && statErr != nil, "%s-%s report mismatch", tc.tool, tc.mode)
			before, _ := os.ReadFile(marker)
			time.Sleep(200 * time.Millisecond)
			after, _ := os.ReadFile(marker)
			assertE(t, bytes.Equal(before, after), "%s-%s child worker kept writing", tc.tool, tc.mode)
			if tc.mode != "nonzero" {
				var pids []int
				okE(t, json.Unmarshal(readBytes(t, pidsFile), &pids))
				assertE(t, len(pids) == 2 && !pidAlive(pids[0]) && !pidAlive(pids[1]), "%s-%s descendant alive: %v", tc.tool, tc.mode, pids)
			}
		})
	}
	t.Run("render-output-inside-chart-refused", func(t *testing.T) {
		dir := realTempDir(t)
		ws, chart := filepath.Join(dir, "workspace"), filepath.Join(dir, "workspace", "chart")
		writeFiles(t, dir, "workspace/.argo-workflows-ls.yaml", cfg360, "workspace/chart/Chart.yaml", "apiVersion: v2\nname: sample\nversion: 0.1.0\n")
		writeJSON(t, dir, "helper-config.json", map[string]string{"tool": "helm", "mode": "render-valid"})
		ec, stdout, _ := runCLISubprocess(t, dir, nil, "render-check", "--root", ws, "--chart", chart, "--helm-binary", toolHelperBin, "--output", filepath.Join(chart, "out"))
		assertE(t, ec == 2 && strings.Contains(strings.ToLower(string(stdout)), "outside"), "output inside chart exit=%d", ec)
	})
}
func TestRealArgoAndHelmIntegration(t *testing.T) {
	argoBin, helm3Bin, helm4Bin, required := os.Getenv("ARGO_WORKFLOWS_TEST_ARGO"), os.Getenv("ARGO_WORKFLOWS_TEST_HELM3"), os.Getenv("ARGO_WORKFLOWS_TEST_HELM4"), os.Getenv("ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED") == "1"
	if argoBin == "" && helm3Bin == "" && helm4Bin == "" {
		assertE(t, !required, "ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 but tool env vars are unset")
		t.Skip("real argo/helm binaries not provided")
	}
	assertE(t, !required || argoBin != "" && helm3Bin != "" && helm4Bin != "", "ARGO_WORKFLOWS_TEST_TOOLS_REQUIRED=1 requires ARGO, HELM3, and HELM4")
	recordTest(t, "subprocess-tools", M{"argo": argoBin != "", "helm3": helm3Bin != "", "helm4": helm4Bin != ""})
	if argoBin != "" {
		t.Run("official-argo-3.6.0-lint", func(t *testing.T) {
			poisonEnv := []string{"ARGO_SERVER=127.0.0.1:1", "ARGO_TOKEN=test-not-a-real-token", "KUBECONFIG=/missing-fixture-config"}
			for _, tc := range []struct {
				name, fixture string
				extra         []string
				wantExit      int
			}{{"valid", "valid.yaml", nil, 0}, {"missing", "missing.yaml", nil, 1}, {"mismatch", "valid.yaml", []string{"--target-version", "3.5.0"}, 2}} {
				ws := mkWS(t, cfg360, "case.yaml", readFixture(t, "domain", tc.fixture))
				ec, stdout, stderr := runCLISubprocess(t, "", poisonEnv, append([]string{"lint-official", "--root", ws, "--argo-binary", argoBin}, tc.extra...)...)
				rep := unmarshalMap(t, stdout)
				assertE(t, ec == tc.wantExit && (tc.name == "mismatch" && strings.Contains(strings.ToLower(fmt.Sprint(rep["error"])), "version") || tc.name != "mismatch" && intFromAny(rep["toolExitCode"]) == tc.wantExit && rep["targetVersion"] == "3.6.0" && rep["toolVersion"] == "argo: v3.6.0"), "argo/%s exit=%d want=%d stderr=%s", tc.name, ec, tc.wantExit, stderr)
			}
		})
	}
	for _, ht := range []struct{ label, bin, verPrefix string }{{"helm3", helm3Bin, "v3."}, {"helm4", helm4Bin, "v4."}} {
		if ht.bin == "" {
			continue
		}
		t.Run(ht.label, func(t *testing.T) {
			ws, genDir := mkWS(t, cfg360), filepath.Join(realTempDir(t), "generated")
			chartDst := filepath.Join(ws, "chart")
			for _, rel := range strings.Fields("Chart.yaml values.yaml templates/workflow.yaml") {
				writeFile(t, chartDst, rel, readFixture(t, "chart", filepath.FromSlash(rel)))
			}
			ec, stdout, stderr := runCLISubprocess(t, "", []string{"XDG_CACHE_HOME=" + realTempDir(t)}, "render-check", "--root", ws, "--chart", chartDst, "--helm-binary", ht.bin, "--output", genDir)
			rep := unmarshalMap(t, stdout)
			ds := mapSlice(rep["diagnostics"])
			assertE(t, ec == 1 && rep["analysisComplete"] == true && len(ds) == 1 && ds[0]["code"] == "SCHEMA_TYPE" && ds[0]["uri"] == fileURI(filepath.Join(genDir, "rendered.yaml")), "%s render-check exit=%d stderr=%s", ht.label, ec, stderr)
			rr, rendered := unmarshalMap(t, readBytes(t, filepath.Join(genDir, "render-report.json"))), string(readBytes(t, filepath.Join(genDir, "rendered.yaml")))
			ecMiss, missOut, _ := runCLISubprocess(t, "", nil, "render-check", "--root", ws, "--chart", chartDst, "--helm-binary", filepath.Join(ws, "missing-helm"), "--output", filepath.Join(realTempDir(t), "miss"))
			assertE(t, strings.HasPrefix(fmt.Sprint(rr["toolVersion"]), ht.verPrefix) && intFromAny(rr["exitCode"]) == 0 && rr["releaseName"] == "argo-ls" && rr["namespace"] == "default" && rr["kubeVersion"] == "1.31.0" && strings.Contains(rendered, `kube-version: "v1.31.0"`) && strings.Contains(rendered, "# Source: workflow-fixture/templates/workflow.yaml") && ecMiss == 2 && strings.Contains(string(missOut), `"error"`), "%s artifacts/missing helm", ht.label)
		})
	}
}
func TestNativeBuildPackageAndRelease(t *testing.T) {
	if os.Getenv("ARGO_WORKFLOWS_TEST_PACKAGING") != "1" {
		t.Skip("set ARGO_WORKFLOWS_TEST_PACKAGING=1 to run native build/packaging verification")
	}
	recordTest(t, "subprocess-packaging", M{"platform": runtime.GOOS + "/" + runtime.GOARCH})
	workDir := realTempDir(t)
	buildDir, pkgDir, srcTar, plat := filepath.Join(workDir, "build"), filepath.Join(workDir, "package"), filepath.Join(workDir, "source.tar"), runtime.GOOS+"/"+runtime.GOARCH
	gitRun := func(args ...string) []byte {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		return cmdOut(t, cmd)
	}
	headCommit, builtBin, builtSHA, canReuse := strings.TrimSpace(string(gitRun("rev-parse", "HEAD"))), e2eBinary, e2eBinarySHA256, false
	if out, err := exec.Command("go", "version", "-m", e2eBinary).Output(); testing.Short() && os.Getenv("ARGO_WORKFLOWS_E2E_BINARY") != "" && headCommit != "" && err == nil {
		s := strings.ReplaceAll(string(out), "\r\n", "\n") + "\n"
		canReuse = strings.Contains(s, "\tbuild\tvcs=git\n") && strings.Contains(s, "\tbuild\tvcs.revision="+headCommit+"\n") && strings.Contains(s, "\tbuild\tvcs.modified=false\n")
	}
	if !canReuse {
		cleanTree := filepath.Join(workDir, "clean-head")
		gitRun("worktree", "add", "--detach", cleanTree, "HEAD")
		t.Cleanup(func() {
			_, _ = exec.Command("git", "-C", repoRoot, "worktree", "remove", "--force", cleanTree).CombinedOutput()
		})
		bRec := unmarshalMap(t, cmdOut(t, exec.Command(devtoolBin, "native-build", "--root", cleanTree, "--output", buildDir, "--platform", plat)))
		builtBin, builtSHA = fmt.Sprint(bRec["binary"]), fmt.Sprint(bRec["binarySha256"])
	}
	gitRun("archive", "--format=tar", "--output", srcTar, "HEAD")
	srcSha := sha256File(t, srcTar)
	pRec := unmarshalMap(t, cmdOut(t, exec.Command(devtoolBin, "package-native", "--binary", builtBin, "--sha256", builtSHA, "--platform", plat, "--source-archive", srcTar, "--source-sha256", srcSha, "--output", pkgDir)))
	zipPath := fmt.Sprint(pRec["zip"])
	assertE(t, zipPath != "" && sha256File(t, zipPath) == fmt.Sprint(pRec["zipSha256"]), "packaged zip invalid")
	zr := mustE(zip.OpenReader(zipPath))(t)
	defer zr.Close()
	members, rootPrefix, hasVendorLicense := map[string]bool{}, filepath.Base(fmt.Sprint(pRec["folder"]))+"/", false
	for _, f := range zr.File {
		rel, ok := strings.CutPrefix(f.Name, rootPrefix)
		assertE(t, ok, "unexpected zip root member: %s", f.Name)
		members[rel], hasVendorLicense = true, hasVendorLicense || strings.HasPrefix(rel, "licenses/vendor/")
	}
	eachE(append([]string{"argo-workflows-ls" + pickE(runtime.GOOS == "windows", ".exe", "")}, strings.Fields("LICENSE README.txt native/manifest.json licenses/go/LICENSE licenses/go/PATENTS licenses/schemas/LICENSE provenance/native-build.txt provenance/scripts/windows-runtime.json provenance/compat/catalog.lock.json")...), func(req string) { assertE(t, members[req], "packaged zip missing %q", req) })
	assertE(t, hasVendorLicense && exec.Command(devtoolBin, "package-native", "--binary", builtBin, "--sha256", strings.Repeat("0", 64), "--platform", plat, "--source-archive", srcTar, "--source-sha256", srcSha, "--output", filepath.Join(workDir, "bad-pkg")).Run() != nil, "vendor notices or mismatch rejection failed")
}
