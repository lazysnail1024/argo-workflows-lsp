package applog

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestParseLevelAndString(t *testing.T) {
	cases := []struct {
		raw  string
		want Level
		str  string
	}{
		{"", LevelOff, "off"},
		{"off", LevelOff, "off"},
		{"NONE", LevelOff, "off"},
		{" disabled ", LevelOff, "off"},
		{"error", LevelError, "error"},
		{"warn", LevelWarn, "warn"},
		{"WARNING", LevelWarn, "warn"},
		{"info", LevelInfo, "info"},
		{"debug", LevelDebug, "debug"},
	}
	for _, tc := range cases {
		got, err := ParseLevel(tc.raw)
		if err != nil {
			t.Fatalf("ParseLevel(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want || got.String() != tc.str {
			t.Fatalf("ParseLevel(%q) = (%v, %q), want (%v, %q)", tc.raw, got, got.String(), tc.want, tc.str)
		}
	}
	if _, err := ParseLevel("verbose"); err == nil {
		t.Fatal("ParseLevel(\"verbose\") expected error, got nil")
	}
}

func TestLevelOffWritesZeroBytes(t *testing.T) {
	var buf bytes.Buffer
	logger := New(&buf, LevelOff)
	if logger != Discard() {
		t.Fatal("expected LevelOff logger to be shared Discard logger")
	}
	logger.Error("should not be emitted", "k", "v")
	if buf.Len() != 0 {
		t.Fatalf("LevelOff emitted %d bytes: %q", buf.Len(), buf.String())
	}
	if New(nil, LevelDebug) != Discard() {
		t.Fatal("expected nil writer to return Discard logger")
	}
}

func TestLevelFilteringAndContextAttributes(t *testing.T) {
	if FromContext(context.Background()) != Discard() {
		t.Fatal("expected default context logger to be Discard")
	}
	var buf bytes.Buffer
	ctx := WithLogger(context.Background(), New(&buf, LevelWarn))
	ctx = With(ctx, "component", "lsp")

	log := FromContext(ctx)
	log.Debug("hidden debug")
	log.Info("hidden info")
	log.Warn("visible warn", "code", 42)
	log.Error("visible error")

	out := buf.String()
	if strings.Contains(out, "hidden") {
		t.Fatalf("unexpected lower-level output: %q", out)
	}
	if !strings.Contains(out, "visible warn") || !strings.Contains(out, "component=lsp") || !strings.Contains(out, "code=42") {
		t.Fatalf("missing warn attributes: %q", out)
	}
	if !strings.Contains(out, "visible error") {
		t.Fatalf("missing error output: %q", out)
	}
}

func TestFromEnv(t *testing.T) {
	var buf bytes.Buffer
	t.Setenv(EnvLogLevel, "info")
	FromEnv(&buf).Info("hello env")
	if !strings.Contains(buf.String(), "hello env") {
		t.Fatalf("expected env logger output, got %q", buf.String())
	}

	buf.Reset()
	t.Setenv(EnvLogLevel, "invalid-level")
	if FromEnv(&buf) != Discard() {
		t.Fatal("expected invalid env log level to fall back to Discard")
	}
}
