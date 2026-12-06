//go:build !cgo || purego

package buildinfo

const (
	// ParserBackend identifies the active YAML CST parser backend compiled into this binary.
	ParserBackend = "purego"
	// CGOEnabled reports whether the CGO tree-sitter parser path is active.
	CGOEnabled = false
)
