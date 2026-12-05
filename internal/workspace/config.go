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
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/fileuri"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/helmsource"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	yaml "sigs.k8s.io/yaml"
)

const MaxSnapshotBytes = 128 * 1024 * 1024

var ErrRenderInputsChanged, errWSStop = errors.New("render inputs changed; save inputs and request a new render action"), errors.New("")

type (
	snapshotBudgetKey struct{}
	snapshotBudget    struct{ bytes int }
	inputProblem      string
	wsErr             struct{ error }
	Scope             struct {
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
	RenderProfile struct {
		Chart       string   `json:"chart"`
		Values      []string `json:"values,omitempty"`
		ReleaseName string   `json:"releaseName,omitempty"`
		Namespace   string   `json:"namespace,omitempty"`
		KubeVersion string   `json:"kubeVersion,omitempty"`
		APIVersions []string `json:"apiVersions,omitempty"`
	}
	RenderOptions struct {
		Root, File, Scope, TargetVersion, Profile  string
		Chart, ReleaseName, Namespace, KubeVersion string
		Values, APIVersions                        []string
		RequireChartInRoot                         bool
	}
	RenderValue struct {
		Path   string `json:"path"`
		SHA256 string `json:"sha256"`
	}
	RenderRequest struct {
		Root            string            `json:"root"`
		RootRealPath    string            `json:"rootRealPath"`
		SelectedFile    string            `json:"selectedFile,omitempty"`
		Chart           string            `json:"chart"`
		ChartRealPath   string            `json:"chartRealPath"`
		Scope           string            `json:"scope"`
		TargetVersion   string            `json:"targetVersion"`
		Profile         string            `json:"profile"`
		ReleaseName     string            `json:"releaseName"`
		Namespace       string            `json:"namespace"`
		KubeVersion     string            `json:"kubeVersion"`
		APIVersions     []string          `json:"apiVersions"`
		Values          []RenderValue     `json:"values"`
		InputSHA256     map[string]string `json:"inputSha256"`
		InputRealPaths  map[string]string `json:"inputRealPaths"`
		RequestIdentity string            `json:"requestIdentity"`
		options         RenderOptions
	}
)

func (p inputProblem) Error() string { return string(p) }
func wmust[T any](v T, err error) T  { wcheck(err); return v }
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
func wcheck(err error)                 { doIf(err != nil, func() { panic(wsErr{err}) }) }
func wstop(ok bool)                    { doIf(ok, func() { panic(wsErr{errWSStop}) }) }
func wreq(ok bool, f string, a ...any) { doIf(!ok, func() { panic(wsErr{fmt.Errorf(f, a...)}) }) }
func wprob(ok bool, msg string)        { doIf(!ok, func() { panic(wsErr{inputProblem(msg)}) }) }
func pick[T any](c bool, a, b T) T     { return map[bool]T{true: a, false: b}[c] }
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
	return pick(add < 0 || b.bytes > MaxSnapshotBytes-add, errors.New("retained input snapshot text exceeds 128 MiB"), nil)
}
func wcatch(errp *error) {
	if r := recover(); r != nil {
		e, ok := r.(wsErr)
		doIf(!ok, func() { panic(r) })
		doIf(e.error != errWSStop, func() { *errp = e.error })
	}
}
func glob(pattern, name string) (ok bool, err error) {
	defer wcatch(&err)
	wreq(pattern != "" && !strings.HasPrefix(pattern, "/") && !strings.Contains(pattern, "\\"), "invalid relative glob %q", pattern)
	parts := strings.Split(pattern, "/")
	each(parts, func(p string) {
		wreq(p != ".." && p != "", "invalid glob %q", pattern)
		doIf(p != "**", func() { wmust(path.Match(p, "")); wreq(!strings.Contains(p, "**"), "** must occupy a segment") })
	})
	var match func([]string, []string) bool
	match = func(p, n []string) bool {
		if len(p) == 0 {
			return len(n) == 0
		}
		if p[0] == "**" {
			return match(p[1:], n) || len(n) > 0 && match(p, n[1:])
		}
		m, _ := path.Match(p[0], append(n, "")[0])
		return len(n) > 0 && m && match(p[1:], n[1:])
	}
	return match(parts, strings.Split(name, "/")), nil
}
func matches(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		lit, ok := p, false
		if i := strings.IndexAny(p, "*?["); i >= 0 {
			lit = p[:i]
		}
		ok, _ = glob(p, name)
		return strings.HasPrefix(name, lit) && ok
	})
}
func loadConfig(ctx context.Context, root string, overlay *string) (c Config, raw []byte, err error) {
	c = Config{SchemaVersion: 1, TargetVersion: compat.DefaultVersion, ReferencePolicy: "open", targetSource: "default"}
	defer wcatch(&err)
	if overlay != nil {
		raw = []byte(*overlay)
	} else {
		worktrace.Add(ctx, worktrace.ReadAttempts, 1)
		f, openErr := openConfig(filepath.Join(root, ".argo-workflows-ls.yaml"))
		if openErr != nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			return c, nil, pick(os.IsNotExist(openErr), nil, openErr)
		}
		defer f.Close()
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > 1024*1024 {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			wcheck(statErr)
			wreq(info.Mode().IsRegular(), "configuration must be a regular file")
			wreq(false, "configuration exceeds 1 MiB")
		}
		raw, err = io.ReadAll(io.LimitReader(f, 1024*1024+1))
		worktrace.Add(ctx, worktrace.ReadBytes, int64(len(raw)))
		if err != nil {
			worktrace.Add(ctx, worktrace.ReadFailures, 1)
			return c, nil, err
		}
		worktrace.Add(ctx, worktrace.ReadFiles, 1)
	}
	if len(raw) > 1024*1024 {
		doIf(overlay == nil, func() { worktrace.Add(ctx, worktrace.ReadFailures, 1) })
		wreq(false, "configuration exceeds 1 MiB")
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
	wcheck(yaml.UnmarshalStrict(raw, &d))
	doIf(d.SchemaVersion != nil, func() { c.SchemaVersion = *d.SchemaVersion })
	doIf(d.TargetVersion != nil, func() { c.TargetVersion, c.targetSource = *d.TargetVersion, "root" })
	doIf(d.ReferencePolicy != nil, func() { c.ReferencePolicy = *d.ReferencePolicy })
	c.DefaultNamespace, c.Exclude, c.Scopes = d.DefaultNamespace, d.Exclude, d.Scopes
	wreq(c.SchemaVersion == 1 || c.SchemaVersion == 2, "unsupported configuration schemaVersion")
	wreq(!(c.SchemaVersion == 1 && len(d.RenderProfiles) != 0), "renderProfiles requires configuration schemaVersion 2")
	wreq(string(d.RenderProfiles) != "null", "renderProfiles must be an object")
	if len(d.RenderProfiles) != 0 {
		dec := json.NewDecoder(bytes.NewReader(d.RenderProfiles))
		dec.DisallowUnknownFields()
		wcheck(dec.Decode(&c.RenderProfiles))
	}
	for name, profile := range c.RenderProfiles {
		ok := len(name) >= 1 && len(name) <= 64
		for i, ch := range name {
			ok = ok && (ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || i > 0 && (ch == '.' || ch == '-' || ch == '_'))
		}
		wreq(ok, "render profile names must be 1\u201364 ASCII letters/digits/dot/dash/underscore, starting with a letter or digit")
		wreq(profilePath(profile.Chart), "render profile %q chart must be a root-relative path without ..", name)
		wreq(!slices.ContainsFunc(profile.Values, func(p string) bool { return !profilePath(p) || p == "." }), "render profile %q values must be root-relative file paths without ..", name)
		wcheck(validateRenderParameters(profile.ReleaseName, profile.Namespace, profile.KubeVersion, profile.APIVersions))
	}
	wreq(c.ReferencePolicy == "open" || c.ReferencePolicy == "closed", "invalid referencePolicy")
	names := map[string]bool{}
	each(c.Scopes, func(s Scope) {
		wreq(s.Name != "" && s.Name != "unassigned" && !names[s.Name] && len(s.Include) != 0, "scope names must be unique and include must be nonempty")
		names[s.Name] = true
		each(s.Include, func(p string) { wmust(glob(p, "")) })
	})
	each(c.Exclude, func(p string) { wmust(glob(p, "")) })
	return c, raw, nil
}
func makeTarget(root, scope, ver, from string, hashInput []byte) Target {
	sum := sha256.Sum256(hashInput)
	return Target{ID: root + "#" + scope, Root: root, Scope: scope, Version: ver, Source: from, SchemaHash: compat.SchemaHash(ver), Experimental: !compat.Accepted(ver), ConfigHash: hex.EncodeToString(sum[:])}
}
func resolveScopeVersion(cfg Config, scopeTarget, override string) (string, string) {
	ver, from := cfg.TargetVersion, cfg.targetSource
	doIf(scopeTarget != "", func() { ver, from = scopeTarget, "scope" })
	doIf(override != "", func() { ver, from = override, "cli" })
	return ver, from
}
func Describe(ctx context.Context, root, override string, overlay *string) (result Workspace, err error) {
	defer wcatch(&err)
	wcheck(ctx.Err())
	abs := wmust(filepath.Abs(root))
	cfg, raw, e := loadConfig(ctx, abs, overlay)
	wcheck(e)
	result, scopes := Workspace{Root: abs, Config: cfg, IncompleteScopes: map[string]bool{}}, slices.Clone(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []Scope{{Name: "root"}}
	} else if compat.Resolve(cmp.Or(override, cfg.TargetVersion)) == nil {
		scopes = append(scopes, Scope{Name: "unassigned"})
	}
	each(scopes, func(s Scope) {
		wcheck(ctx.Err())
		ver, from := resolveScopeVersion(cfg, s.TargetVersion, override)
		wcheck(compat.Resolve(ver))
		result.Targets = append(result.Targets, makeTarget(abs, s.Name, ver, from, append(slices.Clone(raw), []byte("\n"+abs+"\n"+s.Name+"\n"+ver)...)))
	})
	return result, nil
}
func LoadContext(ctx context.Context, root, selected, override string) (w Workspace, err error) {
	defer wcatch(&err)
	w = wmust(Describe(ctx, root, override, nil))
	wreq(selected == "" || selected == "unassigned" || selected == "root" && len(w.Config.Scopes) == 0 || slices.ContainsFunc(w.Config.Scopes, func(s Scope) bool { return s.Name == selected }), "unknown scope %q", selected)
	return readDocuments(ctx, w, selected, override)
}
func scopeName(cfg Config, relative string) (name string, err error) {
	defer wcatch(&err)
	if len(cfg.Scopes) == 0 {
		return "root", nil
	}
	name, count := "unassigned", 0
	each(cfg.Scopes, func(s Scope) { doIf(matches(s.Include, relative), func() { name, count = s.Name, count+1 }) })
	wreq(count <= 1, "file %s matches multiple scopes", relative)
	return name, nil
}
func OpenDocument(w Workspace, snapshot source.Snapshot, override string) (doc Document, err error) {
	defer wcatch(&err)
	filename := wmust(fileuri.Path(string(snapshot.URI())))
	doIf(HelmTemplate(w.Root, filename) && helmsource.HasActions(snapshot.Text()), func() { snapshot, _ = source.New(snapshot.URI(), snapshot.Revision(), "") })
	return Document{Snapshot: snapshot, Target: wmust(documentTarget(w, filename, override))}, nil
}
func OpenBuffer(ctx context.Context, root, override string, overlay *string, snapshot source.Snapshot) (d Document, err error) {
	defer wcatch(&err)
	return OpenDocument(wmust(Describe(ctx, root, override, overlay)), snapshot, override)
}
func documentTarget(w Workspace, filename, override string) (t Target, err error) {
	defer wcatch(&err)
	wreq(within(w.Root, filename), "buffer is outside root")
	rel := filepath.ToSlash(wmust(filepath.Rel(w.Root, filename)))
	name := wmust(scopeName(w.Config, rel))
	doIf(matches(w.Config.Exclude, rel) || slices.ContainsFunc(strings.Split(rel, "/"), isIgnoredDir), func() { name = "opened:" + wmust(fileuri.FromPath(filename)) })
	return targetForScope(w, name, override)
}
func targetForScope(w Workspace, name, override string) (t Target, err error) {
	defer wcatch(&err)
	scopeTarget := ""
	each(w.Config.Scopes, func(s Scope) { doIf(s.Name == name, func() { scopeTarget = s.TargetVersion }) })
	ver, from := resolveScopeVersion(w.Config, scopeTarget, override)
	wcheck(compat.Resolve(ver))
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
	defer func() { doIf(resultErr != nil, func() { worktrace.Add(ctx, worktrace.ReadFailures, 1) }) }()
	defer wcatch(&resultErr)
	wcheck(ctx.Err())
	before := wmust(os.Lstat(filename))
	const limit = 5 * 1024 * 1024
	wprob(before.Mode().IsRegular(), "input is not a regular file")
	wprob(before.Size() <= limit, "input exceeds 5 MiB")
	budget, _ := ctx.Value(snapshotBudgetKey{}).(*snapshotBudget)
	doIf(budget == nil, func() { budget = &snapshotBudget{} })
	wcheck(budget.check(int(before.Size())))
	f := wmust(openConfig(filename))
	defer f.Close()
	opened := wmust(f.Stat())
	wprob(opened.Mode().IsRegular() && os.SameFile(before, opened) && opened.Size() == before.Size() && opened.ModTime().Equal(before.ModTime()), "input grew or changed during read")
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	worktrace.Add(ctx, worktrace.ReadBytes, int64(len(raw)))
	wcheck(err)
	worktrace.Add(ctx, worktrace.ReadFiles, 1)
	wcheck(ctx.Err())
	after, cur := wmust(f.Stat()), wmust(os.Lstat(filename))
	wprob(len(raw) <= limit && cur.Mode().IsRegular() && os.SameFile(opened, cur) && after.Size() == opened.Size() && after.ModTime().Equal(opened.ModTime()) && cur.Size() == after.Size() && cur.ModTime().Equal(after.ModTime()) && int64(len(raw)) == after.Size(), "input grew or changed during read")
	wcheck(ctx.Err())
	wprob(utf8.Valid(raw), "source: text is not valid UTF-8")
	wcheck(budget.check(len(raw)))
	budget.bytes += len(raw)
	return string(raw), nil
}
func readDocuments(ctx context.Context, header Workspace, selected, override string) (result Workspace, err error) {
	result, result.Targets = header, nil
	defer wcatch(&err)
	doIf(ctx.Value(snapshotBudgetKey{}) == nil, func() { ctx = WithSnapshotBudget(ctx, 0) })
	wreq(wmust(os.Stat(header.Root)).IsDir(), "root is not a directory")
	count, targets, knownTargets := 0, map[string]bool{}, make(map[string]Target, len(header.Targets))
	each(header.Targets, func(t Target) { knownTargets[t.Scope] = t })
	wcheck(filepath.WalkDir(header.Root, func(p string, d fs.DirEntry, err error) (wErr error) {
		defer wcatch(&wErr)
		wcheck(cmp.Or(ctx.Err(), err))
		if d.IsDir() {
			return pick(isIgnoredDir(d.Name()), filepath.SkipDir, nil)
		}
		wstop(d.Type()&os.ModeSymlink != 0)
		rel := wmust(candidatePath(header.Root, p, nil))
		wstop(rel == "")
		count++
		wreq(count <= 50000, "workspace exceeds 50000 YAML files")
		wstop(matches(header.Config.Exclude, rel))
		name := wmust(scopeName(header.Config, rel))
		wstop(selected != "" && name != selected)
		uri, text, rErr := wmust(fileuri.FromPath(p)), "", error(nil)
		text, rErr = ReadText(ctx, p)
		if rErr != nil {
			if _, ok := rErr.(inputProblem); !ok {
				return rErr
			}
		} else if HelmTemplate(header.Root, p) && helmsource.HasActions(text) {
			return nil
		} else if snap, sErr := source.New(source.URI(uri), 1, text); sErr == nil {
			target, ok := knownTargets[name]
			doIf(!ok, func() { target = wmust(targetForScope(header, name, override)); knownTargets[name] = target })
			result.Documents = append(result.Documents, Document{Snapshot: snap, Target: target})
			doIf(!targets[target.ID], func() { result.Targets, targets[target.ID] = append(result.Targets, target), true })
			return nil
		} else {
			rErr = sErr
		}
		result.IncompleteScopes[header.Root+"#"+name], result.NotEvaluated = true, append(result.NotEvaluated, p+": "+rErr.Error())
		return nil
	}))
	return result, nil
}
func HelmTemplate(root, name string) bool {
	rel, err := filepath.Rel(root, name)
	if err != nil {
		return false
	}
	for parts, i := strings.Split(rel, string(filepath.Separator)), 0; i < len(parts); i++ {
		if parts[i] == "templates" {
			if _, e := os.Stat(filepath.Join(append(append([]string{root}, parts[:i]...), "Chart.yaml")...)); e == nil {
				return true
			}
		}
	}
	return false
}
func NearestChart(start string) (p string, err error) {
	defer wcatch(&err)
	p = wmust(filepath.Abs(start))
	doIf(!wmust(os.Stat(p)).IsDir(), func() { p = filepath.Dir(p) })
	for {
		if info, e := os.Stat(filepath.Join(p, "Chart.yaml")); e == nil && info.Mode().IsRegular() {
			return p, nil
		}
		parent := filepath.Dir(p)
		wreq(parent != p, "no Chart.yaml in ancestors of %s; select a chart file or pass --chart", start)
		p = parent
	}
}
func profilePath(p string) bool {
	return p != "" && !filepath.IsAbs(p) && !strings.ContainsAny(p, "\\\x00\r\n") && !slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == ".." || s == "" })
}
func validateRenderParameters(release, namespace, kube string, apis []string) (err error) {
	defer wcatch(&err)
	wreq(!strings.HasPrefix(release, "-"), "releaseName must not start with a flag prefix")
	wreq(!slices.ContainsFunc(append([]string{release, namespace, kube}, apis...), func(v string) bool { return strings.ContainsAny(v, "\x00\r\n") }), "render parameters must be single-line values")
	return nil
}
func confined(root, name string) (err error) {
	defer wcatch(&err)
	wreq(within(root, name) && within(wmust(filepath.EvalSymlinks(root)), wmust(filepath.EvalSymlinks(name))), "render input is outside workspace: %s", name)
	return nil
}
func ResolveRenderRequest(ctx context.Context, opt RenderOptions) (r RenderRequest, err error) {
	defer wcatch(&err)
	r = RenderRequest{options: opt, Profile: opt.Profile, Values: []RenderValue{}, APIVersions: append([]string{}, opt.APIVersions...), ReleaseName: opt.ReleaseName, Namespace: opt.Namespace, KubeVersion: opt.KubeVersion}
	header := wmust(Describe(ctx, opt.Root, opt.TargetVersion, nil))
	r.Root, r.RootRealPath = header.Root, wmust(filepath.EvalSymlinks(header.Root))
	chart, values := opt.Chart, slices.Clone(opt.Values)
	if opt.Profile != "" {
		profile, ok := header.Config.RenderProfiles[opt.Profile]
		wreq(ok, "unknown render profile %q", opt.Profile)
		chart, values = filepath.Join(r.Root, filepath.FromSlash(profile.Chart)), nil
		each(profile.Values, func(n string) {
			p := filepath.Join(r.Root, filepath.FromSlash(n))
			wcheck(confined(r.Root, p))
			values = append(values, p)
		})
		r.ReleaseName, r.Namespace, r.KubeVersion, r.APIVersions = profile.ReleaseName, profile.Namespace, profile.KubeVersion, append([]string{}, profile.APIVersions...)
	}
	r.ReleaseName, r.Namespace, r.KubeVersion = cmp.Or(r.ReleaseName, "argo-ls"), cmp.Or(r.Namespace, "default"), cmp.Or(r.KubeVersion, "1.31.0")
	wcheck(validateRenderParameters(r.ReleaseName, r.Namespace, r.KubeVersion, r.APIVersions))
	doIf(opt.File != "", func() { r.SelectedFile = wmust(filepath.Abs(opt.File)); wcheck(confined(r.Root, r.SelectedFile)) })
	doIf(chart == "", func() { chart = wmust(NearestChart(cmp.Or(r.SelectedFile, r.Root))) })
	r.Chart = wmust(filepath.Abs(chart))
	doIf(opt.RequireChartInRoot || opt.Profile != "", func() { wcheck(confined(r.Root, r.Chart)) })
	r.ChartRealPath = wmust(filepath.EvalSymlinks(r.Chart))
	info, sErr := os.Stat(filepath.Join(r.Chart, "Chart.yaml"))
	wreq(sErr == nil && info.Mode().IsRegular(), "selected chart requires a regular Chart.yaml")
	doIf(r.SelectedFile != "", func() {
		wreq(filepath.Clean(wmust(NearestChart(r.SelectedFile))) == filepath.Clean(r.Chart), "render profile/chart does not own the selected file")
	})
	member := r.SelectedFile
	doIf(member == "" && opt.Profile != "", func() { member = filepath.Join(r.Chart, "Chart.yaml") })
	if member != "" {
		target := wmust(documentTarget(header, member, opt.TargetVersion))
		wreq(opt.Scope == "" || opt.Scope == target.Scope, "requested scope %q does not own the selected file (%s)", opt.Scope, target.Scope)
		r.Scope, r.TargetVersion = target.Scope, target.Version
	} else {
		scope := opt.Scope
		if scope == "" {
			wreq(len(header.Config.Scopes) <= 1, "multiple scopes require --file or explicit --scope")
			scope = "root"
			doIf(len(header.Config.Scopes) == 1, func() { scope = header.Config.Scopes[0].Name })
		}
		idx := slices.IndexFunc(header.Targets, func(t Target) bool { return t.Scope == scope })
		wreq(idx >= 0, "unknown scope %q", scope)
		r.Scope, r.TargetVersion = scope, header.Targets[idx].Version
	}
	each(values, func(n string) { r.Values = append(r.Values, RenderValue{Path: wmust(filepath.Abs(n))}) })
	r.InputSHA256, r.InputRealPaths, err = r.Inputs(ctx, "")
	wcheck(err)
	for i := range r.Values {
		r.Values[i].SHA256 = r.InputSHA256[r.Values[i].Path]
	}
	sum := sha256.Sum256(wmust(json.Marshal(r)))
	r.RequestIdentity = hex.EncodeToString(sum[:])
	return r, nil
}
func (r RenderRequest) Current(ctx context.Context) bool {
	cur, err := ResolveRenderRequest(ctx, r.options)
	return err == nil && cur.RequestIdentity == r.RequestIdentity
}
func (r RenderRequest) Inputs(ctx context.Context, executable string) (result, realPaths map[string]string, err error) {
	defer wcatch(&err)
	result, realPaths, remaining := map[string]string{}, map[string]string{}, int64(128*1024*1024)
	add := func(name string) (resErr error) {
		defer func() { doIf(resErr != nil, func() { worktrace.Add(ctx, worktrace.ReadFailures, 1) }) }()
		defer wcatch(&resErr)
		wcheck(ctx.Err())
		abs := wmust(filepath.Abs(name))
		_, exists := result[abs]
		wstop(exists)
		worktrace.Add(ctx, worktrace.ReadAttempts, 1)
		wreq(len(result) < 20000, "render input provenance exceeds 20000 files")
		real, before := wmust(filepath.EvalSymlinks(abs)), wmust(os.Stat(abs))
		wreq(before.Mode().IsRegular() && before.Size() <= remaining, "render input invalid or exceeds 128 MiB: %s", abs)
		f := wmust(os.Open(abs))
		defer f.Close()
		opened, sErr := f.Stat()
		wreq(sErr == nil && os.SameFile(before, opened), "render input changed while opening: %s", abs)
		h := sha256.New()
		n, cErr := io.Copy(h, io.LimitReader(f, remaining+1))
		worktrace.Add(ctx, worktrace.ReadBytes, n)
		wcheck(cErr)
		worktrace.Add(ctx, worktrace.ReadFiles, 1)
		remaining -= n
		wreq(remaining >= 0, "render input provenance exceeds 128 MiB")
		after, sErr := os.Stat(abs)
		afterReal, realErr := filepath.EvalSymlinks(abs)
		wreq(sErr == nil && realErr == nil && real == afterReal && os.SameFile(opened, after) && opened.Size() == after.Size() && opened.ModTime() == after.ModTime(), "render input changed while reading: %s", abs)
		result[abs], realPaths[abs] = hex.EncodeToString(h.Sum(nil)), real
		return nil
	}
	wcheck(filepath.WalkDir(r.Chart, func(p string, e os.DirEntry, err error) (wErr error) {
		defer wcatch(&wErr)
		wcheck(cmp.Or(err, ctx.Err()))
		wreq(e.Type()&os.ModeSymlink == 0, "chart symlinks prevent complete input provenance: %s", p)
		wstop(e.IsDir())
		return add(p)
	}))
	each(r.Values, func(v RenderValue) { wcheck(add(v.Path)) })
	each([]string{r.SelectedFile, executable}, func(p string) { doIf(p != "", func() { wcheck(add(p)) }) })
	cfg := filepath.Join(r.Root, ".argo-workflows-ls.yaml")
	if _, e := os.Stat(cfg); os.IsNotExist(e) {
		result[cfg], realPaths[cfg] = "absent", cfg
	} else {
		wcheck(e)
		wcheck(add(cfg))
	}
	return result, realPaths, nil
}
func (r RenderRequest) InputsEqual(ctx context.Context, exe string, h, p map[string]string) bool {
	cur, real, err := r.Inputs(ctx, exe)
	return err == nil && maps.Equal(h, cur) && maps.Equal(p, real) && r.Current(ctx)
}
func (r RenderRequest) Arguments() []string {
	args := []string{"template", r.ReleaseName, r.Chart, "--namespace", r.Namespace, "--kube-version", r.KubeVersion, "--include-crds"}
	each(r.Values, func(v RenderValue) { args = append(args, "--values", v.Path) })
	each(r.APIVersions, func(api string) { args = append(args, "--api-versions", api) })
	return args
}
