package lsp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	shared "github.com/lazysnail1024/k8s-crd-toolkit/workspace"
)

// ============================================================================
// TLC NDJSON Trace Validation Harness (real Go -> NDJSON -> TLC replay)
// ============================================================================

type tlaToolchain struct {
	repoRoot string
	specDir  string
	javaBin  string
	toolsJar string
	commJar  string
}

func resolveTLAToolchain(t *testing.T) (tlaToolchain, bool) {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	assertL(t, ok, "runtime.Caller failed")
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
	specDir := filepath.Join(repoRoot, "spec", "tla")

	javaBin := os.Getenv("ARGO_TLA_JAVA")
	if javaBin == "" {
		exe := "java"
		if runtime.GOOS == "windows" {
			exe = "java.exe"
		}
		localJDK := filepath.Join(repoRoot, "artifacts", "tools", "jdk21", "bin", exe)
		if info, err := os.Stat(localJDK); err == nil && !info.IsDir() {
			javaBin = localJDK
		} else if found, err := exec.LookPath("java"); err == nil {
			javaBin = found
		}
	}
	toolsJar := os.Getenv("ARGO_TLA_JAR")
	if toolsJar == "" {
		toolsJar = filepath.Join(repoRoot, "artifacts", "tools", "tla2tools.jar")
	}
	commJar := os.Getenv("ARGO_TLA_COMMUNITY_JAR")
	if commJar == "" {
		commJar = filepath.Join(repoRoot, "artifacts", "tools", "CommunityModules-deps.jar")
	}

	required := os.Getenv("ARGO_TLA_VERIFY") == "1"
	missing := []string{}
	if javaBin == "" {
		missing = append(missing, "java")
	}
	if _, err := os.Stat(toolsJar); err != nil {
		missing = append(missing, toolsJar)
	}
	if _, err := os.Stat(commJar); err != nil {
		missing = append(missing, commJar)
	}
	if len(missing) > 0 {
		if required {
			t.Fatalf("ARGO_TLA_VERIFY=1 requires TLA+ toolchain, missing: %s", strings.Join(missing, ", "))
		}
		t.Skipf("TLA+ trace validator unavailable (run devtool install-tla): missing %s", strings.Join(missing, ", "))
		return tlaToolchain{}, false
	}
	return tlaToolchain{
		repoRoot: repoRoot,
		specDir:  specDir,
		javaBin:  javaBin,
		toolsJar: toolsJar,
		commJar:  commJar,
	}, true
}

func writeTraceNDJSON(t *testing.T, records []map[string]any) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.ndjson")
	f, err := os.Create(path)
	okL(t, err)
	defer f.Close()
	enc := json.NewEncoder(f)
	for i, rec := range records {
		if err := enc.Encode(rec); err != nil {
			t.Fatalf("encode NDJSON step %d: %v", i, err)
		}
	}
	return path
}

func cloneTraceRecords(src []map[string]any) []map[string]any {
	out := make([]map[string]any, len(src))
	for i, rec := range src {
		b, err := json.Marshal(rec)
		if err != nil {
			panic(err)
		}
		var cp map[string]any
		if err := json.Unmarshal(b, &cp); err != nil {
			panic(err)
		}
		out[i] = cp
	}
	return out
}

type tlcTraceOutcome struct {
	passed   bool
	output   string
	warnings []string
}

func runTLATrace(t *testing.T, tc tlaToolchain, spec, cfg string, records []map[string]any) tlcTraceOutcome {
	t.Helper()
	tracePath := writeTraceNDJSON(t, records)
	metaDir := filepath.Join(t.TempDir(), "states")
	okL(t, os.MkdirAll(metaDir, 0o755))

	cp := tc.toolsJar + string(os.PathListSeparator) + tc.commJar
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, tc.javaBin,
		"-XX:+UseParallelGC",
		"-Xmx1g",
		"-cp", cp,
		"tlc2.TLC",
		"-cleanup",
		"-noGenerateSpecTE",
		"-metadir", metaDir,
		"-workers", "2",
		"-config", cfg,
		spec,
	)
	cmd.Dir = tc.specDir
	cmd.Env = append(os.Environ(), "TRACE_PATH="+tracePath)
	out, err := cmd.CombinedOutput()
	outStr := string(out)
	var warnings []string
	for _, line := range strings.Split(outStr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Warning:") {
			warnings = append(warnings, trimmed)
		}
	}
	passed := err == nil && strings.Contains(outStr, "Model checking completed. No error has been found.")
	return tlcTraceOutcome{passed: passed, output: outStr, warnings: warnings}
}

func assertTLATracePassed(t *testing.T, tc tlaToolchain, spec, cfg, label string, records []map[string]any) {
	t.Helper()
	res := runTLATrace(t, tc, spec, cfg, records)
	if !res.passed {
		var dump strings.Builder
		for i, rec := range records {
			b, _ := json.Marshal(rec)
			fmt.Fprintf(&dump, "  [%d] %s\n", i+1, b)
		}
		t.Fatalf("%s: TLC rejected valid Go trace (%s):\nTrace:\n%s\nTLC:\n%s", label, spec, dump.String(), res.output)
	}
	if len(res.warnings) > 0 {
		t.Fatalf("%s: TLC emitted unexpected warnings:\n%s", label, strings.Join(res.warnings, "\n"))
	}
	t.Logf("%s: TLC verified %d real Go trace steps against %s (0 warnings)", label, len(records), spec)
}

func assertTLATraceRejected(t *testing.T, tc tlaToolchain, spec, cfg, label string, badRecords []map[string]any, wantFragment string) {
	t.Helper()
	res := runTLATrace(t, tc, spec, cfg, badRecords)
	if res.passed {
		t.Fatalf("negative control %s: TLC unexpectedly PASSED corrupted trace on %s!\n%s", label, spec, res.output)
	}
	if wantFragment != "" && !strings.Contains(res.output, wantFragment) {
		t.Fatalf("negative control %s: expected TLC output containing %q, got:\n%s", label, wantFragment, res.output)
	}
	t.Logf("negative control %s: TLC rejected corrupted trace as expected (%s)", label, wantFragment)
}

// ============================================================================
// Live ServeWithOptions Pipe Driver + Scheduler NDJSON Trace Recorder
// ============================================================================

type liveLSPClient struct {
	t       *testing.T
	inW     *io.PipeWriter
	outR    *bufio.Reader
	done    chan int
	logs    bytes.Buffer
	mu      sync.Mutex
	resps   map[string]message
	respCh  chan message
	uriMap  map[string]string // real URI -> TLA URI ("u1", "u2")
	nextID  int
	reqURIs map[string]string // req ID string -> TLA URI
	content map[string]int    // TLA URI -> monotonic content ID
	trace   []map[string]any
	paused  chan string
	resume  chan struct{}
	holdIDs map[string]bool
	evCh    chan schedulerTraceEvent
	catCh   chan *catalog
	cat     *catalog
}

func startLiveLSP(t *testing.T, root string, uriMap map[string]string, rootReady bool, maxEpoch, maxReqID, maxActions int) *liveLSPClient {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	c := &liveLSPClient{
		t:       t,
		inW:     inW,
		outR:    bufio.NewReader(outR),
		done:    make(chan int, 1),
		resps:   map[string]message{},
		respCh:  make(chan message, 32),
		uriMap:  uriMap,
		reqURIs: map[string]string{},
		content: map[string]int{},
		paused:  make(chan string, 8),
		resume:  make(chan struct{}, 8),
		holdIDs: map[string]bool{},
		evCh:    make(chan schedulerTraceEvent, 64),
		catCh:   make(chan *catalog, 1),
	}
	uris := make([]string, 0, len(uriMap))
	for _, alias := range uriMap {
		uris = append(uris, alias)
		c.content[alias] = 1
	}
	slices.Sort(uris)
	c.trace = append(c.trace, map[string]any{
		"op":           "init",
		"uris":         uris,
		"epoch":        0,
		"rootReady":    rootReady,
		"maxEpoch":     maxEpoch,
		"maxReqID":     maxReqID,
		"maxLaneQueue": 8,
		"maxActions":   maxActions,
	})

	hook := &schedulerTraceHook{
		onStart: func(cat *catalog) {
			c.catCh <- cat
		},
		onEvent: func(ev schedulerTraceEvent) {
			c.recordEvent(ev)
		},
		beforeWorkerFinish: func(method, id string) {
			c.mu.Lock()
			hold := c.holdIDs[id]
			c.mu.Unlock()
			if hold {
				c.paused <- id
				<-c.resume
			}
		},
	}

	go func() {
		code := ServeWithOptions(inR, outW, &c.logs, Options{
			InProcess: true,
			traceHook: hook,
		})
		_ = outW.Close()
		c.done <- code
	}()

	go func() {
		for {
			m, err := readClientMessage(c.outR)
			if err != nil {
				close(c.respCh)
				return
			}
			if len(m.ID) > 0 {
				c.respCh <- m
			}
		}
	}()

	// Initialize session (bumps s.epoch 0 -> 1).
	initID := "init"
	c.sendRaw(M{
		"jsonrpc": "2.0",
		"id":      initID,
		"method":  "initialize",
		"params": M{
			"rootUri":      uriL(t, root),
			"capabilities": M{"workspace": M{"workspaceEdit": M{"documentChanges": true}}},
		},
	})
	_ = c.waitResp(`"init"`)
	c.cat = <-c.catCh
	c.sendRaw(M{"jsonrpc": "2.0", "method": "initialized", "params": M{}})
	return c
}

func (c *liveLSPClient) waitCatalogReady(root string) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ready := false
		c.cat.locked(func() {
			r := c.cat.roots[root]
			if r != nil && r.done && r.unknown == 0 && r.pending == 0 && r.known >= len(c.uriMap) {
				ready = true
				for _, u := range r.unready {
					if u > 0 {
						ready = false
					}
				}
			}
		})
		if ready {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	c.t.Fatalf("timed out waiting for catalog root %s to become ready", root)
}

func tlaMethodName(lspMethod string, isHelm bool) string {
	switch lspMethod {
	case "textDocument/hover":
		return "hover"
	case "textDocument/definition":
		if isHelm {
			return "helmDefinition"
		}
		return "definition"
	case "textDocument/rename":
		return "rename"
	case "textDocument/codeAction":
		return "codeAction"
	case "codeAction/resolve":
		return "codeActionResolve"
	default:
		return lspMethod
	}
}

func (c *liveLSPClient) recordEvent(ev schedulerTraceEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	alias := c.uriMap[ev.URI]
	if alias == "" && ev.ID != "" {
		alias = c.reqURIs[ev.ID]
	}
	switch ev.Op {
	case "open":
		if alias == "" {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":          "open",
			"uri":         alias,
			"content":     c.content[alias],
			"overBudget":  ev.OverBudget,
			"epoch":       int(ev.Epoch),
			"version":     int(ev.Version),
			"unavailable": ev.Unavailable,
		})
	case "emptyChange":
		if alias == "" {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":      "emptyChange",
			"uri":     alias,
			"epoch":   int(ev.Epoch),
			"version": int(ev.Version),
		})
	case "change":
		if alias == "" {
			return
		}
		if !ev.OverBudget && !ev.Unavailable {
			c.content[alias]++
		}
		c.trace = append(c.trace, map[string]any{
			"op":          "change",
			"uri":         alias,
			"content":     c.content[alias],
			"whole":       ev.WholeChange,
			"overBudget":  ev.OverBudget,
			"epoch":       int(ev.Epoch),
			"version":     int(ev.Version),
			"unavailable": ev.Unavailable,
		})
	case "close":
		if alias == "" {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":    "close",
			"uri":   alias,
			"epoch": int(ev.Epoch),
		})
	case "enqueue":
		idNum, err := strconv.Atoi(ev.ID)
		if err != nil {
			return
		}
		isHelm := strings.Contains(ev.URI, "/templates/")
		c.trace = append(c.trace, map[string]any{
			"op":       "enqueue",
			"id":       idNum,
			"method":   tlaMethodName(ev.Method, isHelm),
			"uri":      alias,
			"lane":     ev.Lane,
			"accepted": ev.Accepted,
			"code":     ev.Code,
		})
	case "dispatch":
		idNum, err := strconv.Atoi(ev.ID)
		if err != nil {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":       "dispatch",
			"id":       idNum,
			"lane":     ev.Lane,
			"launched": ev.Launched,
			"code":     ev.Code,
		})
	case "execute":
		idNum, err := strconv.Atoi(ev.ID)
		if err != nil {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":       "execute",
			"id":       idNum,
			"lane":     ev.Lane,
			"failed":   ev.Failed,
			"failCode": ev.Code,
		})
	case "finish":
		idNum, err := strconv.Atoi(ev.ID)
		if err != nil {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":                  "finish",
			"id":                  idNum,
			"lane":                ev.Lane,
			"epoch":               int(ev.Epoch),
			"abortedBeforeFinish": ev.AbortedBeforeFinish,
			"kind":                ev.Kind,
			"code":                ev.Code,
		})
	case "cancel":
		idNum, err := strconv.Atoi(ev.ID)
		if err != nil {
			return
		}
		c.trace = append(c.trace, map[string]any{
			"op":   "cancel",
			"id":   idNum,
			"lane": ev.Lane,
			"code": ev.Code,
		})
	case "shutdown":
		c.trace = append(c.trace, map[string]any{
			"op":    "shutdown",
			"epoch": int(ev.Epoch),
		})
	}
	select {
	case c.evCh <- ev:
	default:
	}
}

func (c *liveLSPClient) recordDiskModify(realURI string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	alias := c.uriMap[realURI]
	c.content[alias]++
	c.trace = append(c.trace, map[string]any{
		"op":      "diskModify",
		"uri":     alias,
		"content": c.content[alias],
	})
}

func (c *liveLSPClient) sendRaw(payload M) {
	c.t.Helper()
	data := lmust(json.Marshal(payload))
	_, err := fmt.Fprintf(c.inW, "Content-Length: %d\r\n\r\n%s", len(data), data)
	okL(c.t, err)
}

func (c *liveLSPClient) waitEvent(wantOp string) schedulerTraceEvent {
	c.t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-c.evCh:
			if ev.Op == wantOp {
				return ev
			}
		case <-deadline:
			c.t.Fatalf("timed out waiting for scheduler event %q", wantOp)
		}
	}
}

func (c *liveLSPClient) sendReq(method, realURI string, params M, hold bool) int {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	idStr := strconv.Itoa(id)
	c.reqURIs[idStr] = c.uriMap[realURI]
	if hold {
		c.holdIDs[idStr] = true
	}
	c.mu.Unlock()
	c.sendRaw(M{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	return id
}

func (c *liveLSPClient) waitPaused(id int) {
	c.t.Helper()
	want := strconv.Itoa(id)
	select {
	case got := <-c.paused:
		assertL(c.t, got == want, "expected paused request %s, got %s", want, got)
	case <-time.After(10 * time.Second):
		c.t.Fatalf("timed out waiting for worker %s to pause", want)
	}
}

func (c *liveLSPClient) releasePaused() {
	c.resume <- struct{}{}
}

func (c *liveLSPClient) waitResp(rawID string) message {
	c.t.Helper()
	if m, ok := c.resps[rawID]; ok {
		delete(c.resps, rawID)
		return m
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case m, ok := <-c.respCh:
			if !ok {
				c.t.Fatalf("LSP stdout closed while waiting for response %s; logs:\n%s", rawID, c.logs.String())
			}
			key := string(m.ID)
			if key == rawID {
				return m
			}
			c.resps[key] = m
		case <-deadline:
			c.t.Fatalf("timed out waiting for response %s; logs:\n%s", rawID, c.logs.String())
		}
	}
}

func (c *liveLSPClient) shutdownAndClose() []map[string]any {
	c.t.Helper()
	c.sendRaw(M{"jsonrpc": "2.0", "id": "shut", "method": "shutdown", "params": M{}})
	_ = c.waitResp(`"shut"`)
	c.sendRaw(M{"jsonrpc": "2.0", "method": "exit", "params": M{}})
	_ = c.inW.Close()
	select {
	case code := <-c.done:
		assertL(c.t, code == 0, "expected ServeWithOptions exit 0, got %d; logs:\n%s", code, c.logs.String())
	case <-time.After(10 * time.Second):
		c.t.Fatalf("ServeWithOptions did not exit after shutdown/exit")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneTraceRecords(c.trace)
}

func readClientMessage(r *bufio.Reader) (message, error) {
	length := -1
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return message{}, err
		}
		if line == "\r\n" {
			break
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			return message{}, errors.New("invalid LSP header")
		}
		if strings.EqualFold(k, "Content-Length") {
			parsed, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return message{}, err
			}
			length = parsed
		}
	}
	if length < 0 {
		return message{}, errors.New("missing Content-Length")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return message{}, err
	}
	var m message
	if err := json.Unmarshal(data, &m); err != nil {
		return message{}, err
	}
	return m, nil
}
func respErrorCode(t *testing.T, m message) (bool, int) {
	t.Helper()
	if len(m.Error) == 0 || string(m.Error) == "null" {
		return false, 0
	}
	var e struct {
		Code int `json:"code"`
	}
	okL(t, json.Unmarshal(m.Error, &e))
	return true, e.Code
}

// ============================================================================
// 1. Real ServeWithOptions -> NDJSON -> TLC Trace Conformance (+ Negatives)
// ============================================================================

func TestTLATraceSchedulerConformance(t *testing.T) {
	tc, hasTLA := resolveTLAToolchain(t)

	t.Run("HelmSiblingEditUnavailableRecoveryAndDiskModify", func(t *testing.T) {
		root := t.TempDir()
		writeURIL(t, root, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		writeURIL(t, root, "charts/biz/Chart.yaml", "apiVersion: v2\nname: biz\nversion: 0.1.0\n")

		tplV1 := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: WorkflowTemplate",
			"metadata:",
			"  name: chart-local-tpl",
			"  namespace: argo",
			"spec:",
			"  templates:",
			"    - name: render",
			"      container:",
			`        image: {{ .Values.image | default "alpine" | quote }}`,
			"",
		}, "\n")
		tplV2 := "\n\n" + tplV1
		tplV3 := "\n\n\n\n" + tplV1
		tplDiskV2 := "\n\n\n\n\n\n" + tplV1
		callerText := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: {{ .Release.Name }}-wf",
			"  namespace: argo",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: run",
			"            templateRef:",
			"              name: chart-local-tpl",
			"              template: render",
			"",
		}, "\n")
		tplPath, tplURI := writeURIL(t, root, "charts/biz/templates/local-tpl.yaml", tplV1)
		_, callerURI := writeURIL(t, root, "charts/biz/templates/caller.yaml", callerText)
		pos := helmPosAt(t, callerText, "template: render", len("template: "))
		defParams := M{
			"textDocument": M{"uri": callerURI},
			"position":     M{"line": pos.Line, "character": pos.Character},
		}

		client := startLiveLSP(t, root, map[string]string{
			callerURI: "u1",
			tplURI:    "u2",
		}, true, 16, 8, 4)

		// Open caller (u1) and sibling template (u2).
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": M{
			"textDocument": M{"uri": callerURI, "languageId": "yaml", "version": 1, "text": callerText},
		}})
		client.waitEvent("open")
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": M{
			"textDocument": M{"uri": tplURI, "languageId": "yaml", "version": 1, "text": tplV1},
		}})
		client.waitEvent("open")

		// Req 1: in-flight helmDefinition raced with concurrent didChange on sibling u2.
		id1 := client.sendReq("textDocument/definition", callerURI, defParams, true)
		client.waitPaused(id1)
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument":   M{"uri": tplURI, "version": 2},
			"contentChanges": []M{{"text": tplV2}},
		}})
		client.waitEvent("change")
		client.releasePaused()
		isErr, code := respErrorCode(t, client.waitResp(strconv.Itoa(id1)))
		assertL(t, isErr && code == -32801, "req 1: expected -32801 after concurrent sibling edit, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Req 2: fresh helmDefinition succeeds.
		id2 := client.sendReq("textDocument/definition", callerURI, defParams, false)
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id2)))
		assertL(t, !isErr && code == 0, "req 2: expected fresh helmDefinition success, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Make sibling u2 unavailable via >5 MiB didChange, then race helmDefinition with full-text recovery (Bug #4a).
		oversized := strings.Repeat("x", 5*1024*1024+64)
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument":   M{"uri": tplURI, "version": 3},
			"contentChanges": []M{{"text": oversized}},
		}})
		client.waitEvent("change")

		id3 := client.sendReq("textDocument/definition", callerURI, defParams, true)
		client.waitPaused(id3)
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument":   M{"uri": tplURI, "version": 4},
			"contentChanges": []M{{"text": tplV3}},
		}})
		client.waitEvent("change")
		client.releasePaused()
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id3)))
		assertL(t, isErr && code == -32801, "req 3 (Bug #4a): expected -32801 after unavailable sibling recovery, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Close sibling u2 so helmDefinition reads from disk, then concurrently modify disk file (Bug #4b).
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didClose", "params": M{
			"textDocument": M{"uri": tplURI},
		}})
		client.waitEvent("close")

		id4 := client.sendReq("textDocument/definition", callerURI, defParams, true)
		client.waitPaused(id4)
		writeL(t, tplPath, tplDiskV2)
		client.recordDiskModify(tplURI)
		client.releasePaused()
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id4)))
		assertL(t, isErr && code == -32801, "req 4 (Bug #4b): expected -32801 after concurrent disk chart edit, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Req 5: fresh helmDefinition after disk edit succeeds.
		id5 := client.sendReq("textDocument/definition", callerURI, defParams, false)
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id5)))
		assertL(t, !isErr && code == 0, "req 5: expected fresh helmDefinition after disk edit to succeed, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		trace := client.shutdownAndClose()
		if !hasTLA {
			return
		}

		assertTLATracePassed(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"Scheduler/HelmConcurrency", trace)

		// Negative controls: corrupt real finish outcomes and prove TLC rejects each one.
		corruptFinish := func(reqID int) []map[string]any {
			bad := cloneTraceRecords(trace)
			found := false
			for _, rec := range bad {
				if rec["op"] == "finish" && int(rec["id"].(float64)) == reqID {
					rec["kind"] = "result"
					rec["code"] = 0
					found = true
					break
				}
			}
			assertL(t, found, "did not find finish event for req %d", reqID)
			return bad
		}
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"StaleHelmDefAfterSiblingEdit", corruptFinish(id1), "Invariant Inv_TraceConforms is violated.")
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"StaleHelmDefAfterUnavailableRecovery_Bug4a", corruptFinish(id3), "Invariant Inv_TraceConforms is violated.")
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"StaleHelmDefAfterDiskModify_Bug4b", corruptFinish(id4), "Invariant Inv_TraceConforms is violated.")
	})

	t.Run("EmptyDidChangeFencesRenameAndOversizedCodeActionResolve", func(t *testing.T) {
		root := t.TempDir()
		writeURIL(t, root, ".argo-workflows-ls.yaml", "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
		wfText := strings.Join([]string{
			"apiVersion: argoproj.io/v1alpha1",
			"kind: Workflow",
			"metadata:",
			"  name: edit-trace-wf",
			"spec:",
			"  entrypoint: main",
			"  templates:",
			"    - name: main",
			"      steps:",
			"        - - name: run",
			"            template: step-a",
			"    - name: step-a",
			"      container:",
			"        image: alpine",
			"        imagePullPolcy: Always",
			"",
		}, "\n")
		_, wfURI := writeURIL(t, root, "wf.yaml", wfText)
		_, libURI := writeURIL(t, root, "lib.yaml", testLibYAML)

		renamePos := helmPosAt(t, wfText, "template: step-a", len("template: "))
		renameParams := M{
			"textDocument": M{"uri": wfURI},
			"position":     M{"line": renamePos.Line, "character": renamePos.Character},
			"newName":      "step-b",
		}
		caParams := M{
			"textDocument": M{"uri": wfURI},
			"range":        M{"start": M{"line": 0, "character": 0}, "end": M{"line": 16, "character": 0}},
			"context":      M{"only": []string{"quickfix"}},
		}

		client := startLiveLSP(t, root, map[string]string{
			wfURI:  "u1",
			libURI: "u2",
		}, true, 16, 8, 4)

		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": M{
			"textDocument": M{"uri": wfURI, "languageId": "yaml", "version": 1, "text": wfText},
		}})
		client.waitEvent("open")
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didOpen", "params": M{
			"textDocument": M{"uri": libURI, "languageId": "yaml", "version": 1, "text": testLibYAML},
		}})
		client.waitEvent("open")
		client.waitCatalogReady(root)

		// Req 1: in-flight rename raced with version-bumping empty didChange (Bug #1).
		id1 := client.sendReq("textDocument/rename", wfURI, renameParams, true)
		client.waitPaused(id1)
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument":   M{"uri": wfURI, "version": 2},
			"contentChanges": []M{},
		}})
		client.waitEvent("emptyChange")
		// Empty didChange MUST eagerly abort in-flight rename with -32801.
		isErr, code := respErrorCode(t, client.waitResp(strconv.Itoa(id1)))
		assertL(t, isErr && code == -32801, "req 1 (Bug #1): expected -32801 on in-flight rename after empty didChange, got err=%v code=%d", isErr, code)
		client.releasePaused()
		client.waitEvent("finish")

		// Req 2: fresh rename succeeds at version 2.
		id2 := client.sendReq("textDocument/rename", wfURI, renameParams, false)
		r2 := client.waitResp(strconv.Itoa(id2))
		isErr, code = respErrorCode(t, r2)
		assertL(t, !isErr && code == 0, "req 2: expected fresh rename success, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Req 3: codeAction produces quickfix token at version 2.
		id3 := client.sendReq("textDocument/codeAction", wfURI, caParams, false)
		r3 := client.waitResp(strconv.Itoa(id3))
		isErr, code = respErrorCode(t, r3)
		assertL(t, !isErr && code == 0, "req 3: expected codeAction success, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")
		var actions []struct {
			Title string           `json:"title"`
			Data  *actionTokenData `json:"data"`
		}
		okL(t, json.Unmarshal(r3.Result, &actions))
		assertL(t, len(actions) > 0 && actions[0].Data != nil, "expected quickfix token from codeAction")

		// Normal didChange at version 3: commitBuffer retains s.actions; actions.go:189 rejects stale token via docVersion/revision.
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument":   M{"uri": wfURI, "version": 3},
			"contentChanges": []M{{"text": wfText + "# edited\n"}},
		}})
		client.waitEvent("change")

		// Req 4: codeAction/resolve with version-2 token after normal edit MUST fail with -32801.
		id4 := client.sendReq("codeAction/resolve", wfURI, M{
			"title": actions[0].Title,
			"kind":  "quickfix",
			"data":  M{"token": actions[0].Data.Token},
		}, false)
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id4)))
		assertL(t, isErr && code == -32801, "req 4: expected -32801 on codeAction/resolve after normal edit, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		// Incremental oversized (>5 MiB) didChange marks wf.yaml unavailable and drops pending actions.
		oversized := strings.Repeat("a", 5*1024*1024+64)
		client.sendRaw(M{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": M{
			"textDocument": M{"uri": wfURI, "version": 4},
			"contentChanges": []M{{
				"range": M{"start": M{"line": 0, "character": 0}, "end": M{"line": 0, "character": 0}},
				"text":  oversized,
			}},
		}})
		ovEv := client.waitEvent("change")
		assertL(t, !ovEv.WholeChange && ovEv.OverBudget && ovEv.Unavailable,
			"expected incremental over-budget change event (whole=false, overBudget=true, unavailable=true), got %+v", ovEv)

		// Req 5: codeAction/resolve with stale token on unavailable buffer MUST fail with -32801.
		id5 := client.sendReq("codeAction/resolve", wfURI, M{
			"title": actions[0].Title,
			"kind":  "quickfix",
			"data":  M{"token": actions[0].Data.Token},
		}, false)
		isErr, code = respErrorCode(t, client.waitResp(strconv.Itoa(id5)))
		assertL(t, isErr && code == -32801, "req 5: expected -32801 on codeAction/resolve after incremental >5 MiB change, got err=%v code=%d", isErr, code)
		client.waitEvent("finish")

		trace := client.shutdownAndClose()
		if !hasTLA {
			return
		}

		assertTLATracePassed(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"Scheduler/EmptyDidChangeAndResolve", trace)

		// Negative control 1 (Bug #1): corrupt empty didChange epoch so it does not bump.
		badEmptyEpoch := cloneTraceRecords(trace)
		for _, rec := range badEmptyEpoch {
			if rec["op"] == "emptyChange" {
				rec["epoch"] = int(rec["epoch"].(float64)) - 1
				break
			}
		}
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"EmptyDidChangeNoEpochBump_Bug1", badEmptyEpoch, "Invariant Inv_TraceConforms is violated.")

		// Negative control 2 (Bug #1): corrupt rename finish to claim result 0 after empty didChange.
		badRename := cloneTraceRecords(trace)
		for _, rec := range badRename {
			if rec["op"] == "finish" && int(rec["id"].(float64)) == id1 {
				rec["abortedBeforeFinish"] = false
				rec["kind"] = "result"
				rec["code"] = 0
				break
			}
		}
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"StaleRenameAfterEmptyDidChange_Bug1", badRename, "Invariant Inv_TraceConforms is violated.")

		// Negative control 3: corrupt codeAction/resolve on unavailable buffer to claim result 0.
		badResolve := cloneTraceRecords(trace)
		for _, rec := range badResolve {
			if rec["op"] == "finish" && int(rec["id"].(float64)) == id5 {
				rec["kind"] = "result"
				rec["code"] = 0
				break
			}
		}
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"CodeActionResolveOnUnavailableBuffer", badResolve, "Invariant Inv_TraceConforms is violated.")

		// Negative control 4: corrupt Go post-state unavailable=false on over-budget incremental change
		// (proves non-circular pre-accept overBudget catches Go budget enforcement regressions).
		badBudget := cloneTraceRecords(trace)
		mutatedBudget := false
		for _, rec := range badBudget {
			if rec["op"] == "change" && rec["overBudget"] == true {
				rec["unavailable"] = false
				mutatedBudget = true
				break
			}
		}
		assertL(t, mutatedBudget, "expected change event with overBudget=true")
		assertTLATraceRejected(t, tc, "Trace_LSPScheduler.tla", "Trace_LSPScheduler.cfg",
			"OverBudgetIncrementalChangeNotRefused", badBudget, "Invariant Inv_TraceConforms is violated.")
	})
}

// ============================================================================
// 2. Real catalog -> NDJSON -> TLC Trace Conformance (+ Negatives)
// ============================================================================

type catalogTraceRecorder struct {
	mu          sync.Mutex
	uriMap      map[string]string
	workerNames map[shared.WorkTicket]string
	records     []map[string]any
	c           *catalog
	root        string
	targetID    string
}

func newTracedUnscannedCatalog(t *testing.T, root, cfgText string) (*catalog, *catalogRoot, session, string) {
	t.Helper()
	writeL(t, filepath.Join(root, ".argo-workflows-ls.yaml"), cfgText)
	c := testCatalogNoWorkers(t)
	header := lmust(workspace.Describe(context.Background(), root, "", nil))
	r := &catalogRoot{
		header:   header,
		identity: catalogIdentity(header, ""),
		done:     false,
		epoch:    1,
		scanEpoch: 0,
		priority: map[string]bool{},
	}
	c.roots[root] = r
	emptySnap, err := source.New(source.URI(uriL(t, filepath.Join(root, "a.yaml"))), 0, "")
	okL(t, err)
	sel, err := workspace.OpenDocument(header, emptySnap, "")
	okL(t, err)
	s := session{
		catalog:        c,
		roots:          []string{root},
		initialized:    true,
		versionedEdits: true,
		buffers:        map[string]buffer{},
		pending:        map[string]bool{},
		actions:        map[string]pendingAction{},
		out:            io.Discard,
		log:            io.Discard,
	}
	return c, r, s, sel.Target.ID
}

func (r *catalogTraceRecorder) appendRecord(m map[string]any) {
	r.mu.Lock()
	r.records = append(r.records, m)
	r.mu.Unlock()
}

func (r *catalogTraceRecorder) snapshotRecords() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneTraceRecords(r.records)
}

func (r *catalogTraceRecorder) appendHookEvent(ev catalogTraceEvent) {
	m := map[string]any{"op": ev.Op}
	if ev.URI != "" {
		if alias := r.uriMap[string(ev.URI)]; alias != "" {
			m["uri"] = alias
		} else {
			return
		}
	}
	if ev.Worker != "" {
		m["worker"] = ev.Worker
	}
	switch ev.Op {
	case "workerDiskIO":
	case "symStart":
		m["end"] = ev.End
	case "symPage":
		m["ok"] = ev.OK
	case "symFinish":
		m["ok"] = ev.OK
		aliases := make([]string, 0, len(ev.MatchURIs))
		for _, u := range ev.MatchURIs {
			if alias := r.uriMap[u]; alias != "" {
				aliases = append(aliases, alias)
			}
		}
		slices.Sort(aliases)
		m["matchURIs"] = aliases
	default:
		if ev.Op == "openBuffer" || ev.Op == "changeBuffer" {
			content := 1
			if strings.Contains(ev.Text, "needle") {
				content = 2
			}
			m["content"] = content
		}
		m["known"] = ev.Known
		m["unknown"] = ev.Unknown
		m["pending"] = ev.Pending
		m["members"] = ev.Members
		m["unreadyTarget"] = ev.UnreadyTarget
		m["unreadyNoTarget"] = ev.UnreadyNoTarget
		m["scopeReady"] = ev.ScopeReady
		m["queryFilesLen"] = ev.QueryFilesLen
	}
	r.records = append(r.records, m)
}

func (r *catalogTraceRecorder) popAs(t *testing.T, worker string) shared.WorkTicket {
	t.Helper()
	job, ok := r.c.popNext(worker)
	assertL(t, ok, "expected queued catalog work for %s", worker)
	return job
}

func TestTLATraceCatalogConformance(t *testing.T) {
	tc, hasTLA := resolveTLAToolchain(t)

	nonMatchYAML := testLibYAML
	matchYAML := strings.Replace(testLibYAML, "name: work", "name: needle-work", 1)

	t.Run("RetiredWorkerRecreateAndMultiPassDiscovery", func(t *testing.T) {
		root := t.TempDir()
		u1Path, u1URI := writeURIL(t, root, "a.yaml", nonMatchYAML)
		u2URI := uriL(t, filepath.Join(root, "b.yaml"))
		c, r, _, targetID := newTracedUnscannedCatalog(t, root, testCfgClosed)

		rec := &catalogTraceRecorder{
			uriMap:      map[string]string{u1URI: "u1", u2URI: "u2"},
			workerNames: map[shared.WorkTicket]string{},
			c:           c,
			root:        root,
			targetID:    targetID,
			records: []map[string]any{{
				"op":          "init",
				"uris":        []string{"u1", "u2"},
				"workers":     []string{"w1", "w2"},
				"targetID":    targetID,
				"maxEpoch":    8,
				"maxStamp":    16,
				"maxSerial":   32,
				"diskPresent": []string{"u1"},
				"matchInit":   []string{},
			}},
		}
		w1Done := make(chan struct{})
		w1Paused := make(chan struct{})
		w1Release := make(chan struct{})
		c.traceHook = &catalogTraceHook{
			targetID:    targetID,
			symPageSize: 1,
			onPop: func(job shared.WorkTicket, worker string) {
				rec.mu.Lock()
				rec.workerNames[job] = worker
				rec.mu.Unlock()
			},
			workerName: func(job shared.WorkTicket) string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return rec.workerNames[job]
			},
			onEvent: func(ev catalogTraceEvent) {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				rec.appendHookEvent(ev)
			},
			beforeComplete: func(job shared.WorkTicket) {
				rec.mu.Lock()
				w := rec.workerNames[job]
				rec.mu.Unlock()
				if w == "w1" {
					close(w1Paused)
					<-w1Release
				}
			},
		}

		// 1. Pass 1 discovery observes u1 (known=1, unknown=1, pending=1, unreadyNoTarget=1).
		_ = c.discoverRoot(r)

		// 2. Worker w1 pops u1 (via catalog.popNext hook) and runs real c.process(w1Job), pausing before c.complete.
		w1Job := rec.popAs(t, "w1")
		assertL(t, string(w1Job.URI) == u1URI, "expected w1 to pop u1")
		go func() {
			defer close(w1Done)
			c.process(w1Job)
		}()
		<-w1Paused

		// 3. Delete u1 on disk and handle watcher delete (hook emitted inside catalog.diskEvent).
		okL(t, os.Remove(u1Path))
		rec.appendRecord(map[string]any{"op": "diskToggleDelete", "uri": "u1", "present": false})
		c.locked(func() { c.diskEvent(source.URI(u1URI), true) })

		// 4. Finish pass 1 after watcherDelete (r.pending=0 -> r.reported=true), then recreate u1
		//    and trigger pass 2 discovery BEFORE retired w1 completes.
		c.locked(func() { c.finishPass(r) })
		writeL(t, u1Path, nonMatchYAML)
		rec.appendRecord(map[string]any{"op": "diskToggleDelete", "uri": "u1", "present": true})
		c.locked(func() {
			r.nextPass = time.Now().Add(-time.Second)
		})
		_ = c.discoverRoot(r)

		// 5. Release retired w1 so real c.complete(w1Job) promotes deferred rerun; w2 pops and indexes u1.
		close(w1Release)
		<-w1Done
		w2Job := rec.popAs(t, "w2")
		assertL(t, string(w2Job.URI) == u1URI, "expected w2 to pop rerun for u1")
		c.process(w2Job)
		c.locked(func() { c.finishPass(r) })
		assertL(t, c.scopeReady(root, targetID), "expected scope ready after retired worker rerun completed")

		trace := rec.snapshotRecords()
		if !hasTLA {
			return
		}
		assertTLATracePassed(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"Catalog/RetiredWorkerRecreateMultiPass", trace)

		// Negative control: corrupt unreadyNoTarget to 0 on discoverObserve (old NoTarget accounting bug).
		badNoTarget := cloneTraceRecords(trace)
		mutated := false
		for _, step := range badNoTarget {
			if step["op"] == "discoverObserve" && int(step["unreadyNoTarget"].(float64)) == 1 {
				step["unreadyNoTarget"] = 0
				mutated = true
				break
			}
		}
		assertL(t, mutated, "expected discoverObserve step with unreadyNoTarget=1")
		assertTLATraceRejected(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"NoTargetReadinessAccountingBug", badNoTarget, "Invariant Inv_TraceConforms is violated.")
	})

	t.Run("WorkspaceSymbolsPaginationAddFileAndNonMatchingToMatching", func(t *testing.T) {
		root := t.TempDir()
		_, u1URI := writeURIL(t, root, "a.yaml", nonMatchYAML)
		u2Path := filepath.Join(root, "b.yaml")
		u2URI := uriL(t, u2Path)
		c, r, s, targetID := newTracedUnscannedCatalog(t, root, testCfgClosed)

		rec := &catalogTraceRecorder{
			uriMap:      map[string]string{u1URI: "u1", u2URI: "u2"},
			workerNames: map[shared.WorkTicket]string{},
			c:           c,
			root:        root,
			targetID:    targetID,
			records: []map[string]any{{
				"op":          "init",
				"uris":        []string{"u1", "u2"},
				"workers":     []string{"w1", "w2"},
				"targetID":    targetID,
				"maxEpoch":    8,
				"maxStamp":    16,
				"maxSerial":   32,
				"diskPresent": []string{"u1"},
				"matchInit":   []string{},
			}},
		}
		var afterPage func(next int)
		c.traceHook = &catalogTraceHook{
			targetID:    targetID,
			symPageSize: 1,
			onPop: func(job shared.WorkTicket, worker string) {
				rec.mu.Lock()
				rec.workerNames[job] = worker
				rec.mu.Unlock()
			},
			workerName: func(job shared.WorkTicket) string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return rec.workerNames[job]
			},
			onEvent: func(ev catalogTraceEvent) {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				rec.appendHookEvent(ev)
			},
			afterSymPage: func(next int) {
				if afterPage != nil {
					afterPage(next)
				}
			},
		}

		// 1. Discover and index u1 (non-matching symbol "work").
		_ = c.discoverRoot(r)
		j1 := rec.popAs(t, "w1")
		c.process(j1)
		c.locked(func() { c.finishPass(r) })

		// 2. Bug #5a: workspaceSymbols scans page 1 (u1, 0 matches), then u2 is added via openBuffer
		//    (hook emitted inside catalog.syncInputs) before symFinish -> MUST return ErrQueryChanged!
		openedU2 := false
		afterPage = func(next int) {
			if !openedU2 && next == 1 {
				openedU2 = true
				openDocL(t, &s, u2URI, matchYAML)
			}
		}
		_, _, symErr := c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		assertL(t, errors.Is(symErr, index.ErrQueryChanged), "Bug #5a: expected ErrQueryChanged after addFile during pagination, got %v", symErr)
		afterPage = nil

		// 3. Index u2 (matching symbol "needle-work") and run a clean two-page workspaceSymbols query.
		j2 := rec.popAs(t, "w2")
		c.process(j2)
		items, proofs, symErr := c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		okL(t, symErr)
		assertL(t, len(items) == 1 && items[0].Location.URI == u2URI, "expected single match on u2, got %+v", items)
		assertL(t, c.valid(proofs), "expected valid proofs after clean paged query")

		// 4. Bug #5b: start paged workspaceSymbols across [u1, u2]; after page 1 scans non-matching u1,
		//    open & mutate u1 to matching content before page 2 -> page 2 MUST return ErrQueryChanged!
		mutatedU1 := false
		afterPage = func(next int) {
			if !mutatedU1 && next == 1 {
				mutatedU1 = true
				openDocL(t, &s, u1URI, matchYAML)
			}
		}
		_, _, symErr = c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		assertL(t, errors.Is(symErr, index.ErrQueryChanged), "Bug #5b: expected ErrQueryChanged after non-matching file mutated mid-page, got %v", symErr)
		afterPage = nil

		trace := rec.snapshotRecords()
		if !hasTLA {
			return
		}
		assertTLATracePassed(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"Catalog/WorkspaceSymbolsPagination", trace)

		// Negative control 1 (Bug #5a): corrupt symFinish after concurrent addFile to claim ok=true.
		badAddFile := cloneTraceRecords(trace)
		mut := false
		for _, step := range badAddFile {
			if step["op"] == "symFinish" && step["ok"] == false {
				step["ok"] = true
				mut = true
				break
			}
		}
		assertL(t, mut, "expected symFinish with ok=false after addFile")
		assertTLATraceRejected(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"WorkspaceSymbolsAllowsAddFile_Bug5a", badAddFile, "Invariant Inv_TraceConforms is violated.")

		// Negative control 2 (Bug #5b): corrupt symPage after concurrent non-matching->matching edit to claim ok=true.
		badMutate := cloneTraceRecords(trace)
		mut = false
		for _, step := range badMutate {
			if step["op"] == "symPage" && step["ok"] == false {
				step["ok"] = true
				mut = true
				break
			}
		}
		assertL(t, mut, "expected symPage with ok=false after non-matching->matching mutation")
		assertTLATraceRejected(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"WorkspaceSymbolsAllowsMidPageMutation_Bug5b", badMutate, "Invariant Inv_TraceConforms is violated.")
	})

	t.Run("LiveWorkerLoopDiscoveryOpenChangeCloseAndSymbols", func(t *testing.T) {
		root := t.TempDir()
		_, u1URI := writeURIL(t, root, "a.yaml", nonMatchYAML)
		_, u2URI := writeURIL(t, root, "b.yaml", matchYAML)
		c, r, s, targetID := newTracedUnscannedCatalog(t, root, testCfgClosed)
		r.checked = time.Now()

		rec := &catalogTraceRecorder{
			uriMap:      map[string]string{u1URI: "u1", u2URI: "u2"},
			workerNames: map[shared.WorkTicket]string{},
			c:           c,
			root:        root,
			targetID:    targetID,
			records: []map[string]any{{
				"op":          "init",
				"uris":        []string{"u1", "u2"},
				"workers":     []string{"w1", "w2"},
				"targetID":    targetID,
				"maxEpoch":    8,
				"maxStamp":    16,
				"maxSerial":   32,
				"diskPresent": []string{"u1", "u2"},
				"matchInit":   []string{"u2"},
			}},
		}
		c.traceHook = &catalogTraceHook{
			workers:     2,
			targetID:    targetID,
			symPageSize: 1,
			onPop: func(job shared.WorkTicket, worker string) {
				rec.mu.Lock()
				rec.workerNames[job] = worker
				rec.mu.Unlock()
			},
			workerName: func(job shared.WorkTicket) string {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				return rec.workerNames[job]
			},
			onEvent: func(ev catalogTraceEvent) {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				rec.appendHookEvent(ev)
			},
		}

		// Launch real catalog.discover() and 2 live catalog.worker() goroutines.
		okL(t, c.Start(context.Background()))
		closed := false
		closeCatalog := func() {
			if !closed {
				closed = true
				okL(t, c.Close(timeoutL(t)))
			}
		}
		t.Cleanup(closeCatalog)

		waitSettled := func() {
			t.Helper()
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				settled := false
				c.locked(func() {
					rr := c.roots[root]
					settled = rr != nil && rr.reported && rr.pending == 0 && c.scopeReadyLocked(rr, targetID)
				})
				if settled {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for live catalog workers to settle")
		}

		// 1. Live discover() + live worker() goroutines index both u1 and u2 from disk.
		waitSettled()
		items, proofs, symErr := c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		okL(t, symErr)
		assertL(t, len(items) == 1 && items[0].Location.URI == u2URI && c.valid(proofs),
			"expected live workers to index u2 match, got %+v", items)

		// 2. Open u1 with matching content -> live worker() wakes via queue.Wake() and indexes overlay.
		openDocL(t, &s, u1URI, matchYAML)
		waitSettled()
		items, proofs, symErr = c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		okL(t, symErr)
		assertL(t, len(items) == 2 && c.valid(proofs),
			"expected live workers to index opened u1 match alongside u2, got %+v", items)

		// 3. Change u1 back to non-matching content -> live worker() re-indexes overlay.
		acceptL(t, &s, "textDocument/didChange", M{
			"textDocument":   M{"uri": u1URI, "version": 2},
			"contentChanges": []M{{"text": nonMatchYAML}},
		})
		waitSettled()
		items, proofs, symErr = c.workspaceSymbols(timeoutL(t), "needle", workspaceSymbolWorkLimit)
		okL(t, symErr)
		assertL(t, len(items) == 1 && items[0].Location.URI == u2URI && c.valid(proofs),
			"expected live workers to drop u1 match after didChange, got %+v", items)

		// 4. Close u1 -> live worker() falls back to disk content and settles cleanly.
		acceptL(t, &s, "textDocument/didClose", M{"textDocument": M{"uri": u1URI}})
		waitSettled()

		// Join all live worker/discover goroutines before snapshotting trace.
		closeCatalog()

		trace := rec.snapshotRecords()
		assertL(t, len(trace) >= 20, "expected full live worker trace, got only %d steps", len(trace))
		if !hasTLA {
			return
		}
		assertTLATracePassed(t, tc, "Trace_LSPCatalog.tla", "Trace_LSPCatalog.cfg",
			"Catalog/LiveWorkerLoop", trace)
	})
}

func mustSnap(t *testing.T, c *catalog, uri string) source.Snapshot {
	t.Helper()
	snap, ok := c.documents.Snapshot(source.URI(uri))
	assertL(t, ok, "expected open snapshot for %s", uri)
	return snap
}

// ============================================================================
// 3. Targeted Behavioral Regression Tests Derived from TLC Counterexamples
// ============================================================================

func TestTLACatalogDiscoverRecreateWhileRetiredWorkerRunning(t *testing.T) {
	c, root, _ := newReadyCatalog(t, testCfgClosed)
	p, uri := writeURIL(t, root, "a.yaml", testLibYAML)
	u := source.URI(uri)

	c.locked(func() { c.diskEvent(u, false) })
	retiredJob := popJob(t, c)
	assertL(t, retiredJob.URI == u, "expected popped job for %s, got %s", u, retiredJob.URI)

	okL(t, os.Remove(p))
	c.locked(func() { c.diskEvent(u, true) })
	c.locked(func() {
		assertL(t, c.files[u] == nil, "expected file removed from c.files")
		assertL(t, c.queue.Pending(u), "expected retired worker to keep queue.Pending(u) true")
	})

	writeL(t, p, testLibYAML)
	r := c.roots[root]
	c.locked(func() {
		r.done = false
		r.scanEpoch = 0
		r.reported = false
	})
	_ = c.discoverRoot(r)

	c.locked(func() {
		f := c.files[u]
		assertL(t, f != nil, "expected recreated file in c.files")
		assertL(t, r.known == len(c.files), "readiness known=%d != len(c.files)=%d", r.known, len(c.files))
		assertL(t, r.unknown == 1, "readiness unknown=%d, want 1", r.unknown)
		assertL(t, r.unready[""] == 1, "readiness unready[NoTarget]=%d, want 1", r.unready[""])
		assertL(t, c.queue.Waiting(u), "expected recreated file queued for rerun while retired worker is active")
	})

	c.complete(retiredJob)
	drainCatalog(t, c)
	c.locked(func() {
		f := c.files[u]
		assertL(t, f != nil && f.target.ID != "", "recreated file stranded without target: %+v", f)
		assertL(t, r.unknown == 0, "expected unknown=0 after drain, got %d", r.unknown)
		assertL(t, r.unready[""] == 0, "expected unready[NoTarget]=0 after drain, got %d", r.unready[""])
		assertL(t, c.scopeReadyLocked(r, f.target.ID), "expected scope ready after drain")
	})
}

func TestTLACatalogDocumentsForKeysFallbackBufferFence(t *testing.T) {
	c, root, s := newReadyCatalog(t, "schemaVersion: 1\ntargetVersion: '3.6.0'\n")
	wtV1 := testLibYAML
	wtV2 := "\n\n" + testLibYAML
	wfText := strings.Join([]string{
		"apiVersion: argoproj.io/v1alpha1",
		"kind: Workflow",
		"metadata:",
		"  name: caller-wf",
		"  namespace: argo",
		"spec:",
		"  entrypoint: main",
		"  templates:",
		"    - name: main",
		"      steps:",
		"        - - name: call",
		"            templateRef:",
		"              name: library",
		"              template: work",
		"",
	}, "\n")
	_, wtURI := writeURIL(t, root, "lib.yaml", wtV1)
	_, wfURI := writeURIL(t, root, "wf.yaml", wfText)

	openDocL(t, &s, wtURI, wtV1)
	openDocL(t, &s, wfURI, wfText)

	header := c.roots[root].header
	c.locked(func() { c.roots[root].problem = "configuration pending" })

	clonedBufs := maps.Clone(s.buffers)
	callerDoc, err := s.bufferDocument(wfURI)
	okL(t, err)

	acceptL(t, &s, "textDocument/didChange", M{
		"textDocument":   M{"uri": wtURI, "version": 2},
		"contentChanges": []M{{"text": wtV2}},
	})

	docs, proofs, err := c.helmExternalDocuments(timeoutL(t), root, "", s.roots, header, callerDoc, clonedBufs, nil)
	okL(t, err)
	assertL(t, len(docs) == 1, "expected 1 fallback open document, got %d", len(docs))
	assertL(t, !s.proofsValid(proofs), "expected fallback buffer proof to reject stale open buffer after concurrent didChange")
}
