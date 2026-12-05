package compat

import (
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const DefaultVersion = "auto"

var (
	//go:embed catalog.lock.json
	catalog []byte
	//go:embed modeled-rules.json
	modeledRules         []byte
	ErrSchemaUnavailable = errors.New("no schema")
	catalogHash          = sync.OnceValue(func() string { s := sha256.Sum256(catalog); return hex.EncodeToString(s[:]) })
	modeledRulesHash     = sync.OnceValue(func() string { s := sha256.Sum256(modeledRules); return hex.EncodeToString(s[:]) })
	catalogIndex         = sync.OnceValues(func() (map[string]catalogVersion, error) {
		var d struct {
			Versions  []catalogVersion
			Automatic catalogVersion
		}
		if err := json.Unmarshal(catalog, &d); err != nil {
			return nil, err
		}
		idx := map[string]catalogVersion{DefaultVersion: d.Automatic}
		for _, v := range d.Versions {
			idx[v.Version] = v
		}
		return idx, nil
	})
	supportedCatalog = sync.OnceValue(func() (vs []string) {
		idx, _ := catalogIndex()
		for v := range idx {
			if v != DefaultVersion {
				vs = append(vs, v)
			}
		}
		slices.SortFunc(vs, func(a, b string) int {
			pa, pb := verTuple(a), verTuple(b)
			return cmp.Or(cmp.Compare(pa[0], pb[0]), cmp.Compare(pa[1], pb[1]), cmp.Compare(pa[2], pb[2]))
		})
		return vs
	})
	supportedMajors = sync.OnceValue(func() (m []int) {
		for _, v := range supportedCatalog() {
			if k := verTuple(v)[0]; len(m) == 0 || m[len(m)-1] != k {
				m = append(m, k)
			}
		}
		return m
	})
)

type (
	catalogSource struct {
		Kind, URL         string
		AvailableVersions []string
		NormalizedSchemas map[string]struct {
			File           string
			BranchVersions [][]string
		}
	}
	catalogVersion struct {
		Version, UpstreamCommit, SchemaSha256 string
		Sources                               []catalogSource
	}
)

func verTuple(v string) (p [3]int) {
	for i, s := range strings.Split(v, ".")[:min(3, len(strings.Split(v, ".")))] {
		p[i], _ = strconv.Atoi(s)
	}
	return p
}
func Accepted(v string) bool      { return Resolve(v) == nil }
func Hash() string                { return catalogHash() }
func ModeledRulesHash() string    { return modeledRulesHash() }
func SupportedVersions() []string { return slices.Clone(supportedCatalog()) }
func SupportedMajors() []int      { return slices.Clone(supportedMajors()) }
func ExperimentalReason(v string) string {
	return "target " + v + " is outside the embedded supported release catalog"
}
func SchemaHash(v string) string { idx, _ := catalogIndex(); return idx[v].SchemaSha256 }
func SupportedRange() map[string]string {
	if v := supportedCatalog(); len(v) > 0 {
		return map[string]string{"minimum": v[0], "maximum": v[len(v)-1]}
	}
	return nil
}
func Resolve(version string) error {
	idx, err := catalogIndex()
	switch _, ok := idx[version]; {
	case version == "":
		return errors.New("target version must be resolved before analysis")
	case err != nil:
		return fmt.Errorf("invalid embedded catalog: %w", err)
	case !ok:
		return fmt.Errorf("unknown target version: %s; use auto or an exact supported version from compat/catalog.lock.json; remove an editor targetVersion override to restore the file pin", version)
	}
	return nil
}
func lookupSchema(version, apiVersion, kind string) (catalogVersion, catalogSource, string, [][]string, error) {
	idx, err := catalogIndex()
	target, ok := idx[version]
	if err != nil || !ok {
		return catalogVersion{}, catalogSource{}, "", nil, cmp.Or(err, fmt.Errorf("unknown target version: %s", version))
	}
	for _, s := range target.Sources {
		if sc, ok := s.NormalizedSchemas[apiVersion]; s.Kind == kind && ok {
			return target, s, sc.File, sc.BranchVersions, nil
		}
	}
	return target, catalogSource{}, "", nil, fmt.Errorf("%w for target %s GVK %s/%s", ErrSchemaUnavailable, version, apiVersion, kind)
}
func SchemaFile(v, api, k string) (string, error) {
	_, _, f, _, e := lookupSchema(v, api, k)
	return f, e
}
func SchemaBranchVersions(api, k string) ([][]string, error) {
	_, _, _, b, e := lookupSchema(DefaultVersion, api, k)
	return b, e
}
func SchemaSource(version, apiVersion, kind string) (string, error) {
	target, src, _, _, err := lookupSchema(version, apiVersion, kind)
	if err != nil {
		return "", err
	}
	if version != DefaultVersion {
		return fmt.Sprintf("[%s](%s)", target.UpstreamCommit, src.URL), nil
	}
	v := map[bool][]string{true: SupportedVersions(), false: src.AvailableVersions}[len(src.AvailableVersions) == 0]
	return fmt.Sprintf("[supported releases %s\u2013%s](%s)", v[0], v[len(v)-1], src.URL), nil
}
