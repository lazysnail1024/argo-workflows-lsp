package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	windowsSystemDLLs = map[string]bool{
		"kernel32.dll": true, "msvcrt.dll": true, "ntdll.dll": true, "ws2_32.dll": true,
		"advapi32.dll": true, "shell32.dll": true, "user32.dll": true, "iphlpapi.dll": true,
		"bcrypt.dll": true, "secur32.dll": true, "crypt32.dll": true, "ole32.dll": true,
		"oleaut32.dll": true, "combase.dll": true, "ucrtbase.dll": true,
	}
	hexAddrRe = regexp.MustCompile(`0x[0-9a-fA-F]+`)
	dllNameRe = regexp.MustCompile(`DLL Name:\s*(\S+)`)
)

func versionMatches(root, version string) error {
	if !releaseSemverRe.MatchString(version) {
		return fmt.Errorf("release version must be a stable semantic version or alpha/beta/rc prerelease")
	}
	raw, err := readBoundedRegular(filepath.Join(root, "VERSION"), 1024)
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) != version {
		return fmt.Errorf("release version must match the LSP VERSION file")
	}
	return nil
}

func verifyCleanSource(root, commit string) error {
	if !sha40Re.MatchString(commit) {
		return fmt.Errorf("expected an exact source commit")
	}
	headCmd := exec.Command("git", "rev-parse", "HEAD")
	headCmd.Dir = root
	headOut, err := headCmd.Output()
	if err != nil {
		return fmt.Errorf("release assets require the exact clean committed source: %w", err)
	}
	statusCmd := exec.Command("git", "status", "--porcelain", "--untracked-files=all")
	statusCmd.Dir = root
	statusOut, err := statusCmd.Output()
	if err != nil {
		return fmt.Errorf("release assets require the exact clean committed source: %w", err)
	}
	if strings.TrimSpace(string(headOut)) != commit || len(statusOut) > 0 {
		return fmt.Errorf("release assets require the exact clean committed source")
	}
	return nil
}

func verifyReleaseIdentity(identity map[string]any, version, commit string) error {
	required := map[string]any{
		"product":                "argo-workflows",
		"serverVersion":          version,
		"adapterContractVersion": float64(1),
		"analysisReady":          true,
		"sourceCommit":           commit,
		"dirty":                  false,
		"buildMode":              "release",
	}
	for k, want := range required {
		if !reflect.DeepEqual(identity[k], want) {
			return fmt.Errorf("native identity must match the clean pinned release and source commit (%s)", k)
		}
	}
	wantCfg := []any{float64(1), float64(2)}
	wantRep := []any{float64(1)}
	if !reflect.DeepEqual(identity["configSchemaVersions"], wantCfg) || !reflect.DeepEqual(identity["reportSchemaVersions"], wantRep) {
		return fmt.Errorf("unsupported native release capabilities")
	}
	if tk, _ := identity["toolkitVersion"].(string); tk == "" {
		return fmt.Errorf("native release is missing its toolkit identity")
	}
	if ch, _ := identity["catalogHash"].(string); !sha64Re.MatchString(ch) {
		return fmt.Errorf("native release is missing its catalog SHA-256")
	}
	return nil
}

func releaseAssetName(version, platform string) (string, error) {
	if !supportedPlatforms[platform] {
		return "", fmt.Errorf("unsupported release platform: %s", platform)
	}
	name := fmt.Sprintf("argo-workflows-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-"))
	if strings.HasPrefix(platform, "windows/") {
		name += ".exe"
	}
	return name, nil
}

func validateRuntimeDeps(rt map[string]any, platform string) error {
	osName, _, _ := strings.Cut(platform, "/")
	expectedTool := map[string]string{"linux": "ldd", "darwin": "otool -L", "windows": "objdump -p"}[osName]
	if rt == nil || rt["tool"] != expectedTool || rt["exitCode"] != float64(0) {
		return fmt.Errorf("missing native runtime dependency inspection")
	}
	output, _ := rt["output"].(string)
	if strings.TrimSpace(output) == "" {
		return fmt.Errorf("empty native runtime dependency inspection output")
	}
	if strings.HasPrefix(platform, "windows/") {
		foundSet := map[string]bool{}
		for _, m := range dllNameRe.FindAllStringSubmatch(output, -1) {
			foundSet[m[1]] = true
		}
		var libs []string
		for k := range foundSet {
			libs = append(libs, k)
		}
		sort.Strings(libs)
		rawLibs, _ := rt["libraries"].([]any)
		var recLibs []string
		for _, item := range rawLibs {
			s, _ := item.(string)
			recLibs = append(recLibs, s)
		}
		if len(libs) == 0 || !reflect.DeepEqual(libs, recLibs) {
			return fmt.Errorf("windows runtime import inventory differs from objdump evidence")
		}
		var unsupported []string
		for _, lib := range libs {
			lower := strings.ToLower(lib)
			if !windowsSystemDLLs[lower] && !strings.HasPrefix(lower, "api-ms-win-") {
				unsupported = append(unsupported, lib)
			}
		}
		if len(unsupported) > 0 {
			return fmt.Errorf("non-system Windows runtime dependency requires reviewed redistribution: %s", strings.Join(unsupported, ", "))
		}
	}
	return nil
}

func inspectRuntimeDeps(root, binaryPath, platform string) (map[string]any, error) {
	var argv []string
	switch {
	case strings.HasPrefix(platform, "linux/"):
		argv = []string{"ldd", binaryPath}
	case strings.HasPrefix(platform, "darwin/"):
		argv = []string{"otool", "-L", binaryPath}
	case strings.HasPrefix(platform, "windows/"):
		argv = []string{"objdump", "-p", binaryPath}
	default:
		return nil, fmt.Errorf("unsupported platform: %s", platform)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = root
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("native runtime dependency inspection failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
	}
	normalized := hexAddrRe.ReplaceAllString(stdout.String(), "ADDRESS")
	rt := map[string]any{
		"tool":     strings.Join(argv[:len(argv)-1], " "),
		"exitCode": float64(0),
		"output":   normalized,
	}
	if strings.HasPrefix(platform, "windows/") {
		foundSet := map[string]bool{}
		for _, m := range dllNameRe.FindAllStringSubmatch(normalized, -1) {
			foundSet[m[1]] = true
		}
		var libs []any
		var sorted []string
		for k := range foundSet {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			libs = append(libs, k)
		}
		rt["libraries"] = libs
	}
	if err := validateRuntimeDeps(rt, platform); err != nil {
		return nil, err
	}
	return rt, nil
}

func sourceInventory(root, commit, dstTar string) (string, map[string][]byte, error) {
	cmd := exec.Command("git", "archive", "--format=tar", "--output", dstTar, commit)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", nil, fmt.Errorf("git archive failed: %w\n%s", err, string(out))
	}
	data, err := readBoundedRegular(dstTar, 256*1024*1024)
	if err != nil {
		return "", nil, err
	}
	files, archivedCommit, err := readSourceArchiveFiles(data)
	if err != nil {
		return "", nil, err
	}
	if archivedCommit != commit {
		return "", nil, fmt.Errorf("source archive does not identify exact release commit (%s vs %s)", archivedCommit, commit)
	}
	return sha256Hex(data), files, nil
}

func publishAtomicDir(root, outArg string, files map[string][]byte) error {
	absOut, err := validateOutputPath(root, outArg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
		return err
	}
	tmpParent, err := os.MkdirTemp(filepath.Dir(absOut), ".release-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpParent)
	stageDir := filepath.Join(tmpParent, "assets")
	if err := os.Mkdir(stageDir, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		mode := os.FileMode(0o644)
		if strings.HasPrefix(name, "argo-workflows-ls-") && !strings.HasSuffix(name, ".zip") {
			mode = 0o755
		}
		dst := filepath.Join(stageDir, name)
		if err := os.WriteFile(dst, files[name], mode); err != nil {
			return err
		}
		_ = os.Chmod(dst, mode)
	}
	return os.Rename(stageDir, absOut)
}

func readZipArchiveMembers(data []byte, rootPrefix string) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	members := map[string][]byte{}
	var total uint64
	for _, entry := range zr.File {
		name := entry.Name
		if !strings.HasPrefix(name, rootPrefix+"/") || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
			return nil, fmt.Errorf("unsafe release archive member: %s", name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == "" || part == ".." {
				return nil, fmt.Errorf("unsafe release archive member: %s", name)
			}
		}
		if _, dup := members[name]; dup {
			return nil, fmt.Errorf("duplicate release archive member: %s", name)
		}
		if entry.FileInfo().IsDir() || ((entry.ExternalAttrs>>16)&0o170000) != 0o100000 || entry.UncompressedSize64 > maxAssetBytes {
			return nil, fmt.Errorf("release archive must contain bounded regular files: %s", name)
		}
		total += entry.UncompressedSize64
		if total > 256*1024*1024 {
			return nil, fmt.Errorf("release archive content exceeds size limit")
		}
		rc, err := entry.Open()
		if err != nil {
			return nil, err
		}
		b, readErr := io.ReadAll(io.LimitReader(rc, maxAssetBytes+1))
		rc.Close()
		if readErr != nil {
			return nil, readErr
		}
		members[name] = b
	}
	out := make(map[string][]byte, len(members))
	prefix := rootPrefix + "/"
	for k, v := range members {
		out[strings.TrimPrefix(k, prefix)] = v
	}
	return out, nil
}

func validateReleaseRecord(record map[string]any, files map[string][]byte, version, commit, sourceHash string, expectedSource map[string][]byte) error {
	platform, _ := record["platform"].(string)
	binaryName, err := releaseAssetName(version, platform)
	if err != nil {
		return err
	}
	rootPrefix := fmt.Sprintf("argo-workflows-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-"))
	archiveName := rootPrefix + ".zip"
	if record["schemaVersion"] != float64(1) || record["product"] != "argo-workflows" || record["version"] != version || record["sourceCommit"] != commit {
		return fmt.Errorf("release record version, product or source commit mismatch")
	}
	if record["binaryAsset"] != binaryName || record["archiveAsset"] != archiveName || record["archiveRoot"] != rootPrefix {
		return fmt.Errorf("release asset name or platform mismatch")
	}
	rt, _ := record["runtimeDependencies"].(map[string]any)
	if err := validateRuntimeDeps(rt, platform); err != nil {
		return err
	}
	binary := files[binaryName]
	archive := files[archiveName]
	if len(binary) == 0 || sha256Hex(binary) != record["binarySha256"] || sha256Hex(archive) != record["archiveSha256"] {
		return fmt.Errorf("release binary or archive SHA-256 mismatch")
	}
	members, err := readZipArchiveMembers(archive, rootPrefix)
	if err != nil {
		return err
	}
	manifestBytes := members["native/manifest.json"]
	if sha256Hex(manifestBytes) != record["manifestSha256"] {
		return fmt.Errorf("release package manifest SHA-256 mismatch")
	}
	var pkg map[string]any
	if err := json.Unmarshal(manifestBytes, &pkg); err != nil {
		return err
	}
	if !reflect.DeepEqual(pkg, record["package"]) {
		return fmt.Errorf("archived package provenance differs from release record")
	}
	if pkg["schemaVersion"] != float64(1) || pkg["product"] != "argo-workflows" || pkg["platform"] != platform {
		return fmt.Errorf("native package identity or platform mismatch")
	}
	actualHashes := map[string]any{}
	for name, data := range members {
		if name != "native/manifest.json" {
			actualHashes[name] = sha256Hex(data)
		}
	}
	if !reflect.DeepEqual(actualHashes, pkg["filesSha256"]) {
		return fmt.Errorf("release archive file inventory or checksum mismatch")
	}
	for _, req := range []string{"LICENSE", "licenses/go/LICENSE", "licenses/go/PATENTS", "licenses/schemas/LICENSE", "provenance/native-build.txt", "provenance/native-version.stdout", "provenance/native-version.stderr"} {
		if _, ok := members[req]; !ok {
			return fmt.Errorf("release archive is missing required file: %s", req)
		}
	}
	for name, wantVal := range expectedSource {
		if !bytes.Equal(members[name], wantVal) {
			return fmt.Errorf("release archive source/license inventory differs from exact source: %s", name)
		}
	}
	if strings.HasPrefix(platform, "windows/") {
		var pinnedWin map[string]any
		if err := json.Unmarshal(expectedSource["provenance/scripts/windows-runtime.json"], &pinnedWin); err != nil {
			return err
		}
		if !reflect.DeepEqual(pkg["windowsRuntime"], pinnedWin) {
			return fmt.Errorf("windows runtime provenance differs from exact source pin")
		}
		var ws windowsRuntimeSpec
		if err := json.Unmarshal(expectedSource["provenance/scripts/windows-runtime.json"], &ws); err != nil {
			return err
		}
		if err := verifyWindowsNotices(ws, members); err != nil {
			return err
		}
	} else if _, hasWin := pkg["windowsRuntime"]; hasWin {
		return fmt.Errorf("non-Windows package must not claim a Windows runtime build")
	}
	for name := range members {
		if strings.HasPrefix(name, "extension/") {
			return fmt.Errorf("native release must be independent of all editor adapters")
		}
	}
	execName := "argo-workflows-ls"
	if strings.HasPrefix(platform, "windows/") {
		execName += ".exe"
	}
	if !bytes.Equal(members[execName], binary) {
		return fmt.Errorf("raw release binary differs from legal archive")
	}
	if pkg["binarySha256"] != sha256Hex(binary) || pkg["binarySize"] != float64(len(binary)) {
		return fmt.Errorf("package binary identity differs from release bytes")
	}
	if pkg["sourceArchiveSha256"] != sourceHash {
		return fmt.Errorf("release package source archive checksum mismatch")
	}
	wantSrcID := map[string]any{
		"status":        "verified-vcs",
		"archiveCommit": commit,
		"nativeCommit":  commit,
		"nativeDirty":   false,
	}
	if !reflect.DeepEqual(pkg["sourceIdentity"], wantSrcID) {
		return fmt.Errorf("native package provenance is not the exact clean source commit")
	}
	ident, _ := pkg["identity"].(map[string]any)
	if err := verifyReleaseIdentity(ident, version, commit); err != nil {
		return err
	}
	var archivedIdent map[string]any
	if err := json.Unmarshal(members["provenance/native-version.stdout"], &archivedIdent); err != nil {
		return err
	}
	if !reflect.DeepEqual(archivedIdent, ident) {
		return fmt.Errorf("archived native identity differs from release provenance")
	}
	if ident["catalogHash"] != sha256Hex(members["provenance/compat/catalog.lock.json"]) {
		return fmt.Errorf("native catalog hash differs from exact source catalog")
	}
	settings := map[string]string{}
	for _, line := range strings.Split(string(members["provenance/native-build.txt"]), "\n") {
		parts := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(parts) >= 3 && parts[1] == "build" {
			if k, v, ok := strings.Cut(parts[2], "="); ok {
				settings[k] = v
			}
		}
	}
	osName, arch, _ := strings.Cut(platform, "/")
	for k, want := range map[string]string{"GOOS": osName, "GOARCH": arch, "vcs": "git", "vcs.revision": commit, "vcs.modified": "false"} {
		if settings[k] != want {
			return fmt.Errorf("archived Go metadata mismatch (%s=%q want %q)", k, settings[k], want)
		}
	}
	return nil
}

func cmdReleaseVersion(args []string) error {
	fs := flag.NewFlagSet("release-version", flag.ContinueOnError)
	tagFlag := fs.String("tag", "", "optional v-prefixed release tag")
	reqVerFlag := fs.String("requested-version", "", "optional requested release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *commitFlag == "" {
		return fmt.Errorf("--source-commit is required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	rawVer, err := readBoundedRegular(filepath.Join(root, "VERSION"), 1024)
	if err != nil {
		return err
	}
	version := strings.TrimSpace(string(rawVer))
	if *tagFlag != "" {
		if !strings.HasPrefix(*tagFlag, "v") {
			return fmt.Errorf("release tag must start with v")
		}
		if err := versionMatches(root, strings.TrimPrefix(*tagFlag, "v")); err != nil {
			return err
		}
	}
	if err := versionMatches(root, version); err != nil {
		return err
	}
	if *reqVerFlag != "" && *reqVerFlag != version {
		return fmt.Errorf("requested release version must match VERSION")
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	fmt.Println("version=" + version)
	return nil
}

func cmdReleaseStage(args []string) error {
	fs := flag.NewFlagSet("release-stage", flag.ContinueOnError)
	buildFlag := fs.String("build", "", "path to native-build build.json")
	outputFlag := fs.String("output", "", "output directory")
	versionFlag := fs.String("version", "", "release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *buildFlag == "" || *outputFlag == "" || *versionFlag == "" || *commitFlag == "" {
		return fmt.Errorf("--build, --output, --version, and --source-commit are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	if err := versionMatches(root, *versionFlag); err != nil {
		return err
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	buildAbs, err := filepath.Abs(*buildFlag)
	if err != nil {
		return err
	}
	buildBytes, err := readBoundedRegular(buildAbs, 4*1024*1024)
	if err != nil {
		return err
	}
	var buildRec map[string]any
	if err := json.Unmarshal(buildBytes, &buildRec); err != nil {
		return err
	}
	ident, _ := buildRec["identity"].(map[string]any)
	if err := verifyReleaseIdentity(ident, *versionFlag, *commitFlag); err != nil {
		return err
	}
	if buildRec["sourceCommit"] != *commitFlag || buildRec["sourceStatus"] != "" {
		return fmt.Errorf("build report does not describe exact clean source commit")
	}
	platform, _ := buildRec["platform"].(string)
	binaryName, err := releaseAssetName(*versionFlag, platform)
	if err != nil {
		return err
	}
	binaryPath, _ := buildRec["binary"].(string)
	if !filepath.IsAbs(binaryPath) {
		return fmt.Errorf("native build report must contain an absolute binary path")
	}
	binaryBytes, err := readBoundedRegular(binaryPath, maxAssetBytes)
	if err != nil {
		return err
	}
	binHash := sha256Hex(binaryBytes)
	if binHash != buildRec["binarySha256"] {
		return fmt.Errorf("native binary checksum differs from build report")
	}

	tmpDir, err := os.MkdirTemp("", "workflows-release-package-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	sourceTar := filepath.Join(tmpDir, "source.tar")
	sourceHash, expectedSource, err := sourceInventory(root, *commitFlag, sourceTar)
	if err != nil {
		return err
	}
	if strings.HasPrefix(platform, "windows/") {
		var pinnedWin map[string]any
		if err := json.Unmarshal(expectedSource["provenance/scripts/windows-runtime.json"], &pinnedWin); err != nil {
			return err
		}
		if !reflect.DeepEqual(buildRec["windowsRuntime"], pinnedWin) {
			return fmt.Errorf("native build report lacks exact pinned Windows runtime inputs")
		}
	}
	pkgRes, err := packageNativeInternal(binaryPath, binHash, platform, sourceTar, sourceHash, filepath.Join(tmpDir, "package"))
	if err != nil {
		return err
	}
	archiveBytes, err := readBoundedRegular(pkgRes.Zip, maxAssetBytes)
	if err != nil {
		return err
	}
	manifestBytes, err := readBoundedRegular(filepath.Join(pkgRes.Folder, "native", "manifest.json"), 4*1024*1024)
	if err != nil {
		return err
	}
	var pkgObj map[string]any
	if err := json.Unmarshal(manifestBytes, &pkgObj); err != nil {
		return err
	}
	pkgBin, err := readBoundedRegular(pkgRes.Binary, maxAssetBytes)
	if err != nil {
		return err
	}
	if sha256Hex(archiveBytes) != pkgRes.ZipSHA256 || binHash != pkgRes.BinarySHA256 || !bytes.Equal(pkgBin, binaryBytes) || !reflect.DeepEqual(pkgObj["identity"], ident) {
		return fmt.Errorf("release inputs changed or identity differs during staging")
	}
	rt, err := inspectRuntimeDeps(root, binaryPath, platform)
	if err != nil {
		return err
	}
	afterBin, err := readBoundedRegular(binaryPath, maxAssetBytes)
	if err != nil || !bytes.Equal(afterBin, binaryBytes) {
		return fmt.Errorf("native binary changed during runtime dependency inspection")
	}

	archiveName := fmt.Sprintf("argo-workflows-ls-%s-%s.zip", *versionFlag, strings.ReplaceAll(platform, "/", "-"))
	recordName := fmt.Sprintf("release-%s.json", strings.ReplaceAll(platform, "/", "-"))
	record := map[string]any{
		"schemaVersion":       float64(1),
		"product":             "argo-workflows",
		"platform":            platform,
		"version":             *versionFlag,
		"sourceCommit":        *commitFlag,
		"binaryAsset":         binaryName,
		"archiveAsset":        archiveName,
		"archiveRoot":         filepath.Base(pkgRes.Folder),
		"binarySha256":        binHash,
		"archiveSha256":       sha256Hex(archiveBytes),
		"manifestSha256":      sha256Hex(manifestBytes),
		"package":             pkgObj,
		"runtimeDependencies": rt,
	}
	recordBytes, err := canonicalPrettyJSON(record)
	if err != nil {
		return err
	}
	// Round-trip through JSON so map types match validation expectations.
	var decodedRec map[string]any
	if err := json.Unmarshal(recordBytes, &decodedRec); err != nil {
		return err
	}
	stagedFiles := map[string][]byte{
		binaryName:  binaryBytes,
		archiveName: archiveBytes,
		recordName:  recordBytes,
	}
	if err := validateReleaseRecord(decodedRec, stagedFiles, *versionFlag, *commitFlag, sourceHash, expectedSource); err != nil {
		return err
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	if err := publishAtomicDir(root, *outputFlag, stagedFiles); err != nil {
		return err
	}
	var names []string
	for k := range stagedFiles {
		names = append(names, k)
	}
	sort.Strings(names)
	out, _ := canonicalCompactJSON(map[string]any{
		"platform":            platform,
		"version":             *versionFlag,
		"files":               names,
		"runtimeDependencies": rt,
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdReleaseCollect(args []string) error {
	fs := flag.NewFlagSet("release-collect", flag.ContinueOnError)
	inputsFlag := fs.String("inputs", "", "directory containing per-platform subdirectories")
	outputFlag := fs.String("output", "", "output directory")
	versionFlag := fs.String("version", "", "release version")
	commitFlag := fs.String("source-commit", "", "exact git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inputsFlag == "" || *outputFlag == "" || *versionFlag == "" || *commitFlag == "" {
		return fmt.Errorf("--inputs, --output, --version, and --source-commit are required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	if err := versionMatches(root, *versionFlag); err != nil {
		return err
	}
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	records, err := filepath.Glob(filepath.Join(*inputsFlag, "*", "release-*.json"))
	if err != nil {
		return err
	}
	sort.Strings(records)

	tmpDir, err := os.MkdirTemp("", "workflows-release-source-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	sourceHash, expectedSource, err := sourceInventory(root, *commitFlag, filepath.Join(tmpDir, "source.tar"))
	if err != nil {
		return err
	}

	seenPlats := map[string]bool{}
	allFiles := map[string][]byte{}
	for _, recPath := range records {
		rawRec, err := readBoundedRegular(recPath, 4*1024*1024)
		if err != nil {
			return err
		}
		var rec map[string]any
		if err := json.Unmarshal(rawRec, &rec); err != nil {
			return err
		}
		plat, _ := rec["platform"].(string)
		if seenPlats[plat] {
			return fmt.Errorf("duplicate release platform: %s", plat)
		}
		binAsset, _ := rec["binaryAsset"].(string)
		arcAsset, _ := rec["archiveAsset"].(string)
		recBase := filepath.Base(recPath)
		expectedNames := map[string]bool{binAsset: true, arcAsset: true, recBase: true}
		for n := range expectedNames {
			if !safeAssetNameRe.MatchString(n) {
				return fmt.Errorf("unsafe release asset filename: %q", n)
			}
		}
		parentDir := filepath.Dir(recPath)
		entries, err := os.ReadDir(parentDir)
		if err != nil {
			return err
		}
		actualNames := map[string]bool{}
		for _, e := range entries {
			actualNames[e.Name()] = true
		}
		if !reflect.DeepEqual(actualNames, expectedNames) {
			return fmt.Errorf("unexpected or missing platform release files in %s", parentDir)
		}
		current := map[string][]byte{}
		for n := range expectedNames {
			data, err := readBoundedRegular(filepath.Join(parentDir, n), maxAssetBytes)
			if err != nil {
				return err
			}
			current[n] = data
		}
		if err := validateReleaseRecord(rec, current, *versionFlag, *commitFlag, sourceHash, expectedSource); err != nil {
			return err
		}
		for n, data := range current {
			if _, dup := allFiles[n]; dup {
				return fmt.Errorf("duplicate release asset filename: %s", n)
			}
			allFiles[n] = data
		}
		seenPlats[plat] = true
	}
	if len(seenPlats) != len(supportedPlatforms) || len(records) != len(supportedPlatforms) {
		return fmt.Errorf("release requires all five native platforms (got %d)", len(seenPlats))
	}
	for plat := range supportedPlatforms {
		if !seenPlats[plat] {
			return fmt.Errorf("missing required platform: %s", plat)
		}
	}

	var fileNames []string
	for k := range allFiles {
		fileNames = append(fileNames, k)
	}
	sort.Strings(fileNames)
	var sumBuf strings.Builder
	for _, n := range fileNames {
		fmt.Fprintf(&sumBuf, "%s  %s\n", sha256Hex(allFiles[n]), n)
	}
	allFiles["SHA256SUMS"] = []byte(sumBuf.String())
	if err := verifyCleanSource(root, *commitFlag); err != nil {
		return err
	}
	if err := publishAtomicDir(root, *outputFlag, allFiles); err != nil {
		return err
	}
	var plats, allNames []string
	for p := range seenPlats {
		plats = append(plats, p)
	}
	for n := range allFiles {
		allNames = append(allNames, n)
	}
	sort.Strings(plats)
	sort.Strings(allNames)
	out, _ := canonicalCompactJSON(map[string]any{
		"version":      *versionFlag,
		"sourceCommit": *commitFlag,
		"platforms":    plats,
		"files":        allNames,
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdReleaseVerifyTag(args []string) error {
	fs := flag.NewFlagSet("release-verify-tag", flag.ContinueOnError)
	commitFlag := fs.String("commit", "", "exact 40-hex commit SHA")
	tagFlag := fs.String("tag", "", "release tag name (vX.Y.Z)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	commit := *commitFlag
	if commit == "" {
		commit = os.Getenv("RELEASE_COMMIT")
	}
	tag := *tagFlag
	if tag == "" {
		tag = os.Getenv("RELEASE_TAG")
	}
	if !sha40Re.MatchString(commit) || tag == "" {
		return fmt.Errorf("release requires an exact 40-hex commit SHA and non-empty tag")
	}
	apiBase := strings.TrimRight(os.Getenv("RELEASE_API_URL"), "/")
	repo := os.Getenv("GH_REPO")
	token := os.Getenv("GH_TOKEN")
	if apiBase == "" || repo == "" || token == "" {
		return fmt.Errorf("RELEASE_API_URL, GH_REPO, and GH_TOKEN are required")
	}
	baseURL := apiBase + "/repos/" + repo
	client := &http.Client{Timeout: 60 * time.Second}
	apiCall := func(method, apiPath string, payload any, absentOK bool) ([]byte, bool, error) {
		var body io.Reader
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				return nil, false, err
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, baseURL+apiPath, body)
		if err != nil {
			return nil, false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		resp, err := client.Do(req)
		if err != nil {
			return nil, false, err
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
		if err != nil {
			return nil, false, err
		}
		if resp.StatusCode == http.StatusNotFound && method == http.MethodGet && absentOK {
			return nil, false, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, false, fmt.Errorf("GitHub %s %s failed: HTTP %d", method, apiPath, resp.StatusCode)
		}
		return data, true, nil
	}

	for page := 1; ; page++ {
		data, _, err := apiCall(http.MethodGet, fmt.Sprintf("/releases?per_page=100&page=%d", page), nil, false)
		if err != nil {
			return err
		}
		var releases []struct {
			TagName string `json:"tag_name"`
		}
		if err := json.Unmarshal(data, &releases); err != nil {
			return err
		}
		for _, r := range releases {
			if r.TagName == tag {
				return fmt.Errorf("this release already exists, including any draft; published pins must not be overwritten")
			}
		}
		if len(releases) < 100 {
			break
		}
	}

	refPath := "/git/ref/tags/" + url.PathEscape(tag)
	_, found, err := apiCall(http.MethodGet, refPath, nil, true)
	if err != nil {
		return err
	}
	if !found {
		if _, _, err := apiCall(http.MethodPost, "/git/refs", map[string]string{
			"ref": "refs/tags/" + tag,
			"sha": commit,
		}, false); err != nil {
			return err
		}
	}
	data, _, err := apiCall(http.MethodGet, refPath, nil, false)
	if err != nil {
		return err
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	if err := json.Unmarshal(data, &ref); err != nil {
		return err
	}
	if ref.Ref != "refs/tags/"+tag {
		return fmt.Errorf("GitHub returned a different tag reference")
	}
	objType, objSHA := ref.Object.Type, ref.Object.SHA
	for i := 0; i < 16 && objType == "tag"; i++ {
		tagData, _, err := apiCall(http.MethodGet, "/git/tags/"+objSHA, nil, false)
		if err != nil {
			return err
		}
		var tagObj struct {
			Object struct {
				Type string `json:"type"`
				SHA  string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(tagData, &tagObj); err != nil {
			return err
		}
		objType, objSHA = tagObj.Object.Type, tagObj.Object.SHA
	}
	if objType != "commit" || objSHA != commit {
		return fmt.Errorf("existing tag does not resolve to this exact verified commit")
	}
	fmt.Printf("Verified %s at %s; existing tags were not modified\n", tag, commit)
	return nil
}

func cmdVerifyReports(args []string) error {
	fs := flag.NewFlagSet("verify-reports", flag.ContinueOnError)
	inputsFlag := fs.String("inputs", "", "directory containing downloaded E2E reports")
	assetsFlag := fs.String("assets", "", "optional directory containing per-platform release assets")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *inputsFlag == "" {
		return fmt.Errorf("--inputs is required")
	}
	type e2eReport struct {
		Product      string `json:"product"`
		Platform     string `json:"platform"`
		BinarySHA256 string `json:"binarySHA256"`
		TestCount    int    `json:"testCount"`
		PassedCount  int    `json:"passedCount"`
		FailedCount  int    `json:"failedCount"`
		Passed       bool   `json:"passed"`
	}
	seen := map[string]e2eReport{}
	err := filepath.Walk(*inputsFlag, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), "-report.json") {
			return nil
		}
		data, err := readBoundedRegular(p, 16*1024*1024)
		if err != nil {
			return err
		}
		var rep e2eReport
		if err := json.Unmarshal(data, &rep); err != nil {
			return fmt.Errorf("invalid report %s: %w", p, err)
		}
		if rep.Product != "argo-workflows" {
			return fmt.Errorf("unexpected product in report %s: %q", p, rep.Product)
		}
		if !supportedPlatforms[rep.Platform] {
			return fmt.Errorf("unsupported platform in report %s: %q", p, rep.Platform)
		}
		if _, dup := seen[rep.Platform]; dup {
			return fmt.Errorf("duplicate E2E report for platform %s", rep.Platform)
		}
		if !rep.Passed || rep.TestCount <= 0 || rep.PassedCount != rep.TestCount || rep.FailedCount != 0 {
			return fmt.Errorf("E2E report for %s did not pass cleanly (passed=%v total=%d passedCount=%d failedCount=%d)",
				rep.Platform, rep.Passed, rep.TestCount, rep.PassedCount, rep.FailedCount)
		}
		seen[rep.Platform] = rep
		return nil
	})
	if err != nil {
		return err
	}
	for plat := range supportedPlatforms {
		if _, ok := seen[plat]; !ok {
			return fmt.Errorf("missing E2E report for required platform %s", plat)
		}
	}
	if *assetsFlag != "" {
		records, err := filepath.Glob(filepath.Join(*assetsFlag, "*", "release-*.json"))
		if err != nil {
			return err
		}
		if len(records) != len(supportedPlatforms) {
			return fmt.Errorf("expected %d staged platform records, got %d", len(supportedPlatforms), len(records))
		}
		for _, recPath := range records {
			raw, err := readBoundedRegular(recPath, 4*1024*1024)
			if err != nil {
				return err
			}
			var rec struct {
				Platform     string `json:"platform"`
				BinarySHA256 string `json:"binarySha256"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				return err
			}
			rep, ok := seen[rec.Platform]
			if !ok {
				return fmt.Errorf("missing E2E report for staged platform %s", rec.Platform)
			}
			if rep.BinarySHA256 != rec.BinarySHA256 {
				return fmt.Errorf("E2E tested binary SHA-256 differs from staged release binary for %s", rec.Platform)
			}
		}
	}
	out, _ := canonicalCompactJSON(map[string]any{"passed": true, "platforms": len(seen)})
	_, _ = os.Stdout.Write(out)
	return nil
}
