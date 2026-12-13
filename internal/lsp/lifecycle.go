package lsp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/applog"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
)

// Lifecycle defines explicit startup and teardown phases for LSP server subsystems.
type Lifecycle interface {
	Name() string
	Start(ctx context.Context) error
	Close(ctx context.Context) error
}

// lifecycleManager starts registered components in order (rolling back on error)
// and closes them in reverse order with slow-operation monitoring.
type lifecycleManager struct {
	components []Lifecycle
	started    []Lifecycle
	logger     *slog.Logger
	monitor    *worktrace.Monitor
}

func newLifecycleManager(logger *slog.Logger, monitor *worktrace.Monitor, components ...Lifecycle) *lifecycleManager {
	if logger == nil {
		logger = applog.Discard()
	}
	return &lifecycleManager{
		components: components,
		logger:     logger,
		monitor:    monitor,
	}
}

func (m *lifecycleManager) Start(ctx context.Context) error {
	for _, comp := range m.components {
		stop := m.monitor.Start(ctx, "start:"+comp.Name())
		m.logger.Debug("starting component", "component", comp.Name())
		err := comp.Start(ctx)
		stop()
		if err != nil {
			m.logger.Error("component start failed", "component", comp.Name(), "error", err)
			_ = m.Close(ctx)
			return fmt.Errorf("start %s: %w", comp.Name(), err)
		}
		m.started = append(m.started, comp)
	}
	return nil
}

func (m *lifecycleManager) Close(ctx context.Context) error {
	var errs []error
	for i := len(m.started) - 1; i >= 0; i-- {
		comp := m.started[i]
		stop := m.monitor.Start(ctx, "close:"+comp.Name())
		m.logger.Debug("closing component", "component", comp.Name())
		err := comp.Close(ctx)
		stop()
		if err != nil {
			m.logger.Warn("component close error", "component", comp.Name(), "error", err)
			errs = append(errs, fmt.Errorf("close %s: %w", comp.Name(), err))
		}
	}
	m.started = nil
	return errors.Join(errs...)
}

func (c *catalog) Name() string { return "catalog" }

func (c *catalog) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return nil
	}
	c.started = true
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.discover()
	}()
	workers := max(2, min(8, runtime.GOMAXPROCS(0)))
	if c.traceHook != nil && c.traceHook.workers > 0 {
		workers = c.traceHook.workers
	}
	for i := range workers {
		workerName := fmt.Sprintf("w%d", i+1)
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.workerLoop(workerName)
		}()
	}
	return nil
}

func (c *catalog) Close(ctx context.Context) error {
	c.cancel()
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
