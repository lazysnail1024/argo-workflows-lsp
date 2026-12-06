package buildinfo

import (
	"strings"
	"testing"
)

func TestBuildInfoMetadata(t *testing.T) {
	if !strings.HasPrefix(GoVersion(), "go") {
		t.Fatalf("unexpected GoVersion: %q", GoVersion())
	}
	if BuildTags() == nil {
		t.Fatal("BuildTags must return a non-nil slice so JSON encodes [] instead of null")
	}
	if CGOEnabled {
		if ParserBackend != "treesitter-cgo" {
			t.Fatalf("CGOEnabled=true but ParserBackend=%q", ParserBackend)
		}
	} else {
		if ParserBackend != "purego" {
			t.Fatalf("CGOEnabled=false but ParserBackend=%q", ParserBackend)
		}
	}
}
