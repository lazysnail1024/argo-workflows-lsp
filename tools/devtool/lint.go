package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	reMDLink       = regexp.MustCompile(`\[[^\]]+\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	reModReplace   = regexp.MustCompile(`(?m)^\s*replace\b`)
	reModToolkit   = regexp.MustCompile(`github\.com/lazysnail1024/k8s-crd-toolkit\s+(\S+)`)
	reShardRun     = regexp.MustCompile(`--run\s+"([^"]+)"`)
	reTestIdent    = regexp.MustCompile(`Test[A-Za-z0-9_]+`)
	forbiddenBases = map[string]bool{
		"AGENTS.md": true, "CLAUDE.md": true, "GEMINI.md": true,
		"DESIGN.md": true, "FAILURE_MODES.md": true, ".cursorrules": true, ".windsurfrules": true,
	}
)

func hasCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x3000 && r <= 0x303F) || (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0xFF00 && r <= 0xFFEF) {
			return true
		}
	}
	return false
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func gitFiles(root string, args ...string) []string {
	out := runCmd(root, nil, "git", append([]string{"ls-files"}, args...)...)
	var res []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if l != "" {
			res = append(res, filepath.ToSlash(l))
		}
	}
	return res
}

func checkMarkdownLinks(root, rel string, data []byte, errs *[]string) {
	baseDir := filepath.Dir(filepath.Join(root, filepath.FromSlash(rel)))
	cleanRoot := filepath.Clean(root)
	inFence := false
	for idx, line := range strings.Split(string(data), "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range reMDLink.FindAllStringSubmatch(line, -1) {
			target := strings.TrimSpace(m[1])
			if target == "" || strings.HasPrefix(target, "#") || strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			pathPart, _, _ := strings.Cut(target, "#")
			if pathPart == "" {
				continue
			}
			resolved := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(pathPart)))
			relToRoot, err := filepath.Rel(cleanRoot, resolved)
			if err != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
				*errs = append(*errs, fmt.Sprintf("%s:%d: link escapes repository root: %s", rel, idx+1, target))
				continue
			}
			if _, err := os.Stat(resolved); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s:%d: broken relative link: %s", rel, idx+1, target))
			}
		}
	}
}

func checkE2EShards(root string, errs *[]string) {
	fset := token.NewFileSet()
	e2eTests := map[string]bool{}
	entries := must(os.ReadDir(filepath.Join(root, "tests", "e2e")))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, "tests", "e2e", e.Name()), nil, 0)
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("tests/e2e/%s: parse error: %v", e.Name(), err))
			continue
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Name.Name == "TestMain" {
				continue
			}
			e2eTests[fn.Name.Name] = true
		}
	}
	wf := string(readBoundedRegular(filepath.Join(root, ".github", "workflows", "native.yml"), 4<<20))
	var shardPatterns []*regexp.Regexp
	referenced := map[string]bool{}
	for _, m := range reShardRun.FindAllStringSubmatch(wf, -1) {
		pat, err := regexp.Compile(m[1])
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("native.yml invalid --run regex %q: %v", m[1], err))
			continue
		}
		shardPatterns = append(shardPatterns, pat)
		for _, name := range reTestIdent.FindAllString(m[1], -1) {
			referenced[name] = true
		}
	}
	if len(shardPatterns) == 0 {
		*errs = append(*errs, "native.yml contains no E2E --run shards")
		return
	}
	for name := range e2eTests {
		matched := false
		for _, pat := range shardPatterns {
			if pat.MatchString(name) {
				matched = true
				break
			}
		}
		if !matched {
			*errs = append(*errs, fmt.Sprintf("tests/e2e top-level test %s is not matched by any native.yml E2E shard", name))
		}
	}
	for name := range referenced {
		if !e2eTests[name] {
			*errs = append(*errs, fmt.Sprintf("native.yml E2E shard references missing test %s", name))
		}
	}
}

func cmdLintRepo(args []string) {
	fl := parseStrFlags("lint-repo", args, "root", "")
	root := findRepoRoot(fl["root"])
	var errs []string

	tracked := gitFiles(root)
	active := gitFiles(root, "--cached", "--others", "--exclude-standard")

	// 1. Committed hygiene & no vendor/raw schemas.
	for _, rel := range tracked {
		base := filepath.Base(rel)
		if forbiddenBases[base] || strings.HasSuffix(base, "_SCENARIOS.md") || strings.HasSuffix(base, ".py") {
			errs = append(errs, fmt.Sprintf("forbidden tracked file: %s", rel))
		}
		for _, pfx := range []string{"artifacts/", "vendor/", "dist/", "build/", "schemas/raw/"} {
			if strings.HasPrefix(rel, pfx) {
				errs = append(errs, fmt.Sprintf("forbidden tracked directory %s: %s", pfx, rel))
			}
		}
		if strings.HasPrefix(rel, "schemas/") && rel != "schemas/LICENSE" {
			errs = append(errs, fmt.Sprintf("unexpected tracked file under schemas/: %s", rel))
		}
	}

	// 2. Toolkit contract hash lock & go.mod alignment.
	var lock struct {
		ContractFile          string `json:"contractFile"`
		ContractSha256        string `json:"contractSha256"`
		ImplementationVersion string `json:"implementationVersion"`
	}
	lock = readJSON[struct {
		ContractFile          string `json:"contractFile"`
		ContractSha256        string `json:"contractSha256"`
		ImplementationVersion string `json:"implementationVersion"`
	}](filepath.Join(root, "contracts", "toolkit.lock.json"), 1<<20)
	contractBytes := readBoundedRegular(filepath.Join(root, "contracts", lock.ContractFile), 4<<20)
	if got := sha256Hex(contractBytes); got != lock.ContractSha256 {
		errs = append(errs, fmt.Sprintf("contracts/%s SHA-256 %s != toolkit.lock.json %s", lock.ContractFile, got, lock.ContractSha256))
	}
	goModBytes := readBoundedRegular(filepath.Join(root, "go.mod"), 1<<20)
	if reModReplace.Match(goModBytes) {
		errs = append(errs, "go.mod must not contain replace directives")
	}
	if m := reModToolkit.FindSubmatch(goModBytes); m == nil || string(m[1]) != lock.ImplementationVersion {
		errs = append(errs, fmt.Sprintf("go.mod k8s-crd-toolkit version does not match toolkit.lock.json %q", lock.ImplementationVersion))
	}

	// 3. No internal toolkit imports or cross-LSP imports.
	cmd := exec.Command("go", "list", "-mod=readonly", "-deps", "./cmd/...", "./internal/...")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOTOOLCHAIN=local")
	depsOut, err := cmd.CombinedOutput()
	if err != nil {
		errs = append(errs, fmt.Sprintf("go list -deps failed: %v\n%s", err, string(depsOut)))
	} else {
		for _, dep := range strings.Split(strings.TrimSpace(string(depsOut)), "\n") {
			if strings.Contains(dep, "k8s-crd-toolkit/") && strings.Contains(dep, "/internal/") && !strings.HasPrefix(dep, "github.com/lazysnail1024/k8s-crd-toolkit/yamlview/internal/") {
				errs = append(errs, fmt.Sprintf("forbidden toolkit internal dependency: %s", dep))
			}
			if strings.Contains(dep, "argocd-lsp") {
				errs = append(errs, fmt.Sprintf("forbidden cross-LSP dependency: %s", dep))
			}
		}
	}

	// 4. Verify native.yml E2E shard regex coverage matches tests/e2e top-level Test* functions.
	checkE2EShards(root, &errs)

	// 5. Active file checks: ASCII Go, no CJK, no -mod=vendor in CI, valid Markdown links.
	for _, rel := range active {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		if strings.HasSuffix(rel, ".go") && !isASCII(b) {
			errs = append(errs, fmt.Sprintf("%s contains non-ASCII bytes (escape Unicode literals)", rel))
		}
		if strings.HasPrefix(rel, ".github/workflows/") && strings.Contains(string(b), "-mod=vendor") {
			errs = append(errs, fmt.Sprintf("%s must not use -mod=vendor", rel))
		}
		if rel != "contracts/"+lock.ContractFile && !strings.HasPrefix(filepath.Base(rel), "LICENSE") && !strings.HasPrefix(rel, "compat/") && hasCJK(string(b)) {
			errs = append(errs, fmt.Sprintf("%s contains CJK characters in committed content", rel))
		}
		if strings.HasSuffix(rel, ".md") && rel != "contracts/"+lock.ContractFile {
			checkMarkdownLinks(root, rel, b, &errs)
		}
	}

	if len(errs) > 0 {
		slices.Sort(errs)
		fail("lint-repo failed (%d issues):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}
	fmt.Printf("lint-repo ok (%d active files checked)\n", len(active))
}
