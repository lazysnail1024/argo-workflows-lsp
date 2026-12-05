package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"
)

type windowsRuntimeSpec struct {
	Distribution  string            `json:"distribution"`
	ArchiveURL    string            `json:"archiveURL"`
	ArchiveSHA256 string            `json:"archiveSHA256"`
	RuntimeFiles  map[string]string `json:"runtimeFiles"`
	LegalFiles    map[string]string `json:"legalFiles"`
}

func verifyWindowsRuntime(spec windowsRuntimeSpec, env []string) (map[string][]byte, error) {
	if len(spec.RuntimeFiles) == 0 {
		return nil, fmt.Errorf("windows runtime pin has no runtimeFiles")
	}
	if len(spec.LegalFiles) == 0 {
		return nil, fmt.Errorf("windows runtime pin has no legalFiles")
	}
	if _, ok := spec.RuntimeFiles["bin/gcc.exe"]; !ok {
		return nil, fmt.Errorf("windows runtime pin does not identify gcc.exe")
	}
	envMap := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[strings.ToUpper(k)] = v
		}
	}
	compiler := envMap["CC"]
	if compiler == "" {
		cmd := exec.Command("go", "env", "CC")
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go env CC: %w", err)
		}
		compiler = strings.TrimSpace(string(out))
	}
	resolved, err := lookPathInEnv(compiler, envMap["PATH"], envMap["PATHEXT"])
	if err != nil {
		return nil, fmt.Errorf("pinned Windows compiler is unavailable: %s", compiler)
	}
	compilerPath, err := filepath.EvalSymlinks(resolved)
	if err != nil {
		compilerPath = resolved
	}
	if !strings.EqualFold(filepath.Base(compilerPath), "gcc.exe") {
		return nil, fmt.Errorf("pinned Windows runtime requires gcc.exe")
	}
	toolRoot := filepath.Dir(filepath.Dir(compilerPath))
	notices := map[string][]byte{}
	checkSet := func(category, baseDir string, inv map[string]string) error {
		for name, expected := range inv {
			if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.Contains(name, ":") || !sha64Re.MatchString(expected) {
				return fmt.Errorf("windows runtime pin has invalid file or checksum: %s", name)
			}
			for _, part := range strings.Split(name, "/") {
				if part == "" || part == ".." {
					return fmt.Errorf("windows runtime pin has invalid path: %s", name)
				}
			}
			full := filepath.Join(baseDir, filepath.FromSlash(name))
			data, err := readBoundedRegular(full, maxAssetBytes)
			if err != nil {
				return fmt.Errorf("windows runtime input differs from pinned distribution (%s): %w", name, err)
			}
			if sha256Hex(data) != expected {
				return fmt.Errorf("windows runtime input differs from pinned distribution: %s", name)
			}
			if category == "legalFiles" {
				notices["licenses/windows-runtime/"+name] = data
			}
		}
		return nil
	}
	if err := checkSet("runtimeFiles", toolRoot, spec.RuntimeFiles); err != nil {
		return nil, err
	}
	if err := checkSet("legalFiles", filepath.Join(toolRoot, "licenses"), spec.LegalFiles); err != nil {
		return nil, err
	}
	return notices, nil
}

func lookPathInEnv(file, pathEnv, pathExt string) (string, error) {
	if filepath.IsAbs(file) {
		if _, err := os.Stat(file); err == nil {
			return file, nil
		}
		return "", os.ErrNotExist
	}
	exts := []string{""}
	if runtime.GOOS == "windows" {
		if pathExt == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		for _, ext := range strings.Split(pathExt, ";") {
			if ext != "" {
				exts = append(exts, strings.ToLower(ext))
			}
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		for _, ext := range exts {
			cand := filepath.Join(dir, file)
			if ext != "" && !strings.HasSuffix(strings.ToLower(file), ext) {
				cand += ext
			}
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand, nil
			}
		}
	}
	return exec.LookPath(file)
}

func verifyWindowsNotices(spec windowsRuntimeSpec, files map[string][]byte) error {
	if len(spec.LegalFiles) == 0 {
		return fmt.Errorf("windows runtime pin has no legalFiles")
	}
	expected := map[string]string{}
	for name, digest := range spec.LegalFiles {
		expected["licenses/windows-runtime/"+name] = digest
	}
	actual := map[string]string{}
	for name, data := range files {
		if strings.HasPrefix(name, "licenses/windows-runtime/") {
			actual[name] = sha256Hex(data)
		}
	}
	if !reflect.DeepEqual(expected, actual) {
		return fmt.Errorf("windows runtime notices differ from the pinned distribution")
	}
	return nil
}

func cleanWindowsBuildEnv() []string {
	allowed := map[string]bool{
		"PATH": true, "HOME": true, "USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true,
		"TMPDIR": true, "TMP": true, "TEMP": true, "SYSTEMROOT": true, "SYSTEMDRIVE": true,
		"WINDIR": true, "COMSPEC": true, "PATHEXT": true, "LOCALAPPDATA": true, "APPDATA": true,
		"PROGRAMFILES": true, "PROGRAMFILES(X86)": true, "PROGRAMW6432": true,
		"GOROOT": true, "GOCACHE": true, "GOMODCACHE": true, "GOTMPDIR": true, "CC": true,
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && allowed[strings.ToUpper(k)] {
			env = append(env, kv)
		}
	}
	overrides := []string{
		"GOENV=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=1", "GOFLAGS=",
		"GOPROXY=off", "GOSUMDB=off", "CGO_CFLAGS=-O2 -g", "CGO_CPPFLAGS=",
		"CGO_CXXFLAGS=-O2 -g", "CGO_FFLAGS=-O2 -g", "CGO_LDFLAGS=-O2 -g", "LC_ALL=C",
	}
	return append(env, overrides...)
}

func cleanUnixBuildEnv() []string {
	return append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=1", "GOFLAGS=")
}

func cmdNativeBuild(args []string) error {
	fs := flag.NewFlagSet("native-build", flag.ContinueOnError)
	outputFlag := fs.String("output", "", "output directory")
	platformFlag := fs.String("platform", "", "host platform os/arch")
	releaseVerFlag := fs.String("release-version", "", "optional exact release version")
	sourceCommitFlag := fs.String("source-commit", "", "optional expected git commit SHA")
	rootFlag := fs.String("root", "", "repository root")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outputFlag == "" {
		return fmt.Errorf("--output is required")
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	host := hostPlatform()
	targetPlat := *platformFlag
	if targetPlat == "" {
		targetPlat = host
	}
	if targetPlat != host || !supportedPlatforms[host] {
		return fmt.Errorf("native execution required: requested %s, actual %s", targetPlat, host)
	}
	absOut, err := filepath.Abs(*outputFlag)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return err
	}

	isWindows := targetPlat == "windows/amd64"
	var buildEnv []string
	if isWindows {
		buildEnv = cleanWindowsBuildEnv()
	} else {
		buildEnv = cleanUnixBuildEnv()
	}

	runOut := func(dir string, env []string, name string, argv ...string) (string, error) {
		c := exec.Command(name, argv...)
		c.Dir = dir
		if env != nil {
			c.Env = env
		}
		out, err := c.CombinedOutput()
		if err != nil {
			return string(out), fmt.Errorf("%s %v failed: %w\n%s", name, argv, err, string(out))
		}
		return string(out), nil
	}

	headOut, err := runOut(root, nil, "git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	sourceCommit := strings.TrimSpace(headOut)
	if *sourceCommitFlag != "" && *sourceCommitFlag != sourceCommit {
		return fmt.Errorf("source commit mismatch: requested %s, HEAD is %s", *sourceCommitFlag, sourceCommit)
	}
	statusOut, err := runOut(root, nil, "git", "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	goVersionOut, err := runOut(root, buildEnv, "go", "version")
	if err != nil {
		return err
	}
	goEnvOut, err := runOut(root, buildEnv, "go", "env", "-json")
	if err != nil {
		return err
	}
	var goEnvMap map[string]string
	if err := json.Unmarshal([]byte(goEnvOut), &goEnvMap); err != nil {
		return err
	}

	var winSpec *windowsRuntimeSpec
	var winLegal map[string][]byte
	if isWindows {
		rawSpec, err := readBoundedRegular(filepath.Join(root, "scripts", "windows-runtime.json"), 1024*1024)
		if err != nil {
			return err
		}
		var s windowsRuntimeSpec
		if err := json.Unmarshal(rawSpec, &s); err != nil {
			return err
		}
		winLegal, err = verifyWindowsRuntime(s, buildEnv)
		if err != nil {
			return err
		}
		winSpec = &s
	}

	releaseVersion := *releaseVerFlag
	linkerFlags := ""
	if releaseVersion != "" {
		if err := versionMatches(root, releaseVersion); err != nil {
			return err
		}
		if len(statusOut) > 0 {
			return fmt.Errorf("release build requires an exact clean committed source")
		}
		wantGo, err := expectedGoVersion(root)
		if err != nil {
			return err
		}
		if goEnvMap["GOVERSION"] != wantGo {
			return fmt.Errorf("release build requires pinned Go toolchain %s, got %s", wantGo, goEnvMap["GOVERSION"])
		}
		linkerFlags = fmt.Sprintf("-X %s.ServerVersion=%s -X %s.SourceCommit=%s -X %s.Dirty=false -X %s.BuildMode=release",
			buildinfoPkg, releaseVersion, buildinfoPkg, sourceCommit, buildinfoPkg, buildinfoPkg)
	}
	if isWindows {
		linkerFlags += ` -linkmode=external -extldflags "-static -Wl,-Map,workflows-native-link.map"`
	}
	linkerFlags = strings.TrimSpace(linkerFlags)

	binName := "argo-workflows-ls"
	if isWindows {
		binName += ".exe"
	}
	binaryPath := filepath.Join(absOut, binName)
	buildArgs := []string{"build", "-mod=vendor", "-buildvcs=true", "-trimpath"}
	if linkerFlags != "" {
		buildArgs = append(buildArgs, "-ldflags", linkerFlags)
	}
	buildArgs = append(buildArgs, "-o", binaryPath, "./cmd/argo-workflows-ls")

	var linkMapMeta map[string]any
	retainWindowsMap := func(buildDir string) error {
		if !isWindows {
			return nil
		}
		afterLegal, err := verifyWindowsRuntime(*winSpec, buildEnv)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(afterLegal, winLegal) {
			return fmt.Errorf("windows runtime inputs changed during native build")
		}
		mapPath := filepath.Join(buildDir, "workflows-native-link.map")
		mapData, err := readBoundedRegular(mapPath, maxAssetBytes)
		if err != nil {
			return fmt.Errorf("missing or invalid Windows static linker map: %w", err)
		}
		dst := filepath.Join(absOut, "native-link.map")
		if err := os.WriteFile(dst, mapData, 0o644); err != nil {
			return err
		}
		_ = os.Remove(mapPath)
		linkMapMeta = map[string]any{
			"file":           "native-link.map",
			"sha256":         sha256Hex(mapData),
			"buildDirectory": buildDir,
		}
		return nil
	}

	if releaseVersion != "" {
		tmpDir, err := os.MkdirTemp("", "workflows-release-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		snapshot := filepath.Join(tmpDir, "source")
		if _, err := runOut(root, nil, "git", "worktree", "add", "--detach", snapshot, sourceCommit); err != nil {
			return err
		}
		defer func() {
			_, _ = runOut(root, nil, "git", "worktree", "remove", "--force", snapshot)
		}()
		if _, err := runOut(snapshot, buildEnv, "go", buildArgs...); err != nil {
			return err
		}
		if err := retainWindowsMap(snapshot); err != nil {
			return err
		}
	} else {
		if _, err := runOut(root, buildEnv, "go", buildArgs...); err != nil {
			return err
		}
		if err := retainWindowsMap(root); err != nil {
			return err
		}
	}

	if _, err := runOut(root, buildEnv, "go", "version", "-m", binaryPath); err != nil {
		return err
	}
	idCmd := exec.Command(binaryPath, "version", "--json")
	idOut, err := idCmd.Output()
	if err != nil {
		return fmt.Errorf("binary version --json failed: %w", err)
	}
	var identity map[string]any
	if err := json.Unmarshal(idOut, &identity); err != nil {
		return fmt.Errorf("decode identity JSON: %w", err)
	}
	if identity["product"] != "argo-workflows" || identity["analysisReady"] != true || identity["defaultTargetVersion"] != "auto" {
		return fmt.Errorf("unexpected native identity: %v", identity)
	}
	if releaseVersion != "" {
		if err := verifyReleaseIdentity(identity, releaseVersion, sourceCommit); err != nil {
			return err
		}
	}
	binBytes, err := readBoundedRegular(binaryPath, maxAssetBytes)
	if err != nil {
		return err
	}

	record := map[string]any{
		"schemaVersion":  1,
		"platform":       targetPlat,
		"sourceCommit":   sourceCommit,
		"sourceStatus":   statusOut,
		"dirty":          len(statusOut) > 0,
		"go":             goVersionOut,
		"goEnvironment":  goEnvOut,
		"linkerFlags":    linkerFlags,
		"buildMode":      identity["buildMode"],
		"productVersion": identity["serverVersion"],
		"binary":         binaryPath,
		"binarySha256":   sha256Hex(binBytes),
		"identity":       identity,
	}
	if winSpec != nil {
		record["windowsRuntime"] = winSpec
	}
	if linkMapMeta != nil {
		record["linkMap"] = linkMapMeta
	}
	encoded, err := canonicalPrettyJSON(record)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(absOut, "build.json"), encoded, 0o644); err != nil {
		return err
	}
	out, _ := canonicalCompactJSON(map[string]any{
		"passed":       true,
		"platform":     targetPlat,
		"binary":       binaryPath,
		"binarySha256": sha256Hex(binBytes),
		"build":        filepath.Join(absOut, "build.json"),
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func readSourceArchiveFiles(payload []byte) (map[string][]byte, string, error) {
	tr := tar.NewReader(bytes.NewReader(payload))
	files := map[string][]byte{}
	seen := map[string]bool{}
	var commit string
	provSet := map[string]bool{}
	for _, f := range provenanceFiles {
		provSet[f] = true
	}
	noticeTokens := []string{"LICENSE", "NOTICE", "COPYING", "COPYRIGHT", "PATENTS"}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if c, ok := hdr.PAXRecords["comment"]; ok {
				commit = c
			}
			continue
		}
		name := strings.TrimSuffix(hdr.Name, "/")
		if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
			return nil, "", fmt.Errorf("unsafe source archive member: %s", hdr.Name)
		}
		for _, part := range strings.Split(name, "/") {
			if part == "" || part == ".." {
				return nil, "", fmt.Errorf("unsafe source archive member: %s", hdr.Name)
			}
		}
		if seen[name] {
			return nil, "", fmt.Errorf("duplicate source archive member: %s", name)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			return nil, "", fmt.Errorf("non-regular source archive member: %s", hdr.Name)
		}
		seen[name] = true
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		parts := strings.Split(name, "/")
		baseUpper := strings.ToUpper(path.Base(name))
		dest := ""
		if name == "LICENSE" {
			dest = name
		} else if provSet[name] {
			dest = "provenance/" + name
		} else if len(parts) >= 2 && parts[0] == "licenses" && parts[1] == "windows-runtime" {
			dest = name
		} else if parts[0] == "vendor" || parts[0] == "schemas" {
			for _, tok := range noticeTokens {
				if strings.Contains(baseUpper, tok) {
					dest = "licenses/" + name
					break
				}
			}
		}
		if dest != "" {
			data, err := io.ReadAll(io.LimitReader(tr, maxAssetBytes+1))
			if err != nil {
				return nil, "", err
			}
			if int64(len(data)) > maxAssetBytes {
				return nil, "", fmt.Errorf("source archive member exceeds size limit: %s", name)
			}
			files[dest] = data
		}
	}

	if commit != "" && !gitCommitRe.MatchString(commit) {
		return nil, "", fmt.Errorf("source archive has an invalid Git commit comment: %q", commit)
	}
	for _, req := range append([]string{"LICENSE"}, provenanceFiles...) {
		if !seen[req] {
			return nil, "", fmt.Errorf("source archive is missing required file: %s", req)
		}
	}
	if _, ok := files["LICENSE"]; !ok {
		return nil, "", fmt.Errorf("source archive is missing LICENSE")
	}
	if _, ok := files["licenses/schemas/LICENSE"]; !ok {
		return nil, "", fmt.Errorf("source archive is missing licenses/schemas/LICENSE")
	}
	hasVendorNotice := false
	for k := range files {
		if strings.HasPrefix(k, "licenses/vendor/") {
			hasVendorNotice = true
			break
		}
	}
	if !hasVendorNotice {
		return nil, "", fmt.Errorf("native source archive lacks required vendor notices")
	}
	var winSpec windowsRuntimeSpec
	if err := json.Unmarshal(files["provenance/scripts/windows-runtime.json"], &winSpec); err != nil {
		return nil, "", err
	}
	if err := verifyWindowsNotices(winSpec, files); err != nil {
		return nil, "", err
	}
	return files, commit, nil
}

func readBuildMetadata(binaryPath string) (string, string, map[string]string, error) {
	out, err := exec.Command("go", "version", "-m", binaryPath).Output()
	if err != nil {
		return "", "", nil, fmt.Errorf("go version -m failed: %w", err)
	}
	build := string(out)
	lines := strings.Split(strings.TrimRight(build, "\r\n"), "\n")
	if len(lines) == 0 || !strings.Contains(lines[0], ": ") {
		return "", "", nil, fmt.Errorf("native has no Go build metadata")
	}
	firstLine := strings.TrimRight(lines[0], "\r")
	idx := strings.LastIndex(firstLine, ": ")
	goVersion := firstLine[idx+2:]
	settings := map[string]string{}
	mainPkg := ""
	for _, rawLine := range lines[1:] {
		line := strings.TrimRight(rawLine, "\r")
		fields := strings.Split(line, "\t")
		if len(fields) >= 3 && fields[1] == "path" {
			mainPkg = fields[2]
		}
		if len(fields) >= 3 && fields[1] == "build" {
			if k, v, ok := strings.Cut(fields[2], "="); ok {
				settings[k] = v
			}
		}
	}
	if mainPkg != mainPackagePath {
		return "", "", nil, fmt.Errorf("native Go main package mismatch: got %q", mainPkg)
	}
	activeGo, err := exec.Command("go", "env", "GOVERSION").Output()
	if err != nil {
		return "", "", nil, err
	}
	if strings.TrimSpace(string(activeGo)) != goVersion {
		return "", "", nil, fmt.Errorf("active Go toolchain (%s) must match native build (%s)", strings.TrimSpace(string(activeGo)), goVersion)
	}
	return build, goVersion, settings, nil
}

type packageResult struct {
	Folder       string `json:"folder"`
	Binary       string `json:"binary"`
	Zip          string `json:"zip"`
	ZipSHA256    string `json:"zipSha256"`
	BinarySHA256 string `json:"binarySha256"`
}

func packageNativeInternal(binaryPath, binaryHash, targetPlat, sourceArchivePath, sourceHash, outDir string) (packageResult, error) {
	var empty packageResult
	if !sha64Re.MatchString(binaryHash) || !sha64Re.MatchString(sourceHash) {
		return empty, fmt.Errorf("SHA-256 must be 64 lowercase hexadecimal characters")
	}
	absBin, err := filepath.Abs(binaryPath)
	if err != nil {
		return empty, err
	}
	payload, err := readBoundedRegular(absBin, maxAssetBytes)
	if err != nil {
		return empty, err
	}
	sourcePayload, err := readBoundedRegular(sourceArchivePath, 256*1024*1024)
	if err != nil {
		return empty, err
	}
	if sha256Hex(payload) != binaryHash || sha256Hex(sourcePayload) != sourceHash {
		return empty, fmt.Errorf("native or source archive SHA-256 mismatch")
	}
	host := hostPlatform()
	if targetPlat != host || !supportedPlatforms[host] {
		return empty, fmt.Errorf("package on the target native host; requested %s, host %s", targetPlat, host)
	}

	idCmd := exec.Command(absBin, "version", "--json")
	var idStdout, idStderr bytes.Buffer
	idCmd.Stdout = &idStdout
	idCmd.Stderr = &idStderr
	if err := idCmd.Run(); err != nil {
		return empty, fmt.Errorf("native version --json failed: %w (%s)", err, idStderr.String())
	}
	var identity map[string]any
	if err := json.Unmarshal(idStdout.Bytes(), &identity); err != nil {
		return empty, err
	}
	accepted, _ := identity["acceptedTargetVersions"].([]any)
	if identity["product"] != "argo-workflows" || identity["adapterContractVersion"] != float64(1) || identity["analysisReady"] != true || len(accepted) == 0 {
		return empty, fmt.Errorf("native product, readiness, contract, or accepted target mismatch")
	}
	buildTxt, goVersion, settings, err := readBuildMetadata(absBin)
	if err != nil {
		return empty, err
	}
	osName, arch, _ := strings.Cut(targetPlat, "/")
	if settings["GOOS"] != osName || settings["GOARCH"] != arch {
		return empty, fmt.Errorf("native build platform mismatch")
	}
	files, archiveCommit, err := readSourceArchiveFiles(sourcePayload)
	if err != nil {
		return empty, err
	}

	revision := settings["vcs.revision"]
	modified := settings["vcs.modified"]
	var nativeCommit any
	var nativeDirty any
	status := "unavailable"
	if revision != "" {
		if settings["vcs"] != "git" || modified != "false" {
			return empty, fmt.Errorf("native VCS metadata must describe a clean Git source snapshot")
		}
		if revision != archiveCommit {
			return empty, fmt.Errorf("native VCS revision (%s) does not match source archive commit (%s)", revision, archiveCommit)
		}
		status = "verified-vcs"
		nativeCommit = revision
		nativeDirty = false
	} else if modified != "" {
		nativeDirty = modified == "true"
	}
	var archCommitAny any
	if archiveCommit != "" {
		archCommitAny = archiveCommit
	}
	provenance := map[string]any{
		"status":        status,
		"archiveCommit": archCommitAny,
		"nativeCommit":  nativeCommit,
		"nativeDirty":   nativeDirty,
	}

	var winSpec *windowsRuntimeSpec
	if osName == "windows" {
		var ws windowsRuntimeSpec
		if err := json.Unmarshal(files["provenance/scripts/windows-runtime.json"], &ws); err != nil {
			return empty, err
		}
		actualNotices, err := verifyWindowsRuntime(ws, os.Environ())
		if err != nil {
			return empty, err
		}
		for k, v := range actualNotices {
			if !bytes.Equal(files[k], v) {
				return empty, fmt.Errorf("windows compiler notices do not match source archive: %s", k)
			}
		}
		winSpec = &ws
	}
	if identity["catalogHash"] != sha256Hex(files["provenance/compat/catalog.lock.json"]) {
		return empty, fmt.Errorf("native catalog hash does not match the source archive")
	}
	goRootOut, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return empty, err
	}
	goRoot := strings.TrimSpace(string(goRootOut))
	for _, name := range []string{"LICENSE", "PATENTS"} {
		data, err := readBoundedRegular(filepath.Join(goRoot, name), 4*1024*1024)
		if err != nil {
			return empty, fmt.Errorf("read Go %s: %w", name, err)
		}
		files["licenses/go/"+name] = data
	}

	rawLines := strings.Split(strings.TrimRight(buildTxt, "\r\n"), "\n")
	for i := range rawLines {
		rawLines[i] = strings.TrimRight(rawLines[i], "\r")
	}
	firstParts := strings.Split(rawLines[0], ": ")
	nativeBuildContent := "native: " + strings.Join(firstParts[1:], "\n") + "\n" + strings.Join(rawLines[1:], "\n") + "\n"
	files["provenance/native-build.txt"] = []byte(nativeBuildContent)
	files["provenance/native-version.stdout"] = idStdout.Bytes()
	files["provenance/native-version.stderr"] = idStderr.Bytes()

	nativeName := "argo-workflows-ls"
	if osName == "windows" {
		nativeName += ".exe"
	}
	files[nativeName] = payload
	files["README.txt"] = []byte(
		"Argo Workflows language server\n\n" +
			"Run argo-workflows-ls serve --stdio from any LSP-capable editor.\n" +
			"Run argo-workflows-ls check --help for the standalone validator.\n" +
			"No editor, Rust toolchain or network access is required for analysis.\n" +
			"Retain the included licenses and provenance when redistributing.\n",
	)

	filesSha := map[string]string{}
	for k, v := range files {
		filesSha[k] = sha256Hex(v)
	}
	manifest := map[string]any{
		"schemaVersion":       1,
		"product":             "argo-workflows",
		"platform":            targetPlat,
		"binarySha256":        binaryHash,
		"binarySize":          len(payload),
		"identity":            identity,
		"sourceArchiveSha256": sourceHash,
		"sourceIdentity":      provenance,
		"toolchain":           map[string]any{"goVersion": goVersion},
		"filesSha256":         filesSha,
	}
	if winSpec != nil {
		manifest["windowsRuntime"] = winSpec
	}
	manifestBytes, err := canonicalPrettyJSON(manifest)
	if err != nil {
		return empty, err
	}
	files["native/manifest.json"] = manifestBytes

	absOut, err := filepath.Abs(outDir)
	if err != nil {
		return empty, err
	}
	verStr, _ := identity["serverVersion"].(string)
	pkgName := "argo-workflows-ls-" + verStr + "-" + strings.ReplaceAll(targetPlat, "/", "-")
	folder := filepath.Join(absOut, pkgName)
	zipPath := filepath.Join(absOut, pkgName+".zip")
	if _, err := os.Lstat(folder); err == nil {
		return empty, fmt.Errorf("output folder already exists: %s", folder)
	}
	if _, err := os.Lstat(zipPath); err == nil {
		return empty, fmt.Errorf("output zip already exists: %s", zipPath)
	}
	if err := os.MkdirAll(absOut, 0o755); err != nil {
		return empty, err
	}
	tmpDir, err := os.MkdirTemp(absOut, ".native-package-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(tmpDir)

	stageFolder := filepath.Join(tmpDir, pkgName)
	if err := os.Mkdir(stageFolder, 0o755); err != nil {
		return empty, err
	}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestCompression)
	})
	fixedTime := time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

	for _, rel := range keys {
		data := files[rel]
		mode := os.FileMode(0o644)
		unixAttr := uint32(0o100644) << 16
		if rel == nativeName {
			mode = 0o755
			unixAttr = uint32(0o100755) << 16
		}
		dst := filepath.Join(stageFolder, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return empty, err
		}
		if err := os.WriteFile(dst, data, mode); err != nil {
			return empty, err
		}
		_ = os.Chmod(dst, mode)

		zh := &zip.FileHeader{
			Name:               pkgName + "/" + rel,
			Method:             zip.Deflate,
			CreatorVersion:     (3 << 8) | 20, // Unix
			ExternalAttrs:      unixAttr,
			Modified:           fixedTime,
			UncompressedSize64: uint64(len(data)),
		}
		w, err := zw.CreateHeader(zh)
		if err != nil {
			return empty, err
		}
		if _, err := w.Write(data); err != nil {
			return empty, err
		}
	}
	if err := zw.Close(); err != nil {
		return empty, err
	}
	zipBytes := zipBuf.Bytes()
	stagedZip := filepath.Join(tmpDir, pkgName+".zip")
	if err := os.WriteFile(stagedZip, zipBytes, 0o644); err != nil {
		return empty, err
	}
	if err := os.Rename(stageFolder, folder); err != nil {
		return empty, err
	}
	if err := os.Rename(stagedZip, zipPath); err != nil {
		return empty, err
	}
	return packageResult{
		Folder:       folder,
		Binary:       filepath.Join(folder, nativeName),
		Zip:          zipPath,
		ZipSHA256:    sha256Hex(zipBytes),
		BinarySHA256: binaryHash,
	}, nil
}

func cmdPackageNative(args []string) error {
	fs := flag.NewFlagSet("package-native", flag.ContinueOnError)
	binFlag := fs.String("binary", "", "path to compiled binary")
	shaFlag := fs.String("sha256", "", "expected binary SHA-256")
	platFlag := fs.String("platform", "", "host platform os/arch")
	srcFlag := fs.String("source-archive", "", "git source archive tar")
	srcShaFlag := fs.String("source-sha256", "", "expected source archive SHA-256")
	outFlag := fs.String("output", "dist", "output directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *binFlag == "" || *shaFlag == "" || *platFlag == "" || *srcFlag == "" || *srcShaFlag == "" {
		return fmt.Errorf("--binary, --sha256, --platform, --source-archive, and --source-sha256 are required")
	}
	res, err := packageNativeInternal(*binFlag, *shaFlag, *platFlag, *srcFlag, *srcShaFlag, *outFlag)
	if err != nil {
		return err
	}
	out, _ := canonicalCompactJSON(res)
	_, _ = os.Stdout.Write(out)
	return nil
}
