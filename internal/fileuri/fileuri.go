// Package fileuri translates local absolute paths and LSP file URIs on the host OS.
package fileuri

import (
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
)

func FromPath(name string) (string, error) {
	if !filepath.IsAbs(name) || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("file path must be absolute and contain no NUL bytes")
	}
	path := filepath.ToSlash(filepath.Clean(name))
	if runtime.GOOS == "windows" {
		if !drivePath(path) {
			return "", fmt.Errorf("only local Windows drive paths are supported; UNC and device paths are unsupported")
		}
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String(), nil
}
func Path(raw string) (string, error) {
	uri, err := url.Parse(raw)
	if err != nil || uri.Scheme != "file" || uri.Opaque != "" || uri.User != nil || uri.Host != "" && uri.Host != "localhost" || uri.RawQuery != "" || uri.ForceQuery || uri.Fragment != "" {
		return "", fmt.Errorf("only local file URIs without query or fragment are supported")
	}
	path := uri.Path
	if strings.ContainsRune(path, '\x00') {
		return "", fmt.Errorf("file URI must contain no NUL bytes")
	}
	if runtime.GOOS == "windows" {
		if !strings.HasPrefix(path, "/") || !drivePath(path[1:]) || strings.Contains(path, "\\") {
			return "", fmt.Errorf("Windows file URI must contain a local absolute drive path; UNC and device paths are unsupported")
		}
		path = path[1:]
	}
	if name := filepath.Clean(filepath.FromSlash(path)); !filepath.IsAbs(name) {
		return "", fmt.Errorf("file URI must be absolute")
	} else {
		return name, nil
	}
}
func drivePath(p string) bool {
	return len(p) >= 3 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') && p[1] == ':' && p[2] == '/'
}
