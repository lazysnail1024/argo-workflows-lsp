package workspace

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
)

type (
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

func NearestChart(start string) (string, error) {
	p, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		p = filepath.Dir(p)
	}
	for {
		if cInfo, e := os.Stat(filepath.Join(p, "Chart.yaml")); e == nil && cInfo.Mode().IsRegular() {
			return p, nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", fmt.Errorf("no Chart.yaml in ancestors of %s; select a chart file or pass --chart", start)
		}
		p = parent
	}
}

func profilePath(p string) bool {
	return p != "" && !filepath.IsAbs(p) && !strings.ContainsAny(p, "\\\x00\r\n") && !slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == ".." || s == "" })
}

func validateRenderParameters(release, namespace, kube string, apis []string) error {
	if strings.HasPrefix(release, "-") {
		return errors.New("releaseName must not start with a flag prefix")
	}
	if slices.ContainsFunc(append([]string{release, namespace, kube}, apis...), func(v string) bool { return strings.ContainsAny(v, "\x00\r\n") }) {
		return errors.New("render parameters must be single-line values")
	}
	return nil
}

func confined(root, name string) error {
	if !within(root, name) {
		return fmt.Errorf("render input is outside workspace: %s", name)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	realName, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	if !within(realRoot, realName) {
		return fmt.Errorf("render input is outside workspace: %s", name)
	}
	return nil
}

func ResolveRenderRequest(ctx context.Context, opt RenderOptions) (RenderRequest, error) {
	r := RenderRequest{
		options:     opt,
		Profile:     opt.Profile,
		Values:      []RenderValue{},
		APIVersions: append([]string{}, opt.APIVersions...),
		ReleaseName: opt.ReleaseName,
		Namespace:   opt.Namespace,
		KubeVersion: opt.KubeVersion,
	}
	header, err := Describe(ctx, opt.Root, opt.TargetVersion, nil)
	if err != nil {
		return RenderRequest{}, err
	}
	r.Root = header.Root
	r.RootRealPath, err = filepath.EvalSymlinks(header.Root)
	if err != nil {
		return RenderRequest{}, err
	}
	chart, values := opt.Chart, slices.Clone(opt.Values)
	if opt.Profile != "" {
		profile, ok := header.Config.RenderProfiles[opt.Profile]
		if !ok {
			return RenderRequest{}, fmt.Errorf("unknown render profile %q", opt.Profile)
		}
		chart, values = filepath.Join(r.Root, filepath.FromSlash(profile.Chart)), nil
		for _, n := range profile.Values {
			p := filepath.Join(r.Root, filepath.FromSlash(n))
			if err := confined(r.Root, p); err != nil {
				return RenderRequest{}, err
			}
			values = append(values, p)
		}
		r.ReleaseName, r.Namespace, r.KubeVersion, r.APIVersions = profile.ReleaseName, profile.Namespace, profile.KubeVersion, append([]string{}, profile.APIVersions...)
	}
	r.ReleaseName = cmp.Or(r.ReleaseName, "argo-ls")
	r.Namespace = cmp.Or(r.Namespace, "default")
	r.KubeVersion = cmp.Or(r.KubeVersion, "1.31.0")
	if err := validateRenderParameters(r.ReleaseName, r.Namespace, r.KubeVersion, r.APIVersions); err != nil {
		return RenderRequest{}, err
	}
	if opt.File != "" {
		r.SelectedFile, err = filepath.Abs(opt.File)
		if err != nil {
			return RenderRequest{}, err
		}
		if err := confined(r.Root, r.SelectedFile); err != nil {
			return RenderRequest{}, err
		}
	}
	if chart == "" {
		chart, err = NearestChart(cmp.Or(r.SelectedFile, r.Root))
		if err != nil {
			return RenderRequest{}, err
		}
	}
	r.Chart, err = filepath.Abs(chart)
	if err != nil {
		return RenderRequest{}, err
	}
	if opt.RequireChartInRoot || opt.Profile != "" {
		if err := confined(r.Root, r.Chart); err != nil {
			return RenderRequest{}, err
		}
	}
	r.ChartRealPath, err = filepath.EvalSymlinks(r.Chart)
	if err != nil {
		return RenderRequest{}, err
	}
	info, sErr := os.Stat(filepath.Join(r.Chart, "Chart.yaml"))
	if sErr != nil || !info.Mode().IsRegular() {
		return RenderRequest{}, errors.New("selected chart requires a regular Chart.yaml")
	}
	if r.SelectedFile != "" {
		nearest, err := NearestChart(r.SelectedFile)
		if err != nil {
			return RenderRequest{}, err
		}
		if filepath.Clean(nearest) != filepath.Clean(r.Chart) {
			return RenderRequest{}, errors.New("render profile/chart does not own the selected file")
		}
	}
	member := r.SelectedFile
	if member == "" && opt.Profile != "" {
		member = filepath.Join(r.Chart, "Chart.yaml")
	}
	if member != "" {
		target, err := documentTarget(header, member, opt.TargetVersion)
		if err != nil {
			return RenderRequest{}, err
		}
		if opt.Scope != "" && opt.Scope != target.Scope {
			return RenderRequest{}, fmt.Errorf("requested scope %q does not own the selected file (%s)", opt.Scope, target.Scope)
		}
		r.Scope, r.TargetVersion = target.Scope, target.Version
	} else {
		scope := opt.Scope
		if scope == "" {
			if len(header.Config.Scopes) > 1 {
				return RenderRequest{}, errors.New("multiple scopes require --file or explicit --scope")
			}
			scope = "root"
			if len(header.Config.Scopes) == 1 {
				scope = header.Config.Scopes[0].Name
			}
		}
		idx := slices.IndexFunc(header.Targets, func(t Target) bool { return t.Scope == scope })
		if idx < 0 {
			return RenderRequest{}, fmt.Errorf("unknown scope %q", scope)
		}
		r.Scope, r.TargetVersion = scope, header.Targets[idx].Version
	}
	for _, n := range values {
		absVal, err := filepath.Abs(n)
		if err != nil {
			return RenderRequest{}, err
		}
		r.Values = append(r.Values, RenderValue{Path: absVal})
	}
	r.InputSHA256, r.InputRealPaths, err = r.Inputs(ctx, "")
	if err != nil {
		return RenderRequest{}, err
	}
	for i := range r.Values {
		r.Values[i].SHA256 = r.InputSHA256[r.Values[i].Path]
	}
	encoded, err := json.Marshal(r)
	if err != nil {
		return RenderRequest{}, err
	}
	sum := sha256.Sum256(encoded)
	r.RequestIdentity = hex.EncodeToString(sum[:])
	return r, nil
}

func (r RenderRequest) Current(ctx context.Context) bool {
	cur, err := ResolveRenderRequest(ctx, r.options)
	return err == nil && cur.RequestIdentity == r.RequestIdentity
}

func (r RenderRequest) Inputs(ctx context.Context, executable string) (map[string]string, map[string]string, error) {
	result, realPaths, remaining := map[string]string{}, map[string]string{}, int64(128*1024*1024)
	add := func(name string) (resErr error) {
		defer func() {
			if resErr != nil {
				worktrace.Add(ctx, worktrace.ReadFailures, 1)
			}
		}()
		if err := ctx.Err(); err != nil {
			return err
		}
		abs, err := filepath.Abs(name)
		if err != nil {
			return err
		}
		if _, exists := result[abs]; exists {
			return nil
		}
		worktrace.Add(ctx, worktrace.ReadAttempts, 1)
		if len(result) >= 20000 {
			return errors.New("render input provenance exceeds 20000 files")
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return err
		}
		before, err := os.Stat(abs)
		if err != nil {
			return err
		}
		if !before.Mode().IsRegular() || before.Size() > remaining {
			return fmt.Errorf("render input invalid or exceeds 128 MiB: %s", abs)
		}
		f, err := openConfig(abs)
		if err != nil {
			return err
		}
		defer f.Close()
		opened, sErr := f.Stat()
		if sErr != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) || opened.Size() != before.Size() || !opened.ModTime().Equal(before.ModTime()) {
			return fmt.Errorf("render input changed while opening: %s", abs)
		}
		h := sha256.New()
		n, cErr := io.Copy(h, io.LimitReader(f, remaining+1))
		worktrace.Add(ctx, worktrace.ReadBytes, n)
		if cErr != nil {
			return cErr
		}
		worktrace.Add(ctx, worktrace.ReadFiles, 1)
		remaining -= n
		if remaining < 0 {
			return errors.New("render input provenance exceeds 128 MiB")
		}
		fAfter, fErr := f.Stat()
		after, sErr := os.Stat(abs)
		afterReal, realErr := filepath.EvalSymlinks(abs)
		if fErr != nil || sErr != nil || realErr != nil || real != afterReal || !after.Mode().IsRegular() || !os.SameFile(opened, after) || fAfter.Size() != opened.Size() || !fAfter.ModTime().Equal(opened.ModTime()) || after.Size() != fAfter.Size() || !after.ModTime().Equal(fAfter.ModTime()) || n != fAfter.Size() {
			return fmt.Errorf("render input changed while reading: %s", abs)
		}
		result[abs], realPaths[abs] = hex.EncodeToString(h.Sum(nil)), real
		return nil
	}
	walkErr := filepath.WalkDir(r.Chart, func(p string, e os.DirEntry, err error) error {
		if err := cmp.Or(err, ctx.Err()); err != nil {
			return err
		}
		if e.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("chart symlinks prevent complete input provenance: %s", p)
		}
		if e.IsDir() {
			return nil
		}
		return add(p)
	})
	if walkErr != nil {
		return nil, nil, walkErr
	}
	for _, v := range r.Values {
		if err := add(v.Path); err != nil {
			return nil, nil, err
		}
	}
	for _, p := range []string{r.SelectedFile, executable} {
		if p != "" {
			if err := add(p); err != nil {
				return nil, nil, err
			}
		}
	}
	cfg := filepath.Join(r.Root, ".argo-workflows-ls.yaml")
	if _, e := os.Stat(cfg); os.IsNotExist(e) {
		result[cfg], realPaths[cfg] = "absent", cfg
	} else if e != nil {
		return nil, nil, e
	} else if err := add(cfg); err != nil {
		return nil, nil, err
	}
	return result, realPaths, nil
}

func (r RenderRequest) InputsEqual(ctx context.Context, exe string, h, p map[string]string) bool {
	cur, real, err := r.Inputs(ctx, exe)
	return err == nil && maps.Equal(h, cur) && maps.Equal(p, real) && r.Current(ctx)
}

func (r RenderRequest) Arguments() []string {
	args := []string{"template", r.ReleaseName, r.Chart, "--namespace", r.Namespace, "--kube-version", r.KubeVersion, "--include-crds"}
	for _, v := range r.Values {
		args = append(args, "--values", v.Path)
	}
	for _, api := range r.APIVersions {
		args = append(args, "--api-versions", api)
	}
	return args
}
