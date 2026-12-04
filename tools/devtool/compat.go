package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

var (
	exactVerRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	safeIDRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
)

var modeledScenarioRules = []string{
	"argument-value-from",
	"template-empty-arguments",
	"argument-configmap",
	"dag-omitted",
	"workflow-parameters-json",
	"external-exit",
	"argument-overwrites-default",
	"argument-value-from-restriction",
	"absent-output-marker",
}

func parseSemver3(s string) ([3]int, error) {
	if !exactVerRe.MatchString(s) {
		return [3]int{}, fmt.Errorf("invalid exact release version: %q", s)
	}
	parts := strings.Split(s, ".")
	a, _ := strconv.Atoi(parts[0])
	b, _ := strconv.Atoi(parts[1])
	c, _ := strconv.Atoi(parts[2])
	return [3]int{a, b, c}, nil
}

func cmpSemver3(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

func canonicalCompactDigest(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	// Strip trailing newline added by json.Encoder to match Python json.dumps(..., separators=(",", ":")).
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return sha256Hex(b), nil
}

func gitBlobSHA1(blob []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(blob))
	_, _ = h.Write(blob)
	return hex.EncodeToString(h.Sum(nil))
}

func cmdCheckModeledRules(args []string) error {
	flags := flag.NewFlagSet("check-modeled-rules", flag.ContinueOnError)
	manifestFlag := flags.String("manifest", "", "path to compat/modeled-rules.json")
	catalogFlag := flags.String("catalog", "", "path to compat/catalog.lock.json")
	sourceDirFlag := flags.String("source-dir", "", "optional directory of <sourceID>.go.txt upstream files")
	rootFlag := flags.String("root", "", "repository root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	manifestPath := *manifestFlag
	if manifestPath == "" {
		manifestPath = filepath.Join(root, "compat", "modeled-rules.json")
	}
	catalogPath := *catalogFlag
	if catalogPath == "" {
		catalogPath = filepath.Join(root, "compat", "catalog.lock.json")
	}

	errs := []string{}
	check := func(cond bool, msg string) {
		if !cond {
			errs = append(errs, msg)
		}
	}

	manifestRaw, err := readBoundedRegular(manifestPath, 16*1024*1024)
	if err != nil {
		return err
	}
	catalogRaw, err := readBoundedRegular(catalogPath, 32*1024*1024)
	if err != nil {
		return err
	}

	var manifest struct {
		SchemaVersion int    `json:"schemaVersion"`
		Product       string `json:"product"`
		Coverage      struct {
			Kind                            string `json:"kind"`
			AllCatalogRuntimeSourcesAudited bool   `json:"allCatalogRuntimeSourcesAudited"`
			UpstreamRuntimeExecutionProved  bool   `json:"upstreamRuntimeExecutionProved"`
			CatalogVersionCount             int    `json:"catalogVersionCount"`
			CatalogPinSetSHA256             string `json:"catalogPinSetSHA256"`
		} `json:"coverage"`
		Sources []struct {
			ID           string `json:"id"`
			Repository   string `json:"repository"`
			Version      string `json:"version"`
			Commit       string `json:"commit"`
			UpstreamPath string `json:"upstreamPath"`
			URL          string `json:"url"`
			Bytes        int    `json:"bytes"`
			SHA256       string `json:"sha256"`
			GitBlobSHA1  string `json:"gitBlobSHA1"`
		} `json:"sources"`
		Rules []struct {
			ID                   string   `json:"id"`
			BehaviorScenarioIDs  []string `json:"behaviorScenarioIDs"`
			ModelCondition       string   `json:"modelCondition"`
			Limitations          []string `json:"limitations"`
			FeatureEnabledRanges []struct {
				MinInclusive string `json:"minInclusive"`
				MaxExclusive string `json:"maxExclusive"`
			} `json:"featureEnabledRanges"`
			Boundaries []struct {
				Before string `json:"before"`
				After  string `json:"after"`
			} `json:"boundaries"`
			Evidence []struct {
				SourceID  string `json:"sourceID"`
				Functions []struct {
					Function  string `json:"function"`
					SHA256    string `json:"sha256"`
					StartByte int    `json:"startByte"`
					EndByte   int    `json:"endByte"`
					StartLine int    `json:"startLine"`
					EndLine   int    `json:"endLine"`
				} `json:"functions"`
				Callers []struct {
					SourceID  string `json:"sourceID"`
					Function  string `json:"function"`
					SHA256    string `json:"sha256"`
					StartByte int    `json:"startByte"`
					EndByte   int    `json:"endByte"`
					StartLine int    `json:"startLine"`
					EndLine   int    `json:"endLine"`
				} `json:"callers"`
			} `json:"evidence"`
			ConstantEvidence *struct {
				SourceID string `json:"sourceID"`
				Name     string `json:"name"`
				Value    any    `json:"value"`
				Line     int    `json:"line"`
			} `json:"constantEvidence"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return err
	}
	var catalog struct {
		Versions []struct {
			Version        string `json:"version"`
			UpstreamCommit string `json:"upstreamCommit"`
			SchemaSHA256   string `json:"schemaSha256"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(catalogRaw, &catalog); err != nil {
		return err
	}

	pins := make([][2]string, 0, len(catalog.Versions))
	pinIndex := map[string]string{}
	schemaPins := make([][2]string, 0, len(catalog.Versions))
	for _, row := range catalog.Versions {
		pins = append(pins, [2]string{row.Version, row.UpstreamCommit})
		schemaPins = append(schemaPins, [2]string{row.Version, row.SchemaSHA256})
		pinIndex[row.Version] = row.UpstreamCommit
		_, verr := parseSemver3(row.Version)
		check(verr == nil, fmt.Sprintf("invalid catalog version %q", row.Version))
		check(sha40Re.MatchString(row.UpstreamCommit), fmt.Sprintf("invalid catalog commit for %s", row.Version))
	}
	check(len(pinIndex) == len(pins), "catalog contains duplicate release versions")
	pinHash, err := canonicalCompactDigest(pins)
	if err != nil {
		return err
	}
	schemaPinHash, err := canonicalCompactDigest(schemaPins)
	if err != nil {
		return err
	}

	check(manifest.SchemaVersion == 1 && manifest.Product == "argo-workflows", "unsupported provenance schema or product")
	check(manifest.Coverage.Kind == "boundary-samples", "coverage must retain boundary-samples limitation")
	check(!manifest.Coverage.AllCatalogRuntimeSourcesAudited, "boundary evidence cannot claim all catalog runtime sources audited")
	check(!manifest.Coverage.UpstreamRuntimeExecutionProved, "source evidence cannot claim upstream runtime execution")
	check(manifest.Coverage.CatalogVersionCount == len(catalog.Versions), "reviewed catalog release count changed")
	check(manifest.Coverage.CatalogPinSetSHA256 == pinHash, "reviewed release/commit inventory differs")

	sourceIndex := map[string]int{}
	blobs := map[string][]byte{}
	sampledReleases := map[string]bool{}
	for idx, src := range manifest.Sources {
		sourceIndex[src.ID] = idx
		sampledReleases[src.Version] = true
		check(safeIDRe.MatchString(src.ID), fmt.Sprintf("unsafe source ID %q", src.ID))
		check(src.Repository == "argoproj/argo-workflows", fmt.Sprintf("unexpected source repository for %s", src.ID))
		check(pinIndex[src.Version] == src.Commit && src.Commit != "", fmt.Sprintf("source commit is not catalog pin: %s", src.ID))
		check(sha64Re.MatchString(src.SHA256) && sha40Re.MatchString(src.GitBlobSHA1), fmt.Sprintf("invalid source digest: %s", src.ID))
		check(src.Bytes > 0, fmt.Sprintf("invalid source size: %s", src.ID))
		wantURL := "https://github.com/" + src.Repository + "/blob/" + src.Commit + "/" + src.UpstreamPath
		check(src.URL == wantURL, fmt.Sprintf("source URL is not pinned: %s", src.ID))
		if *sourceDirFlag != "" && safeIDRe.MatchString(src.ID) {
			p := filepath.Join(*sourceDirFlag, src.ID+".go.txt")
			blob, readErr := os.ReadFile(p)
			if readErr != nil {
				// Optional local snapshots may only hold a subset (e.g. compat/upstream/semantic).
				if !os.IsNotExist(readErr) {
					check(false, fmt.Sprintf("read source %s: %v", src.ID, readErr))
				}
				continue
			}
			blobs[src.ID] = blob
			check(len(blob) == src.Bytes, fmt.Sprintf("source size mismatch: %s", src.ID))
			check(sha256Hex(blob) == src.SHA256, fmt.Sprintf("source SHA256 mismatch: %s", src.ID))
			check(gitBlobSHA1(blob) == src.GitBlobSHA1, fmt.Sprintf("Git blob mismatch: %s", src.ID))
		}
	}
	check(len(sourceIndex) == len(manifest.Sources), "duplicate source IDs")

	ruleIDs := map[string]bool{}
	wantRuleIDs := map[string]bool{}
	for _, id := range modeledScenarioRules {
		wantRuleIDs[id] = true
	}
	usedSources := map[string]bool{}
	funcCount := 0

	verifyFn := func(sourceID, fnName, fnHash string, startByte, endByte, startLine, endLine int) {
		funcCount++
		usedSources[sourceID] = true
		sIdx, ok := sourceIndex[sourceID]
		check(ok, fmt.Sprintf("unknown function source: %s", sourceID))
		check(fnName != "", fmt.Sprintf("missing function name: %s", sourceID))
		check(sha64Re.MatchString(fnHash), fmt.Sprintf("invalid function hash: %s/%s", sourceID, fnName))
		if ok {
			check(startByte >= 0 && startByte < endByte && endByte <= manifest.Sources[sIdx].Bytes,
				fmt.Sprintf("invalid function byte range: %s/%s", sourceID, fnName))
		}
		check(startLine > 0 && startLine <= endLine, fmt.Sprintf("invalid function line range: %s/%s", sourceID, fnName))
		if blob, hasBlob := blobs[sourceID]; hasBlob && startByte >= 0 && endByte <= len(blob) && startByte < endByte {
			decl := blob[startByte:endByte]
			check(sha256Hex(decl) == fnHash, fmt.Sprintf("function/caller SHA256 mismatch: %s/%s", sourceID, fnName))
			gotStart := bytes.Count(blob[:startByte], []byte("\n")) + 1
			gotEnd := bytes.Count(blob[:endByte-1], []byte("\n")) + 1
			check(gotStart == startLine && gotEnd == endLine, fmt.Sprintf("function/caller line mismatch: %s/%s", sourceID, fnName))
			header, _, _ := bytes.Cut(decl, []byte("{"))
			fnRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(fnName) + `\s*\(`)
			check(bytes.HasPrefix(decl, []byte("func ")) && bytes.HasSuffix(decl, []byte("}")) && fnRe.Match(header),
				fmt.Sprintf("function/caller declaration mismatch: %s/%s", sourceID, fnName))
		}
	}

	for _, rule := range manifest.Rules {
		rid := rule.ID
		check(!ruleIDs[rid], fmt.Sprintf("duplicate modeled rule ID: %s", rid))
		ruleIDs[rid] = true
		check(reflect.DeepEqual(rule.BehaviorScenarioIDs, []string{"wf-compatibility/" + rid}),
			fmt.Sprintf("missing independently named behavior scenario: %s", rid))
		check(rule.ModelCondition != "" && len(rule.Limitations) > 0, fmt.Sprintf("missing condition/limitations: %s", rid))
		check(len(rule.FeatureEnabledRanges) > 0, fmt.Sprintf("missing feature ranges: %s", rid))
		type verRange struct{ lo, hi [3]int }
		var ranges []verRange
		var prevHi *[3]int
		for _, r := range rule.FeatureEnabledRanges {
			lo, err1 := parseSemver3(r.MinInclusive)
			hi, err2 := parseSemver3(r.MaxExclusive)
			check(err1 == nil && err2 == nil && cmpSemver3(lo, hi) < 0, fmt.Sprintf("invalid range in %s", rid))
			if prevHi != nil {
				check(cmpSemver3(*prevHi, lo) <= 0, fmt.Sprintf("overlapping/unsorted ranges in %s", rid))
			}
			hiCopy := hi
			prevHi = &hiCopy
			ranges = append(ranges, verRange{lo, hi})
			hasRel := false
			for rel := range pinIndex {
				rv, _ := parseSemver3(rel)
				if cmpSemver3(lo, rv) <= 0 && cmpSemver3(rv, hi) < 0 {
					hasRel = true
					break
				}
			}
			check(hasRel, fmt.Sprintf("range contains no catalog release: %s", rid))
		}
		inRanges := func(v string) bool {
			rv, err := parseSemver3(v)
			if err != nil {
				return false
			}
			for _, r := range ranges {
				if cmpSemver3(r.lo, rv) <= 0 && cmpSemver3(rv, r.hi) < 0 {
					return true
				}
			}
			return false
		}
		for _, b := range rule.Boundaries {
			_, okBefore := pinIndex[b.Before]
			_, okAfter := pinIndex[b.After]
			check(okBefore && okAfter, fmt.Sprintf("boundary release outside catalog: %s", rid))
			check(!inRanges(b.Before) && inRanges(b.After), fmt.Sprintf("boundary does not cross modeled feature ranges: %s", rid))
		}
		for _, ev := range rule.Evidence {
			for _, f := range ev.Functions {
				verifyFn(ev.SourceID, f.Function, f.SHA256, f.StartByte, f.EndByte, f.StartLine, f.EndLine)
			}
			for _, c := range ev.Callers {
				verifyFn(c.SourceID, c.Function, c.SHA256, c.StartByte, c.EndByte, c.StartLine, c.EndLine)
			}
		}
		if rule.ConstantEvidence != nil {
			ce := rule.ConstantEvidence
			usedSources[ce.SourceID] = true
			_, ok := sourceIndex[ce.SourceID]
			check(ok, fmt.Sprintf("unknown constant source: %s", rid))
			if blob, hasBlob := blobs[ce.SourceID]; hasBlob {
				lines := strings.Split(string(blob), "\n")
				check(ce.Line > 0 && ce.Line <= len(lines), fmt.Sprintf("invalid constant source line: %s", rid))
				if ce.Line > 0 && ce.Line <= len(lines) {
					decl := lines[ce.Line-1]
					valJSON, _ := json.Marshal(ce.Value)
					check(strings.Contains(decl, ce.Name) && strings.Contains(decl, string(valJSON)),
						fmt.Sprintf("constant source declaration differs: %s", rid))
				}
			}
		}
	}
	check(reflect.DeepEqual(ruleIDs, wantRuleIDs), "modeled rule IDs do not match independently named boundary scenarios")
	for sid := range sourceIndex {
		check(usedSources[sid], fmt.Sprintf("unused source entry: %s", sid))
	}

	report := map[string]any{
		"schemaVersion":                       1,
		"kind":                                "modeled-rule-provenance-check",
		"networkUsed":                         false,
		"runtimeExecutionProved":              false,
		"allCatalogRuntimeSourcesAudited":     false,
		"catalogVersionCount":                 len(catalog.Versions),
		"catalogPinSetSHA256":                 pinHash,
		"catalogDeclaredSchemaIdentitySHA256": schemaPinHash,
		"modeledRulesSHA256":                  sha256Hex(manifestRaw),
		"ruleCount":                           len(manifest.Rules),
		"sourceFileCount":                     len(manifest.Sources),
		"sampledReleaseCount":                 len(sampledReleases),
		"functionAndCallerCount":              funcCount,
		"exactLocalSourcesVerified":           len(blobs),
		"valid":                               len(errs) == 0,
		"errors":                              errs,
	}
	out, _ := canonicalPrettyJSON(report)
	_, _ = os.Stdout.Write(out)
	if len(errs) > 0 {
		return fmt.Errorf("modeled-rule provenance validation failed (%d errors)", len(errs))
	}
	return nil
}

func cmdCollectCatalog(args []string) error {
	flags := flag.NewFlagSet("collect-catalog", flag.ContinueOnError)
	rootFlag := flags.String("root", "", "repository root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	provDir := filepath.Join(root, "compat", "upstream")
	if err := os.MkdirAll(provDir, 0o755); err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	fetch := func(u string) ([]byte, int, error) {
		var lastErr error
		for attempt := 0; attempt < 4; attempt++ {
			req, _ := http.NewRequest(http.MethodGet, u, nil)
			req.Header.Set("User-Agent", "argo-workflows-lsp-devtool")
			resp, err := client.Do(req)
			if err != nil {
				lastErr = err
				time.Sleep(time.Duration(attempt+1) * time.Second)
				continue
			}
			b, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
			resp.Body.Close()
			if readErr != nil {
				lastErr = readErr
				time.Sleep(time.Duration(attempt+1) * time.Second)
				continue
			}
			if resp.StatusCode == http.StatusNotFound {
				return nil, http.StatusNotFound, nil
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return b, resp.StatusCode, nil
			}
			lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
			time.Sleep(time.Duration(attempt+1) * time.Second)
		}
		return nil, 0, lastErr
	}

	rawTags, err := exec.Command("git", "ls-remote", "--tags", "https://github.com/argoproj/argo-workflows.git").Output()
	if err != nil {
		return fmt.Errorf("git ls-remote tags: %w", err)
	}
	if err := os.WriteFile(filepath.Join(provDir, "tags.txt"), rawTags, 0o644); err != nil {
		return err
	}
	var allReleases []map[string]any
	for page := 1; ; page++ {
		raw, status, err := fetch(fmt.Sprintf("https://api.github.com/repos/argoproj/argo-workflows/releases?per_page=100&page=%d", page))
		if err != nil || status != http.StatusOK {
			return fmt.Errorf("fetch GitHub releases page %d: %v (status %d)", page, err, status)
		}
		if err := os.WriteFile(filepath.Join(provDir, fmt.Sprintf("releases-%d.json", page)), raw, 0o644); err != nil {
			return err
		}
		var pageItems []map[string]any
		if err := json.Unmarshal(raw, &pageItems); err != nil {
			return err
		}
		allReleases = append(allReleases, pageItems...)
		if len(pageItems) < 100 {
			break
		}
	}
	out, _ := canonicalCompactJSON(map[string]any{
		"releasesRecorded": len(allReleases),
		"tagsBytes":        len(rawTags),
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdNormalizeSchemas(args []string) error {
	flags := flag.NewFlagSet("normalize-schemas", flag.ContinueOnError)
	rootFlag := flags.String("root", "", "repository root")
	checkOnly := flags.Bool("check", false, "verify normalized schemas without mutating catalog.lock.json")
	if err := flags.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	if err := cmdCheckModeledRules([]string{"--root", root}); err != nil {
		return fmt.Errorf("modeled semantic provenance must be reviewed before schema normalization: %w", err)
	}
	catalogPath := filepath.Join(root, "compat", "catalog.lock.json")
	rawCatalog, err := readBoundedRegular(catalogPath, 32*1024*1024)
	if err != nil {
		return err
	}
	var catalog map[string]any
	if err := json.Unmarshal(rawCatalog, &catalog); err != nil {
		return err
	}
	allowedKW := map[string]bool{
		"type": true, "properties": true, "required": true, "items": true, "format": true, "default": true,
		"anyOf": true, "allOf": true, "oneOf": true, "not": true, "additionalProperties": true, "pattern": true,
		"enum": true, "const": true, "description": true, "title": true, "nullable": true,
		"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
		"minLength": true, "maxLength": true, "minItems": true, "maxItems": true, "uniqueItems": true,
		"minProperties": true, "maxProperties": true, "multipleOf": true,
		"x-kubernetes-map-type": true, "x-kubernetes-int-or-string": true, "x-kubernetes-list-type": true,
		"x-kubernetes-list-map-keys": true, "x-kubernetes-preserve-unknown-fields": true, "x-kubernetes-validations": true,
	}

	atMostOne := func(names []string) map[string]any {
		var allOf []any
		for i := 0; i < len(names); i++ {
			for j := i + 1; j < len(names); j++ {
				allOf = append(allOf, map[string]any{"not": map[string]any{"required": []any{names[i], names[j]}}})
			}
		}
		return map[string]any{"allOf": allOf}
	}
	countExpr := func(names []string, base string) string {
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = "(has(" + base + "." + n + ") ? 1 : 0)"
		}
		return strings.Join(parts, " + ") + " <= 1"
	}
	artifactNames := []string{"s3", "git", "http", "artifactory", "hdfs", "raw", "oss", "gcs", "azure", "plugin"}
	templateNames := []string{"container", "script", "dag", "steps", "resource", "suspend", "containerSet", "data", "http", "plugin"}
	celPairs := map[string][]any{
		"!has(self.depends) || !has(self.dependencies)": {"depends", "dependencies"},
		"!has(self.depends) || !has(self.continueOn)":   {"depends", "continueOn"},
		"!(has(self.count) && has(self.end))":           {"count", "end"},
		"(has(self.manifest) && !has(self.manifestFrom)) || (!has(self.manifest) && has(self.manifestFrom)) || (!has(self.manifest) && !has(self.manifestFrom))": {"manifest", "manifestFrom"},
	}
	celSeen := map[string]bool{}
	translateCEL := func(rule string) (map[string]any, error) {
		celSeen[rule] = true
		if rule == countExpr(artifactNames, "self") {
			return atMostOne(artifactNames), nil
		}
		if rule == "self.all(t, "+countExpr(templateNames, "t")+")" {
			return map[string]any{"items": atMostOne(templateNames)}, nil
		}
		if pair, ok := celPairs[rule]; ok {
			return map[string]any{"not": map[string]any{"required": pair}}, nil
		}
		switch rule {
		case "!has(self.realtime) || !self.realtime || !self.value.contains('resourcesDuration.')":
			return map[string]any{"not": map[string]any{"required": []any{"realtime", "value"}, "properties": map[string]any{"realtime": map[string]any{"const": true}, "value": map[string]any{"pattern": `resourcesDuration\.`}}}}, nil
		case "!(has(self.depends) || has(self.dependencies)) || !self.name.matches('^[0-9]')":
			return map[string]any{"not": map[string]any{"required": []any{"name"}, "properties": map[string]any{"name": map[string]any{"pattern": "^[0-9]"}}, "anyOf": []any{map[string]any{"required": []any{"depends"}}, map[string]any{"required": []any{"dependencies"}}}}}, nil
		case `self.all(t, !(has(t.timeout) && t.timeout != "" && (has(t.steps) || has(t.dag))))`:
			return map[string]any{"items": map[string]any{"not": map[string]any{"required": []any{"timeout"}, "properties": map[string]any{"timeout": map[string]any{"not": map[string]any{"const": ""}}}, "anyOf": []any{map[string]any{"required": []any{"steps"}}, map[string]any{"required": []any{"dag"}}}}}}, nil
		case "self.all(t, !(has(t.activeDeadlineSeconds) && (has(t.steps) || has(t.dag))))":
			return map[string]any{"items": map[string]any{"not": map[string]any{"required": []any{"activeDeadlineSeconds"}, "anyOf": []any{map[string]any{"required": []any{"steps"}}, map[string]any{"required": []any{"dag"}}}}}}, nil
		default:
			return nil, fmt.Errorf("unreviewed CEL rule: %s", rule)
		}
	}

	var normNode func(any) (any, error)
	normNode = func(val any) (any, error) {
		if b, ok := val.(bool); ok {
			return b, nil
		}
		m, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("schema node must be object or boolean")
		}
		res := make(map[string]any, len(m))
		for k, v := range m {
			if !allowedKW[k] {
				return nil, fmt.Errorf("unreviewed schema keyword: %s", k)
			}
			res[k] = v
		}
		var celValidations []any
		if rawVals, ok := res["x-kubernetes-validations"].([]any); ok {
			celValidations = rawVals
			delete(res, "x-kubernetes-validations")
		}
		if nullable, _ := res["nullable"].(bool); nullable {
			delete(res, "nullable")
			switch t := res["type"].(type) {
			case string:
				res["type"] = []any{t, "null"}
			case []any:
				hasNull := false
				for _, x := range t {
					if x == "null" {
						hasNull = true
					}
				}
				if !hasNull {
					res["type"] = append(append([]any(nil), t...), "null")
				}
			}
		} else {
			delete(res, "nullable")
		}
		for _, pair := range [][2]string{{"exclusiveMinimum", "minimum"}, {"exclusiveMaximum", "maximum"}} {
			if b, ok := res[pair[0]].(bool); ok {
				delete(res, pair[0])
				if b {
					bound, has := res[pair[1]]
					if !has {
						return nil, fmt.Errorf("exclusive bound missing threshold: %s", pair[0])
					}
					delete(res, pair[1])
					res[pair[0]] = bound
				}
			}
		}
		if ios, _ := res["x-kubernetes-int-or-string"].(bool); ios {
			if _, hasAnyOf := res["anyOf"]; !hasAnyOf {
				res["anyOf"] = []any{map[string]any{"type": "integer"}, map[string]any{"type": "string"}}
			}
		}
		if props, ok := res["properties"].(map[string]any); ok {
			outProps := make(map[string]any, len(props))
			for k, v := range props {
				nv, err := normNode(v)
				if err != nil {
					return nil, err
				}
				outProps[k] = nv
			}
			res["properties"] = outProps
		}
		for _, key := range []string{"items", "additionalProperties", "not"} {
			if v, ok := res[key]; ok {
				nv, err := normNode(v)
				if err != nil {
					return nil, err
				}
				res[key] = nv
			}
		}
		for _, key := range []string{"allOf", "anyOf", "oneOf"} {
			if arr, ok := res[key].([]any); ok {
				outArr := make([]any, len(arr))
				for i, item := range arr {
					nv, err := normNode(item)
					if err != nil {
						return nil, err
					}
					outArr[i] = nv
				}
				res[key] = outArr
			}
		}
		if len(celValidations) > 0 {
			existing, _ := res["allOf"].([]any)
			for _, item := range celValidations {
				vm, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid CEL validation entry")
				}
				for k := range vm {
					if k != "rule" && k != "message" {
						return nil, fmt.Errorf("unreviewed CEL validation option: %s", k)
					}
				}
				ruleStr, _ := vm["rule"].(string)
				translated, err := translateCEL(ruleStr)
				if err != nil {
					return nil, err
				}
				existing = append(existing, translated)
			}
			res["allOf"] = existing
		}
		return res, nil
	}

	outDir := filepath.Join(root, "internal", "assets", "schemas")
	rawSeen := map[string]bool{}
	versions, _ := catalog["versions"].([]any)
	for _, vi := range versions {
		vm, _ := vi.(map[string]any)
		sources, _ := vm["sources"].([]any)
		for _, si := range sources {
			sm, _ := si.(map[string]any)
			sha, _ := sm["sha256"].(string)
			if rawSeen[sha] {
				continue
			}
			rawSeen[sha] = true
			relPath, _ := sm["path"].(string)
			rawBytes, err := readBoundedRegular(filepath.Join(root, filepath.FromSlash(relPath)), 32*1024*1024)
			if err != nil {
				return err
			}
			if sha256Hex(rawBytes) != sha {
				return fmt.Errorf("raw CRD SHA-256 mismatch for %s", relPath)
			}
			var crd map[string]any
			if err := yaml.Unmarshal(rawBytes, &crd); err != nil {
				return fmt.Errorf("parse CRD %s: %w", relPath, err)
			}
			spec, _ := crd["spec"].(map[string]any)
			crdVersions, _ := spec["versions"].([]any)
			for _, cv := range crdVersions {
				cvm, _ := cv.(map[string]any)
				schMap, _ := cvm["schema"].(map[string]any)
				openAPI, ok := schMap["openAPIV3Schema"]
				if !ok {
					return fmt.Errorf("missing openAPIV3Schema in %s", relPath)
				}
				norm, err := normNode(openAPI)
				if err != nil {
					return err
				}
				normMap := norm.(map[string]any)
				normMap["$schema"] = "https://json-schema.org/draft/2020-12/schema"
				if !*checkOnly {
					encoded, err := canonicalCompactJSON(normMap)
					if err != nil {
						return err
					}
					encoded = bytes.TrimSuffix(encoded, []byte("\n"))
					digest := sha256Hex(encoded)
					if err := os.WriteFile(filepath.Join(outDir, digest+".json"), encoded, 0o644); err != nil {
						return err
					}
				}
			}
		}
	}
	out, _ := canonicalCompactJSON(map[string]any{
		"passed":         true,
		"rawSources":     len(rawSeen),
		"celConstraints": len(celSeen),
		"checkOnly":      *checkOnly,
	})
	_, _ = os.Stdout.Write(out)
	return nil
}

func cmdVendorNative(args []string) error {
	flags := flag.NewFlagSet("vendor-native", flag.ContinueOnError)
	rootFlag := flags.String("root", "", "repository root")
	if err := flags.Parse(args); err != nil {
		return err
	}
	root, err := findRepoRoot(*rootFlag)
	if err != nil {
		return err
	}
	vendorDir := filepath.Join(root, "vendor")
	_ = filepath.WalkDir(vendorDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o755)
		}
		return nil
	})
	env := append(os.Environ(), "GOWORK=off")
	cmd := exec.Command("go", "mod", "vendor")
	cmd.Dir = root
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go mod vendor failed: %w\n%s", err, string(out))
	}

	copyTree := func(src, dst string) error {
		return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(src, p)
			if err != nil {
				return err
			}
			target := filepath.Join(dst, rel)
			if d.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.WriteFile(target, data, 0o644)
		})
	}

	extraTrees := map[string][]string{
		"github.com/tree-sitter/go-tree-sitter": {"include", "src"},
		"github.com/lazysnail1024/k8s-crd-toolkit": {
			filepath.Join("yamlview", "internal", "parser", "grammar", "tree_sitter"),
		},
	}
	for mod, subdirs := range extraTrees {
		listCmd := exec.Command("go", "list", "-mod=mod", "-m", "-json", mod)
		listCmd.Dir = root
		listCmd.Env = env
		out, err := listCmd.Output()
		if err != nil {
			return fmt.Errorf("go list %s: %w", mod, err)
		}
		var meta struct {
			Dir string `json:"Dir"`
		}
		if err := json.Unmarshal(out, &meta); err != nil {
			return err
		}
		for _, sub := range subdirs {
			if err := copyTree(filepath.Join(meta.Dir, sub), filepath.Join(vendorDir, filepath.FromSlash(mod), sub)); err != nil {
				return err
			}
		}
	}

	// Keep ASCII comments/escapes in vendored golang.org/x/text/internal/number.
	numDir := filepath.Join(vendorDir, "golang.org", "x", "text", "internal", "number")
	if raw, err := os.ReadFile(filepath.Join(numDir, "number.go")); err == nil {
		updated := strings.ReplaceAll(string(raw), "could return '\u4e09'", "could return U+4E09 (CJK digit three)")
		_ = os.WriteFile(filepath.Join(numDir, "number.go"), []byte(updated), 0o644)
	}
	if raw, err := os.ReadFile(filepath.Join(numDir, "tables.go")); err == nil {
		updated := strings.ReplaceAll(string(raw), "\u975e\u6578\u503c\u975e\u6570\u503c", `\u975e\u6578\u503c\u975e\u6570\u503c`)
		_ = os.WriteFile(filepath.Join(numDir, "tables.go"), []byte(updated), 0o644)
	}

	// Verify and apply recorded Expr formatter patch.
	type patchSpec struct {
		File           string `json:"file"`
		UpstreamSHA256 string `json:"upstreamSha256"`
		PatchedSHA256  string `json:"patchedSha256"`
	}
	var exprPatch patchSpec
	rawEP, err := readBoundedRegular(filepath.Join(root, "contracts", "expr-patch.json"), 1024*1024)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rawEP, &exprPatch); err != nil {
		return err
	}
	epPath := filepath.Join(root, filepath.FromSlash(exprPatch.File))
	epOrig, err := os.ReadFile(epPath)
	if err != nil {
		return err
	}
	if sha256Hex(epOrig) != exprPatch.UpstreamSHA256 {
		return fmt.Errorf("expr source does not match pinned patch input")
	}
	epPatched := strings.ReplaceAll(string(epOrig), `var indLine = "\n | "`, "var indLine strings.Builder\n\t\tindLine.WriteString(\"\\n | \")")
	epPatched = strings.ReplaceAll(epPatched, `indLine += "."`, `indLine.WriteByte('.')`)
	epPatched = strings.ReplaceAll(epPatched, `indLine += "^"`, `indLine.WriteByte('^')`)
	epPatched = strings.ReplaceAll(epPatched, `srcLine += indLine`, `srcLine += indLine.String()`)
	if sha256Hex([]byte(epPatched)) != exprPatch.PatchedSHA256 {
		return fmt.Errorf("expr patch output hash differs")
	}
	if err := os.WriteFile(epPath, []byte(epPatched), 0o644); err != nil {
		return err
	}

	// Verify and apply recorded JSON Schema indexed queue patch.
	var jsPatch patchSpec
	rawJP, err := readBoundedRegular(filepath.Join(root, "contracts", "jsonschema-patch.json"), 1024*1024)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(rawJP, &jsPatch); err != nil {
		return err
	}
	jpPath := filepath.Join(root, filepath.FromSlash(jsPatch.File))
	jpOrig, err := os.ReadFile(jpPath)
	if err != nil {
		return err
	}
	if sha256Hex(jpOrig) != jsPatch.UpstreamSHA256 {
		return fmt.Errorf("jsonschema source does not match pinned patch input")
	}
	jpPatched := string(jpOrig)
	jpPatched = strings.ReplaceAll(jpPatched, "for _, sch := range *q {", "for _, sch := range q.ordered {")
	jpPatched = strings.ReplaceAll(jpPatched, "type queue []*Schema", "type queue struct {\n\tordered []*Schema\n\tindexed map[urlPtr]*Schema\n}")
	jpPatched = strings.ReplaceAll(jpPatched, "\t*q = append(*q, sch)", "\tif q.indexed == nil {\n\t\tq.indexed = make(map[urlPtr]*Schema)\n\t}\n\tq.ordered = append(q.ordered, sch)\n\tq.indexed[sch.up] = sch")
	jpPatched = strings.ReplaceAll(jpPatched, "\ti := slices.IndexFunc(*q, func(sch *Schema) bool { return sch.up == up })\n\tif i != -1 {\n\t\treturn (*q)[i]\n\t}\n\treturn nil", "\treturn q.indexed[up]")
	jpPatched = strings.ReplaceAll(jpPatched, "return (*q)[i]", "return q.ordered[i]")
	jpPatched = strings.ReplaceAll(jpPatched, "return len(*q)", "return len(q.ordered)")
	if sha256Hex([]byte(jpPatched)) != jsPatch.PatchedSHA256 {
		return fmt.Errorf("jsonschema patch output hash differs")
	}
	if err := os.WriteFile(jpPath, []byte(jpPatched), 0o644); err != nil {
		return err
	}
	return nil
}
