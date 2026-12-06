// Package workspace loads configuration, scopes, render requests, and bounded YAML snapshots.
package workspace

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	yaml "sigs.k8s.io/yaml"
)

const MaxSnapshotBytes = 128 * 1024 * 1024

var ErrRenderInputsChanged = errors.New("render inputs changed; save inputs and request a new render action")

type (
	snapshotBudgetKey struct{}
	snapshotBudget    struct {
		mu    sync.Mutex
		bytes int
	}
	inputProblem string
	Scope        struct {
		Name          string   `json:"name"`
		Include       []string `json:"include"`
		TargetVersion string   `json:"targetVersion"`
	}
	Config struct {
		targetSource     string
		SchemaVersion    int                      `json:"schemaVersion"`
		TargetVersion    string                   `json:"targetVersion"`
		ReferencePolicy  string                   `json:"referencePolicy"`
		DefaultNamespace string                   `json:"defaultNamespace"`
		Exclude          []string                 `json:"exclude"`
		Scopes           []Scope                  `json:"scopes"`
		RenderProfiles   map[string]RenderProfile `json:"renderProfiles,omitempty"`
		Deprecations     []Deprecation            `json:"deprecations,omitempty"`
	}
	Target struct {
		ID               string  `json:"id"`
		Root             string  `json:"root"`
		Scope            string  `json:"scope"`
		Version          string  `json:"version"`
		Source           string  `json:"source"`
		SchemaHash       string  `json:"schemaHash"`
		RulesetID        *string `json:"rulesetId"`
		ConfigHash       string  `json:"configHash"`
		AnalysisComplete bool    `json:"analysisComplete"`
		Experimental     bool    `json:"experimental"`
	}
	Document struct {
		Snapshot source.Snapshot
		Target   Target
	}
	Workspace struct {
		Root             string
		Config           Config
		Documents        []Document
		Targets          []Target
		NotEvaluated     []string
		IncompleteScopes map[string]bool
	}
)

func (p inputProblem) Error() string { return string(p) }

func isIgnoredDir(n string) bool {
	return n == ".git" || n == "node_modules" || n == "vendor" || n == ".argo-ls"
}

func within(root, name string) bool {
	rel, err := filepath.Rel(root, name)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func WithSnapshotBudget(ctx context.Context, reserved int) context.Context {
	return context.WithValue(ctx, snapshotBudgetKey{}, &snapshotBudget{bytes: reserved})
}

func (b *snapshotBudget) check(add int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if add < 0 || b.bytes > MaxSnapshotBytes-add {
		return errors.New("retained input snapshot text exceeds 128 MiB")
	}
	return nil
}

func (b *snapshotBudget) reserve(add int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if add < 0 || b.bytes > MaxSnapshotBytes-add {
		return errors.New("retained input snapshot text exceeds 128 MiB")
	}
	b.bytes += add
	return nil
}

func glob(pattern, name string) (bool, error) {
	if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "\\") {
		return false, fmt.Errorf("invalid relative glob %q", pattern)
	}
	parts := strings.Split(pattern, "/")
	for _, p := range parts {
		if p == ".." || p == "" {
			return false, fmt.Errorf("invalid glob %q", pattern)
		}
		if p != "**" {
			if _, err := path.Match(p, ""); err != nil {
				return false, err
			}
			if strings.Contains(p, "**") {
				return false, errors.New("** must occupy a segment")
			}
		}
	}
	var match func([]string, []string) bool
	match = func(p, n []string) bool {
		if len(p) == 0 {
			return len(n) == 0
		}
		if p[0] == "**" {
			return match(p[1:], n) || len(n) > 0 && match(p, n[1:])
		}
		if len(n) == 0 {
			return false
		}
		m, _ := path.Match(p[0], n[0])
		return m && match(p[1:], n[1:])
	}
	return match(parts, strings.Split(name, "/")), nil
}

func matches(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		lit := p
		if i := strings.IndexAny(p, "*?["); i >= 0 {
			lit = p[:i]
		}
		if !strings.HasPrefix(name, lit) {
			return false
		}
		ok, _ := glob(p, name)
		return ok
	})
}

func loadConfig(ctx context.Context, root string, overlay *string) (Config, []byte, error) {
	c := Config{SchemaVersion: 1, TargetVersion: compat.DefaultVersion, ReferencePolicy: "open", targetSource: "default"}
	var raw []byte
	if overlay != nil {
		raw = []byte(*overlay)
	} else {
		worktrace.Add(ctx, worktrace.ReadAttempts, 1)
		f, openErr := openConfig(filepath.Join(root, ".argo-workflows-ls.yaml"))
		if openErr != nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			if os.IsNotExist(openErr) {
				return c, nil, nil
			}
			return c, nil, openErr
		}
		defer f.Close()
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > 1024*1024 {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			if statErr != nil {
				return c, nil, statErr
			}
			if !info.Mode().IsRegular() {
				return c, nil, errors.New("configuration must be a regular file")
			}
			return c, nil, errors.New("configuration exceeds 1 MiB")
		}
		var err error
		raw, err = io.ReadAll(io.LimitReader(f, 1024*1024+1))
		worktrace.Add(ctx, worktrace.ReadBytes, int64(len(raw)))
		if err != nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			return c, nil, err
		}
		worktrace.Add(ctx, worktrace.ReadFiles, 1)
	}
	if len(raw) > 1024*1024 {
		if overlay == nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
		}
		return c, nil, errors.New("configuration exceeds 1 MiB")
	}
	var d struct {
		SchemaVersion    *int            `json:"schemaVersion"`
		TargetVersion    *string         `json:"targetVersion"`
		ReferencePolicy  *string         `json:"referencePolicy"`
		DefaultNamespace string          `json:"defaultNamespace"`
		Exclude          []string        `json:"exclude"`
		Scopes           []Scope         `json:"scopes"`
		RenderProfiles   json.RawMessage `json:"renderProfiles"`
	}
	worktrace.Add(ctx, worktrace.ConfigDecodes, 1)
	if err := yaml.UnmarshalStrict(raw, &d); err != nil {
		return c, nil, err
	}
	if d.SchemaVersion != nil {
		c.SchemaVersion = *d.SchemaVersion
	}
	if d.TargetVersion != nil {
		c.TargetVersion, c.targetSource = *d.TargetVersion, "root"
	}
	if d.ReferencePolicy != nil {
		c.ReferencePolicy = *d.ReferencePolicy
	}
	c.DefaultNamespace, c.Exclude, c.Scopes = d.DefaultNamespace, d.Exclude, d.Scopes
	if c.SchemaVersion != 1 && c.SchemaVersion != 2 {
		return c, nil, errors.New("unsupported configuration schemaVersion")
	}
	if c.SchemaVersion == 1 && len(d.RenderProfiles) != 0 {
		return c, nil, errors.New("renderProfiles requires configuration schemaVersion 2")
	}
	if string(d.RenderProfiles) == "null" {
		return c, nil, errors.New("renderProfiles must be an object")
	}
	if len(d.RenderProfiles) != 0 {
		dec := json.NewDecoder(bytes.NewReader(d.RenderProfiles))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c.RenderProfiles); err != nil {
			return c, nil, err
		}
	}
	for name, profile := range c.RenderProfiles {
		ok := len(name) >= 1 && len(name) <= 64
		for i, ch := range name {
			ok = ok && (ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || i > 0 && (ch == '.' || ch == '-' || ch == '_'))
		}
		if !ok {
			return c, nil, errors.New("render profile names must be 1\u201364 ASCII letters/digits/dot/dash/underscore, starting with a letter or digit")
		}
		if !profilePath(profile.Chart) {
			return c, nil, fmt.Errorf("render profile %q chart must be a root-relative path without ..", name)
		}
		if slices.ContainsFunc(profile.Values, func(p string) bool { return !profilePath(p) || p == "." }) {
			return c, nil, fmt.Errorf("render profile %q values must be root-relative file paths without ..", name)
		}
		if err := validateRenderParameters(profile.ReleaseName, profile.Namespace, profile.KubeVersion, profile.APIVersions); err != nil {
			return c, nil, err
		}
	}
	if c.ReferencePolicy != "open" && c.ReferencePolicy != "closed" {
		return c, nil, errors.New("invalid referencePolicy")
	}
	names := map[string]bool{}
	for _, s := range c.Scopes {
		if s.Name == "" || s.Name == "unassigned" || names[s.Name] || len(s.Include) == 0 {
			return c, nil, errors.New("scope names must be unique and include must be nonempty")
		}
		names[s.Name] = true
		for _, p := range s.Include {
			if _, err := glob(p, ""); err != nil {
				return c, nil, err
			}
		}
	}
	for _, p := range c.Exclude {
		if _, err := glob(p, ""); err != nil {
			return c, nil, err
		}
	}
	c.Deprecations = evaluateDeprecations(ctx, c, d.SchemaVersion != nil)
	return c, raw, nil
}

func makeTarget(root, scope, ver, from string, hashInput []byte) Target {
	sum := sha256.Sum256(hashInput)
	return Target{ID: root + "#" + scope, Root: root, Scope: scope, Version: ver, Source: from, SchemaHash: compat.SchemaHash(ver), Experimental: !compat.Accepted(ver), ConfigHash: hex.EncodeToString(sum[:])}
}

func resolveScopeVersion(cfg Config, scopeTarget, override string) (string, string) {
	ver, from := cfg.TargetVersion, cfg.targetSource
	if scopeTarget != "" {
		ver, from = scopeTarget, "scope"
	}
	if override != "" {
		ver, from = override, "cli"
	}
	return ver, from
}

func Describe(ctx context.Context, root, override string, overlay *string) (Workspace, error) {
	if err := ctx.Err(); err != nil {
		return Workspace{}, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return Workspace{}, err
	}
	cfg, raw, err := loadConfig(ctx, abs, overlay)
	if err != nil {
		return Workspace{}, err
	}
	result, scopes := Workspace{Root: abs, Config: cfg, IncompleteScopes: map[string]bool{}}, slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []Scope{{Name: "root"}}
	} else if compat.Resolve(cmp.Or(override, cfg.TargetVersion)) == nil {
		scopes = append(scopes, Scope{Name: "unassigned"})
	}
	for _, s := range scopes {
		if err := ctx.Err(); err != nil {
			return Workspace{}, err
		}
		ver, from := resolveScopeVersion(cfg, s.TargetVersion, override)
		if err := compat.Resolve(ver); err != nil {
			return Workspace{}, err
		}
		result.Targets = append(result.Targets, makeTarget(abs, s.Name, ver, from, append(slices.Clone(raw), []byte("\n"+abs+"\n"+s.Name+"\n"+ver)...)))
	}
	return result, nil
}

func LoadContext(ctx context.Context, root, selected, override string) (Workspace, error) {
	w, err := Describe(ctx, root, override, nil)
	if err != nil {
		return Workspace{}, err
	}
	valid := selected == "" || selected == "unassigned" || (selected == "root" && len(w.Config.Scopes) == 0) || slices.ContainsFunc(w.Config.Scopes, func(s Scope) bool { return s.Name == selected })
	if !valid {
		return Workspace{}, fmt.Errorf("unknown scope %q", selected)
	}
	return readDocuments(ctx, w, selected, override)
}

func scopeName(cfg Config, relative string) (string, error) {
	if len(cfg.Scopes) == 0 {
		return "root", nil
	}
	name, count := "unassigned", 0
	for _, s := range cfg.Scopes {
		if matches(s.Include, relative) {
			name, count = s.Name, count+1
		}
	}
	if count > 1 {
		return "", fmt.Errorf("file %s matches multiple scopes", relative)
	}
	return name, nil
}

func OpenDocument(w Workspace, snapshot source.Snapshot, override string) (Document, error) {
	filename, err := fileuri.Path(string(snapshot.URI()))
	if err != nil {
		return Document{}, err
	}
	if HelmTemplate(w.Root, filename) && helmsource.HasActions(snapshot.Text()) {
		snapshot, _ = source.New(snapshot.URI(), snapshot.Revision(), "")
	}
	target, err := documentTarget(w, filename, override)
	if err != nil {
		return Document{}, err
	}
	return Document{Snapshot: snapshot, Target: target}, nil
}

func OpenBuffer(ctx context.Context, root, override string, overlay *string, snapshot source.Snapshot) (Document, error) {
	w, err := Describe(ctx, root, override, overlay)
	if err != nil {
		return Document{}, err
	}
	return OpenDocument(w, snapshot, override)
}

func documentTarget(w Workspace, filename, override string) (Target, error) {
	if !within(w.Root, filename) {
		return Target{}, errors.New("buffer is outside root")
	}
	relRaw, err := filepath.Rel(w.Root, filename)
	if err != nil {
		return Target{}, err
	}
	rel := filepath.ToSlash(relRaw)
	name, err := scopeName(w.Config, rel)
	if err != nil {
		return Target{}, err
	}
	if matches(w.Config.Exclude, rel) || slices.ContainsFunc(strings.Split(rel, "/"), isIgnoredDir) {
		uri, err := fileuri.FromPath(filename)
		if err != nil {
			return Target{}, err
		}
		name = "opened:" + uri
	}
	return targetForScope(w, name, override)
}

func targetForScope(w Workspace, name, override string) (Target, error) {
	scopeTarget := ""
	for _, s := range w.Config.Scopes {
		if s.Name == name {
			scopeTarget = s.TargetVersion
		}
	}
	ver, from := resolveScopeVersion(w.Config, scopeTarget, override)
	if err := compat.Resolve(ver); err != nil {
		return Target{}, err
	}
	if i := slices.IndexFunc(w.Targets, func(t Target) bool {
		return t.Root == w.Root && t.Scope == name && t.Version == ver && t.Source == from
	}); i >= 0 {
		return w.Targets[i], nil
	}
	id, _ := json.Marshal([]any{w.Config, w.Root, name, ver, from})
	return makeTarget(w.Root, name, ver, from, id), nil
}

func Candidate(w Workspace, filename string, roots []string) (bool, error) {
	relative, err := candidatePath(w.Root, filename, roots)
	return relative != "" && !matches(w.Config.Exclude, relative), err
}

func candidatePath(root, filename string, roots []string) (string, error) {
	abs, err := filepath.Abs(filename)
	if err != nil || !within(root, abs) {
		return "", err
	}
	rel, err := filepath.Rel(root, abs)
	ext, parts := filepath.Ext(abs), strings.Split(rel, string(filepath.Separator))
	if err != nil || rel == "." || (ext != ".yaml" && ext != ".yml") || filepath.Base(abs) == ".argo-workflows-ls.yaml" || slices.ContainsFunc(parts, isIgnoredDir) || slices.ContainsFunc(roots, func(nested string) bool {
		return filepath.Clean(nested) != filepath.Clean(root) && within(root, nested) && within(nested, abs)
	}) {
		return "", err
	}
	for dir, i := root, 0; i < len(parts)-1; i++ {
		dir = filepath.Join(dir, parts[i])
		if info, err := os.Lstat(dir); os.IsNotExist(err) {
			break
		} else if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", err
		}
	}
	return filepath.ToSlash(rel), nil
}

func ReadText(ctx context.Context, filename string) (text string, resultErr error) {
	worktrace.Add(ctx, worktrace.ReadAttempts, 1)
	defer func() {
		if resultErr != nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
		}
	}()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	before, err := os.Lstat(filename)
	if err != nil {
		return "", err
	}
	const limit = 5 * 1024 * 1024
	if !before.Mode().IsRegular() {
		return "", inputProblem("input is not a regular file")
	}
	if before.Size() > limit {
		return "", inputProblem("input exceeds 5 MiB")
	}
	budget, _ := ctx.Value(snapshotBudgetKey{}).(*snapshotBudget)
	if budget == nil {
		budget = &snapshotBudget{}
	}
	if err := budget.check(int(before.Size())); err != nil {
		return "", err
	}
	f, err := openConfig(filename)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(before, opened) || opened.Size() != before.Size() || !opened.ModTime().Equal(before.ModTime()) {
		return "", inputProblem("input grew or changed during read")
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	worktrace.Add(ctx, worktrace.ReadBytes, int64(len(raw)))
	if err != nil {
		return "", err
	}
	worktrace.Add(ctx, worktrace.ReadFiles, 1)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	after, err := f.Stat()
	if err != nil {
		return "", err
	}
	cur, err := os.Lstat(filename)
	if err != nil {
		return "", err
	}
	if len(raw) > limit || !cur.Mode().IsRegular() || !os.SameFile(opened, cur) || after.Size() != opened.Size() || !after.ModTime().Equal(opened.ModTime()) || cur.Size() != after.Size() || !cur.ModTime().Equal(after.ModTime()) || int64(len(raw)) != after.Size() {
		return "", inputProblem("input grew or changed during read")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !utf8.Valid(raw) {
		return "", inputProblem("source: text is not valid UTF-8")
	}
	if err := budget.reserve(len(raw)); err != nil {
		return "", err
	}
	return string(raw), nil
}

func readDocuments(ctx context.Context, header Workspace, selected, override string) (Workspace, error) {
	result := header
	result.Targets = nil
	if ctx.Value(snapshotBudgetKey{}) == nil {
		ctx = WithSnapshotBudget(ctx, 0)
	}
	rootInfo, err := os.Stat(header.Root)
	if err != nil {
		return result, err
	}
	if !rootInfo.IsDir() {
		return result, errors.New("root is not a directory")
	}
	count, targets, knownTargets := 0, map[string]bool{}, make(map[string]Target, len(header.Targets))
	for _, t := range header.Targets {
		knownTargets[t.Scope] = t
	}

	type candidateItem struct {
		path  string
		scope string
	}
	var items []candidateItem
	verifiedDirs := map[string]bool{header.Root: true}
	walkErr := filepath.WalkDir(header.Root, func(p string, d fs.DirEntry, err error) error {
		if err := cmp.Or(ctx.Err(), err); err != nil {
			return err
		}
		if d.IsDir() {
			if isIgnoredDir(d.Name()) {
				return filepath.SkipDir
			}
			verifiedDirs[p] = true
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		var rel string
		if verifiedDirs[filepath.Dir(p)] {
			ext := filepath.Ext(p)
			if (ext != ".yaml" && ext != ".yml") || filepath.Base(p) == ".argo-workflows-ls.yaml" {
				return nil
			}
			r, rErr := filepath.Rel(header.Root, p)
			if rErr != nil {
				return rErr
			}
			if r == "." {
				return nil
			}
			rel = filepath.ToSlash(r)
		} else {
			cRel, cErr := candidatePath(header.Root, p, nil)
			if cErr != nil {
				return cErr
			}
			if cRel == "" {
				return nil
			}
			rel = cRel
		}
		count++
		if count > 50000 {
			return errors.New("workspace exceeds 50000 YAML files")
		}
		if matches(header.Config.Exclude, rel) {
			return nil
		}
		name, sErr := scopeName(header.Config, rel)
		if sErr != nil {
			return sErr
		}
		if selected != "" && name != selected {
			return nil
		}
		items = append(items, candidateItem{path: p, scope: name})
		return nil
	})
	if walkErr != nil {
		return result, walkErr
	}

	type readOutcome struct {
		snap     source.Snapshot
		skipHelm bool
		probErr  error
		fatalErr error
	}
	outcomes := make([]readOutcome, len(items))
	processOne := func(readCtx context.Context, it candidateItem) readOutcome {
		uri, uErr := fileuri.FromPath(it.path)
		if uErr != nil {
			return readOutcome{fatalErr: uErr}
		}
		text, rErr := ReadText(readCtx, it.path)
		if rErr != nil {
			var prob inputProblem
			if !errors.As(rErr, &prob) {
				return readOutcome{fatalErr: rErr}
			}
			return readOutcome{probErr: rErr}
		}
		if HelmTemplate(header.Root, it.path) && helmsource.HasActions(text) {
			return readOutcome{skipHelm: true}
		}
		snap, sErr := source.New(source.URI(uri), 1, text)
		if sErr != nil {
			return readOutcome{probErr: sErr}
		}
		return readOutcome{snap: snap}
	}

	if len(items) < 4 {
		for i, it := range items {
			out := processOne(ctx, it)
			if out.fatalErr != nil {
				return result, out.fatalErr
			}
			outcomes[i] = out
		}
	} else {
		workers := min(len(items), max(2, min(8, runtime.GOMAXPROCS(0))))
		readCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		jobs := make(chan int, workers*2)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if readCtx.Err() != nil {
						outcomes[idx] = readOutcome{fatalErr: readCtx.Err()}
						continue
					}
					out := processOne(readCtx, items[idx])
					outcomes[idx] = out
					if out.fatalErr != nil {
						cancel()
					}
				}
			}()
		}
		for i := range items {
			select {
			case jobs <- i:
			case <-readCtx.Done():
				outcomes[i] = readOutcome{fatalErr: readCtx.Err()}
			}
		}
		close(jobs)
		wg.Wait()
	}

	for i, it := range items {
		out := outcomes[i]
		if out.fatalErr != nil {
			return result, out.fatalErr
		}
		if out.skipHelm {
			continue
		}
		if out.probErr != nil {
			result.IncompleteScopes[header.Root+"#"+it.scope] = true
			result.NotEvaluated = append(result.NotEvaluated, it.path+": "+out.probErr.Error())
			continue
		}
		target, ok := knownTargets[it.scope]
		if !ok {
			var tErr error
			target, tErr = targetForScope(header, it.scope, override)
			if tErr != nil {
				return result, tErr
			}
			knownTargets[it.scope] = target
		}
		result.Documents = append(result.Documents, Document{Snapshot: out.snap, Target: target})
		if !targets[target.ID] {
			result.Targets = append(result.Targets, target)
			targets[target.ID] = true
		}
	}
	return result, nil
}
