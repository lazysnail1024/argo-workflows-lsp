// Command devtool provides pure-Go native build, packaging, release staging,
// oracle tool installation, modeled-rule verification, and schema/vendor
// maintenance utilities for argo-workflows-lsp.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

const (
	mainPackagePath = "github.com/lazysnail1024/argo-workflows-lsp/cmd/argo-workflows-ls"
	buildinfoPkg    = "github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo"
	maxAssetBytes   = 128 * 1024 * 1024
)

var (
	supportedPlatforms = map[string]bool{
		"linux/amd64":   true,
		"linux/arm64":   true,
		"darwin/amd64":  true,
		"darwin/arm64":  true,
		"windows/amd64": true,
	}
	provenanceFiles = []string{
		"VERSION",
		"go.mod",
		"go.sum",
		"contracts/toolkit.lock.json",
		"contracts/expr-patch.json",
		"contracts/jsonschema-patch.json",
		"compat/catalog.lock.json",
		"scripts/windows-runtime.json",
	}
	sha40Re         = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha64Re         = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitCommitRe     = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	releaseSemverRe = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.(?:0|[1-9][0-9]*))?$`)
	safeAssetNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "native-build":
		err = cmdNativeBuild(os.Args[2:])
	case "package-native":
		err = cmdPackageNative(os.Args[2:])
	case "release-version":
		err = cmdReleaseVersion(os.Args[2:])
	case "release-stage":
		err = cmdReleaseStage(os.Args[2:])
	case "release-collect":
		err = cmdReleaseCollect(os.Args[2:])
	case "release-verify-tag":
		err = cmdReleaseVerifyTag(os.Args[2:])
	case "verify-reports":
		err = cmdVerifyReports(os.Args[2:])
	case "run-e2e":
		err = cmdRunE2E(os.Args[2:])
	case "install-tools":
		err = cmdInstallTools(os.Args[2:])
	case "check-modeled-rules":
		err = cmdCheckModeledRules(os.Args[2:])
	case "collect-catalog":
		err = cmdCollectCatalog(os.Args[2:])
	case "normalize-schemas":
		err = cmdNormalizeSchemas(os.Args[2:])
	case "vendor-native":
		err = cmdVendorNative(os.Args[2:])
	case "help", "-h", "--help":
		usage()
		return
	default:
		err = fmt.Errorf("unknown subcommand %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: devtool <native-build|package-native|release-version|release-stage|release-collect|release-verify-tag|verify-reports|run-e2e|install-tools|check-modeled-rules|collect-catalog|normalize-schemas|vendor-native> [flags]")
}

func hostPlatform() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

func findRepoRoot(explicit string) (string, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "VERSION")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("repository root with go.mod and VERSION not found")
		}
		dir = parent
	}
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func readBoundedRegular(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected regular file: %s", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("file exceeds size limit (%d bytes): %s", limit, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("expected regular file: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds size limit (%d bytes): %s", limit, path)
	}
	return data, nil
}

func canonicalPrettyJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func canonicalCompactJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func validateOutputPath(root, output string) (string, error) {
	absOut, err := filepath.Abs(output)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(absOut); err == nil {
		return "", fmt.Errorf("output must not already exist: %s", absOut)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(absRoot, absOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) == 0 || (parts[0] != "artifacts" && parts[0] != "build" && parts[0] != "dist") {
			return "", fmt.Errorf("in-checkout outputs must be under artifacts, build or dist")
		}
	}
	return absOut, nil
}

func expectedGoVersion(root string) (string, error) {
	raw, err := readBoundedRegular(filepath.Join(root, "go.mod"), 1024*1024)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "go" {
			return "go" + fields[1], nil
		}
	}
	return "", fmt.Errorf("go directive not found in go.mod")
}
