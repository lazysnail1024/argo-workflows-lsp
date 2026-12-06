package compat

import (
	"cmp"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const DefaultVersion = "auto"

var (
	//go:embed catalog.lock.json
	catalog string
	//go:embed modeled-rules.json
	modeledRules         string
	ErrSchemaUnavailable = errors.New("no schema")
	catalogHash          = sync.OnceValue(func() string {
		h := sha256.New()
		_, _ = io.WriteString(h, catalog)
		return hex.EncodeToString(h.Sum(nil))
	})
	modeledRulesHash = sync.OnceValue(func() string {
		h := sha256.New()
		_, _ = io.WriteString(h, modeledRules)
		return hex.EncodeToString(h.Sum(nil))
	})
	catalogData      = sync.OnceValues(parseCatalog)
	supportedCatalog = sync.OnceValue(func() (vs []string) {
		d, _ := catalogData()
		if d == nil {
			return nil
		}
		vs = make([]string, 0, len(d.versions))
		for v := range d.versions {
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
	schemaKey struct {
		version, apiVersion, kind string
	}
	schemaEntry struct {
		file              string
		url               string
		upstreamCommit    string
		availableVersions []string
		branchVersions    [][]string
	}
	versionMeta struct {
		upstreamCommit string
		schemaSha256   string
	}
	parsedCatalog struct {
		versions map[string]versionMeta
		schemas  map[schemaKey]schemaEntry
	}
	jsonScan struct {
		s   string
		pos int
	}
)

func (p *jsonScan) skipWS() {
	s, i, n := p.s, p.pos, len(p.s)
	for i < n && (s[i] == ' ' || s[i] == '\n' || s[i] == '\r' || s[i] == '\t') {
		i++
	}
	p.pos = i
}

func (p *jsonScan) readString() (string, error) {
	p.skipWS()
	s, i, n := p.s, p.pos, len(p.s)
	if i >= n || s[i] != '"' {
		return "", errors.New("expected string")
	}
	i++
	start := i
	for i < n {
		c := s[i]
		if c == '"' {
			p.pos = i + 1
			return s[start:i], nil
		}
		if c == '\\' {
			// Fall back to encoding/json for escaped strings.
			for j := i; j < n; j++ {
				if s[j] == '\\' {
					j++
					continue
				}
				if s[j] == '"' {
					var out string
					if err := json.Unmarshal([]byte(s[start-1:j+1]), &out); err != nil {
						return "", err
					}
					p.pos = j + 1
					return out, nil
				}
			}
			return "", errors.New("unterminated string")
		}
		i++
	}
	return "", errors.New("unterminated string")
}

func (p *jsonScan) skipValue() error {
	p.skipWS()
	s, i, n := p.s, p.pos, len(p.s)
	if i >= n {
		return errors.New("unexpected EOF")
	}
	switch s[i] {
	case '"':
		i++
		for i < n {
			c := s[i]
			if c == '"' {
				p.pos = i + 1
				return nil
			}
			if c == '\\' {
				i += 2
				continue
			}
			i++
		}
		return errors.New("unterminated string")
	case '{', '[':
		depth := 0
		for i < n {
			c := s[i]
			if c == '"' {
				i++
				for i < n {
					cc := s[i]
					if cc == '"' {
						i++
						break
					}
					if cc == '\\' {
						i += 2
						continue
					}
					i++
				}
				continue
			}
			if c == '{' || c == '[' {
				depth++
			} else if c == '}' || c == ']' {
				depth--
				if depth == 0 {
					p.pos = i + 1
					return nil
				}
			}
			i++
		}
		return errors.New("unterminated container")
	default:
		for i < n {
			c := s[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\n' || c == '\r' || c == '\t' {
				break
			}
			i++
		}
		p.pos = i
		return nil
	}
}

func (p *jsonScan) readStringSlice() ([]string, error) {
	p.skipWS()
	if p.pos >= len(p.s) || p.s[p.pos] != '[' {
		return nil, p.skipValue()
	}
	p.pos++
	var out []string
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, errors.New("unterminated array")
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		v, err := p.readString()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		p.skipWS()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
		}
	}
}

func (p *jsonScan) readBranchVersions() ([][]string, error) {
	p.skipWS()
	if p.pos >= len(p.s) || p.s[p.pos] != '[' {
		return nil, p.skipValue()
	}
	p.pos++
	var out [][]string
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, errors.New("unterminated array")
		}
		if p.s[p.pos] == ']' {
			p.pos++
			return out, nil
		}
		item, err := p.readStringSlice()
		if err != nil {
			return nil, err
		}
		out = append(out, item)
		p.skipWS()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
		}
	}
}

func (p *jsonScan) expectByte(b byte) error {
	p.skipWS()
	if p.pos >= len(p.s) || p.s[p.pos] != b {
		return fmt.Errorf("expected %q", b)
	}
	p.pos++
	return nil
}

func parseVersionObj(p *jsonScan, out *parsedCatalog, forceVer string) error {
	if err := p.expectByte('{'); err != nil {
		return err
	}
	var ver, commit, sha string
	type rawNorm struct {
		api    string
		file   string
		branch [][]string
	}
	type rawSrc struct {
		kind  string
		url   string
		avail []string
		norms []rawNorm
	}
	var sources []rawSrc
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return errors.New("unterminated version object")
		}
		if p.s[p.pos] == '}' {
			p.pos++
			break
		}
		k, err := p.readString()
		if err != nil {
			return err
		}
		if err := p.expectByte(':'); err != nil {
			return err
		}
		switch k {
		case "version":
			ver, err = p.readString()
		case "upstreamCommit":
			commit, err = p.readString()
		case "schemaSha256":
			sha, err = p.readString()
		case "sources":
			if err = p.expectByte('['); err != nil {
				return err
			}
			for {
				p.skipWS()
				if p.pos >= len(p.s) {
					return errors.New("unterminated sources")
				}
				if p.s[p.pos] == ']' {
					p.pos++
					break
				}
				if err = p.expectByte('{'); err != nil {
					return err
				}
				var src rawSrc
				for {
					p.skipWS()
					if p.pos >= len(p.s) {
						return errors.New("unterminated source")
					}
					if p.s[p.pos] == '}' {
						p.pos++
						break
					}
					sk, sErr := p.readString()
					if sErr != nil {
						return sErr
					}
					if sErr = p.expectByte(':'); sErr != nil {
						return sErr
					}
					switch sk {
					case "kind":
						src.kind, sErr = p.readString()
					case "url":
						src.url, sErr = p.readString()
					case "availableVersions":
						src.avail, sErr = p.readStringSlice()
					case "normalizedSchemas":
						if sErr = p.expectByte('{'); sErr != nil {
							return sErr
						}
						for {
							p.skipWS()
							if p.pos >= len(p.s) {
								return errors.New("unterminated normalizedSchemas")
							}
							if p.s[p.pos] == '}' {
								p.pos++
								break
							}
							api, nErr := p.readString()
							if nErr != nil {
								return nErr
							}
							if nErr = p.expectByte(':'); nErr != nil {
								return nErr
							}
							if nErr = p.expectByte('{'); nErr != nil {
								return nErr
							}
							rn := rawNorm{api: api}
							for {
								p.skipWS()
								if p.pos >= len(p.s) {
									return errors.New("unterminated schema entry")
								}
								if p.s[p.pos] == '}' {
									p.pos++
									break
								}
								nk, eErr := p.readString()
								if eErr != nil {
									return eErr
								}
								if eErr = p.expectByte(':'); eErr != nil {
									return eErr
								}
								switch nk {
								case "file":
									rn.file, eErr = p.readString()
								case "branchVersions":
									rn.branch, eErr = p.readBranchVersions()
								default:
									eErr = p.skipValue()
								}
								if eErr != nil {
									return eErr
								}
								p.skipWS()
								if p.pos < len(p.s) && p.s[p.pos] == ',' {
									p.pos++
								}
							}
							src.norms = append(src.norms, rn)
							p.skipWS()
							if p.pos < len(p.s) && p.s[p.pos] == ',' {
								p.pos++
							}
						}
					default:
						sErr = p.skipValue()
					}
					if sErr != nil {
						return sErr
					}
					p.skipWS()
					if p.pos < len(p.s) && p.s[p.pos] == ',' {
						p.pos++
					}
				}
				sources = append(sources, src)
				p.skipWS()
				if p.pos < len(p.s) && p.s[p.pos] == ',' {
					p.pos++
				}
			}
		default:
			err = p.skipValue()
		}
		if err != nil {
			return err
		}
		p.skipWS()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
		}
	}
	if forceVer != "" {
		ver = forceVer
	}
	out.versions[ver] = versionMeta{upstreamCommit: commit, schemaSha256: sha}
	for _, src := range sources {
		for _, rn := range src.norms {
			out.schemas[schemaKey{version: ver, apiVersion: rn.api, kind: src.kind}] = schemaEntry{
				file:              rn.file,
				url:               src.url,
				upstreamCommit:    commit,
				availableVersions: src.avail,
				branchVersions:    rn.branch,
			}
		}
	}
	return nil
}

func parseCatalog() (*parsedCatalog, error) {
	p := jsonScan{s: catalog}
	if err := p.expectByte('{'); err != nil {
		return nil, err
	}
	out := &parsedCatalog{
		versions: make(map[string]versionMeta, 160),
		schemas:  make(map[schemaKey]schemaEntry, 1100),
	}
	for {
		p.skipWS()
		if p.pos >= len(p.s) {
			return nil, errors.New("unterminated catalog")
		}
		if p.s[p.pos] == '}' {
			p.pos++
			return out, nil
		}
		k, err := p.readString()
		if err != nil {
			return nil, err
		}
		if err := p.expectByte(':'); err != nil {
			return nil, err
		}
		switch k {
		case "versions":
			if err = p.expectByte('['); err != nil {
				return nil, err
			}
			for {
				p.skipWS()
				if p.pos >= len(p.s) {
					return nil, errors.New("unterminated versions")
				}
				if p.s[p.pos] == ']' {
					p.pos++
					break
				}
				if err = parseVersionObj(&p, out, ""); err != nil {
					return nil, err
				}
				p.skipWS()
				if p.pos < len(p.s) && p.s[p.pos] == ',' {
					p.pos++
				}
			}
		case "automatic":
			if err = parseVersionObj(&p, out, DefaultVersion); err != nil {
				return nil, err
			}
		default:
			if err = p.skipValue(); err != nil {
				return nil, err
			}
		}
		p.skipWS()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
		}
	}
}

func verTuple(v string) (p [3]int) {
	for i := range 3 {
		part, rest, ok := strings.Cut(v, ".")
		p[i], _ = strconv.Atoi(part)
		if !ok {
			break
		}
		v = rest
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
func SchemaHash(v string) string {
	d, _ := catalogData()
	if d == nil {
		return ""
	}
	return d.versions[v].schemaSha256
}
func SupportedRange() map[string]string {
	if v := supportedCatalog(); len(v) > 0 {
		return map[string]string{"minimum": v[0], "maximum": v[len(v)-1]}
	}
	return nil
}
func Resolve(version string) error {
	d, err := catalogData()
	if version == "" {
		return errors.New("target version must be resolved before analysis")
	}
	if err != nil {
		return fmt.Errorf("invalid embedded catalog: %w", err)
	}
	if _, ok := d.versions[version]; !ok {
		return fmt.Errorf("unknown target version: %s; use auto or an exact supported version from compat/catalog.lock.json; remove an editor targetVersion override to restore the file pin", version)
	}
	return nil
}
func lookupSchema(version, apiVersion, kind string) (schemaEntry, error) {
	d, err := catalogData()
	if err != nil {
		return schemaEntry{}, err
	}
	if _, ok := d.versions[version]; !ok {
		return schemaEntry{}, fmt.Errorf("unknown target version: %s", version)
	}
	entry, ok := d.schemas[schemaKey{version: version, apiVersion: apiVersion, kind: kind}]
	if !ok {
		return schemaEntry{}, fmt.Errorf("%w for target %s GVK %s/%s", ErrSchemaUnavailable, version, apiVersion, kind)
	}
	return entry, nil
}
func SchemaFile(v, api, k string) (string, error) {
	e, err := lookupSchema(v, api, k)
	return e.file, err
}
func SchemaBranchVersions(api, k string) ([][]string, error) {
	e, err := lookupSchema(DefaultVersion, api, k)
	return e.branchVersions, err
}
func SchemaSource(version, apiVersion, kind string) (string, error) {
	e, err := lookupSchema(version, apiVersion, kind)
	if err != nil {
		return "", err
	}
	if version != DefaultVersion {
		return fmt.Sprintf("[%s](%s)", e.upstreamCommit, e.url), nil
	}
	v := e.availableVersions
	if len(v) == 0 {
		v = supportedCatalog()
	}
	return fmt.Sprintf("[supported releases %s\u2013%s](%s)", v[0], v[len(v)-1], e.url), nil
}
