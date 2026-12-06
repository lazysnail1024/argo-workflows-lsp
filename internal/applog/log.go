// Package applog provides context-scoped structured logging built on log/slog.
package applog

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Level controls structured diagnostic logging verbosity.
type Level int

const (
	LevelOff Level = iota
	LevelError
	LevelWarn
	LevelInfo
	LevelDebug
)

const EnvLogLevel = "ARGO_WORKFLOWS_LS_LOG_LEVEL"

type ctxKey struct{}

var discardLogger = slog.New(slog.DiscardHandler)

// ParseLevel parses a case-insensitive log level name.
func ParseLevel(raw string) (Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off", "none", "disabled":
		return LevelOff, nil
	case "error":
		return LevelError, nil
	case "warn", "warning":
		return LevelWarn, nil
	case "info":
		return LevelInfo, nil
	case "debug":
		return LevelDebug, nil
	default:
		return LevelOff, fmt.Errorf("unsupported log level %q (expected off, error, warn, info, or debug)", raw)
	}
}

// String returns the canonical lowercase name of l.
func (l Level) String() string {
	switch l {
	case LevelError:
		return "error"
	case LevelWarn:
		return "warn"
	case LevelInfo:
		return "info"
	case LevelDebug:
		return "debug"
	default:
		return "off"
	}
}

// New creates a structured logger writing to w at level, or a zero-cost discard logger when LevelOff.
func New(w io.Writer, level Level) *slog.Logger {
	if level == LevelOff || w == nil {
		return discardLogger
	}
	var sl slog.Level
	switch level {
	case LevelDebug:
		sl = slog.LevelDebug
	case LevelInfo:
		sl = slog.LevelInfo
	case LevelWarn:
		sl = slog.LevelWarn
	default:
		sl = slog.LevelError
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: sl}))
}

// FromEnv constructs a logger from ARGO_WORKFLOWS_LS_LOG_LEVEL (defaulting to off on empty or invalid values).
func FromEnv(w io.Writer) *slog.Logger {
	level, err := ParseLevel(os.Getenv(EnvLogLevel))
	if err != nil {
		return discardLogger
	}
	return New(w, level)
}

// Discard returns a shared no-op logger.
func Discard() *slog.Logger { return discardLogger }

// WithLogger attaches logger to ctx.
func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = discardLogger
	}
	return context.WithValue(ctx, ctxKey{}, logger)
}

// FromContext returns the logger bound to ctx, or a no-op logger if none is set.
func FromContext(ctx context.Context) *slog.Logger {
	if ctx != nil {
		if l, ok := ctx.Value(ctxKey{}).(*slog.Logger); ok && l != nil {
			return l
		}
	}
	return discardLogger
}

// With derives a child context whose logger includes the given slog attributes.
func With(ctx context.Context, args ...any) context.Context {
	l := FromContext(ctx)
	if l == discardLogger || len(args) == 0 {
		return ctx
	}
	return WithLogger(ctx, l.With(args...))
}
