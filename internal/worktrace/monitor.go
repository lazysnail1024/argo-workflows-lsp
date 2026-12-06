package worktrace

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
)

// Monitor watches long-running operations (startup, shutdown, requests) and
// logs or emits trace warnings whenever an operation exceeds its threshold.
type Monitor struct {
	threshold time.Duration
	logger    *slog.Logger
	tracer    *Tracer
	onSlow    func(name string, elapsed time.Duration)
}

// NewMonitor constructs a slow-operation watchdog. A non-positive threshold disables monitoring.
func NewMonitor(threshold time.Duration, logger *slog.Logger, tracer *Tracer) *Monitor {
	if threshold <= 0 {
		return nil
	}
	if logger == nil {
		logger = applog.Discard()
	}
	return &Monitor{
		threshold: threshold,
		logger:    logger,
		tracer:    tracer,
	}
}

// WithSlowHook registers an optional callback invoked when an operation exceeds threshold.
func (m *Monitor) WithSlowHook(fn func(name string, elapsed time.Duration)) *Monitor {
	if m != nil {
		m.onSlow = fn
	}
	return m
}

// Start begins watching an operation and returns a stop function that must be called on completion.
func (m *Monitor) Start(ctx context.Context, name string) func() {
	if m == nil || m.threshold <= 0 {
		return func() {}
	}
	started := time.Now()
	logger := m.logger
	if ctxLogger := applog.FromContext(ctx); ctxLogger != applog.Discard() {
		logger = ctxLogger
	}
	var mu sync.Mutex
	var stopped, slowed bool
	var firedDone chan struct{}
	timer := time.AfterFunc(m.threshold, func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		slowed = true
		done := make(chan struct{})
		firedDone = done
		mu.Unlock()
		defer close(done)
		elapsed := time.Since(started)
		logger.Warn("slow operation detected", "operation", name, "elapsed", elapsed.Round(time.Millisecond).String(), "threshold", m.threshold.String())
		if m.tracer != nil {
			m.emitEvent("slow", name, elapsed)
		}
		if m.onSlow != nil {
			m.onSlow(name, elapsed)
		}
	})
	var once sync.Once
	return func() {
		once.Do(func() {
			timer.Stop()
			mu.Lock()
			stopped = true
			wasSlow := slowed
			done := firedDone
			mu.Unlock()
			if done != nil {
				<-done
			}
			if wasSlow {
				elapsed := time.Since(started)
				logger.Warn("slow operation finished", "operation", name, "elapsed", elapsed.Round(time.Millisecond).String())
				if m.tracer != nil {
					m.emitEvent("slow-finish", name, elapsed)
				}
			}
		})
	}
}

func (m *Monitor) emitEvent(event, name string, elapsed time.Duration) {
	payload := map[string]any{
		"phase":                "work",
		"origin":               "monitor",
		"sequence":             m.tracer.sequence.Add(1),
		"event":                event,
		"operation":            name,
		"elapsedNanoseconds":   elapsed.Nanoseconds(),
		"thresholdNanoseconds": m.threshold.Nanoseconds(),
	}
	if data, err := json.Marshal(payload); err == nil {
		_, _ = m.tracer.w.Write(append(data, '\n'))
	}
}
