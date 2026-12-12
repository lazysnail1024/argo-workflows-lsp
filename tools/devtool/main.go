// Command devtool provides native build, packaging, release staging,
// oracle tool installation, modeled-rule verification, and schema utilities.
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/flate"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

type (
	obj            = map[string]any
	toolErr        struct{ err error }
	pinnedToolSpec struct{ Name, Version, URL, SHA256, Member, RelOut string }
	winRuntimeSpec struct {
		Distribution  string            `json:"distribution"`
		ArchiveURL    string            `json:"archiveURL"`
		ArchiveSHA256 string            `json:"archiveSHA256"`
		RuntimeFiles  map[string]string `json:"runtimeFiles"`
		LegalFiles    map[string]string `json:"legalFiles"`
	}
	packageResult struct {
		Folder       string `json:"folder"`
		Binary       string `json:"binary"`
		Zip          string `json:"zip"`
		ZipSHA256    string `json:"zipSha256"`
		BinarySHA256 string `json:"binarySha256"`
	}
)

const mainPackagePath, buildinfoPkg, maxAssetBytes = "github.com/lazysnail1024/argo-workflows-lsp/cmd/argo-workflows-ls", "github.com/lazysnail1024/argo-workflows-lsp/internal/buildinfo", 128 * 1024 * 1024

var (
	supportedPlatforms                                                                                          = wordSet("linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64")
	provenanceFiles                                                                                             = []string{"VERSION", "go.mod", "go.sum", "contracts/toolkit.lock.json", "compat/catalog.lock.json", "scripts/windows-runtime.json"}
	noticeTokens                                                                                                = strings.Fields("LICENSE NOTICE COPYING COPYRIGHT PATENTS")
	windowsSystemDLLs                                                                                           = wordSet("kernel32.dll msvcrt.dll ntdll.dll ws2_32.dll advapi32.dll shell32.dll user32.dll iphlpapi.dll bcrypt.dll secur32.dll crypt32.dll ole32.dll oleaut32.dll combase.dll ucrtbase.dll")
	modeledRulesSet                                                                                             = wordSet("argument-value-from template-empty-arguments argument-configmap dag-omitted workflow-parameters-json external-exit argument-overwrites-default argument-value-from-restriction absent-output-marker")
	sha40Re, sha64Re, gitCommitRe, releaseSemverRe, exactVerRe, safeIDRe, safeAssetNameRe, hexAddrRe, dllNameRe = regexp.MustCompile(`^[0-9a-f]{40}$`), regexp.MustCompile(`^[0-9a-f]{64}$`), regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`), regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:alpha|beta|rc)\.(?:0|[1-9][0-9]*))?$`), regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`), regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`), regexp.MustCompile(`^[A-Za-z0-9._-]+$`), regexp.MustCompile(`0x[0-9a-fA-F]+`), regexp.MustCompile(`DLL Name:\s*(\S+)`)
	pinnedOracleTools                                                                                           = []pinnedToolSpec{
		{"argo", "3.6.0", "https://github.com/argoproj/argo-workflows/releases/download/v3.6.0/argo-linux-amd64.gz", "fa527acfeebc3a8c74a015883ff0ad97ac1114796389289eea631f5073a93343", "", "argo"},
		{"helm", "3.19.0", "https://get.helm.sh/helm-v3.19.0-linux-amd64.tar.gz", "a7f81ce08007091b86d8bd696eb4d86b8d0f2e1b9f6c714be62f82f96a594496", "linux-amd64/helm", "helm"},
		{"helm4", "4.3.1", "https://get.helm.sh/helm-v4.3.1-linux-amd64.tar.gz", "0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b", "linux-amd64/helm", filepath.Join("helm4", "helm")},
	}
)

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(s) {
		m[w] = true
	}
	return m
}
func pick[T any](c bool, a, b T) T                            { return map[bool]T{true: a, false: b}[c] }
func fail(f string, a ...any)                                 { panic(toolErr{fmt.Errorf(f, a...)}) }
func check(e error)                                           { require(e == nil, "%v", e) }
func must[T any](v T, e error) T                              { check(e); return v }
func require(ok bool, f string, a ...any)                     { doIf(!ok, func() { fail(f, a...) }) }
func hostPlatform() string                                    { return runtime.GOOS + "/" + runtime.GOARCH }
func sha256Hex(b []byte) string                               { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func decodeJSON[T any](b []byte) (v T)                        { check(json.Unmarshal(b, &v)); return v }
func readJSON[T any](p string, lim int64) T                   { return decodeJSON[T](readBoundedRegular(p, lim)) }
func writeCompactJSON(v any)                                  { _, _ = os.Stdout.Write(encodeJSON(v, false)) }
func sortedKeys[V any](m map[string]V) []string               { return slices.Sorted(maps.Keys(m)) }
func exeSuffix(isWin bool) string                             { return pick(isWin, ".exe", "") }
func goEnv(k string) string                                   { return strings.TrimSpace(string(runCmd("", nil, "go", "env", k))) }
func addIf[T any](s *[]T, ok bool, v ...T)                    { doIf(ok, func() { *s = append(*s, v...) }) }
func putIf[K comparable, V any](m map[K]V, k K, v V, ok bool) { doIf(ok, func() { m[k] = v }) }
func writeFilePerm(p string, b []byte, m os.FileMode) {
	check(os.MkdirAll(filepath.Dir(p), 0o755))
	check(os.WriteFile(p, b, m))
}
func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func each[T any](s []T, fn func(T)) {
	for _, x := range s {
		fn(x)
	}
}
func reqFlags(fl map[string]string, ks ...string) {
	each(ks, func(k string) { require(fl[k] != "", "--%s is required", k) })
}
func encodeJSON(v any, pretty bool) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	doIf(pretty, func() { enc.SetIndent("", "  ") })
	check(enc.Encode(v))
	return buf.Bytes()
}
func parseStrFlags(name string, args []string, kv ...string) map[string]string {
	fs, ptrs, out := flag.NewFlagSet(name, flag.ContinueOnError), map[string]*string{}, map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		ptrs[kv[i]] = fs.String(kv[i], kv[i+1], "")
	}
	check(fs.Parse(args))
	for k, p := range ptrs {
		out[k] = *p
	}
	return out
}
func validRelPath(name string, allowColon bool) bool {
	return name != "" && !strings.HasPrefix(name, "/") && !strings.Contains(name, "\\") && (allowColon || !strings.Contains(name, ":")) && !slices.ContainsFunc(strings.Split(name, "/"), func(p string) bool { return p == "" || p == ".." })
}
func isNoticeFile(base string) bool {
	return slices.ContainsFunc(noticeTokens, func(tok string) bool { return strings.Contains(strings.ToUpper(base), tok) })
}
func runCmd(dir string, env []string, name string, argv ...string) []byte {
	c := exec.Command(name, argv...)
	c.Dir, c.Env = dir, env
	out, err := c.CombinedOutput()
	require(err == nil, "%s %v failed: %v\n%s", name, argv, err, string(out))
	return out
}
func findRepoRoot(explicit string) string {
	if explicit != "" {
		return must(filepath.Abs(explicit))
	}
	for dir := must(os.Getwd()); ; dir = filepath.Dir(dir) {
		_, e1 := os.Stat(filepath.Join(dir, "go.mod"))
		if _, e2 := os.Stat(filepath.Join(dir, "VERSION")); e1 == nil && e2 == nil {
			return dir
		}
		require(filepath.Dir(dir) != dir, "repository root with go.mod and VERSION not found")
	}
}
func readBoundedRegular(p string, limit int64) []byte {
	info := must(os.Lstat(p))
	require(info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() <= limit, "invalid or oversized regular file: %s", p)
	f := must(os.Open(p))
	defer f.Close()
	require(must(f.Stat()).Mode().IsRegular(), "expected regular file: %s", p)
	data := must(io.ReadAll(io.LimitReader(f, limit+1)))
	require(int64(len(data)) <= limit, "file exceeds size limit (%d bytes): %s", limit, p)
	return data
}
func expectedGoVersion(root string) string {
	for line := range strings.SplitSeq(string(readBoundedRegular(filepath.Join(root, "go.mod"), 1024*1024)), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "go" {
			return "go" + f[1]
		}
	}
	fail("go directive not found in go.mod")
	return ""
}
func parseBuildMetadata(text string) (goVersion, mainPkg string, settings, deps map[string]string) {
	settings, deps = map[string]string{}, map[string]string{}
	for i, raw := range strings.Split(strings.TrimRight(text, "\r\n"), "\n") {
		if r := strings.TrimRight(raw, "\r"); i == 0 {
			doIf(strings.Contains(r, ": "), func() { goVersion = r[strings.LastIndex(r, ": ")+2:] })
		} else if f := strings.Split(r, "\t"); len(f) >= 3 && f[1] == "path" {
			mainPkg = f[2]
		} else if len(f) >= 3 && f[1] == "build" {
			k, v, ok := strings.Cut(f[2], "=")
			putIf(settings, k, v, ok)
		} else if len(f) >= 4 && f[1] == "dep" {
			deps[f[2]] = f[3]
		}
	}
	return
}
func collectModuleNotices(goMod, goSum []byte, deps map[string]string) map[string][]byte {
	require(len(deps) > 0, "native binary has no linked module dependencies")
	tmpDir := must(os.MkdirTemp("", "workflows-modnotices-"))
	defer os.RemoveAll(tmpDir)
	check(os.WriteFile(filepath.Join(tmpDir, "go.mod"), goMod, 0o644))
	check(os.WriteFile(filepath.Join(tmpDir, "go.sum"), goSum, 0o644))
	cmd := exec.Command("go", append([]string{"list", "-mod=readonly", "-m", "-json"}, sortedKeys(deps)...)...)
	cmd.Dir, cmd.Env = tmpDir, append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok {
		fail("go list module notices failed: %v\n%s", err, string(ee.Stderr))
	}
	check(err)
	notices, seen := map[string][]byte{}, map[string]bool{}
	for dec := json.NewDecoder(bytes.NewReader(out)); dec.More(); {
		var m struct{ Path, Version, Dir string }
		check(dec.Decode(&m))
		if wantVer, ok := deps[m.Path]; ok {
			require(m.Version == wantVer && m.Dir != "", "module %s version/dir mismatch: got %s (%q), want %s", m.Path, m.Version, m.Dir, wantVer)
			seen[m.Path] = true
			check(filepath.WalkDir(m.Dir, func(p string, d fs.DirEntry, walkErr error) error {
				doIf(walkErr == nil && !d.IsDir() && isNoticeFile(d.Name()), func() {
					notices["licenses/vendor/"+m.Path+"/"+filepath.ToSlash(must(filepath.Rel(m.Dir, p)))] = readBoundedRegular(p, maxAssetBytes)
				})
				return walkErr
			}))
		}
	}
	require(len(seen) == len(deps) && len(notices) > 0, "missing module license notices (%d/%d modules, %d notices)", len(seen), len(deps), len(notices))
	return notices
}
func fetchURL(client *http.Client, u string, maxBytes int64) ([]byte, int) {
	lastErr := error(nil)
	for attempt := range 4 {
		req := must(http.NewRequest(http.MethodGet, u, nil))
		req.Header.Set("User-Agent", "argo-workflows-lsp-devtool")
		if resp, err := client.Do(req); err == nil {
			b, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
			resp.Body.Close()
			if rerr == nil && (resp.StatusCode == http.StatusNotFound || resp.StatusCode >= 200 && resp.StatusCode < 300) {
				return b, resp.StatusCode
			}
			lastErr = fmt.Errorf("HTTP %d / %v from %s", resp.StatusCode, rerr, u)
		} else {
			lastErr = err
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	fail("fetch %s failed: %v", u, lastErr)
	return nil, 0
}
func main() {
	defer func() {
		if r := recover(); r != nil {
			te, ok := r.(toolErr)
			doIf(!ok, func() { panic(r) })
			fmt.Fprintln(os.Stderr, te.err)
			os.Exit(2)
		}
	}()
	cmds := map[string]func([]string){
		"native-build": cmdNativeBuild, "package-native": cmdPackageNative, "release-version": cmdReleaseVersion,
		"release-stage": cmdReleaseStage, "release-collect": cmdReleaseCollect, "release-verify-tag": cmdReleaseVerifyTag,
		"verify-reports": cmdVerifyReports, "run-e2e": cmdRunE2E, "install-tools": cmdInstallTools,
		"install-tla": cmdInstallTLA, "verify-tla": cmdVerifyTLA,
		"check-modeled-rules": cmdCheckModeledRules, "collect-catalog": cmdCollectCatalog, "normalize-schemas": cmdNormalizeSchemas,
		"lint-repo": cmdLintRepo,
	}
	if len(os.Args) < 2 || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Fprintln(os.Stderr, "usage: devtool <native-build|package-native|release-version|release-stage|release-collect|release-verify-tag|verify-reports|run-e2e|install-tools|install-tla|verify-tla|check-modeled-rules|collect-catalog|normalize-schemas|lint-repo> [flags]")
		doIf(len(os.Args) < 2, func() { os.Exit(2) })
		return
	}
	fn, ok := cmds[os.Args[1]]
	require(ok, "unknown subcommand %q", os.Args[1])
	fn(os.Args[2:])
}
func cmdInstallTools(args []string) {
	fl := parseStrFlags("install-tools", args, "output", "", "only", "all")
	doIf(fl["output"] == "" || hostPlatform() != "linux/amd64", func() { fail("--output is required on linux/amd64") })
	selected := []pinnedToolSpec(nil)
	each(pinnedOracleTools, func(s pinnedToolSpec) { addIf(&selected, fl["only"] == "all" || fl["only"] == s.Name, s) })
	require(len(selected) > 0, "unknown --only value %q", fl["only"])
	client, manifest := &http.Client{Timeout: 180 * time.Second}, make([]obj, 0, len(selected))
	for _, spec := range selected {
		payload, status := fetchURL(client, spec.URL, 256*1024*1024)
		require(status == http.StatusOK && sha256Hex(payload) == spec.SHA256, "%s download/SHA mismatch", spec.Name)
		gr, executable := must(gzip.NewReader(bytes.NewReader(payload))), []byte(nil)
		if spec.Member == "" {
			executable = must(io.ReadAll(io.LimitReader(gr, 256*1024*1024)))
		} else {
			for tr := tar.NewReader(gr); ; {
				if hdr, err := tr.Next(); err == io.EOF {
					break
				} else {
					check(err)
					if hdr.Name == spec.Member {
						executable = must(io.ReadAll(io.LimitReader(tr, 256*1024*1024)))
						break
					}
				}
			}
		}
		gr.Close()
		require(len(executable) > 0, "%s archive missing %s", spec.Name, spec.Member)
		target := filepath.Join(fl["output"], spec.RelOut)
		writeFilePerm(target, executable, 0o755)
		_ = os.Chmod(target, 0o755)
		manifest = append(manifest, obj{"tool": spec.Name, "version": spec.Version, "url": spec.URL, "archiveSha256": spec.SHA256, "binarySha256": sha256Hex(executable)})
	}
	writeFilePerm(filepath.Join(fl["output"], "manifest.json"), encodeJSON(manifest, true), 0o644)
}
func parseSemver3(s string) (out [3]int, ok bool) {
	if exactVerRe.MatchString(s) {
		for i, p := range strings.Split(s, ".") {
			out[i], _ = strconv.Atoi(p)
		}
		ok = true
	}
	return
}
func cmpSemver3(a, b [3]int) int {
	return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]), cmp.Compare(a[2], b[2]))
}
func cmdCheckModeledRules(args []string) {
	fl := parseStrFlags("check-modeled-rules", args, "manifest", "", "catalog", "", "source-dir", "", "root", "")
	root, errs := findRepoRoot(fl["root"]), []string{}
	assert := func(cond bool, msg string) { addIf(&errs, !cond, msg) }
	manifestRaw, catalogRaw := readBoundedRegular(cmp.Or(fl["manifest"], filepath.Join(root, "compat", "modeled-rules.json")), 16*1024*1024), readBoundedRegular(cmp.Or(fl["catalog"], filepath.Join(root, "compat", "catalog.lock.json")), 32*1024*1024)
	type fnEv struct {
		SourceID, Function, SHA256             string
		StartByte, EndByte, StartLine, EndLine int
	}
	manifest, catalog := decodeJSON[struct {
		SchemaVersion int
		Product       string
		Coverage      struct {
			Kind, CatalogPinSetSHA256                                       string
			AllCatalogRuntimeSourcesAudited, UpstreamRuntimeExecutionProved bool
			CatalogVersionCount                                             int
		}
		Sources []struct {
			ID, Repository, Version, Commit, UpstreamPath, URL, SHA256, GitBlobSHA1 string
			Bytes                                                                   int
		}
		Rules []struct {
			ID, ModelCondition               string
			BehaviorScenarioIDs, Limitations []string
			FeatureEnabledRanges             []struct{ MinInclusive, MaxExclusive string }
			Boundaries                       []struct{ Before, After string }
			Evidence                         []struct {
				SourceID           string
				Functions, Callers []fnEv
			}
			ConstantEvidence *struct {
				SourceID, Name string
				Value          any
				Line           int
			}
		}
	}](manifestRaw), decodeJSON[struct {
		Versions []struct{ Version, UpstreamCommit, SchemaSha256 string }
	}](catalogRaw)
	pins, schemaPins, pinIndex := make([][2]string, 0, len(catalog.Versions)), make([][2]string, 0, len(catalog.Versions)), map[string]string{}
	for _, row := range catalog.Versions {
		pins, schemaPins, pinIndex[row.Version] = append(pins, [2]string{row.Version, row.UpstreamCommit}), append(schemaPins, [2]string{row.Version, row.SchemaSha256}), row.UpstreamCommit
		_, ok := parseSemver3(row.Version)
		assert(ok && sha40Re.MatchString(row.UpstreamCommit), "invalid catalog version/commit: "+row.Version)
	}
	pinHash, schemaPinHash := sha256Hex(bytes.TrimSuffix(encodeJSON(pins, false), []byte("\n"))), sha256Hex(bytes.TrimSuffix(encodeJSON(schemaPins, false), []byte("\n")))
	assert(len(pinIndex) == len(pins) && manifest.SchemaVersion == 1 && manifest.Product == "argo-workflows" && manifest.Coverage.Kind == "boundary-samples" && !manifest.Coverage.AllCatalogRuntimeSourcesAudited && !manifest.Coverage.UpstreamRuntimeExecutionProved && manifest.Coverage.CatalogVersionCount == len(catalog.Versions) && manifest.Coverage.CatalogPinSetSHA256 == pinHash, "invalid manifest coverage/catalog pin")
	sourceIndex, blobs, sampledReleases, ruleIDs, usedSources, funcCount := map[string]int{}, map[string][]byte{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, 0
	for idx, src := range manifest.Sources {
		sourceIndex[src.ID], sampledReleases[src.Version] = idx, true
		assert(safeIDRe.MatchString(src.ID) && src.Repository == "argoproj/argo-workflows" && pinIndex[src.Version] == src.Commit && src.Commit != "" && sha64Re.MatchString(src.SHA256) && sha40Re.MatchString(src.GitBlobSHA1) && src.Bytes > 0 && src.URL == "https://github.com/"+src.Repository+"/blob/"+src.Commit+"/"+src.UpstreamPath, "invalid source metadata: "+src.ID)
		if blob, err := os.ReadFile(filepath.Join(fl["source-dir"], src.ID+".go.txt")); fl["source-dir"] != "" && safeIDRe.MatchString(src.ID) {
			assert(err == nil || os.IsNotExist(err), fmt.Sprintf("read source %s: %v", src.ID, err))
			doIf(err == nil, func() {
				h := sha1.New()
				_, _ = fmt.Fprintf(h, "blob %d\x00%s", len(blob), blob)
				blobs[src.ID] = blob
				assert(len(blob) == src.Bytes && sha256Hex(blob) == src.SHA256 && hex.EncodeToString(h.Sum(nil)) == src.GitBlobSHA1, "source digest mismatch: "+src.ID)
			})
		}
	}
	assert(len(sourceIndex) == len(manifest.Sources), "duplicate source IDs")
	verifyFn := func(sourceID string, f fnEv) {
		funcCount, usedSources[sourceID] = funcCount+1, true
		sIdx, ok := sourceIndex[sourceID]
		assert(ok && f.Function != "" && sha64Re.MatchString(f.SHA256) && f.StartLine > 0 && f.StartLine <= f.EndLine && (!ok || f.StartByte >= 0 && f.StartByte < f.EndByte && f.EndByte <= manifest.Sources[sIdx].Bytes), "invalid function metadata: "+sourceID+"/"+f.Function)
		if blob, has := blobs[sourceID]; has && f.StartByte >= 0 && f.EndByte <= len(blob) && f.StartByte < f.EndByte {
			decl := blob[f.StartByte:f.EndByte]
			header, _, _ := bytes.Cut(decl, []byte("{"))
			assert(sha256Hex(decl) == f.SHA256 && bytes.Count(blob[:f.StartByte], []byte("\n"))+1 == f.StartLine && bytes.Count(blob[:f.EndByte-1], []byte("\n"))+1 == f.EndLine && bytes.HasPrefix(decl, []byte("func ")) && bytes.HasSuffix(decl, []byte("}")) && regexp.MustCompile(`\b`+regexp.QuoteMeta(f.Function)+`\s*\(`).Match(header), "function mismatch: "+sourceID+"/"+f.Function)
		}
	}
	for _, rule := range manifest.Rules {
		rid, ranges, prevHi := rule.ID, [][2][3]int(nil), (*[3]int)(nil)
		assert(!ruleIDs[rid] && reflect.DeepEqual(rule.BehaviorScenarioIDs, []string{"wf-compatibility/" + rid}) && rule.ModelCondition != "" && len(rule.Limitations) > 0 && len(rule.FeatureEnabledRanges) > 0, "invalid rule header: "+rid)
		ruleIDs[rid] = true
		for _, r := range rule.FeatureEnabledRanges {
			lo, ok1 := parseSemver3(r.MinInclusive)
			hi, ok2 := parseSemver3(r.MaxExclusive)
			assert(ok1 && ok2 && cmpSemver3(lo, hi) < 0 && (prevHi == nil || cmpSemver3(*prevHi, lo) <= 0), "invalid range in "+rid)
			prevHi, ranges = &hi, append(ranges, [2][3]int{lo, hi})
			assert(slices.ContainsFunc(slices.Collect(maps.Keys(pinIndex)), func(rel string) bool {
				rv, _ := parseSemver3(rel)
				return cmpSemver3(lo, rv) <= 0 && cmpSemver3(rv, hi) < 0
			}), "range contains no catalog release: "+rid)
		}
		inRanges := func(v string) bool {
			rv, ok := parseSemver3(v)
			return ok && slices.ContainsFunc(ranges, func(r [2][3]int) bool { return cmpSemver3(r[0], rv) <= 0 && cmpSemver3(rv, r[1]) < 0 })
		}
		for _, b := range rule.Boundaries {
			assert(pinIndex[b.Before] != "" && pinIndex[b.After] != "" && !inRanges(b.Before) && inRanges(b.After), "invalid boundary in "+rid)
		}
		for _, ev := range rule.Evidence {
			each(ev.Functions, func(f fnEv) { verifyFn(ev.SourceID, f) })
			each(ev.Callers, func(c fnEv) { verifyFn(c.SourceID, c) })
		}
		if ce := rule.ConstantEvidence; ce != nil {
			_, ok := sourceIndex[ce.SourceID]
			usedSources[ce.SourceID] = true
			assert(ok, "unknown constant source: "+rid)
			if blob, has := blobs[ce.SourceID]; has {
				lines := strings.Split(string(blob), "\n")
				assert(ce.Line > 0 && ce.Line <= len(lines) && strings.Contains(lines[ce.Line-1], ce.Name) && strings.Contains(lines[ce.Line-1], string(must(json.Marshal(ce.Value)))), "constant source differs: "+rid)
			}
		}
	}
	assert(reflect.DeepEqual(ruleIDs, modeledRulesSet), "modeled rule IDs mismatch")
	for sid := range sourceIndex {
		assert(usedSources[sid], "unused source entry: "+sid)
	}
	_, _ = os.Stdout.Write(encodeJSON(obj{"schemaVersion": 1, "kind": "modeled-rule-provenance-check", "networkUsed": false, "runtimeExecutionProved": false, "allCatalogRuntimeSourcesAudited": false, "catalogVersionCount": len(catalog.Versions), "catalogPinSetSHA256": pinHash, "catalogDeclaredSchemaIdentitySHA256": schemaPinHash, "modeledRulesSHA256": sha256Hex(manifestRaw), "ruleCount": len(manifest.Rules), "sourceFileCount": len(manifest.Sources), "sampledReleaseCount": len(sampledReleases), "functionAndCallerCount": funcCount, "exactLocalSourcesVerified": len(blobs), "valid": len(errs) == 0, "errors": errs}, true))
	require(len(errs) == 0, "modeled-rule provenance validation failed (%d errors)", len(errs))
}
func cmdCollectCatalog(args []string) {
	provDir, rawTags := filepath.Join(findRepoRoot(parseStrFlags("collect-catalog", args, "root", "")["root"]), "compat", "upstream"), must(exec.Command("git", "ls-remote", "--tags", "https://github.com/argoproj/argo-workflows.git").Output())
	writeFilePerm(filepath.Join(provDir, "tags.txt"), rawTags, 0o644)
	client, total := &http.Client{Timeout: 60 * time.Second}, 0
	for page := 1; ; page++ {
		raw, status := fetchURL(client, fmt.Sprintf("https://api.github.com/repos/argoproj/argo-workflows/releases?per_page=100&page=%d", page), 64*1024*1024)
		require(status == http.StatusOK, "fetch GitHub releases page %d: HTTP %d", page, status)
		writeFilePerm(filepath.Join(provDir, fmt.Sprintf("releases-%d.json", page)), raw, 0o644)
		if items := decodeJSON[[]obj](raw); func() bool { total += len(items); return len(items) < 100 }() {
			break
		}
	}
	writeCompactJSON(obj{"releasesRecorded": total, "tagsBytes": len(rawTags)})
}
func cmdNormalizeSchemas(args []string) {
	fs := flag.NewFlagSet("normalize-schemas", flag.ContinueOnError)
	rootFlag, checkOnly := fs.String("root", "", ""), fs.Bool("check", false, "")
	check(fs.Parse(args))
	root := findRepoRoot(*rootFlag)
	cmdCheckModeledRules([]string{"--root", root})
	catalog, allowedKW := readJSON[obj](filepath.Join(root, "compat", "catalog.lock.json"), 32*1024*1024), wordSet("type properties required items format default anyOf allOf oneOf not additionalProperties pattern enum const description title nullable minimum maximum exclusiveMinimum exclusiveMaximum minLength maxLength minItems maxItems uniqueItems minProperties maxProperties multipleOf x-kubernetes-map-type x-kubernetes-int-or-string x-kubernetes-list-type x-kubernetes-list-map-keys x-kubernetes-preserve-unknown-fields x-kubernetes-validations")
	atMostOne := func(names []string) obj {
		var allOf []any
		for i := range names {
			for j := i + 1; j < len(names); j++ {
				allOf = append(allOf, obj{"not": obj{"required": []any{names[i], names[j]}}})
			}
		}
		return obj{"allOf": allOf}
	}
	countExpr := func(names []string, base string) string {
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = "(has(" + base + "." + n + ") ? 1 : 0)"
		}
		return strings.Join(parts, " + ") + " <= 1"
	}
	artNames, tplNames := strings.Fields("s3 git http artifactory hdfs raw oss gcs azure plugin"), strings.Fields("container script dag steps resource suspend containerSet data http plugin")
	celFixed, celSeen := map[string]obj{
		countExpr(artNames, "self"):                     atMostOne(artNames),
		"self.all(t, " + countExpr(tplNames, "t") + ")": {"items": atMostOne(tplNames)},
		"!has(self.depends) || !has(self.dependencies)": {"not": obj{"required": []any{"depends", "dependencies"}}},
		"!has(self.depends) || !has(self.continueOn)":   {"not": obj{"required": []any{"depends", "continueOn"}}},
		"!(has(self.count) && has(self.end))":           {"not": obj{"required": []any{"count", "end"}}},
		"(has(self.manifest) && !has(self.manifestFrom)) || (!has(self.manifest) && has(self.manifestFrom)) || (!has(self.manifest) && !has(self.manifestFrom))": {"not": obj{"required": []any{"manifest", "manifestFrom"}}},
		"!has(self.realtime) || !self.realtime || !self.value.contains('resourcesDuration.')":                                                                    {"not": obj{"required": []any{"realtime", "value"}, "properties": obj{"realtime": obj{"const": true}, "value": obj{"pattern": `resourcesDuration\.`}}}},
		"!(has(self.depends) || has(self.dependencies)) || !self.name.matches('^[0-9]')":                                                                         {"not": obj{"required": []any{"name"}, "properties": obj{"name": obj{"pattern": "^[0-9]"}}, "anyOf": []any{obj{"required": []any{"depends"}}, obj{"required": []any{"dependencies"}}}}},
		`self.all(t, !(has(t.timeout) && t.timeout != "" && (has(t.steps) || has(t.dag))))`:                                                                      {"items": obj{"not": obj{"required": []any{"timeout"}, "properties": obj{"timeout": obj{"not": obj{"const": ""}}}, "anyOf": []any{obj{"required": []any{"steps"}}, obj{"required": []any{"dag"}}}}}},
		"self.all(t, !(has(t.activeDeadlineSeconds) && (has(t.steps) || has(t.dag))))":                                                                           {"items": obj{"not": obj{"required": []any{"activeDeadlineSeconds"}, "anyOf": []any{obj{"required": []any{"steps"}}, obj{"required": []any{"dag"}}}}}},
	}, map[string]bool{}
	var normNode func(any) any
	normNode = func(val any) any {
		if b, ok := val.(bool); ok {
			return b
		}
		m, ok := val.(obj)
		require(ok, "schema node must be object or boolean")
		res := make(obj, len(m))
		for k, v := range m {
			require(allowedKW[k], "unreviewed schema keyword: %s", k)
			res[k] = v
		}
		celVals, _ := res["x-kubernetes-validations"].([]any)
		nullable, _ := res["nullable"].(bool)
		delete(res, "x-kubernetes-validations")
		delete(res, "nullable")
		if nullable {
			if s, ok := res["type"].(string); ok {
				res["type"] = []any{s, "null"}
			} else if t, ok := res["type"].([]any); ok && !strings.Contains(fmt.Sprint(t), "null") {
				res["type"] = append(slices.Clone(t), "null")
			}
		}
		for _, pair := range [][2]string{{"exclusiveMinimum", "minimum"}, {"exclusiveMaximum", "maximum"}} {
			if b, ok := res[pair[0]].(bool); ok {
				delete(res, pair[0])
				doIf(b, func() {
					bound, has := res[pair[1]]
					require(has, "exclusive bound missing threshold: %s", pair[0])
					delete(res, pair[1])
					res[pair[0]] = bound
				})
			}
		}
		ios, _ := res["x-kubernetes-int-or-string"].(bool)
		putIf(res, "anyOf", any([]any{obj{"type": "integer"}, obj{"type": "string"}}), ios && res["anyOf"] == nil)
		for k, v := range res {
			switch k {
			case "properties":
				if props, ok := v.(obj); ok {
					out := make(obj, len(props))
					for pk, pv := range props {
						out[pk] = normNode(pv)
					}
					res[k] = out
				}
			case "items", "additionalProperties", "not":
				res[k] = normNode(v)
			case "allOf", "anyOf", "oneOf":
				if arr, ok := v.([]any); ok {
					out := make([]any, len(arr))
					for i, item := range arr {
						out[i] = normNode(item)
					}
					res[k] = out
				}
			}
		}
		if len(celVals) > 0 {
			existing, _ := res["allOf"].([]any)
			each(celVals, func(item any) {
				vm, ok := item.(obj)
				require(ok, "invalid CEL validation entry")
				for k := range vm {
					require(k == "rule" || k == "message", "unreviewed CEL option: %s", k)
				}
				rule := fmt.Sprint(vm["rule"])
				tr, ok := celFixed[rule]
				require(ok, "unreviewed CEL rule: %s", rule)
				celSeen[rule], existing = true, append(existing, tr)
			})
			res["allOf"] = existing
		}
		return res
	}
	client, outDir, rawSeen := &http.Client{Timeout: 60 * time.Second}, filepath.Join(root, "internal", "assets", "schemas"), map[string]bool{}
	for _, vi := range catalog["versions"].([]any) {
		for _, si := range vi.(obj)["sources"].([]any) {
			sm := si.(obj)
			if sha, relPath := fmt.Sprint(sm["sha256"]), fmt.Sprint(sm["path"]); !rawSeen[sha] {
				rawSeen[sha] = true
				fullPath, rawBytes := filepath.Join(root, filepath.FromSlash(relPath)), []byte(nil)
				if _, err := os.Lstat(fullPath); err == nil {
					rawBytes = readBoundedRegular(fullPath, 32*1024*1024)
				} else {
					u, status := fmt.Sprint(sm["url"]), 0
					require(os.IsNotExist(err) && sm["url"] != nil && u != "", "missing raw CRD %s (%v)", relPath, err)
					rawBytes, status = fetchURL(client, u, 32*1024*1024)
					require(status == http.StatusOK, "fetch %s: HTTP %d", u, status)
				}
				require(sha256Hex(rawBytes) == sha, "raw CRD SHA-256 mismatch for %s", relPath)
				crd := obj(nil)
				check(yaml.Unmarshal(rawBytes, &crd))
				for _, cv := range crd["spec"].(obj)["versions"].([]any) {
					openAPI, ok := cv.(obj)["schema"].(obj)["openAPIV3Schema"]
					require(ok, "missing openAPIV3Schema in %s", relPath)
					normMap := normNode(openAPI).(obj)
					normMap["$schema"] = "https://json-schema.org/draft/2020-12/schema"
					doIf(!*checkOnly, func() {
						enc := bytes.TrimSuffix(encodeJSON(normMap, false), []byte("\n"))
						writeFilePerm(filepath.Join(outDir, sha256Hex(enc)+".json"), enc, 0o644)
					})
				}
			}
		}
	}
	writeCompactJSON(obj{"passed": true, "rawSources": len(rawSeen), "celConstraints": len(celSeen), "checkOnly": *checkOnly})
}
func verifyWindowsRuntime(spec winRuntimeSpec, env []string) map[string][]byte {
	require(len(spec.RuntimeFiles) > 0 && len(spec.LegalFiles) > 0 && spec.RuntimeFiles["bin/gcc.exe"] != "", "windows runtime pin invalid")
	resolved := must(exec.LookPath(strings.TrimSpace(string(runCmd("", env, "go", "env", "CC")))))
	cp, cpErr := filepath.EvalSymlinks(resolved)
	doIf(cpErr == nil, func() { resolved = cp })
	require(strings.EqualFold(filepath.Base(resolved), "gcc.exe"), "pinned Windows runtime requires gcc.exe")
	toolRoot, notices := filepath.Dir(filepath.Dir(resolved)), map[string][]byte{}
	checkSet := func(baseDir string, inv map[string]string, collect bool) {
		for name, expected := range inv {
			require(validRelPath(name, false) && sha64Re.MatchString(expected), "invalid windows runtime pin: %s", name)
			data := readBoundedRegular(filepath.Join(baseDir, filepath.FromSlash(name)), maxAssetBytes)
			require(sha256Hex(data) == expected, "windows runtime mismatch: %s", name)
			putIf(notices, "licenses/windows-runtime/"+name, data, collect)
		}
	}
	checkSet(toolRoot, spec.RuntimeFiles, false)
	checkSet(filepath.Join(toolRoot, "licenses"), spec.LegalFiles, true)
	return notices
}
func verifyWindowsNotices(spec winRuntimeSpec, files map[string][]byte) {
	require(len(spec.LegalFiles) > 0, "windows runtime pin has no legalFiles")
	expected, actual := map[string]string{}, map[string]string{}
	for name, digest := range spec.LegalFiles {
		expected["licenses/windows-runtime/"+name] = digest
	}
	for name, data := range files {
		putIf(actual, name, sha256Hex(data), strings.HasPrefix(name, "licenses/windows-runtime/"))
	}
	require(reflect.DeepEqual(expected, actual), "windows runtime notices differ from pinned distribution")
}
func cleanBuildEnv(windows bool) []string {
	if !windows {
		return append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=1", "GOFLAGS=")
	}
	allowed, env := wordSet("PATH HOME USERPROFILE HOMEDRIVE HOMEPATH TMPDIR TMP TEMP SYSTEMROOT SYSTEMDRIVE WINDIR COMSPEC PATHEXT LOCALAPPDATA APPDATA PROGRAMFILES PROGRAMFILES(X86) PROGRAMW6432 GOROOT GOCACHE GOMODCACHE GOTMPDIR CC"), []string(nil)
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		addIf(&env, ok && allowed[strings.ToUpper(k)], kv)
	}
	return append(env, "GOENV=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=1", "GOFLAGS=", "GOPROXY=off", "GOSUMDB=off", "CGO_CFLAGS=-O2 -g", "CGO_CPPFLAGS=", "CGO_CXXFLAGS=-O2 -g", "CGO_FFLAGS=-O2 -g", "CGO_LDFLAGS=-O2 -g", "LC_ALL=C")
}
func cmdNativeBuild(args []string) {
	fl := parseStrFlags("native-build", args, "output", "", "platform", hostPlatform(), "release-version", "", "source-commit", "", "root", "")
	root, host, targetPlat := findRepoRoot(fl["root"]), hostPlatform(), fl["platform"]
	require(fl["output"] != "" && targetPlat == host && supportedPlatforms[host], "native execution and --output required: %s vs %s", targetPlat, host)
	absOut, isWindows := must(filepath.Abs(fl["output"])), targetPlat == "windows/amd64"
	check(os.MkdirAll(absOut, 0o755))
	buildEnv, sourceCommit := cleanBuildEnv(isWindows), strings.TrimSpace(string(runCmd(root, nil, "git", "rev-parse", "HEAD")))
	require(fl["source-commit"] == "" || fl["source-commit"] == sourceCommit, "source commit mismatch: %s vs %s", fl["source-commit"], sourceCommit)
	statusOut, goVersionOut, goEnvOut := runCmd(root, nil, "git", "status", "--porcelain", "--untracked-files=all"), runCmd(root, buildEnv, "go", "version"), runCmd(root, buildEnv, "go", "env", "-json")
	goEnvMap, winSpec, winLegal, releaseVersion, linkerFlags := decodeJSON[map[string]string](goEnvOut), (*winRuntimeSpec)(nil), map[string][]byte(nil), fl["release-version"], ""
	if isWindows {
		s := readJSON[winRuntimeSpec](filepath.Join(root, "scripts", "windows-runtime.json"), 1024*1024)
		winLegal, winSpec = verifyWindowsRuntime(s, buildEnv), &s
	}
	if releaseVersion != "" {
		versionMatches(root, releaseVersion)
		require(len(statusOut) == 0 && goEnvMap["GOVERSION"] == expectedGoVersion(root), "release build requires clean source and pinned Go %s", expectedGoVersion(root))
		linkerFlags = fmt.Sprintf("-X %s.ServerVersion=%s -X %s.SourceCommit=%s -X %s.Dirty=false -X %s.BuildMode=release", buildinfoPkg, releaseVersion, buildinfoPkg, sourceCommit, buildinfoPkg, buildinfoPkg)
	}
	linkerFlags = strings.TrimSpace(linkerFlags + pick(isWindows, ` -linkmode=external -extldflags "-static -Wl,-Map,workflows-native-link.map"`, ""))
	binaryPath, buildArgs, buildDir, linkMapMeta := filepath.Join(absOut, "argo-workflows-ls"+exeSuffix(isWindows)), []string{"build", "-mod=readonly", "-buildvcs=true", "-trimpath"}, root, obj(nil)
	addIf(&buildArgs, linkerFlags != "", "-ldflags", linkerFlags)
	if releaseVersion != "" {
		tmpDir := must(os.MkdirTemp("", "workflows-release-"))
		defer os.RemoveAll(tmpDir)
		buildDir = filepath.Join(tmpDir, "source")
		runCmd(root, nil, "git", "worktree", "add", "--detach", buildDir, sourceCommit)
		defer func() { _ = exec.Command("git", "-C", root, "worktree", "remove", "--force", buildDir).Run() }()
	}
	runCmd(buildDir, buildEnv, "go", append(buildArgs, "-o", binaryPath, "./cmd/argo-workflows-ls")...)
	if isWindows {
		require(reflect.DeepEqual(verifyWindowsRuntime(*winSpec, buildEnv), winLegal), "windows runtime changed during build")
		mapPath := filepath.Join(buildDir, "workflows-native-link.map")
		mapData := readBoundedRegular(mapPath, maxAssetBytes)
		writeFilePerm(filepath.Join(absOut, "native-link.map"), mapData, 0o644)
		_ = os.Remove(mapPath)
		linkMapMeta = obj{"file": "native-link.map", "sha256": sha256Hex(mapData), "buildDirectory": buildDir}
	}
	runCmd(root, buildEnv, "go", "version", "-m", binaryPath)
	identity, binBytes := decodeJSON[obj](must(exec.Command(binaryPath, "version", "--json").Output())), readBoundedRegular(binaryPath, maxAssetBytes)
	require(identity["product"] == "argo-workflows" && identity["analysisReady"] == true && identity["defaultTargetVersion"] == "auto", "unexpected native identity")
	doIf(releaseVersion != "", func() { verifyReleaseIdentity(identity, releaseVersion, sourceCommit) })
	record := obj{"schemaVersion": 1, "platform": targetPlat, "sourceCommit": sourceCommit, "sourceStatus": string(statusOut), "dirty": len(statusOut) > 0, "go": string(goVersionOut), "goEnvironment": string(goEnvOut), "linkerFlags": linkerFlags, "buildMode": identity["buildMode"], "productVersion": identity["serverVersion"], "binary": binaryPath, "binarySha256": sha256Hex(binBytes), "identity": identity}
	putIf(record, "windowsRuntime", any(winSpec), winSpec != nil)
	putIf(record, "linkMap", any(linkMapMeta), linkMapMeta != nil)
	writeFilePerm(filepath.Join(absOut, "build.json"), encodeJSON(record, true), 0o644)
	writeCompactJSON(obj{"passed": true, "platform": targetPlat, "binary": binaryPath, "binarySha256": sha256Hex(binBytes), "build": filepath.Join(absOut, "build.json")})
}
func readSourceArchiveFiles(payload []byte) (map[string][]byte, string) {
	tr, files, seen, provSet, commit := tar.NewReader(bytes.NewReader(payload)), map[string][]byte{}, map[string]bool{}, wordSet(strings.Join(provenanceFiles, " ")), ""
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		check(err)
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			commit = cmp.Or(hdr.PAXRecords["comment"], commit)
		} else {
			name := strings.TrimSuffix(hdr.Name, "/")
			require(validRelPath(name, true) && !seen[name] && (hdr.Typeflag == tar.TypeReg || hdr.Typeflag == tar.TypeDir), "invalid archive member: %s", hdr.Name)
			seen[name] = true
			if hdr.Typeflag == tar.TypeReg {
				parts := strings.Split(name, "/")
				if dest := pick(name == "LICENSE" || len(parts) >= 2 && parts[0] == "licenses" && parts[1] == "windows-runtime", name, pick(provSet[name], "provenance/"+name, pick(parts[0] == "schemas" && isNoticeFile(path.Base(name)), "licenses/"+name, ""))); dest != "" {
					data := must(io.ReadAll(io.LimitReader(tr, maxAssetBytes+1)))
					require(int64(len(data)) <= maxAssetBytes, "archive member exceeds limit: %s", name)
					files[dest] = data
				}
			}
		}
	}
	require(commit == "" || gitCommitRe.MatchString(commit), "invalid Git commit comment: %q", commit)
	each(append([]string{"LICENSE"}, provenanceFiles...), func(req string) { require(seen[req], "source archive missing %s", req) })
	require(len(files["LICENSE"]) > 0 && len(files["licenses/schemas/LICENSE"]) > 0, "source archive missing LICENSE/schemas LICENSE")
	verifyWindowsNotices(decodeJSON[winRuntimeSpec](files["provenance/scripts/windows-runtime.json"]), files)
	return files, commit
}
func packageNativeInternal(binaryPath, binaryHash, targetPlat, sourceArchivePath, sourceHash, outDir string) packageResult {
	require(sha64Re.MatchString(binaryHash) && sha64Re.MatchString(sourceHash) && targetPlat == hostPlatform() && supportedPlatforms[targetPlat], "invalid hash or platform %s", targetPlat)
	absBin, sourcePayload := must(filepath.Abs(binaryPath)), readBoundedRegular(sourceArchivePath, 256*1024*1024)
	payload, idCmd, idStdout, idStderr := readBoundedRegular(absBin, maxAssetBytes), exec.Command(absBin, "version", "--json"), bytes.Buffer{}, bytes.Buffer{}
	require(sha256Hex(payload) == binaryHash && sha256Hex(sourcePayload) == sourceHash, "binary or source SHA-256 mismatch")
	idCmd.Stdout, idCmd.Stderr = &idStdout, &idStderr
	require(idCmd.Run() == nil, "native version --json failed (%s)", idStderr.String())
	identity, buildTxt := decodeJSON[obj](idStdout.Bytes()), string(must(exec.Command("go", "version", "-m", absBin).Output()))
	accepted, _ := identity["acceptedTargetVersions"].([]any)
	goVersion, mainPkg, settings, deps := parseBuildMetadata(buildTxt)
	osName, arch, _ := strings.Cut(targetPlat, "/")
	require(identity["product"] == "argo-workflows" && identity["adapterContractVersion"] == float64(1) && identity["analysisReady"] == true && len(accepted) > 0 && goVersion != "" && mainPkg == mainPackagePath && goEnv("GOVERSION") == goVersion && settings["GOOS"] == osName && settings["GOARCH"] == arch, "native identity or Go metadata mismatch")
	files, archiveCommit := readSourceArchiveFiles(sourcePayload)
	maps.Copy(files, collectModuleNotices(files["provenance/go.mod"], files["provenance/go.sum"], deps))
	revision, modified, status, nativeCommit, nativeDirty, archCommitAny, winSpec := settings["vcs.revision"], settings["vcs.modified"], "unavailable", any(nil), any(nil), any(nil), (*winRuntimeSpec)(nil)
	doIf(revision != "", func() {
		require(settings["vcs"] == "git" && modified == "false" && revision == archiveCommit, "VCS revision mismatch")
		status, nativeCommit, nativeDirty = "verified-vcs", revision, false
	})
	doIf(revision == "" && modified != "", func() { nativeDirty = modified == "true" })
	doIf(archiveCommit != "", func() { archCommitAny = archiveCommit })
	if osName == "windows" {
		ws := decodeJSON[winRuntimeSpec](files["provenance/scripts/windows-runtime.json"])
		for k, v := range verifyWindowsRuntime(ws, os.Environ()) {
			require(bytes.Equal(files[k], v), "windows compiler notices mismatch: %s", k)
		}
		winSpec = &ws
	}
	require(identity["catalogHash"] == sha256Hex(files["provenance/compat/catalog.lock.json"]), "catalog hash mismatch")
	goRoot, rawLines, nativeName := goEnv("GOROOT"), strings.Split(strings.TrimRight(strings.ReplaceAll(buildTxt, "\r\n", "\n"), "\n"), "\n"), "argo-workflows-ls"+exeSuffix(osName == "windows")
	each([]string{"LICENSE", "PATENTS"}, func(n string) { files["licenses/go/"+n] = readBoundedRegular(filepath.Join(goRoot, n), 4*1024*1024) })
	files["provenance/native-build.txt"], files["provenance/native-version.stdout"], files["provenance/native-version.stderr"], files[nativeName], files["README.txt"] = []byte("native: "+goVersion+"\n"+strings.Join(rawLines[1:], "\n")+"\n"), idStdout.Bytes(), idStderr.Bytes(), payload, []byte("Argo Workflows language server\n\nRun argo-workflows-ls serve --stdio from any LSP-capable editor.\nRun argo-workflows-ls check --help for the standalone validator.\nNo editor, Rust toolchain or network access is required for analysis.\nRetain the included licenses and provenance when redistributing.\n")
	filesSha := map[string]string{}
	for k, v := range files {
		filesSha[k] = sha256Hex(v)
	}
	manifest := obj{"schemaVersion": 1, "product": "argo-workflows", "platform": targetPlat, "binarySha256": binaryHash, "binarySize": len(payload), "identity": identity, "sourceArchiveSha256": sourceHash, "sourceIdentity": obj{"status": status, "archiveCommit": archCommitAny, "nativeCommit": nativeCommit, "nativeDirty": nativeDirty}, "toolchain": obj{"goVersion": goVersion}, "filesSha256": filesSha}
	putIf(manifest, "windowsRuntime", any(winSpec), winSpec != nil)
	files["native/manifest.json"] = encodeJSON(manifest, true)
	absOut, pkgName := must(filepath.Abs(outDir)), "argo-workflows-ls-"+fmt.Sprint(identity["serverVersion"])+"-"+strings.ReplaceAll(targetPlat, "/", "-")
	folder, zipPath := filepath.Join(absOut, pkgName), filepath.Join(absOut, pkgName+".zip")
	each([]string{folder, zipPath}, func(p string) { _, e := os.Lstat(p); require(os.IsNotExist(e), "output already exists: %s", p) })
	check(os.MkdirAll(absOut, 0o755))
	tmpDir := must(os.MkdirTemp(absOut, ".native-package-"))
	defer os.RemoveAll(tmpDir)
	stageFolder, zipBuf, fixedTime := filepath.Join(tmpDir, pkgName), bytes.Buffer{}, time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	check(os.Mkdir(stageFolder, 0o755))
	zw := zip.NewWriter(&zipBuf)
	zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) { return flate.NewWriter(out, flate.BestCompression) })
	for _, rel := range sortedKeys(files) {
		data, mode, unixAttr, dst := files[rel], pick(rel == nativeName, os.FileMode(0o755), os.FileMode(0o644)), pick(rel == nativeName, uint32(0o100755)<<16, uint32(0o100644)<<16), filepath.Join(stageFolder, filepath.FromSlash(rel))
		writeFilePerm(dst, data, mode)
		_ = os.Chmod(dst, mode)
		must(must(zw.CreateHeader(&zip.FileHeader{Name: pkgName + "/" + rel, Method: zip.Deflate, CreatorVersion: (3 << 8) | 20, ExternalAttrs: unixAttr, Modified: fixedTime, UncompressedSize64: uint64(len(data))})).Write(data))
	}
	check(zw.Close())
	zipBytes, stagedZip := zipBuf.Bytes(), filepath.Join(tmpDir, pkgName+".zip")
	check(os.WriteFile(stagedZip, zipBytes, 0o644))
	check(os.Rename(stageFolder, folder))
	check(os.Rename(stagedZip, zipPath))
	return packageResult{folder, filepath.Join(folder, nativeName), zipPath, sha256Hex(zipBytes), binaryHash}
}
func cmdPackageNative(args []string) {
	fl := parseStrFlags("package-native", args, "binary", "", "sha256", "", "platform", "", "source-archive", "", "source-sha256", "", "output", "dist")
	reqFlags(fl, "binary", "sha256", "platform", "source-archive", "source-sha256")
	writeCompactJSON(packageNativeInternal(fl["binary"], fl["sha256"], fl["platform"], fl["source-archive"], fl["source-sha256"], fl["output"]))
}
func versionMatches(root, version string) {
	require(releaseSemverRe.MatchString(version) && strings.TrimSpace(string(readBoundedRegular(filepath.Join(root, "VERSION"), 1024))) == version, "release version must match semver and VERSION")
}
func verifyCleanSource(root, commit string) {
	require(sha40Re.MatchString(commit) && strings.TrimSpace(string(runCmd(root, nil, "git", "rev-parse", "HEAD"))) == commit && len(runCmd(root, nil, "git", "status", "--porcelain", "--untracked-files=all")) == 0, "release assets require exact clean committed source")
}
func verifyReleaseIdentity(identity obj, version, commit string) {
	for k, want := range (obj{"product": "argo-workflows", "serverVersion": version, "adapterContractVersion": float64(1), "analysisReady": true, "sourceCommit": commit, "dirty": false, "buildMode": "release"}) {
		require(reflect.DeepEqual(identity[k], want), "native identity mismatch (%s)", k)
	}
	tk, _ := identity["toolkitVersion"].(string)
	ch, _ := identity["catalogHash"].(string)
	require(reflect.DeepEqual(identity["configSchemaVersions"], []any{float64(1), float64(2)}) && reflect.DeepEqual(identity["reportSchemaVersions"], []any{float64(1)}) && tk != "" && sha64Re.MatchString(ch), "unsupported native release capabilities")
}
func releaseAssetName(version, platform string) string {
	require(supportedPlatforms[platform], "unsupported release platform: %s", platform)
	return fmt.Sprintf("argo-workflows-ls-%s-%s%s", version, strings.ReplaceAll(platform, "/", "-"), exeSuffix(strings.HasPrefix(platform, "windows/")))
}
func extractDLLs(output string) []string {
	set := map[string]bool{}
	each(dllNameRe.FindAllStringSubmatch(output, -1), func(m []string) { set[m[1]] = true })
	return sortedKeys(set)
}
func validateRuntimeDeps(rt obj, platform string) {
	osName, _, _ := strings.Cut(platform, "/")
	output, _ := rt["output"].(string)
	require(rt != nil && rt["tool"] == map[string]string{"linux": "ldd", "darwin": "otool -L", "windows": "objdump -p"}[osName] && rt["exitCode"] == float64(0) && strings.TrimSpace(output) != "", "invalid runtime dependency inspection")
	if osName == "windows" {
		libs, recLibs := extractDLLs(output), []string(nil)
		each(rt["libraries"].([]any), func(it any) { recLibs = append(recLibs, fmt.Sprint(it)) })
		require(len(libs) > 0 && reflect.DeepEqual(libs, recLibs), "windows runtime import inventory mismatch")
		each(libs, func(lib string) {
			l := strings.ToLower(lib)
			require(windowsSystemDLLs[l] || strings.HasPrefix(l, "api-ms-win-"), "non-system Windows DLL: %s", lib)
		})
	}
}
func inspectRuntimeDeps(root, binaryPath, platform string) obj {
	osName, _, _ := strings.Cut(platform, "/")
	base, ok := map[string][]string{"linux": {"ldd"}, "darwin": {"otool", "-L"}, "windows": {"objdump", "-p"}}[osName]
	require(ok, "unsupported platform: %s", platform)
	cmd, stdout, stderr := exec.Command(base[0], append(slices.Clone(base[1:]), binaryPath)...), bytes.Buffer{}, bytes.Buffer{}
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, &stdout, &stderr
	require(cmd.Run() == nil, "runtime dep inspection failed: %s", strings.TrimSpace(stderr.String()))
	normalized := hexAddrRe.ReplaceAllString(stdout.String(), "ADDRESS")
	rt := obj{"tool": strings.Join(base, " "), "exitCode": float64(0), "output": normalized}
	if osName == "windows" {
		var libs []any
		each(extractDLLs(normalized), func(k string) { libs = append(libs, k) })
		rt["libraries"] = libs
	}
	validateRuntimeDeps(rt, platform)
	return rt
}
func sourceInventory(root, commit, dstTar string) (string, map[string][]byte) {
	runCmd(root, nil, "git", "archive", "--format=tar", "--output", dstTar, commit)
	data := readBoundedRegular(dstTar, 256*1024*1024)
	files, archivedCommit := readSourceArchiveFiles(data)
	require(archivedCommit == commit, "source archive commit mismatch")
	return sha256Hex(data), files
}
func publishAtomicDir(root, outArg string, files map[string][]byte) {
	absOut := must(filepath.Abs(outArg))
	_, lErr := os.Lstat(absOut)
	require(os.IsNotExist(lErr), "output must not already exist: %s (%v)", absOut, lErr)
	if rel, err := filepath.Rel(must(filepath.Abs(root)), absOut); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		require(len(parts) > 0 && (parts[0] == "artifacts" || parts[0] == "build" || parts[0] == "dist"), "in-checkout outputs must be under artifacts, build or dist")
	}
	check(os.MkdirAll(filepath.Dir(absOut), 0o755))
	tmpParent := must(os.MkdirTemp(filepath.Dir(absOut), ".release-stage-"))
	defer os.RemoveAll(tmpParent)
	stageDir := filepath.Join(tmpParent, "assets")
	check(os.Mkdir(stageDir, 0o755))
	for _, name := range sortedKeys(files) {
		mode, dst := pick(strings.HasPrefix(name, "argo-workflows-ls-") && !strings.HasSuffix(name, ".zip"), os.FileMode(0o755), os.FileMode(0o644)), filepath.Join(stageDir, name)
		check(os.WriteFile(dst, files[name], mode))
		_ = os.Chmod(dst, mode)
	}
	check(os.Rename(stageDir, absOut))
}
func readZipArchiveMembers(data []byte, rootPrefix string) map[string][]byte {
	zr := must(zip.NewReader(bytes.NewReader(data), int64(len(data))))
	out, prefix, total := make(map[string][]byte, len(zr.File)), rootPrefix+"/", uint64(0)
	for _, entry := range zr.File {
		require(strings.HasPrefix(entry.Name, prefix) && validRelPath(entry.Name, true), "unsafe archive member: %s", entry.Name)
		rel := strings.TrimPrefix(entry.Name, prefix)
		_, dup := out[rel]
		total += entry.UncompressedSize64
		require(!dup && !entry.FileInfo().IsDir() && ((entry.ExternalAttrs>>16)&0o170000) == 0o100000 && entry.UncompressedSize64 <= maxAssetBytes && total <= 256*1024*1024, "invalid archive member: %s", entry.Name)
		rc := must(entry.Open())
		out[rel] = must(io.ReadAll(io.LimitReader(rc, maxAssetBytes+1)))
		rc.Close()
	}
	return out
}
func validateReleaseRecord(record obj, files map[string][]byte, version, commit, sourceHash string, expectedSource map[string][]byte) {
	platform, _ := record["platform"].(string)
	binaryName, rootPrefix := releaseAssetName(version, platform), fmt.Sprintf("argo-workflows-ls-%s-%s", version, strings.ReplaceAll(platform, "/", "-"))
	archiveName := rootPrefix + ".zip"
	require(record["schemaVersion"] == float64(1) && record["product"] == "argo-workflows" && record["version"] == version && record["sourceCommit"] == commit && record["binaryAsset"] == binaryName && record["archiveAsset"] == archiveName && record["archiveRoot"] == rootPrefix, "release record mismatch")
	validateRuntimeDeps(record["runtimeDependencies"].(obj), platform)
	binary, archive := files[binaryName], files[archiveName]
	require(len(binary) > 0 && sha256Hex(binary) == record["binarySha256"] && sha256Hex(archive) == record["archiveSha256"], "binary/archive SHA mismatch")
	members := readZipArchiveMembers(archive, rootPrefix)
	manifestBytes := members["native/manifest.json"]
	pkg := decodeJSON[obj](manifestBytes)
	require(sha256Hex(manifestBytes) == record["manifestSha256"] && reflect.DeepEqual(pkg, record["package"]) && pkg["schemaVersion"] == float64(1) && pkg["product"] == "argo-workflows" && pkg["platform"] == platform, "manifest provenance mismatch")
	actualHashes, actualVendor := obj{}, map[string][]byte{}
	for name, data := range members {
		putIf(actualHashes, name, any(sha256Hex(data)), name != "native/manifest.json")
		putIf(actualVendor, name, data, strings.HasPrefix(name, "licenses/vendor/"))
		require(!strings.HasPrefix(name, "extension/"), "native release must be editor-independent")
	}
	require(reflect.DeepEqual(actualHashes, pkg["filesSha256"]), "archive checksum mismatch")
	each([]string{"LICENSE", "licenses/go/LICENSE", "licenses/go/PATENTS", "licenses/schemas/LICENSE", "provenance/native-build.txt", "provenance/native-version.stdout", "provenance/native-version.stderr"}, func(r string) { require(members[r] != nil, "release archive missing %s", r) })
	for name, wantVal := range expectedSource {
		require(bytes.Equal(members[name], wantVal), "archive source/license mismatch: %s", name)
	}
	_, _, settings, deps := parseBuildMetadata(string(members["provenance/native-build.txt"]))
	require(reflect.DeepEqual(actualVendor, collectModuleNotices(expectedSource["provenance/go.mod"], expectedSource["provenance/go.sum"], deps)), "third-party module notices mismatch")
	isWin := strings.HasPrefix(platform, "windows/")
	_, hasWin := pkg["windowsRuntime"]
	require(isWin || !hasWin, "non-Windows package must not claim Windows runtime")
	doIf(isWin, func() {
		require(reflect.DeepEqual(pkg["windowsRuntime"], decodeJSON[obj](expectedSource["provenance/scripts/windows-runtime.json"])), "windows runtime provenance mismatch")
		verifyWindowsNotices(decodeJSON[winRuntimeSpec](expectedSource["provenance/scripts/windows-runtime.json"]), members)
	})
	ident := pkg["identity"].(obj)
	verifyReleaseIdentity(ident, version, commit)
	require(bytes.Equal(members["argo-workflows-ls"+exeSuffix(isWin)], binary) && pkg["binarySha256"] == sha256Hex(binary) && pkg["binarySize"] == float64(len(binary)) && pkg["sourceArchiveSha256"] == sourceHash && reflect.DeepEqual(pkg["sourceIdentity"], obj{"status": "verified-vcs", "archiveCommit": commit, "nativeCommit": commit, "nativeDirty": false}) && reflect.DeepEqual(decodeJSON[obj](members["provenance/native-version.stdout"]), ident) && ident["catalogHash"] == sha256Hex(members["provenance/compat/catalog.lock.json"]), "archived provenance mismatch")
	osName, arch, _ := strings.Cut(platform, "/")
	for k, want := range map[string]string{"GOOS": osName, "GOARCH": arch, "vcs": "git", "vcs.revision": commit, "vcs.modified": "false"} {
		require(settings[k] == want, "archived Go metadata mismatch (%s)", k)
	}
}
func cmdReleaseVersion(args []string) {
	fl := parseStrFlags("release-version", args, "tag", "", "requested-version", "", "source-commit", "", "root", "")
	reqFlags(fl, "source-commit")
	root := findRepoRoot(fl["root"])
	version := strings.TrimSpace(string(readBoundedRegular(filepath.Join(root, "VERSION"), 1024)))
	if fl["tag"] != "" {
		require(strings.HasPrefix(fl["tag"], "v"), "release tag must start with v")
		versionMatches(root, strings.TrimPrefix(fl["tag"], "v"))
	}
	versionMatches(root, version)
	require(fl["requested-version"] == "" || fl["requested-version"] == version, "requested version must match VERSION")
	verifyCleanSource(root, fl["source-commit"])
	fmt.Println("version=" + version)
}
func cmdReleaseStage(args []string) {
	fl := parseStrFlags("release-stage", args, "build", "", "output", "", "version", "", "source-commit", "", "root", "")
	reqFlags(fl, "build", "output", "version", "source-commit")
	root, ver, commit := findRepoRoot(fl["root"]), fl["version"], fl["source-commit"]
	versionMatches(root, ver)
	verifyCleanSource(root, commit)
	buildRec := readJSON[obj](must(filepath.Abs(fl["build"])), 4*1024*1024)
	ident, platform, binaryPath := buildRec["identity"].(obj), fmt.Sprint(buildRec["platform"]), fmt.Sprint(buildRec["binary"])
	verifyReleaseIdentity(ident, ver, commit)
	require(buildRec["sourceCommit"] == commit && buildRec["sourceStatus"] == "" && filepath.IsAbs(binaryPath), "build report invalid")
	binaryName, binaryBytes := releaseAssetName(ver, platform), readBoundedRegular(binaryPath, maxAssetBytes)
	binHash := sha256Hex(binaryBytes)
	require(binHash == buildRec["binarySha256"], "binary SHA mismatch")
	tmpDir := must(os.MkdirTemp("", "workflows-release-package-"))
	defer os.RemoveAll(tmpDir)
	sourceTar := filepath.Join(tmpDir, "source.tar")
	sourceHash, expectedSource := sourceInventory(root, commit, sourceTar)
	require(!strings.HasPrefix(platform, "windows/") || reflect.DeepEqual(buildRec["windowsRuntime"], decodeJSON[obj](expectedSource["provenance/scripts/windows-runtime.json"])), "windows runtime mismatch")
	pkgRes := packageNativeInternal(binaryPath, binHash, platform, sourceTar, sourceHash, filepath.Join(tmpDir, "package"))
	archiveBytes, manifestBytes := readBoundedRegular(pkgRes.Zip, maxAssetBytes), readBoundedRegular(filepath.Join(pkgRes.Folder, "native", "manifest.json"), 4*1024*1024)
	pkgObj, rt := decodeJSON[obj](manifestBytes), inspectRuntimeDeps(root, binaryPath, platform)
	require(sha256Hex(archiveBytes) == pkgRes.ZipSHA256 && binHash == pkgRes.BinarySHA256 && bytes.Equal(readBoundedRegular(pkgRes.Binary, maxAssetBytes), binaryBytes) && reflect.DeepEqual(pkgObj["identity"], ident) && bytes.Equal(readBoundedRegular(binaryPath, maxAssetBytes), binaryBytes), "release inputs changed")
	platSlug := strings.ReplaceAll(platform, "/", "-")
	archiveName, recordName := fmt.Sprintf("argo-workflows-ls-%s-%s.zip", ver, platSlug), fmt.Sprintf("release-%s.json", platSlug)
	recordBytes := encodeJSON(obj{"schemaVersion": float64(1), "product": "argo-workflows", "platform": platform, "version": ver, "sourceCommit": commit, "binaryAsset": binaryName, "archiveAsset": archiveName, "archiveRoot": filepath.Base(pkgRes.Folder), "binarySha256": binHash, "archiveSha256": sha256Hex(archiveBytes), "manifestSha256": sha256Hex(manifestBytes), "package": pkgObj, "runtimeDependencies": rt}, true)
	stagedFiles := map[string][]byte{binaryName: binaryBytes, archiveName: archiveBytes, recordName: recordBytes}
	validateReleaseRecord(decodeJSON[obj](recordBytes), stagedFiles, ver, commit, sourceHash, expectedSource)
	verifyCleanSource(root, commit)
	publishAtomicDir(root, fl["output"], stagedFiles)
	writeCompactJSON(obj{"platform": platform, "version": ver, "files": sortedKeys(stagedFiles)})
}
func cmdReleaseCollect(args []string) {
	fl := parseStrFlags("release-collect", args, "inputs", "", "output", "", "version", "", "source-commit", "", "root", "")
	reqFlags(fl, "inputs", "output", "version", "source-commit")
	root, ver, commit := findRepoRoot(fl["root"]), fl["version"], fl["source-commit"]
	versionMatches(root, ver)
	verifyCleanSource(root, commit)
	records, tmpDir := must(filepath.Glob(filepath.Join(fl["inputs"], "*", "release-*.json"))), must(os.MkdirTemp("", "workflows-release-source-"))
	defer os.RemoveAll(tmpDir)
	slices.Sort(records)
	sourceHash, expectedSource := sourceInventory(root, commit, filepath.Join(tmpDir, "source.tar"))
	seenPlats, allFiles := map[string]bool{}, map[string][]byte{}
	for _, recPath := range records {
		rec := readJSON[obj](recPath, 32*1024*1024)
		plat, binAsset, arcAsset, parentDir := fmt.Sprint(rec["platform"]), fmt.Sprint(rec["binaryAsset"]), fmt.Sprint(rec["archiveAsset"]), filepath.Dir(recPath)
		expectedNames, actualNames, current := map[string]bool{binAsset: true, arcAsset: true, filepath.Base(recPath): true}, map[string]bool{}, map[string][]byte{}
		require(!seenPlats[plat], "duplicate platform: %s", plat)
		each(must(os.ReadDir(parentDir)), func(e os.DirEntry) { actualNames[e.Name()] = true })
		require(reflect.DeepEqual(actualNames, expectedNames), "unexpected files in %s", parentDir)
		for n := range expectedNames {
			require(safeAssetNameRe.MatchString(n), "unsafe asset filename: %q", n)
			current[n] = readBoundedRegular(filepath.Join(parentDir, n), maxAssetBytes)
		}
		validateReleaseRecord(rec, current, ver, commit, sourceHash, expectedSource)
		for n, data := range current {
			require(allFiles[n] == nil, "duplicate asset filename: %s", n)
			allFiles[n] = data
		}
		seenPlats[plat] = true
	}
	require(len(seenPlats) == len(supportedPlatforms) && len(records) == len(supportedPlatforms), "release requires 5 platforms (got %d)", len(seenPlats))
	var sumBuf strings.Builder
	each(sortedKeys(allFiles), func(n string) { fmt.Fprintf(&sumBuf, "%s  %s\n", sha256Hex(allFiles[n]), n) })
	allFiles["SHA256SUMS"] = []byte(sumBuf.String())
	verifyCleanSource(root, commit)
	publishAtomicDir(root, fl["output"], allFiles)
	writeCompactJSON(obj{"version": ver, "sourceCommit": commit, "platforms": sortedKeys(seenPlats), "files": sortedKeys(allFiles)})
}
func cmdReleaseVerifyTag(args []string) {
	fl := parseStrFlags("release-verify-tag", args, "commit", os.Getenv("RELEASE_COMMIT"), "tag", os.Getenv("RELEASE_TAG"))
	commit, tag, apiBase, repo, token := fl["commit"], fl["tag"], strings.TrimRight(os.Getenv("RELEASE_API_URL"), "/"), os.Getenv("GH_REPO"), os.Getenv("GH_TOKEN")
	require(sha40Re.MatchString(commit) && tag != "" && apiBase != "" && repo != "" && token != "", "release env/flags missing")
	baseURL, client := apiBase+"/repos/"+repo, &http.Client{Timeout: 60 * time.Second}
	apiCall := func(method, apiPath string, payload any, absentOK bool) ([]byte, bool) {
		var body io.Reader
		doIf(payload != nil, func() { body = bytes.NewReader(must(json.Marshal(payload))) })
		req := must(http.NewRequest(method, baseURL+apiPath, body))
		for k, v := range map[string]string{"Accept": "application/vnd.github+json", "Content-Type": "application/json", "Authorization": "Bearer " + token, "X-GitHub-Api-Version": "2022-11-28"} {
			req.Header.Set(k, v)
		}
		resp := must(client.Do(req))
		defer resp.Body.Close()
		data := must(io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024)))
		if resp.StatusCode == http.StatusNotFound && method == http.MethodGet && absentOK {
			return nil, false
		}
		require(resp.StatusCode >= 200 && resp.StatusCode < 300, "GitHub %s %s: HTTP %d", method, apiPath, resp.StatusCode)
		return data, true
	}
	type relItem struct {
		TagName string `json:"tag_name"`
	}
	for page, n := 1, 100; n == 100; page++ {
		data, _ := apiCall(http.MethodGet, fmt.Sprintf("/releases?per_page=100&page=%d", page), nil, false)
		releases := decodeJSON[[]relItem](data)
		require(!slices.ContainsFunc(releases, func(r relItem) bool { return r.TagName == tag }), "release already exists")
		n = len(releases)
	}
	refPath := "/git/ref/tags/" + url.PathEscape(tag)
	if _, found := apiCall(http.MethodGet, refPath, nil, true); !found {
		apiCall(http.MethodPost, "/git/refs", map[string]string{"ref": "refs/tags/" + tag, "sha": commit}, false)
	}
	data, _ := apiCall(http.MethodGet, refPath, nil, false)
	ref := decodeJSON[struct {
		Ref    string
		Object struct{ Type, SHA string }
	}](data)
	require(ref.Ref == "refs/tags/"+tag, "GitHub returned different tag ref")
	objType, objSHA := ref.Object.Type, ref.Object.SHA
	for i := 0; i < 16 && objType == "tag"; i++ {
		td, _ := apiCall(http.MethodGet, "/git/tags/"+objSHA, nil, false)
		to := decodeJSON[struct{ Object struct{ Type, SHA string } }](td)
		objType, objSHA = to.Object.Type, to.Object.SHA
	}
	require(objType == "commit" && objSHA == commit, "existing tag does not resolve to verified commit")
	fmt.Printf("Verified %s at %s; existing tags were not modified\n", tag, commit)
}
func cmdVerifyReports(args []string) {
	fl := parseStrFlags("verify-reports", args, "inputs", "", "assets", "")
	reqFlags(fl, "inputs")
	type e2eReport struct {
		Product, Platform, BinarySHA256     string
		TestCount, PassedCount, FailedCount int
		Passed                              bool
	}
	seen := map[string]e2eReport{}
	check(filepath.Walk(fl["inputs"], func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil || info.IsDir() || !strings.HasSuffix(info.Name(), "-report.json") {
			return walkErr
		}
		rep := readJSON[e2eReport](p, 16*1024*1024)
		_, dup := seen[rep.Platform]
		require(rep.Product == "argo-workflows" && supportedPlatforms[rep.Platform] && !dup && rep.Passed && rep.TestCount > 0 && rep.PassedCount == rep.TestCount && rep.FailedCount == 0, "invalid E2E report %s", p)
		seen[rep.Platform] = rep
		return nil
	}))
	for plat := range supportedPlatforms {
		require(seen[plat].Platform == plat, "missing E2E report for %s", plat)
	}
	if fl["assets"] != "" {
		records := must(filepath.Glob(filepath.Join(fl["assets"], "*", "release-*.json")))
		require(len(records) == len(supportedPlatforms), "expected %d staged records", len(supportedPlatforms))
		each(records, func(recPath string) {
			rec := readJSON[struct{ Platform, BinarySHA256 string }](recPath, 32*1024*1024)
			rep, ok := seen[rec.Platform]
			require(ok && rep.BinarySHA256 == rec.BinarySHA256, "E2E/release binary mismatch for %s", rec.Platform)
		})
	}
	writeCompactJSON(obj{"passed": true, "platforms": sortedKeys(seen)})
}
func cmdRunE2E(args []string) {
	fs := flag.NewFlagSet("run-e2e", flag.ContinueOnError)
	rootFlag, suiteBinFlag, runFlag, logFlag, shortFlag, appendLogFlag, timeoutFlag := fs.String("root", "", ""), fs.String("suite-binary", "", ""), fs.String("run", "", ""), fs.String("log", "artifacts/e2e/test.log", ""), fs.Bool("short", false, ""), fs.Bool("append-log", false, ""), fs.Duration("timeout", 3*time.Minute, "")
	check(fs.Parse(args))
	require(*timeoutFlag > 0, "--timeout must be positive")
	root := findRepoRoot(*rootFlag)
	absLog, buildEnv, suiteBin, compileElapsed := pick(filepath.IsAbs(*logFlag), *logFlag, filepath.Join(root, *logFlag)), cleanBuildEnv(runtime.GOOS == "windows"), *suiteBinFlag, time.Duration(0)
	check(os.MkdirAll(filepath.Dir(absLog), 0o755))
	if suiteBin != "" {
		suiteBin = pick(filepath.IsAbs(suiteBin), suiteBin, filepath.Join(root, suiteBin))
	} else {
		tmpDir := must(os.MkdirTemp("", "workflows-rune2e-"))
		defer os.RemoveAll(tmpDir)
		suiteBin = filepath.Join(tmpDir, "e2e-suite"+exeSuffix(runtime.GOOS == "windows"))
		compileArgs := []string{"test", "-c", "-mod=readonly", "-buildvcs=false", "-trimpath"}
		addIf(&compileArgs, runtime.GOOS == "windows", "-ldflags", `-linkmode=external -extldflags "-static"`)
		start, c := time.Now(), exec.Command("go", append(compileArgs, "-o", suiteBin, "./tests/e2e")...)
		c.Dir, c.Env = root, buildEnv
		out, err := c.CombinedOutput()
		compileElapsed = time.Since(start).Round(time.Millisecond)
		if err != nil {
			_ = os.WriteFile(absLog, out, 0o644)
			_, _ = os.Stdout.Write(out)
			fail("compile ./tests/e2e failed after %s: %v", compileElapsed, err)
		}
	}
	runEnv, hasDevtoolEnv := slices.Clone(buildEnv), false
	for _, kv := range os.Environ() {
		if k, _, ok := strings.Cut(kv, "="); ok && (strings.HasPrefix(strings.ToUpper(k), "ARGO_WORKFLOWS_") || strings.HasPrefix(strings.ToUpper(k), "XDG_")) {
			runEnv, hasDevtoolEnv = append(runEnv, kv), hasDevtoolEnv || strings.EqualFold(k, "ARGO_WORKFLOWS_DEVTOOL_BIN")
		}
	}
	selfExe, exeErr := os.Executable()
	addIf(&runEnv, !hasDevtoolEnv && exeErr == nil && selfExe != "", "ARGO_WORKFLOWS_DEVTOOL_BIN="+selfExe)
	openFlags, startOffset := pick(*appendLogFlag, os.O_CREATE|os.O_WRONLY|os.O_APPEND, os.O_CREATE|os.O_WRONLY|os.O_TRUNC), int64(0)
	if info, err := os.Stat(absLog); *appendLogFlag && err == nil {
		startOffset = info.Size()
	}
	logFile, devNull, testArgs := must(os.OpenFile(absLog, openFlags, 0o644)), must(os.Open(os.DevNull)), []string{"-test.v", "-test.count=1", "-test.timeout=" + timeoutFlag.String()}
	_, _ = fmt.Fprintf(logFile, "[run-e2e] starting suite (compiled=%s platform=%s short=%v timeout=%s run=%q)\n", compileElapsed, hostPlatform(), *shortFlag, timeoutFlag.String(), *runFlag)
	addIf(&testArgs, *shortFlag, "-test.short")
	addIf(&testArgs, *runFlag != "", "-test.run="+*runFlag)
	cmd, runStart := exec.Command(suiteBin, testArgs...), time.Now()
	cmd.Dir, cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = filepath.Join(root, "tests", "e2e"), runEnv, devNull, logFile, logFile
	killTree, startErr := startOwnedSuite(cmd)
	doIf(startErr != nil, func() { _, _ = devNull.Close(), logFile.Close(); fail("start e2e-suite: %v", startErr) })
	waitCh, hardLimit, timedOut, waitErr := make(chan error, 1), *timeoutFlag+30*time.Second, false, error(nil)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case waitErr = <-waitCh:
		killTree()
	case <-time.After(hardLimit):
		timedOut = true
		_, _ = fmt.Fprintf(logFile, "\n[run-e2e] hard wall-clock deadline %s exceeded; terminating process tree\n", hardLimit)
		killTree()
		select {
		case waitErr = <-waitCh:
		case <-time.After(5 * time.Second):
		}
	}
	runElapsed := time.Since(runStart).Round(time.Millisecond)
	_, _ = fmt.Fprintf(logFile, "[run-e2e] finished in %s (timedOut=%v err=%v)\n", runElapsed, timedOut, waitErr)
	_, _ = devNull.Close(), logFile.Close()
	if f, err := os.Open(absLog); err == nil {
		doIf(startOffset > 0, func() { _, _ = f.Seek(startOffset, io.SeekStart) })
		_, _ = io.Copy(os.Stdout, f)
		_ = f.Close()
	}
	require(!timedOut && waitErr == nil, "e2e suite failed after %s (timedOut=%v err=%v log=%s)", runElapsed, timedOut, waitErr, absLog)
}
