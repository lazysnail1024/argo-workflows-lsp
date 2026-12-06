//go:build cgo && !purego

package buildinfo

const (
	// ParserBackend identifies the active YAML CST parser backend compiled into this binary.
	ParserBackend = "treesitter-cgo"
	// CGOEnabled reports whether the CGO tree-sitter parser path is active.
	CGOEnabled = true
)
