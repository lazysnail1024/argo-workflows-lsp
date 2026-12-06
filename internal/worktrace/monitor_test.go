package worktrace

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
)

func TestMonitorNilAndFastPath(t *testing.T) {
	if m := NewMonitor(0, nil, nil); m != nil {
		t.Fatalf("expected nil monitor for zero threshold, got %v", m)
	}
	var nilMon *Monitor
	stopNil := nilMon.Start(context.Background(), "noop")
	stopNil()

	var logBuf, traceBuf bytes.Buffer
	tracer, doneTrace := NewEnabled(&traceBuf)
	defer doneTrace()
	var slowCalls atomic.Int32
	mon := NewMonitor(200*time.Millisecond, applog.New(&logBuf, applog.LevelWarn), tracer).WithSlowHook(func(string, time.Duration) {
		slowCalls.Add(1)
	})
	stop := mon.Start(context.Background(), "fast-op")
	stop()
	stop() // idempotent

	if slowCalls.Load() != 0 {
		t.Fatalf("fast operation triggered slow hook %d times", slowCalls.Load())
	}
	if logBuf.Len() != 0 || traceBuf.Len() != 0 {
		t.Fatalf("fast operation emitted output: log=%q trace=%q", logBuf.String(), traceBuf.String())
	}
}

func TestMonitorSlowOperationEmitsLogsHookAndTrace(t *testing.T) {
	var logBuf, traceBuf bytes.Buffer
	tracer, doneTrace := NewEnabled(&traceBuf)
	defer doneTrace()

	var hookName string
	var hookElapsed time.Duration
	var hookCalls atomic.Int32
	mon := NewMonitor(15*time.Millisecond, applog.New(&logBuf, applog.LevelWarn), tracer).WithSlowHook(func(name string, elapsed time.Duration) {
		hookName = name
		hookElapsed = elapsed
		hookCalls.Add(1)
	})

	stop := mon.Start(context.Background(), "slow-request")
	time.Sleep(50 * time.Millisecond)
	stop()
	stop() // idempotent

	if hookCalls.Load() != 1 || hookName != "slow-request" || hookElapsed < 15*time.Millisecond {
		t.Fatalf("unexpected hook call: calls=%d name=%q elapsed=%v", hookCalls.Load(), hookName, hookElapsed)
	}
	logs := logBuf.String()
	detectedIdx := strings.Index(logs, "slow operation detected")
	finishedIdx := strings.Index(logs, "slow operation finished")
	if detectedIdx < 0 || finishedIdx < 0 || detectedIdx >= finishedIdx {
		t.Fatalf("expected detected before finished in logs: %q", logs)
	}

	lines := strings.Split(strings.TrimSpace(traceBuf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 trace events (slow + slow-finish), got %d: %q", len(lines), traceBuf.String())
	}
	var ev0, ev1 map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &ev0); err != nil {
		t.Fatalf("unmarshal event 0: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &ev1); err != nil {
		t.Fatalf("unmarshal event 1: %v", err)
	}
	if ev0["event"] != "slow" || ev0["operation"] != "slow-request" || ev1["event"] != "slow-finish" || ev1["operation"] != "slow-request" {
		t.Fatalf("unexpected trace events: ev0=%v ev1=%v", ev0, ev1)
	}
}

func TestMonitorConcurrentStartStopRace(t *testing.T) {
	var logBuf, traceBuf bytes.Buffer
	tracer, doneTrace := NewEnabled(&traceBuf)
	defer doneTrace()

	mon := NewMonitor(5*time.Millisecond, applog.New(&logBuf, applog.LevelWarn), tracer)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop := mon.Start(context.Background(), "concurrent-op")
			time.Sleep(6 * time.Millisecond)
			stop()
		}()
	}
	wg.Wait()
}
