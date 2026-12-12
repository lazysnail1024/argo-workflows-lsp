package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	tlaToolsVersion     = "1.8.0"
	tlaToolsURL         = "https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar"
	tlaToolsSHA256      = "f2f243b0a8207e164e7291ef14d0c1fae7be9c7ff00f3b613a72fc407ac4e22a"
	tlaCommunityVersion = "202612012002"
	tlaCommunityURL     = "https://github.com/tlaplus/CommunityModules/releases/download/202612012002/CommunityModules-deps.jar"
	tlaCommunitySHA256  = "8271a0f6aeba89b4491c597a19ddf9c08e38405455d767af622d887892f4d71d"
)

type tlaMappingManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	Modules       []tlaModuleRecord `json:"modules"`
}

type tlaModuleRecord struct {
	Module  string           `json:"module"`
	Layer   int              `json:"layer"`
	Summary string           `json:"summary"`
	GoFiles []string         `json:"goFiles"`
	Symbols []tlaSymbolEntry `json:"symbols"`
	Actions []string         `json:"actions"`
}

type tlaSymbolEntry struct {
	File   string `json:"file"`
	Kind   string `json:"kind"` // "func", "method", "type", "field", "const", "var"
	Owner  string `json:"owner,omitempty"`
	Name   string `json:"name"`
	TLA    string `json:"tla"`
}

type tlaCheckResult struct {
	Spec           string `json:"spec"`
	Config         string `json:"config"`
	Passed         bool   `json:"passed"`
	StatesGenerated int64 `json:"statesGenerated"`
	DistinctStates int64  `json:"distinctStates"`
	DurationMs     int64  `json:"durationMs"`
}

var (
	reTLCStates = regexp.MustCompile(`(\d+) states generated, (\d+) distinct states found`)
	reTLAIdent  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
)

func ensurePinnedJar(client *http.Client, target, url, wantSHA string, maxBytes int64) bool {
	if existing, err := os.ReadFile(target); err == nil && sha256Hex(existing) == wantSHA {
		return true
	}
	payload, status := fetchURL(client, url, maxBytes)
	got := sha256Hex(payload)
	require(status == http.StatusOK && got == wantSHA, "%s download/SHA-256 mismatch (status=%d got=%s want=%s)", filepath.Base(target), status, got, wantSHA)
	writeFilePerm(target, payload, 0o644)
	return false
}

func cmdInstallTLA(args []string) {
	fl := parseStrFlags("install-tla", args, "output", "artifacts/tools")
	reqFlags(fl, "output")
	absOut := must(filepath.Abs(fl["output"]))
	client := &http.Client{Timeout: 180 * time.Second}

	toolsPath := filepath.Join(absOut, "tla2tools.jar")
	toolsCached := ensurePinnedJar(client, toolsPath, tlaToolsURL, tlaToolsSHA256, 64*1024*1024)

	commPath := filepath.Join(absOut, "CommunityModules-deps.jar")
	commCached := ensurePinnedJar(client, commPath, tlaCommunityURL, tlaCommunitySHA256, 128*1024*1024)

	writeFilePerm(filepath.Join(absOut, "tla-manifest.json"), encodeJSON(obj{
		"tla2tools": obj{
			"version": tlaToolsVersion,
			"url":     tlaToolsURL,
			"sha256":  tlaToolsSHA256,
			"path":    toolsPath,
			"cached":  toolsCached,
		},
		"communityModules": obj{
			"version": tlaCommunityVersion,
			"url":     tlaCommunityURL,
			"sha256":  tlaCommunitySHA256,
			"path":    commPath,
			"cached":  commCached,
		},
	}, true), 0o644)
	writeCompactJSON(obj{
		"passed":                 true,
		"path":                   toolsPath,
		"sha256":                 tlaToolsSHA256,
		"cached":                 toolsCached,
		"communityModulesPath":   commPath,
		"communityModulesSha256": tlaCommunitySHA256,
		"communityModulesCached": commCached,
	})
}

func resolveJavaBinary(root, explicit string) string {
	if explicit != "" {
		abs := must(filepath.Abs(explicit))
		_, err := os.Stat(abs)
		require(err == nil, "java binary not found at %s", abs)
		return abs
	}
	localJDK := filepath.Join(root, "artifacts", "tools", "jdk21", "bin", "java"+exeSuffix(filepath.Separator == '\\'))
	if info, err := os.Stat(localJDK); err == nil && !info.IsDir() {
		return localJDK
	}
	found, err := exec.LookPath("java")
	require(err == nil, "java binary not found (install JDK 21 or pass --java)")
	return found
}

func collectGoFileSymbols(path string) map[string]bool {
	fset := token.NewFileSet()
	f := must(parser.ParseFile(fset, path, nil, 0))
	syms := map[string]bool{}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				syms["func:"+d.Name.Name] = true
			} else if len(d.Recv.List) > 0 {
				owner := recvTypeName(d.Recv.List[0].Type)
				syms["method:"+owner+"."+d.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch s := sp.(type) {
				case *ast.TypeSpec:
					syms["type:"+s.Name.Name] = true
					if st, ok := s.Type.(*ast.StructType); ok && st.Fields != nil {
						for _, fld := range st.Fields.List {
							for _, n := range fld.Names {
								syms["field:"+s.Name.Name+"."+n.Name] = true
							}
						}
					}
				case *ast.ValueSpec:
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for _, n := range s.Names {
						syms[kind+":"+n.Name] = true
					}
				}
			}
		}
	}
	return syms
}

func recvTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return recvTypeName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return recvTypeName(x.X)
	}
	return ""
}

func verifyTLAMapping(root, tlaDir string) int {
	mappingPath := filepath.Join(tlaDir, "mapping.json")
	_, err := os.Stat(mappingPath)
	require(err == nil, "missing required spec/tla/mapping.json")
	m := readJSON[tlaMappingManifest](mappingPath, 8*1024*1024)
	require(m.SchemaVersion == 1 && len(m.Modules) > 0, "invalid spec/tla/mapping.json")
	goCache := map[string]map[string]bool{}
	var errs []string
	verifiedSymbols := 0
	for _, mod := range m.Modules {
		tlaPath := filepath.Join(tlaDir, mod.Module+".tla")
		tlaBytes, err := os.ReadFile(tlaPath)
		if err != nil {
			errs = append(errs, fmt.Sprintf("missing TLA+ module %s: %v", mod.Module, err))
			continue
		}
		tlaSrc := string(tlaBytes)
		for _, act := range mod.Actions {
			if !reTLAIdent.MatchString(act) || !strings.Contains(tlaSrc, act) {
				errs = append(errs, fmt.Sprintf("%s.tla missing mapped action %q", mod.Module, act))
			}
		}
		for _, gf := range mod.GoFiles {
			full := filepath.Join(root, filepath.FromSlash(gf))
			if _, err := os.Stat(full); err != nil {
				errs = append(errs, fmt.Sprintf("%s references missing file %s", mod.Module, gf))
			}
		}
		for _, sym := range mod.Symbols {
			full := filepath.Join(root, filepath.FromSlash(sym.File))
			if strings.HasSuffix(sym.File, ".go") {
				cache, ok := goCache[sym.File]
				if !ok {
					if _, err := os.Stat(full); err != nil {
						errs = append(errs, fmt.Sprintf("%s references missing Go file %s", mod.Module, sym.File))
						continue
					}
					cache = collectGoFileSymbols(full)
					goCache[sym.File] = cache
				}
				key := sym.Kind + ":" + sym.Name
				if sym.Owner != "" {
					key = sym.Kind + ":" + sym.Owner + "." + sym.Name
				}
				if !cache[key] {
					errs = append(errs, fmt.Sprintf("%s: Go symbol %s not found in %s", mod.Module, key, sym.File))
				}
			} else {
				if _, err := os.Stat(full); err != nil {
					errs = append(errs, fmt.Sprintf("%s: contract file %s not found", mod.Module, sym.File))
				}
			}
			if sym.TLA != "" && !strings.Contains(tlaSrc, sym.TLA) {
				errs = append(errs, fmt.Sprintf("%s.tla missing mapped identifier %q", mod.Module, sym.TLA))
			}
			verifiedSymbols++
		}
	}
	require(len(errs) == 0, "mapping.json verification failed (%d issues):\n  %s", len(errs), strings.Join(errs, "\n  "))
	return verifiedSymbols
}

func checkTLCWarnings(base string, out []byte) {
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Warning:") {
			fail("TLC emitted unexpected warning for %s: %s\n%s", base, trimmed, string(out))
		}
	}
}

func cmdVerifyTLA(args []string) {
	fl := parseStrFlags("verify-tla", args,
		"root", "",
		"dir", "spec/tla",
		"jar", "artifacts/tools/tla2tools.jar",
		"community-jar", "artifacts/tools/CommunityModules-deps.jar",
		"java", "",
		"metadir", "artifacts/tla/states",
		"workers", "auto",
		"only", "",
	)
	root := findRepoRoot(fl["root"])
	tlaDir := pick(filepath.IsAbs(fl["dir"]), fl["dir"], filepath.Join(root, fl["dir"]))
	jarPath := pick(filepath.IsAbs(fl["jar"]), fl["jar"], filepath.Join(root, fl["jar"]))
	commJarPath := pick(filepath.IsAbs(fl["community-jar"]), fl["community-jar"], filepath.Join(root, fl["community-jar"]))
	metaBase := pick(filepath.IsAbs(fl["metadir"]), fl["metadir"], filepath.Join(root, fl["metadir"]))
	javaBin := resolveJavaBinary(root, fl["java"])

	jarBytes := readBoundedRegular(jarPath, 64*1024*1024)
	require(sha256Hex(jarBytes) == tlaToolsSHA256, "tla2tools.jar SHA-256 mismatch at %s (got=%s want=%s)", jarPath, sha256Hex(jarBytes), tlaToolsSHA256)
	commBytes := readBoundedRegular(commJarPath, 128*1024*1024)
	require(sha256Hex(commBytes) == tlaCommunitySHA256, "CommunityModules-deps.jar SHA-256 mismatch at %s (got=%s want=%s)", commJarPath, sha256Hex(commBytes), tlaCommunitySHA256)
	classPath := jarPath + string(os.PathListSeparator) + commJarPath

	mappedSymbols := verifyTLAMapping(root, tlaDir)

	entries := must(os.ReadDir(tlaDir))
	var allTLA, mcConfigs []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(name, ".tla") {
			allTLA = append(allTLA, name)
		}
		if strings.HasPrefix(name, "MC_") && strings.HasSuffix(name, ".cfg") {
			base := strings.TrimSuffix(name, ".cfg")
			if fl["only"] == "" || fl["only"] == base || strings.Contains(base, fl["only"]) {
				mcConfigs = append(mcConfigs, base)
			}
		}
	}
	slices.Sort(allTLA)
	slices.Sort(mcConfigs)
	require(len(allTLA) > 0, "no .tla files found in %s", tlaDir)

	// 1. Run SANY parser & semantic checker on every TLA+ module.
	for _, name := range allTLA {
		cmd := exec.Command(javaBin, "-cp", classPath, "tla2sany.SANY", name)
		cmd.Dir = tlaDir
		out, err := cmd.CombinedOutput()
		require(err == nil && !bytes.Contains(out, []byte("Semantic errors")) && !bytes.Contains(out, []byte("Parse Error")), "SANY failed on %s: %v\n%s", name, err, string(out))
	}

	runTraces := fl["only"] == "" || strings.Contains(strings.ToLower(fl["only"]), "trace")
	require(len(mcConfigs) > 0 || runTraces, "no MC_*.cfg specs matched in %s (only=%q)", tlaDir, fl["only"])

	// 2. Run TLC model checker on every MC_*.cfg entry (warnings fail closed).
	results := make([]tlaCheckResult, 0, len(mcConfigs))
	for _, base := range mcConfigs {
		specFile := base + ".tla"
		cfgFile := base + ".cfg"
		_, err := os.Stat(filepath.Join(tlaDir, specFile))
		require(err == nil, "missing TLA+ model file %s for config %s", specFile, cfgFile)
		metaDir := filepath.Join(metaBase, base)
		_ = os.RemoveAll(metaDir)
		check(os.MkdirAll(metaDir, 0o755))

		start := time.Now()
		cmd := exec.Command(javaBin,
			"-XX:+UseParallelGC",
			"-Xmx2g",
			"-cp", classPath,
			"tlc2.TLC",
			"-cleanup",
			"-noGenerateSpecTE",
			"-metadir", metaDir,
			"-workers", fl["workers"],
			"-config", cfgFile,
			specFile,
		)
		cmd.Dir = tlaDir
		out, runErr := cmd.CombinedOutput()
		elapsed := time.Since(start).Milliseconds()

		var states, distinct int64
		if m := reTLCStates.FindSubmatch(out); m != nil {
			states, _ = strconv.ParseInt(string(m[1]), 10, 64)
			distinct, _ = strconv.ParseInt(string(m[2]), 10, 64)
		}
		passed := runErr == nil && bytes.Contains(out, []byte("Model checking completed. No error has been found."))
		if !passed {
			fail("TLC failed for %s (%dms): %v\n%s", base, elapsed, runErr, string(out))
		}
		checkTLCWarnings(base, out)
		results = append(results, tlaCheckResult{
			Spec:            specFile,
			Config:          cfgFile,
			Passed:          true,
			StatesGenerated: states,
			DistinctStates:  distinct,
			DurationMs:      elapsed,
		})
	}

	// 3. Run real Go-to-TLA+ NDJSON trace conformance & negative-control tests.
	traceDurationMs := int64(0)
	if runTraces {
		start := time.Now()
		cmd := exec.Command("go", "test", "-mod=readonly", "-race", "-count=1", "-run", "^TestTLATrace", "./internal/lsp")
		cmd.Dir = root
		cmd.Env = append(os.Environ(),
			"ARGO_TLA_VERIFY=1",
			"ARGO_TLA_JAVA="+javaBin,
			"ARGO_TLA_JAR="+jarPath,
			"ARGO_TLA_COMMUNITY_JAR="+commJarPath,
		)
		out, err := cmd.CombinedOutput()
		traceDurationMs = time.Since(start).Milliseconds()
		require(err == nil, "Go-to-TLA+ NDJSON trace conformance failed (%dms): %v\n%s", traceDurationMs, err, string(out))
	}

	writeCompactJSON(obj{
		"passed":           true,
		"tlaTools":         tlaToolsVersion,
		"communityModules": tlaCommunityVersion,
		"modulesParsed":    len(allTLA),
		"mappedSymbols":    mappedSymbols,
		"modelsChecked":    len(results),
		"tracesVerified":   runTraces,
		"traceDurationMs":  traceDurationMs,
		"results":          results,
	})
}
