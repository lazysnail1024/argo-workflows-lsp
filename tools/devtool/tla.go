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
	tlaToolsVersion = "1.7.4"
	tlaToolsURL     = "https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar"
	tlaToolsSHA256  = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"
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

func cmdInstallTLA(args []string) {
	fl := parseStrFlags("install-tla", args, "output", "artifacts/tools")
	reqFlags(fl, "output")
	absOut := must(filepath.Abs(fl["output"]))
	target := filepath.Join(absOut, "tla2tools.jar")
	if existing, err := os.ReadFile(target); err == nil && sha256Hex(existing) == tlaToolsSHA256 {
		writeFilePerm(filepath.Join(absOut, "tla-manifest.json"), encodeJSON(obj{
			"tool":    "tla2tools",
			"version": tlaToolsVersion,
			"url":     tlaToolsURL,
			"sha256":  tlaToolsSHA256,
			"path":    target,
			"cached":  true,
		}, true), 0o644)
		writeCompactJSON(obj{"passed": true, "path": target, "sha256": tlaToolsSHA256, "cached": true})
		return
	}
	client := &http.Client{Timeout: 180 * time.Second}
	payload, status := fetchURL(client, tlaToolsURL, 64*1024*1024)
	require(status == http.StatusOK && sha256Hex(payload) == tlaToolsSHA256, "tla2tools.jar download/SHA-256 mismatch (status=%d got=%s want=%s)", status, sha256Hex(payload), tlaToolsSHA256)
	writeFilePerm(target, payload, 0o644)
	writeFilePerm(filepath.Join(absOut, "tla-manifest.json"), encodeJSON(obj{
		"tool":    "tla2tools",
		"version": tlaToolsVersion,
		"url":     tlaToolsURL,
		"sha256":  tlaToolsSHA256,
		"path":    target,
		"cached":  false,
	}, true), 0o644)
	writeCompactJSON(obj{"passed": true, "path": target, "sha256": tlaToolsSHA256, "cached": false})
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

func cmdVerifyTLA(args []string) {
	fl := parseStrFlags("verify-tla", args,
		"root", "",
		"dir", "spec/tla",
		"jar", "artifacts/tools/tla2tools.jar",
		"java", "",
		"metadir", "artifacts/tla/states",
		"workers", "auto",
		"only", "",
	)
	root := findRepoRoot(fl["root"])
	tlaDir := pick(filepath.IsAbs(fl["dir"]), fl["dir"], filepath.Join(root, fl["dir"]))
	jarPath := pick(filepath.IsAbs(fl["jar"]), fl["jar"], filepath.Join(root, fl["jar"]))
	metaBase := pick(filepath.IsAbs(fl["metadir"]), fl["metadir"], filepath.Join(root, fl["metadir"]))
	javaBin := resolveJavaBinary(root, fl["java"])

	jarBytes := readBoundedRegular(jarPath, 64*1024*1024)
	require(sha256Hex(jarBytes) == tlaToolsSHA256, "tla2tools.jar SHA-256 mismatch at %s (got=%s want=%s)", jarPath, sha256Hex(jarBytes), tlaToolsSHA256)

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
		cmd := exec.Command(javaBin, "-cp", jarPath, "tla2sany.SANY", name)
		cmd.Dir = tlaDir
		out, err := cmd.CombinedOutput()
		require(err == nil && !bytes.Contains(out, []byte("Semantic errors")) && !bytes.Contains(out, []byte("Parse Error")), "SANY failed on %s: %v\n%s", name, err, string(out))
	}

	// 2. Run TLC model checker on every MC_*.cfg entry.
	require(len(mcConfigs) > 0, "no MC_*.cfg specs matched in %s (only=%q)", tlaDir, fl["only"])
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
			"-cp", jarPath,
			"tlc2.TLC",
			"-cleanup",
			"-nowarning",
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
		results = append(results, tlaCheckResult{
			Spec:            specFile,
			Config:          cfgFile,
			Passed:          true,
			StatesGenerated: states,
			DistinctStates:  distinct,
			DurationMs:      elapsed,
		})
	}

	writeCompactJSON(obj{
		"passed":        true,
		"tlaTools":      tlaToolsVersion,
		"modulesParsed": len(allTLA),
		"mappedSymbols": mappedSymbols,
		"modelsChecked": len(results),
		"results":       results,
	})
}
