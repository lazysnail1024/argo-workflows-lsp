// Package analysis evaluates product-owned documents from immutable snapshots.
package analysis

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/parser/lexer"
	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/assets"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemaquery"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	yaml "sigs.k8s.io/yaml"
)

const (
	symbolQueryWorkLimit, maxFactText, maxFactNodes, refCandQueryLimit, refCandDisplayLimit                                                                                                                     = 1100000, 8 * 1024 * 1024, 512000, 1000, 20
	renameTaggedField, renameExpressionField, renameVariableField                                                                                                                               renameFieldKind = 0, 1, 2
	argumentValueFrom, templateEmptyArguments, argumentConfigMap, dagOmitted, workflowParametersJSON, externalExit, argumentOverwritesDefault, argumentValueFromRestriction, absentOutputMarker semanticFeature = 1 << 0, 1 << 1, 1 << 2, 1 << 3, 1 << 4, 1 << 5, 1 << 6, 1 << 7, 1 << 8
)

type (
	M        = map[string]any
	Position struct {
		Line      uint32 `json:"line"`
		Character uint32 `json:"character"`
	}
	Range struct {
		Start Position `json:"start"`
		End   Position `json:"end"`
	}
	Location struct {
		URI   string `json:"uri"`
		Range Range  `json:"range"`
	}
	Diagnostic struct {
		URI          string `json:"uri"`
		Range        Range  `json:"range"`
		Code         string `json:"code"`
		Source       string `json:"source"`
		Severity     string `json:"severity"`
		Message      string `json:"message"`
		TargetID     string `json:"targetId"`
		PositionKind string `json:"positionKind"`
		ruleIDs      []string
	}
	Result struct {
		Diagnostics  []Diagnostic
		NotEvaluated []string
		Resources    []source.Span
		Completed    bool
	}
	Refusal struct {
		ReasonCode       string     `json:"reasonCode"`
		Message          string     `json:"message"`
		RelatedLocations []Location `json:"relatedLocations"`
		NextStep         string     `json:"nextStep"`
	}
	OperationAvailability struct {
		Operation string `json:"operation"`
		Allowed   bool   `json:"allowed"`
		*Refusal
	}
	InputIdentity struct {
		Source            string `json:"source"`
		URI               string `json:"uri"`
		Version           *int32 `json:"version,omitempty"`
		Revision          uint64 `json:"revision"`
		SHA256            string `json:"sha256"`
		ConfigurationHash string `json:"configurationHash"`
	}
	Completeness struct {
		Document  bool `json:"document"`
		Workspace bool `json:"workspace"`
	}
	ReferenceStatus struct {
		Count    int  `json:"count"`
		Complete bool `json:"complete"`
		*Refusal
	}
	AnalysisExplanation struct {
		Root                string                           `json:"root"`
		Roots               []string                         `json:"roots"`
		Scope               string                           `json:"scope"`
		TargetVersion       string                           `json:"targetVersion"`
		InputIdentity       InputIdentity                    `json:"inputIdentity"`
		Phase               string                           `json:"phase"`
		Completeness        Completeness                     `json:"completeness"`
		Reasons             []*Refusal                       `json:"reasons"`
		Operations          map[string]OperationAvailability `json:"operations"`
		References          *ReferenceStatus                 `json:"references,omitempty"`
		Compatibility       *CompatibilityExplanation        `json:"compatibility,omitempty"`
		ReferenceCandidates *ReferenceCandidateExplanation   `json:"referenceCandidates,omitempty"`
	}
	CompatibilityExclusion struct {
		Code     string   `json:"code"`
		RuleIDs  []string `json:"ruleIds"`
		Message  string   `json:"message"`
		Location Location `json:"location"`
		Versions []string `json:"versions"`
		versions versionSet
	}
	CompatibilityTarget struct {
		Version         string `json:"version"`
		SchemaAccepted  bool   `json:"schemaAccepted"`
		ModeledAccepted bool   `json:"modeledAccepted"`
	}
	CompatibilityWork struct {
		SchemaBranches   int `json:"schemaBranches"`
		SemanticProfiles int `json:"semanticProfiles"`
	}
	ResourceCompatibility struct {
		DocumentIndex      int                       `json:"documentIndex"`
		APIVersion         string                    `json:"apiVersion"`
		Kind               string                    `json:"kind"`
		Name               string                    `json:"name"`
		Location           Location                  `json:"location"`
		Evaluated          bool                      `json:"evaluated"`
		ModeledComplete    bool                      `json:"modeledComplete"`
		SchemaCandidates   []string                  `json:"schemaCandidates"`
		SemanticCandidates []string                  `json:"semanticCandidates"`
		Candidates         []string                  `json:"candidates"`
		Exclusions         []*CompatibilityExclusion `json:"exclusions"`
		Unknowns           []*Refusal                `json:"unknowns"`
		SelectedTarget     *CompatibilityTarget      `json:"selectedTarget,omitempty"`
		Work               CompatibilityWork         `json:"work"`
	}
	CompatibilityExplanation struct {
		Label            string                  `json:"label"`
		CatalogHash      string                  `json:"catalogHash"`
		ModeledRulesHash string                  `json:"modeledRulesHash"`
		ModeledRuleIDs   []string                `json:"modeledRuleIds"`
		Unmodeled        []string                `json:"unmodeled"`
		Evaluated        bool                    `json:"evaluated"`
		ScopeComplete    bool                    `json:"scopeComplete"`
		NotEvaluated     []string                `json:"notEvaluated"`
		Resources        []ResourceCompatibility `json:"resources"`
	}
	ReferenceCandidate struct {
		Kind      string   `json:"kind"`
		Name      string   `json:"name"`
		Namespace string   `json:"namespace"`
		Location  Location `json:"location"`
		*Refusal
	}
	ReferenceCandidateExplanation struct {
		Label         string               `json:"label"`
		Selection     Location             `json:"selection"`
		ScopeComplete bool                 `json:"scopeComplete"`
		Truncated     bool                 `json:"truncated"`
		Complete      bool                 `json:"complete"`
		Items         []ReferenceCandidate `json:"items"`
		*Refusal
	}
	DomainSymbol struct {
		Name, Container string
		Kind            int
		Location        Location
	}
	Fix struct {
		Title, Code string
		Plan        edit.Plan
	}
	ExternalCompletion struct {
		Resources map[source.Span]bool
		Completed bool
	}
	FileSummary struct {
		Facts   index.Facts
		Symbols []DomainSymbol
		Owned   bool
	}
	Facts struct {
		boundary    string
		views       map[snapshotIdentity]yamlview.View
		projections map[projectionIdentity]projectedDocument
		costs       map[snapshotIdentity]factBudget
	}
	FactStore struct {
		mu      sync.Mutex
		entries map[source.URI]*list.Element
		order   list.List
		cost    factBudget
	}
	versionSet        [8]uint64
	semanticFeature   uint16
	renameFieldKind   uint8
	anErr             struct{ err error }
	symbolQueryKey    struct{}
	invocationKey     struct{}
	expansionKey      struct{}
	symbolQueryBudget struct{ remaining int }
	factBudget        struct{ text, nodes int }
	externalIdentity  struct{ target, kind, namespace, name string }
	externalBinding   struct{ from, to, selection Location }
	semanticGroup     struct {
		version  string
		versions versionSet
	}
	versionInventory struct {
		versions []string
		index    map[string]int
		groups   []semanticGroup
		all      versionSet
	}
	snapshotIdentity struct {
		uri      source.URI
		revision source.Revision
		text     string
	}
	projectionIdentity struct {
		snapshotIdentity
		version string
		span    source.Span
	}
	projectedDocument struct {
		value      any
		graphNodes int
		shared     map[source.Span]bool
	}
	invocation struct {
		views       map[snapshotIdentity]yamlview.View
		projections map[projectionIdentity]projectedDocument
		bytes       int
	}
	expansionBudget struct {
		nodes    int
		admitted map[projectionIdentity]bool
		err      error
	}
	workflowValue struct {
		value   any
		node    yamlview.Node
		origin  string
		present bool
		shared  map[source.Span]bool
	}
	workflowMemberValue struct {
		Name  string
		Value workflowValue
	}
	storedDocumentFacts struct {
		identity    snapshotIdentity
		view        yamlview.View
		projections map[projectionIdentity]projectedDocument
		cost        factBudget
	}
	missingArgument struct {
		name    string
		ruleIDs []string
	}
	dependsOccurrence struct {
		name, result string
		span         source.Span
	}
	memberReference struct {
		parts           []string
		dynamic         bool
		spans, computed []source.Span
		dots            []int
	}
	resource struct {
		document              workspace.Document
		root                  yamlview.Node
		kind, name, namespace string
		declarations          map[renameKey]int
		shared                map[source.Span]bool
		semanticSpec          workflowValue
	}
	externalQuery struct {
		omittedParameterUses    map[Location]bool
		candidates              []externalBinding
		definitions, references bool
		position                source.Position
		blocked                 []Location
		uri                     string
		offset                  int
		names                   map[string]int
		origins                 map[string]string
		inexact                 map[string]bool
	}
	workflowParameterID struct {
		uri             source.URI
		resource, index int
	}
	workflowParameterSource struct {
		id       workflowParameterID
		location Location
		exact    bool
	}
	inheritedParameterUse struct {
		sources    map[workflowParameterID]workflowParameterSource
		incomplete bool
	}
	inheritedParameterQuery struct {
		name             string
		uses             map[Location]*inheritedParameterUse
		localDefinitions map[Location]bool
	}
	fieldContext struct {
		schema                                 *jsonschema.Schema
		path                                   []string
		value                                  any
		span                                   source.Span
		key, shared                            bool
		name, prefix, before, after, api, kind string
		existing                               map[string]bool
	}
	queryOutputReference struct {
		producer   renameKey
		kind, name string
		span       source.Span
	}
	renameKey struct {
		owner      int
		kind, name string
	}
	renameOccurrence struct {
		span source.Span
		dot  int
	}
	resourceNameUse struct {
		resource, call int
		name           workflowValue
		identity       externalIdentity
	}
	resourceRenameSelection struct {
		input             workspace.Workspace
		resources         []resource
		uses, occurrences []resourceNameUse
		identity          externalIdentity
		selection         Location
	}
	localRenameBindings struct {
		staticExternalCalls, readOnly                                bool
		ctx                                                          context.Context
		shared                                                       map[source.Span]bool
		symbols, declarations                                        map[renameKey][]renameOccurrence
		positions                                                    map[source.Span]renameKey
		templates                                                    []yamlview.Node
		calls, declarationCount                                      map[renameKey]int
		snapshot                                                     source.Snapshot
		err                                                          error
		blocked                                                      map[renameKey]bool
		visibility, queryPositions, queryAmbiguous, argumentContexts map[source.Span]map[renameKey]bool
		externalOutputs                                              []queryOutputReference
		queryOrigin                                                  string
	}
)

var (
	errStop                  = errors.New("")
	argKinds                 = [2]string{"parameters", "artifacts"}
	ioKinds                  = [4][2]string{{"inputs", "parameters"}, {"inputs", "artifacts"}, {"outputs", "parameters"}, {"outputs", "artifacts"}}
	artifactSources          = strings.Fields("s3 artifactory git http raw oss gcs azure hdfs")
	modeledRuleIDs           = strings.Fields("argument-value-from template-empty-arguments argument-configmap dag-omitted workflow-parameters-json external-exit argument-overwrites-default argument-value-from-restriction absent-output-marker")
	parameterName            = regexp.MustCompile(`^[-a-zA-Z0-9_]+$`)
	workflowFieldName        = regexp.MustCompile(`^[a-zA-Z0-9][-a-zA-Z0-9]*$`)
	expressionName           = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	resourceNamePattern      = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?(?:\.[a-z0-9](?:[-a-z0-9]*[a-z0-9])?)*$`)
	resourceNamespacePattern = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9]*[a-z0-9])?$`)
	refusalNextSteps         = map[string]string{
		"INDEX_INCOMPLETE":          "Wait for the selected scope to finish indexing; fix unavailable inputs if it remains incomplete.",
		"AMBIGUOUS_BINDING":         "Resolve duplicate declarations or shared source locations so the selected name has one binding.",
		"TARGET_UNKNOWN":            "Resolve the target resource and namespace in this scope; provide an explicit namespace or reviewed defaultNamespace and check its target version.",
		"AFFECTED_FILE_NOT_OPEN":    "Open every listed affected file in the editor, then request the operation again.",
		"DYNAMIC_REFERENCE":         "Use a statically resolvable reference or inspect and edit the dynamic references manually.",
		"STALE_INPUT":               "Request a new action or operation for the current buffer and configuration.",
		"REFERENCE_POLICY_OPEN":     "Review whether this scope contains all references; resource rename requires a deliberately configured closed reference policy.",
		"CLIENT_CAPABILITY_MISSING": "Use a client that supports versioned documentChanges; read-only analysis remains available.",
		"UNMODELED_BINDING":         "Inspect these references manually; the static model cannot prove this edit safe.",
		"NO_RENAMABLE_SYMBOL":       "Select a supported, uniquely bound symbol name and request the operation again.",
		"ANALYSIS_UNAVAILABLE":      "Correct the unavailable input or configuration, then request an explanation again.",
		"CANCELLED":                 "Request the operation again when needed.",
	}
	featureIndex = sync.OnceValue(func() map[string]semanticFeature {
		idx := map[string]semanticFeature{compat.DefaultVersion: versionFeatures(compat.DefaultVersion)}
		each(compat.SupportedVersions(), func(v string) { idx[v] = versionFeatures(v) })
		return idx
	})
	compatibilityVersions = sync.OnceValue(func() versionInventory {
		vs, gs := compat.SupportedVersions(), map[semanticFeature]int{}
		inv := versionInventory{versions: vs, index: map[string]int{}}
		for i, v := range vs {
			inv.index[v] = i
			inv.all.add(i)
			f := featureIndex()[v]
			g, ok := gs[f]
			if !ok {
				g, gs[f], inv.groups = len(inv.groups), len(inv.groups), append(inv.groups, semanticGroup{v, versionSet{}})
			}
			inv.groups[g].versions.add(i)
		}
		return inv
	})
)

func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func pick[T any](c bool, a, b T) T { return map[bool]T{true: a, false: b}[c] }
func each[T any](s []T, fn func(T)) {
	for _, x := range s {
		fn(x)
	}
}
func eachMap[K comparable, V any](m map[K]V, fn func(K, V)) {
	for k, v := range m {
		fn(k, v)
	}
}
func eachKey[K comparable, V any](m map[K]V, fn func(K)) {
	for k := range m {
		fn(k)
	}
}
func acheck(e error)                                          { doIf(e != nil, func() { panic(anErr{e}) }) }
func astop(ok bool)                                           { doIf(ok, func() { panic(anErr{errStop}) }) }
func amust[T any](v T, e error) T                             { acheck(e); return v }
func areq(ok bool, e error)                                   { doIf(!ok, func() { panic(anErr{e}) }) }
func areqf(ok bool, f string, a ...any)                       { doIf(!ok, func() { panic(anErr{fmt.Errorf(f, a...)}) }) }
func addIf[T any](s *[]T, ok bool, v ...T)                    { doIf(ok, func() { *s = append(*s, v...) }) }
func putIf[K comparable, V any](m map[K]V, k K, v V, ok bool) { doIf(ok, func() { m[k] = v }) }
func setIf[T any](dst *T, ok bool, v T)                       { doIf(ok, func() { *dst = v }) }
func set2[A, B any](p *A, q *B, ok bool, a A, b B)            { doIf(ok, func() { *p, *q = a, b }) }
func pushMap[K comparable, V any](m map[K][]V, k K, v V, c bool) {
	doIf(c, func() { m[k] = append(m[k], v) })
}
func do1[A any](ok bool, f func(A), a A)                       { doIf(ok, func() { f(a) }) }
func do2[A, B any](ok bool, f func(A, B), a A, b B)            { doIf(ok, func() { f(a, b) }) }
func do3[A, B, C any](ok bool, f func(A, B, C), a A, b B, c C) { doIf(ok, func() { f(a, b, c) }) }
func acatch(ep *error) {
	if r := recover(); r != nil {
		e, ok := r.(anErr)
		doIf(!ok, func() { panic(r) })
		setIf(ep, ep != nil && e.err != errStop, e.err)
	}
}
func (r *Refusal) Error() string    { return r.Message }
func (s *versionSet) add(i int)     { s[i/64] |= 1 << (i % 64) }
func (s versionSet) has(i int) bool { return s[i/64]&(1<<(i%64)) != 0 }
func srcPos(p Position) source.Position {
	return source.Position{Line: p.Line, UTF16Column: p.Character}
}
func isTmpl(k string) bool { return k == "WorkflowTemplate" || k == "ClusterWorkflowTemplate" }
func schemaOnly(k string) bool {
	return slices.Contains(strings.Fields("WorkflowEventBinding WorkflowArtifactGCTask WorkflowTaskResult WorkflowTaskSet"), k)
}
func owned(a, k string) bool {
	return strings.HasPrefix(a, "argoproj.io/") && (k == "Workflow" || k == "CronWorkflow" || isTmpl(k) || schemaOnly(k))
}
func ownedMeta(v any) (string, string, bool) {
	a, k := qstr(v, "apiVersion"), qstr(v, "kind")
	return a, k, owned(a, k)
}
func spanIn(s source.Span, o int) bool { return o >= s.Start && o < s.End }
func snapshotKey(s source.Snapshot) snapshotIdentity {
	return snapshotIdentity{s.URI(), s.Revision(), s.Text()}
}
func sharedAt(m map[source.Span]bool, sp source.Span) bool { return yamlvalue.Shared(m, sp) }
func exOrDer(m map[source.Span]bool, s source.Span, k string) string {
	return pick(sharedAt(m, s), "derived", k)
}
func spanLocation(s source.Snapshot, sp source.Span) Location {
	r, _ := spanRange(s, sp)
	return Location{string(s.URI()), r}
}
func nodeLoc(s source.Snapshot, n yamlview.Node) Location { return spanLocation(s, n.Span()) }
func dagTasks(t workflowValue) []workflowValue            { return wm(t, "dag", "tasks").Elements() }
func mstr(n yamlview.Node, ks ...string) string           { return stringValue(mn(n, ks...)) }
func mn(n yamlview.Node, ks ...string) yamlview.Node {
	each(ks, func(k string) { n = member(n, k) })
	return n
}
func wm(n workflowValue, ks ...string) workflowValue {
	each(ks, func(k string) { n = workflowMember(n, k) })
	return n
}
func wstr(n workflowValue, ks ...string) string { return wStr(wm(n, ks...)) }
func wStr(n workflowValue) string               { s, _ := n.value.(string); return s }
func qstr(v any, ks ...string) string           { s, _ := qm(v, ks...).(string); return s }
func (n workflowValue) Span() source.Span       { return n.node.Span() }
func workflowRoot(v any, n yamlview.Node) workflowValue {
	return workflowValue{v, n, "exact", true, nil}
}
func resourceIndexKey(k, ns, n string) index.Key {
	b, _ := json.Marshal([3]string{k, ns, n})
	return index.Key(b)
}
func isNamedKind(k string) bool                                { return k == "template" || k == "task" || k == "step" }
func staticNS(ns string) bool                                  { return len(ns) <= 63 && resourceNamespacePattern.MatchString(ns) }
func qNode(v workflowValue) yamlview.Node                      { return pick(v.origin == "exact", v.node, yamlview.Node{}) }
func sliceEq(s source.Snapshot, sp source.Span, w string) bool { r, _ := s.Slice(sp); return r == w }
func cpath(p []string, ks ...string) []string                  { return append(slices.Clone(p), ks...) }
func (b *localRenameBindings) resume()                         { setIf(&b.err, b.readOnly && b.ctx.Err() == nil, nil) }
func (b *localRenameBindings) fail(m string)                   { b.err = errors.New(m) }
func (b *localRenameBindings) uniq(k renameKey) bool {
	return len(b.declarations[k]) == 1 && b.declarationCount[k] == 1
}
func (q *externalQuery) hasPos(s source.Snapshot, n yamlview.Node) bool {
	return hasPos(nodeLoc(s, n), q.uri, q.position)
}
func (q *externalQuery) at(u source.URI, sp source.Span) bool {
	return q != nil && q.names != nil && q.uri == string(u) && spanIn(sp, q.offset)
}
func (q *externalQuery) block(l Location) {
	addIf(&q.blocked, !q.references || hasPos(l, q.uri, q.position), l)
}
func (b externalBinding) sel(u string, p source.Position) bool {
	return hasPos(b.from, u, p) || hasPos(b.selection, u, p)
}
func idByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}
func argVal(n any, fs ...string) bool {
	return slices.ContainsFunc(fs, func(f string) bool { return qm(n, f) != nil })
}
func CaptureDocumentFacts(c context.Context, d workspace.Document) *Facts {
	return CaptureFacts(c, workspace.Workspace{Documents: []workspace.Document{d}})
}
func Definitions(c context.Context, s source.Snapshot, v string, p source.Position) []Location {
	r, _ := domainDefinitions(c, s, v, p)
	return r
}
func ExternalDiagnostics(c context.Context, w workspace.Workspace) ([]Diagnostic, map[source.URI]ExternalCompletion) {
	d, _, _, p := external(c, w, nil)
	return d, p
}
func WithLogicalResult(c context.Context) context.Context {
	return context.WithValue(c, expansionKey{}, &expansionBudget{admitted: map[projectionIdentity]bool{}})
}
func resetInv(c context.Context) context.Context {
	return WithLogicalResult(context.WithValue(c, invocationKey{}, (*invocation)(nil)))
}
func sqItems(s *jsonschema.Schema) *jsonschema.Schema {
	it, _ := s.Items.(*jsonschema.Schema)
	return cmp.Or(s.Items2020, it)
}
func newDiag(u string, r Range, c, sv, m, t, o string, rs ...string) Diagnostic {
	return Diagnostic{u, r, c, "argo-workflows", sv, m, t, o, rs}
}
func cmpPos(a, b Position) int {
	return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Character, b.Character))
}
func hasPos(l Location, u string, p source.Position) bool {
	q := Position{p.Line, p.UTF16Column}
	return l.URI == u && cmpPos(q, l.Range.Start) >= 0 && cmpPos(q, l.Range.End) <= 0
}
func refCandRef() *Refusal {
	return Refuse("TARGET_UNKNOWN", "The caller namespace is unknown; a same-name resource does not establish a binding.")
}
func resID(r resource) externalIdentity {
	return externalIdentity{r.document.Target.ID, r.kind, pick(r.kind == "ClusterWorkflowTemplate", "", r.namespace), r.name}
}
func exactResName(n workflowValue) bool {
	s, _, ok := exactName(n.node)
	return ok && n.origin == "exact" && s == wStr(n) && !sharedAt(n.shared, n.node.Span())
}
func scopeWS(w workspace.Workspace, id string) workspace.Workspace {
	w.Documents = slices.DeleteFunc(slices.Clone(w.Documents), func(d workspace.Document) bool { return d.Target.ID != id })
	return w
}
func specOf(r workflowValue, k string) (workflowValue, []string) {
	p := pick(k == "CronWorkflow", []string{"spec", "workflowSpec"}, []string{"spec"})
	return wm(r, p...), p
}
func extOrig(r resource) string {
	return r.kind + " \u00b7 namespace: " + pick(r.kind == "ClusterWorkflowTemplate", "cluster", cmp.Or(r.namespace, "unknown")) + " \u00b7 source: " + string(r.document.Snapshot.URI())
}
func spanRange(s source.Snapshot, sp source.Span) (Range, bool) {
	a, e1 := s.Position(sp.Start)
	b, e2 := s.Position(sp.End)
	return Range{Position{a.Line, a.UTF16Column}, Position{b.Line, b.UTF16Column}}, e1 == nil && e2 == nil
}
func Refuse(c, m string, ls ...Location) *Refusal {
	return &Refusal{c, m, pick(ls == nil, []Location{}, ls), cmp.Or(refusalNextSteps[c], "Review the selected input and its diagnostics, then request the operation again.")}
}
func ExplainInput(s source.Snapshot, src string, v *int32, h string) InputIdentity {
	return InputIdentity{src, string(s.URI()), v, uint64(s.Revision()), fmt.Sprintf("%x", sha256.Sum256([]byte(s.Text()))), h}
}
func compItem(l string, k int, d string, s source.Snapshot, sp source.Span, t string) M {
	r, _ := spanRange(s, sp)
	return M{"label": l, "kind": k, "detail": d, "insertTextFormat": 1, "textEdit": M{"range": r, "newText": t}}
}
func (s *versionSet) bitop(o versionSet, op int) {
	for i := range s {
		s[i] = pick(op == 0, s[i]|o[i], pick(op == 1, s[i]&^o[i], s[i]&o[i]))
	}
}
func (s versionSet) strings() []string {
	r := []string{}
	for i, v := range compatibilityVersions().versions {
		addIf(&r, s.has(i), v)
	}
	return r
}
func walkNode(n yamlview.Node, fn func(yamlview.Node) bool) bool {
	return fn(n) && !slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool { return !walkNode(m.Value, fn) }) && !slices.ContainsFunc(n.Elements(), func(e yamlview.Node) bool { return !walkNode(e, fn) })
}
func walkWF(v workflowValue, fn func(workflowValue)) {
	fn(v)
	each(v.Members(), func(m workflowMemberValue) { walkWF(m.Value, fn) })
	each(v.Elements(), func(e workflowValue) { walkWF(e, fn) })
}
func eachStep(t workflowValue, fn func(workflowValue)) {
	each(wm(t, "steps").Elements(), func(g workflowValue) { each(g.Elements(), fn) })
}
func eachSpecCall(spec workflowValue, fn func(workflowValue, bool)) {
	hook := func(n workflowValue) {
		each(wm(n, "hooks").Members(), func(h workflowMemberValue) { fn(h.Value, true) })
	}
	hook(spec)
	each(wm(spec, "templates").Elements(), func(t workflowValue) {
		hook(t)
		each(dagTasks(t), func(tk workflowValue) { fn(tk, false); hook(tk) })
		eachStep(t, func(st workflowValue) { fn(st, false); hook(st) })
	})
}
func decode(raw string) (v any, err error) {
	defer acatch(&err)
	d := json.NewDecoder(bytes.NewReader(amust(yaml.YAMLToJSONStrict([]byte(raw)))))
	d.UseNumber()
	return v, d.Decode(&v)
}
func stringValue(n yamlview.Node) string {
	raw := n.Raw()
	if n.Kind() == yamlview.Scalar && raw != "" && (raw[0] >= 'a' && raw[0] <= 'z' || raw[0] >= 'A' && raw[0] <= 'Z' || raw[0] == '_') && !strings.ContainsFunc(raw, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == '/')
	}) && !slices.Contains(strings.Fields("y n yes no on off true false null"), strings.ToLower(raw)) {
		return raw
	}
	v, _ := decode(raw)
	s, _ := v.(string)
	return s
}
func member(n yamlview.Node, key string) yamlview.Node {
	ms := n.Members()
	if i := slices.IndexFunc(ms, func(m yamlview.Member) bool { return stringValue(m.Key) == key }); i >= 0 {
		return ms[i].Value
	}
	return yamlview.Node{}
}
func qm(v any, keys ...string) any {
	for _, k := range keys {
		switch x := v.(type) {
		case M:
			v = x[k]
		case []any:
			i, err := strconv.Atoi(k)
			if err != nil || i < 0 || i >= len(x) {
				return nil
			}
			v = x[i]
		default:
			return nil
		}
	}
	return v
}
func ExpansionError(ctx context.Context) error {
	if b, _ := ctx.Value(expansionKey{}).(*expansionBudget); b != nil {
		return b.err
	}
	return nil
}
func WithInvocation(ctx context.Context) context.Context {
	setIf(&ctx, ctx.Value(symbolQueryKey{}) == nil, context.WithValue(ctx, symbolQueryKey{}, &symbolQueryBudget{symbolQueryWorkLimit}))
	setIf(&ctx, ctx.Value(expansionKey{}) == nil, WithLogicalResult(ctx))
	if st, ok := ctx.Value(invocationKey{}).(*invocation); ok && st != nil {
		return ctx
	}
	return context.WithValue(ctx, invocationKey{}, &invocation{views: map[snapshotIdentity]yamlview.View{}, projections: map[projectionIdentity]projectedDocument{}})
}
func queryIndexedSymbols(ctx context.Context, known *index.Index, scope index.Scope, prefix index.Key, query string, limit int) (rows index.SymbolQueryResult, err error) {
	defer acatch(&err)
	ctx = WithInvocation(ctx)
	acheck(ctx.Err())
	b := ctx.Value(symbolQueryKey{}).(*symbolQueryBudget)
	areq(b.remaining > 0, index.ErrQueryBudget)
	rows, err = known.SymbolsWithPrefixContext(ctx, scope, prefix, query, limit, b.remaining)
	b.remaining -= rows.Work
	return rows, err
}
func admitProjection(ctx context.Context, key projectionIdentity, cost int) error {
	b, _ := ctx.Value(expansionKey{}).(*expansionBudget)
	if b == nil || cost == 0 || b.admitted[key] {
		return nil
	}
	if cost > 100000-b.nodes {
		b.err = fmt.Errorf("aggregate alias/merge expansion exceeds 100000 logical nodes")
		return b.err
	}
	b.nodes, b.admitted[key] = b.nodes+cost, true
	return nil
}
func parseView(ctx context.Context, s source.Snapshot) (v yamlview.View, err error) {
	defer acatch(&err)
	acheck(ctx.Err())
	worktrace.Inc(ctx, worktrace.ViewLookups)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	key := snapshotKey(s)
	if st != nil {
		if v, ok := st.views[key]; ok {
			worktrace.Inc(ctx, worktrace.ViewHits)
			return v, nil
		}
	}
	worktrace.Parse(ctx, worktrace.ParseSourceCalls, len(s.Text()))
	v = amust(yamlview.Parse(ctx, s))
	doIf(ctx.Err() == nil && st != nil && st.bytes+len(s.Text()) <= 50*1024*1024, func() { st.views[key], st.bytes = v, st.bytes+len(s.Text()) })
	return v, nil
}
func projectRaw(ctx context.Context, s source.Snapshot, doc yamlview.Document) (yamlvalue.Result, error) {
	worktrace.Inc(ctx, worktrace.ProjectionCalls)
	return yamlvalue.Project(ctx, s, doc, yamlvalue.Options{MaxNodes: 100000, MaxVisits: 100000, RejectExplicitTags: true})
}
func sharedOrigins(ctx context.Context, s source.Snapshot, doc yamlview.Document, ver string) map[source.Span]bool {
	if st, _ := ctx.Value(invocationKey{}).(*invocation); st != nil {
		if v, ok := st.projections[projectionIdentity{snapshotKey(s), ver, doc.Span()}]; ok {
			return v.shared
		}
	}
	p, _ := projectRaw(ctx, s, doc)
	return p.Shared
}
func location(node yamlview.Node, path []string) (yamlview.Node, string) {
	for _, part := range path {
		switch node.Kind() {
		case yamlview.Alias:
			return node, "derived"
		case yamlview.Mapping:
			if next := member(node, part); next.Kind() != yamlview.Empty {
				node = next
			} else {
				return node, "derived"
			}
		case yamlview.Sequence:
			elems := node.Elements()
			if idx, err := strconv.Atoi(part); err != nil || idx < 0 || idx >= len(elems) || elems[idx].Span() == node.Span() {
				return node, "ambiguous"
			} else {
				node = elems[idx]
			}
		default:
			return node, "ambiguous"
		}
	}
	return node, pick(node.Kind() == yamlview.Alias, "derived", "exact")
}
func project(ctx context.Context, snapshot source.Snapshot, doc yamlview.Document, version string) (res any, err error) {
	defer acatch(&err)
	acheck(ctx.Err())
	worktrace.Inc(ctx, worktrace.ProjectionLookups)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	key := projectionIdentity{snapshotKey(snapshot), version, doc.Span()}
	if st != nil {
		if v, ok := st.projections[key]; ok {
			worktrace.Inc(ctx, worktrace.ProjectionHits)
			return v.value, admitProjection(ctx, key, v.graphNodes)
		}
	}
	projected, pErr := projectRaw(ctx, snapshot, doc)
	if pErr != nil {
		var failure *yamlvalue.Error
		if b, ok := ctx.Value(expansionKey{}).(*expansionBudget); ok && errors.As(pErr, &failure) && failure.Code == "INPUT_BUDGET_EXCEEDED" {
			b.err = pErr
		}
		return nil, pErr
	}
	if api, k, ok := ownedMeta(projected.Value); ok {
		_, sErr := compat.SchemaFile(version, api, k)
		areq(sErr == nil || schemaOnly(k) && errors.Is(sErr, compat.ErrSchemaUnavailable), sErr)
	}
	acheck(admitProjection(ctx, key, projected.LogicalNodes))
	if st != nil && ctx.Err() == nil {
		_, ok := st.views[key.snapshotIdentity]
		putIf(st.projections, key, projectedDocument{projected.Value, projected.LogicalNodes, projected.Shared}, ok)
	}
	return projected.Value, nil
}
func OwnsSnapshot(ctx context.Context, snapshot source.Snapshot) (ok bool, err error) {
	defer acatch(&err)
	var unresolved error
	for _, doc := range amust(parseView(ctx, snapshot)).Documents() {
		acheck(ctx.Err())
		root := doc.Root()
		if owned(mstr(root, "apiVersion"), mstr(root, "kind")) {
			return true, nil
		}
		if !doc.Complete() {
			unresolved = fmt.Errorf("incomplete YAML resource identity")
		} else if !walkNode(root, func(n yamlview.Node) bool {
			return n.Kind() != yamlview.Alias && !slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool { return m.Key.Raw() == "<<" })
		}) {
			value, pErr := project(ctx, snapshot, doc, compat.DefaultVersion)
			setIf(&unresolved, pErr != nil, pErr)
			if _, _, yes := ownedMeta(value); pErr == nil && yes {
				return true, nil
			}
		}
	}
	return false, unresolved
}
func (n workflowValue) Kind() yamlview.NodeKind {
	switch n.value.(type) {
	case M:
		return pick(n.present, yamlview.Mapping, yamlview.Empty)
	case []any:
		return pick(n.present, yamlview.Sequence, yamlview.Empty)
	}
	return pick(n.present, yamlview.Scalar, yamlview.Empty)
}
func workflowMember(n workflowValue, key string) workflowValue {
	values, _ := n.value.(M)
	value, exists := values[key]
	node, origin := location(n.node, []string{key})
	return workflowValue{value, node, exOrDer(n.shared, node.Span(), pick(n.origin != "exact", n.origin, origin)), exists, n.shared}
}
func (n workflowValue) Elements() []workflowValue {
	values, _ := n.value.([]any)
	result, seq, nodes := make([]workflowValue, 0, len(values)), n.node.Kind() == yamlview.Sequence, []yamlview.Node(nil)
	doIf(seq, func() { nodes = n.node.Elements() })
	for i, value := range values {
		node, origin := n.node, "ambiguous"
		if seq && i < len(nodes) && nodes[i].Span() != n.node.Span() {
			node, origin = nodes[i], pick(nodes[i].Kind() == yamlview.Alias, "derived", "exact")
		} else if !seq {
			node, origin = location(n.node, []string{strconv.Itoa(i)})
		}
		result = append(result, workflowValue{value, node, pick(n.origin != "exact", n.origin, origin), true, n.shared})
	}
	return result
}
func (n workflowValue) Members() []workflowMemberValue {
	values, _ := n.value.(M)
	out := make([]workflowMemberValue, 0, len(values))
	each(slices.Sorted(maps.Keys(values)), func(k string) { out = append(out, workflowMemberValue{k, workflowMember(n, k)}) })
	return out
}
func FactBoundary(w workspace.Workspace) string {
	if len(w.Documents) == 0 || len(w.NotEvaluated) != 0 || slices.Contains(slices.Collect(maps.Values(w.IncompleteScopes)), true) || slices.ContainsFunc(w.Documents, func(d workspace.Document) bool { return d.Target.ID != w.Documents[0].Target.ID }) {
		return ""
	}
	data, _ := json.Marshal([]any{w.Root, w.Config, w.Targets, w.Documents[0].Target.ID, w.IncompleteScopes})
	return string(data)
}
func (b *factBudget) add(text, nodes int) bool {
	ok := text <= maxFactText-b.text && nodes <= maxFactNodes-b.nodes
	doIf(ok, func() { b.text, b.nodes = b.text+text, b.nodes+nodes })
	return ok
}
func (b *factBudget) node(ctx context.Context, n yamlview.Node, depth int) bool {
	return depth <= 256 && ctx.Err() == nil && b.add(0, 1) &&
		!slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool { return !b.node(ctx, m.Key, depth+1) || !b.node(ctx, m.Value, depth+1) }) &&
		!slices.ContainsFunc(n.Elements(), func(e yamlview.Node) bool { return !b.node(ctx, e, depth+1) })
}
func (b *factBudget) value(ctx context.Context, value any, depth int) bool {
	if depth > 256 || ctx.Err() != nil || !b.add(0, 1) {
		return false
	}
	switch v := value.(type) {
	case M:
		return !slices.ContainsFunc(slices.Collect(maps.Keys(v)), func(k string) bool { return !b.add(len(k), 1) || !b.value(ctx, v[k], depth+1) })
	case []any:
		return !slices.ContainsFunc(v, func(item any) bool { return !b.value(ctx, item, depth+1) })
	case string:
		return b.add(len(v), 0)
	case json.Number:
		return b.add(len(v), 0)
	case nil, bool, float64:
		return true
	}
	return false
}
func CaptureFacts(ctx context.Context, w workspace.Workspace) (res *Facts) {
	defer acatch(nil)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	boundary, budget := FactBoundary(w), factBudget{}
	astop(st == nil || boundary == "" || ctx.Err() != nil || !budget.add(len(boundary), 1))
	inputs, facts := make(map[snapshotIdentity]string, len(w.Documents)), &Facts{boundary, map[snapshotIdentity]yamlview.View{}, map[projectionIdentity]projectedDocument{}, map[snapshotIdentity]factBudget{}}
	each(w.Documents, func(d workspace.Document) { inputs[snapshotKey(d.Snapshot)] = d.Target.Version })
	for key, view := range st.views {
		if _, ok := inputs[key]; ok {
			before := budget
			astop(!budget.add(len(key.text)+len(key.uri), 1) || slices.ContainsFunc(view.Documents(), func(doc yamlview.Document) bool {
				return !doc.Complete() || !budget.add(0, 1) || !budget.node(ctx, doc.Root(), 0)
			}))
			facts.views[key], facts.costs[key] = view, factBudget{budget.text - before.text, budget.nodes - before.nodes}
		}
	}
	astop(len(facts.views) == 0)
	for key, value := range st.projections {
		if inputs[key.snapshotIdentity] == key.version {
			before := budget
			astop(!budget.add(len(key.version), len(value.shared)+1) || !budget.value(ctx, value.value, 0))
			c := facts.costs[key.snapshotIdentity]
			facts.projections[key], facts.costs[key.snapshotIdentity] = value, factBudget{c.text + budget.text - before.text, c.nodes + budget.nodes - before.nodes}
		}
	}
	return pick(ctx.Err() == nil, facts, nil)
}
func (s *FactStore) Store(facts *Facts) {
	defer acatch(nil)
	astop(facts == nil)
	docs := make(map[snapshotIdentity]*storedDocumentFacts, len(facts.views))
	for k, v := range facts.views {
		c := facts.costs[k]
		putIf(docs, k, &storedDocumentFacts{k, v, map[projectionIdentity]projectedDocument{}, c}, c.nodes > 0 && c.text <= maxFactText && c.nodes <= maxFactNodes)
	}
	for k, v := range facts.projections {
		d := docs[k.snapshotIdentity]
		doIf(d != nil, func() {
			k.snapshotIdentity = d.identity
			d.projections[k] = v
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	doIf(s.entries == nil, func() { s.entries = map[source.URI]*list.Element{} })
	for key, doc := range docs {
		s.remove(key.uri)
		for o := s.order.Front(); o != nil && (doc.cost.text > maxFactText-s.cost.text || doc.cost.nodes > maxFactNodes-s.cost.nodes); o = s.order.Front() {
			s.remove(o.Value.(*storedDocumentFacts).identity.uri)
		}
		s.entries[key.uri], s.cost = s.order.PushBack(doc), factBudget{s.cost.text + doc.cost.text, s.cost.nodes + doc.cost.nodes}
	}
}
func (s *FactStore) Restore(ctx context.Context, w workspace.Workspace) {
	defer acatch(nil)
	st, _ := ctx.Value(invocationKey{}).(*invocation)
	astop(st == nil || ctx.Err() != nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, doc := range w.Documents {
		astop(ctx.Err() != nil)
		worktrace.Inc(ctx, worktrace.FactLookups)
		if entry := s.entries[doc.Snapshot.URI()]; entry != nil && entry.Value.(*storedDocumentFacts).identity == snapshotKey(doc.Snapshot) {
			stored := entry.Value.(*storedDocumentFacts)
			s.order.MoveToBack(entry)
			key := stored.identity
			if _, exists := st.views[key]; !exists {
				if st.bytes+len(key.text) > 50*1024*1024 {
					continue
				}
				worktrace.Inc(ctx, worktrace.FactsRestored)
				st.views[key], st.bytes = stored.view, st.bytes+len(key.text)
			}
			for p, v := range stored.projections {
				doIf(p.version == doc.Target.Version, func() {
					_, ex := st.projections[p]
					doIf(!ex, func() { worktrace.Inc(ctx, worktrace.ProjectionsRestored) })
					st.projections[p] = v
				})
			}
		}
	}
}
func (s *FactStore) remove(uri source.URI) {
	if e := s.entries[uri]; e != nil {
		st := e.Value.(*storedDocumentFacts)
		s.cost = factBudget{s.cost.text - st.cost.text, s.cost.nodes - st.cost.nodes}
		delete(s.entries, uri)
		s.order.Remove(e)
	}
}
func (s *FactStore) Delete(u source.URI) { s.mu.Lock(); defer s.mu.Unlock(); s.remove(u) }
func (s *FactStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries, s.cost = nil, factBudget{}
	s.order.Init()
}
func ResourceAlternatives(ctx context.Context, known *index.Index, scope index.Scope, missing index.Key) (items []index.Definition, err error) {
	defer acatch(&err)
	var wanted [3]string
	astop(json.Unmarshal([]byte(missing), &wanted) != nil)
	prefix, _ := json.Marshal(wanted[:2])
	prefix[len(prefix)-1] = ','
	cands := amust(queryIndexedSymbols(ctx, known, scope, index.Key(prefix), "", 1000))
	areqf(!cands.Truncated, "resource repair candidates exceed 1000 matching entries")
	return cands.Items, nil
}
func Summarize(ctx context.Context, header workspace.Workspace, document workspace.Document) (result FileSummary, err error) {
	defer acatch(&err)
	header.Documents, header.IncompleteScopes = []workspace.Document{document}, map[string]bool{}
	resources, complete, progress, _ := externalResources(ctx, header, false)
	acheck(ctx.Err())
	areqf(complete[document.Target.ID], "resource recognition or projection is incomplete")
	result.Owned = len(resources) != 0 || len(progress[document.Snapshot.URI()].Resources) != 0
	meaning := []any{document.Target.Version, header.Config.DefaultNamespace, header.Config.ReferencePolicy}
	for n, r := range resources {
		ns := pick(r.kind == "ClusterWorkflowTemplate", "", r.namespace)
		meaning = append(meaning, []any{r.kind, ns, r.name, r.semanticSpec.value})
		if r.name != "" {
			sel := mn(r.root, "metadata", "name").Span()
			setIf(&sel, sel.Start < r.root.Span().Start || sel.End > r.root.Span().End || sel.Start == sel.End, r.root.Span())
			result.Facts.Symbols = append(result.Facts.Symbols, index.Symbol{ID: index.SymbolID("resource:" + strconv.Itoa(n)), Key: resourceIndexKey(r.kind, ns, r.name), Name: strings.Clone(r.name), Kind: strings.Clone(r.kind), Span: r.root.Span(), Selection: sel})
		}
		externalCalls(r, func(ref, _ workflowValue, _ bool) {
			if id, ok := candidateIdentity(r, ref); ok && id.name != "" && !strings.Contains(id.name, "{{") {
				key, name := resourceIndexKey(id.kind, id.namespace, id.name), wm(ref, "name")
				if _, span, exact := exactName(name.node); name.origin == "exact" && exact && !sharedAt(r.shared, span) {
					result.Facts.References = append(result.Facts.References, index.Reference{Target: key, Span: span})
				} else {
					result.Facts.Dependencies = append(result.Facts.Dependencies, key)
				}
			}
		})
	}
	result.Facts.SemanticDigest = sha256.Sum256(amust(json.Marshal(meaning)))
	if len(resources) > 0 {
		result.Symbols = amust(boundedDomainSymbols(ctx, document.Snapshot, document.Target.Version, 8*1024*1024))
		for n := range result.Symbols {
			s := &result.Symbols[n]
			s.Name, s.Container, s.Location.URI = strings.Clone(s.Name), strings.Clone(s.Container), strings.Clone(s.Location.URI)
		}
	}
	acheck(cmp.Or(ctx.Err(), ExpansionError(ctx)))
	return result, nil
}
func unknownFields(snapshot source.Snapshot, root yamlview.Node, value any, schema *jsonschema.Schema, preserved map[string]bool, version string, shared map[source.Span]bool) (result []Diagnostic) {
	var walk func(any, *jsonschema.Schema, []string)
	walk = func(val any, sch *jsonschema.Schema, path []string) {
		for sch != nil && sch.Ref != nil {
			sch = sch.Ref
		}
		if sch == nil {
			return
		}
		switch obj := val.(type) {
		case M:
			for _, key := range slices.Sorted(maps.Keys(obj)) {
				cp := cpath(path, key)
				if child := sch.Properties[key]; child != nil {
					walk(obj[key], child, cp)
				} else if child, ok := sch.AdditionalProperties.(*jsonschema.Schema); ok && child != nil {
					walk(obj[key], child, cp)
				} else if !preserved[sch.Location] && sch.AdditionalProperties != true && (len(sch.Properties) > 0 || sch.AdditionalProperties != nil) {
					node, posKind := location(root, path)
					if posKind == "exact" {
						posKind = "derived"
						if i := slices.IndexFunc(node.Members(), func(m yamlview.Member) bool { return stringValue(m.Key) == key }); i >= 0 {
							node, posKind = node.Members()[i].Key, "exact"
						}
					}
					r, ok := spanRange(snapshot, node.Span())
					addIf(&result, ok, newDiag(string(snapshot.URI()), r, "SCHEMA_UNKNOWN_FIELD", pick(sch.AdditionalProperties == false, "Error", "Warning"), fmt.Sprintf("field %q is not defined for target %s", key, version), version, exOrDer(shared, node.Span(), posKind)))
				}
			}
		case []any:
			if items := sqItems(sch); items != nil {
				for i, item := range obj {
					walk(item, items, cpath(path, strconv.Itoa(i)))
				}
			}
		}
	}
	walk(value, schema, nil)
	return result
}
func AnalyzeSchema(ctx context.Context, snapshot source.Snapshot, version string) (result Result) {
	ctx, result, auto := WithInvocation(ctx), Result{Diagnostics: []Diagnostic{}, NotEvaluated: []string{}}, version == compat.DefaultVersion
	note := func(err error) bool { addIf(&result.NotEvaluated, err != nil, fmt.Sprint(err)); return err != nil }
	defer acatch(nil)
	view, err := parseView(ctx, snapshot)
	astop(note(err))
	for _, doc := range view.Documents() {
		astop(note(ctx.Err()))
		if !doc.Complete() {
			result.NotEvaluated = append(result.NotEvaluated, "incomplete YAML document")
			continue
		}
		root := doc.Root()
		value, pErr := project(ctx, snapshot, doc, version)
		if note(pErr) {
			continue
		}
		api, resourceKind, ok := ownedMeta(value)
		if !ok {
			continue
		}
		shared := sharedOrigins(ctx, snapshot, doc, version)
		schema, preserved, sErr := assets.CompileWithFieldPolicy(ctx, version, api, resourceKind)
		if errors.Is(sErr, compat.ErrSchemaUnavailable) {
			node, posKind := location(root, []string{"kind"})
			loc := nodeLoc(snapshot, node)
			result.Diagnostics, result.Resources = append(result.Diagnostics, newDiag(loc.URI, loc.Range, "SCHEMA_UNAVAILABLE", "Error", sErr.Error(), version, exOrDer(shared, node.Span(), posKind))), append(result.Resources, root.Span())
			continue
		}
		if note(sErr) {
			continue
		}
		doIf(!auto, func() {
			result.Diagnostics = append(result.Diagnostics, unknownFields(snapshot, root, value, schema, preserved, version, shared)...)
		})
		localDiags, refErr := analyzeLocal(ctx, snapshot, root, value, shared, resourceKind, version)
		result.Diagnostics = append(result.Diagnostics, localDiags...)
		note(refErr)
		if vErr := schema.Validate(value); vErr != nil {
			validation, ok := vErr.(*jsonschema.ValidationError)
			if !ok {
				note(vErr)
				continue
			}
			seen := map[string]bool{}
			each(schemaErrors(validation, auto), func(v *jsonschema.ValidationError) {
				code, path, msg := "SCHEMA_VALIDATION", v.InstanceLocation, v.Error()
				if _, ok := v.ErrorKind.(*kind.Type); ok {
					code = "SCHEMA_TYPE"
				} else if add, ok := v.ErrorKind.(*kind.AdditionalProperties); ok && auto {
					code = "SCHEMA_UNKNOWN_FIELD"
					addIf(&path, len(add.Properties) == 1, add.Properties...)
				}
				if key := code + ":" + strings.Join(path, "/") + ":" + msg; !seen[key] {
					seen[key] = true
					node, posKind := location(root, path)
					if r, ok := spanRange(snapshot, node.Span()); !ok {
						result.NotEvaluated = append(result.NotEvaluated, "unmappable schema location")
					} else {
						result.Diagnostics = append(result.Diagnostics, newDiag(string(snapshot.URI()), r, code, "Error", pick(auto, "No single supported release accepts this resource: "+msg, msg), version, exOrDer(shared, node.Span(), posKind)))
					}
				}
			})
		}
		addIf(&result.Resources, ctx.Err() == nil && refErr == nil, root.Span())
	}
	note(ctx.Err())
	result.Completed = ctx.Err() == nil && len(result.NotEvaluated) == 0
	slices.SortStableFunc(result.Diagnostics, func(a, b Diagnostic) int {
		return cmp.Or(cmpPos(a.Range.Start, b.Range.Start), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Message, b.Message))
	})
	return result
}
func schemaErrors(v *jsonschema.ValidationError, auto bool) (res []*jsonschema.ValidationError) {
	if len(v.Causes) == 0 {
		return []*jsonschema.ValidationError{v}
	}
	if _, ok := v.ErrorKind.(*kind.AnyOf); ok && auto && len(v.InstanceLocation) == 0 {
		for _, c := range v.Causes {
			e := schemaErrors(c, false)
			setIf(&res, res == nil || len(e) < len(res), e)
		}
		return res
	}
	each(v.Causes, func(c *jsonschema.ValidationError) { res = append(res, schemaErrors(c, auto)...) })
	return res
}
func ExplainDocument(ctx context.Context, d workspace.Document, src string, ver *int32, complete bool) AnalysisExplanation {
	res := AnalyzeSchema(WithLogicalResult(ctx), d.Snapshot, d.Target.Version)
	st := AnalysisExplanation{Root: d.Target.Root, Roots: []string{d.Target.Root}, Scope: d.Target.Scope, TargetVersion: d.Target.Version, Phase: pick(len(res.NotEvaluated) != 0, "incomplete", pick(!complete, "indexing", "ready")), Reasons: []*Refusal{}, Operations: map[string]OperationAvailability{}, Completeness: Completeness{len(res.NotEvaluated) == 0, complete}, InputIdentity: ExplainInput(d.Snapshot, src, ver, d.Target.ConfigHash)}
	each(res.NotEvaluated, func(r string) { st.Reasons = append(st.Reasons, Refuse("ANALYSIS_UNAVAILABLE", r)) })
	addIf(&st.Reasons, !complete, Refuse("INDEX_INCOMPLETE", "The current document and the selected workspace scope have separate completeness."))
	return st
}
func (status *AnalysisExplanation) ExplainCompatibility(ctx context.Context, document workspace.Document, w workspace.Workspace) {
	status.Compatibility = ExplainCompatibility(ctx, document, w)
	doIf(status.Completeness.Workspace && !status.Compatibility.ScopeComplete, func() {
		status.Completeness.Workspace, status.Phase, status.Reasons = false, "incomplete", append(status.Reasons, Refuse("INDEX_INCOMPLETE", "The selected scope contains unavailable or unevaluable external-reference inputs."))
	})
}
func ExplainCompatibility(ctx context.Context, document workspace.Document, w workspace.Workspace) *CompatibilityExplanation {
	ctx, result := WithLogicalResult(WithInvocation(ctx)), &CompatibilityExplanation{Label: "Candidates under modeled static constraints", CatalogHash: compat.Hash(), ModeledRulesHash: compat.ModeledRulesHash(), ModeledRuleIDs: slices.Clone(modeledRuleIDs), Unmodeled: []string{"controller-execution", "kubernetes-admission", "expression-evaluation", "live-cluster-resources", "plugins-and-artifacts", "call-argument-value-forms"}, Evaluated: true, NotEvaluated: []string{}, Resources: []ResourceCompatibility{}}
	view, err := parseView(ctx, document.Snapshot)
	if err != nil {
		result.Evaluated, result.NotEvaluated = false, append(result.NotEvaluated, err.Error())
		return result
	}
	selected, inv := scopeWS(w, document.Target.ID), compatibilityVersions()
	resources, complete, _, _ := externalResources(ctx, selected, false)
	result.ScopeComplete = complete[document.Target.ID]
	externalByGroup, unknownCodes := make([][]Diagnostic, len(inv.groups)), map[string]string{"WF_DYNAMIC_REFERENCE": "DYNAMIC_REFERENCE", "WF_TEMPLATE_REF_UNRESOLVED": "TARGET_UNKNOWN", "WF_TEMPLATE_REF_AMBIGUOUS": "AMBIGUOUS_BINDING", "WF_REFERENCE_INCOMPLETE": "ANALYSIS_UNAVAILABLE"}
	for i, group := range inv.groups {
		if ctx.Err() == nil && result.ScopeComplete {
			prepared := slices.Clone(resources)
			for j := range prepared {
				setIf(&prepared[j].document.Target.Version, prepared[j].document.Snapshot.URI() == document.Snapshot.URI(), group.version)
			}
			externalByGroup[i], _, _, _ = externalPrepared(ctx, selected, nil, prepared, complete, map[source.URI]ExternalCompletion{}, map[source.URI]int{}, document.Snapshot.URI())
		}
	}
	for docIndex, doc := range view.Documents() {
		if ctx.Err() != nil {
			result.NotEvaluated = append(result.NotEvaluated, ctx.Err().Error())
			break
		}
		if !doc.Complete() {
			result.NotEvaluated = append(result.NotEvaluated, "incomplete YAML document")
			continue
		}
		value, pErr := project(ctx, document.Snapshot, doc, document.Target.Version)
		if pErr != nil {
			result.NotEvaluated = append(result.NotEvaluated, pErr.Error())
			continue
		}
		api, k, ok := ownedMeta(value)
		if !ok {
			continue
		}
		item, exclusions, unknowns, schemaSet, available, semanticSet := ResourceCompatibility{DocumentIndex: docIndex, APIVersion: api, Kind: k, Name: qstr(value, "metadata", "name"), Location: nodeLoc(document.Snapshot, doc.Root()), Evaluated: true, ModeledComplete: true, Exclusions: []*CompatibilityExclusion{}, Unknowns: []*Refusal{}}, map[string]*CompatibilityExclusion{}, map[string]bool{}, versionSet{}, versionSet{}, inv.all
		unknown := func(cond bool, code, msg string, loc Location) {
			doIf(cond, func() {
				reason := Refuse(code, msg, loc)
				key, _ := json.Marshal(reason)
				doIf(!unknowns[string(key)], func() { unknowns[string(key)], item.Unknowns = true, append(item.Unknowns, reason) })
				item.ModeledComplete = false
			})
		}
		exclude := func(cond bool, code, msg string, loc Location, rules []string, versions versionSet) {
			doIf(cond, func() {
				setIf(&rules, len(rules) == 0, []string{code})
				key, _ := json.Marshal([]any{code, msg, loc, rules})
				entry := exclusions[string(key)]
				doIf(entry == nil, func() {
					entry = &CompatibilityExclusion{Code: code, RuleIDs: rules, Message: msg, Location: loc}
					exclusions[string(key)], item.Exclusions = entry, append(item.Exclusions, entry)
				})
				entry.versions.bitop(versions, 0)
			})
		}
		schema, schemaErr := assets.Compile(ctx, compat.DefaultVersion, api, k)
		branchVersions, mapErr := compat.SchemaBranchVersions(api, k)
		if schemaErr != nil || mapErr != nil || len(schema.AnyOf) != len(branchVersions) {
			item.Evaluated = false
			unknown(true, "ANALYSIS_UNAVAILABLE", fmt.Sprintf("automatic schema or branch mapping unavailable: %v / %v", schemaErr, mapErr), item.Location)
		} else {
			for i, branch := range schema.AnyOf {
				if ctx.Err() != nil {
					item.Evaluated = false
					break
				}
				versions := versionSet{}
				each(branchVersions[i], func(v string) { n, ok := inv.index[v]; do1(ok, versions.add, n) })
				available.bitop(versions, 0)
				item.Work.SchemaBranches++
				if err := branch.Validate(value); err == nil {
					schemaSet.bitop(versions, 0)
				} else if validation, ok := err.(*jsonschema.ValidationError); ok {
					failure := schemaErrors(validation, false)[0]
					node, _ := location(doc.Root(), failure.InstanceLocation)
					exclude(true, "SCHEMA_NO_MATCH", failure.Error(), nodeLoc(document.Snapshot, node), []string{"whole-release-schema"}, versions)
				} else {
					item.Evaluated = false
					unknown(true, "ANALYSIS_UNAVAILABLE", err.Error(), item.Location)
				}
			}
			absent := inv.all
			absent.bitop(available, 1)
			exclude(absent != (versionSet{}), "SCHEMA_UNAVAILABLE", "This resource kind is absent from these releases in the embedded catalog.", nodeLoc(document.Snapshot, member(doc.Root(), "kind")), []string{"whole-release-schema"}, absent)
		}
		shared := sharedOrigins(ctx, document.Snapshot, doc, document.Target.Version)
		for _, r := range resources {
			doIf(r.document.Snapshot.URI() == document.Snapshot.URI() && r.root.Span() == doc.Root().Span(), func() {
				externalCalls(r, func(ref, _ workflowValue, _ bool) {
					loc := nodeLoc(document.Snapshot, ref.node)
					unknown(true, "EXTERNAL_CONTEXT_UNMODELED", "Referenced resource schema and execution constraints are not intersected with this resource's candidate versions.", loc)
					unknown(!result.ScopeComplete, "INDEX_INCOMPLETE", "The selected scope cannot yet prove external bindings; partial external diagnostics do not exclude candidate versions.", loc)
				})
			})
		}
		if schemaOnly(k) {
			unknown(true, "UNMODELED_RESOURCE_SEMANTICS", "This resource kind has schema coverage only.", item.Location)
		} else {
			spec, _ := specOf(workflowValue{value, doc.Root(), "exact", true, shared}, k)
			eachSpecCall(spec, func(call workflowValue, _ bool) {
				args := wm(call, "arguments", "parameters")
				unknown(len(args.Elements()) > 0, "UNMODELED_CALL_ARGUMENT_FORMS", "Callee input supply is modeled, but parameter value/valueFrom form validation at step, task and hook call sites is not yet modeled.", nodeLoc(document.Snapshot, args.node))
			})
		}
		for i, group := range inv.groups {
			if ctx.Err() != nil {
				item.Evaluated = false
				break
			}
			item.Work.SemanticProfiles++
			diags, err := analyzeLocal(ctx, document.Snapshot, doc.Root(), value, shared, k, group.version)
			doIf(err != nil, func() { item.Evaluated = false; unknown(true, "ANALYSIS_UNAVAILABLE", err.Error(), item.Location) })
			each(externalByGroup[i], func(d Diagnostic) { addIf(&diags, hasPos(item.Location, d.URI, srcPos(d.Range.Start)), d) })
			each(diags, func(d Diagnostic) {
				loc := Location{d.URI, d.Range}
				doIf(d.Severity == "Error", func() {
					semanticSet.bitop(group.versions, 1)
					exclude(true, d.Code, d.Message, loc, d.ruleIDs, group.versions)
				})
				unknown(unknownCodes[d.Code] != "", unknownCodes[d.Code], d.Message, loc)
			})
		}
		doIf(ctx.Err() != nil, func() { unknown(true, "ANALYSIS_UNAVAILABLE", ctx.Err().Error(), item.Location) })
		if item.Evaluated {
			both := schemaSet
			both.bitop(semanticSet, 2)
			item.SchemaCandidates, item.SemanticCandidates, item.Candidates = schemaSet.strings(), semanticSet.strings(), both.strings()
			sel, ok := inv.index[document.Target.Version]
			setIf(&item.SelectedTarget, ok, &CompatibilityTarget{document.Target.Version, schemaSet.has(sel), semanticSet.has(sel)})
		}
		each(item.Exclusions, func(ex *CompatibilityExclusion) { ex.Versions = ex.versions.strings() })
		slices.SortStableFunc(item.Exclusions, func(a, b *CompatibilityExclusion) int {
			return cmp.Or(cmpPos(a.Location.Range.Start, b.Location.Range.Start), cmp.Compare(a.Code, b.Code), cmp.Compare(a.Message, b.Message))
		})
		result.Evaluated, result.Resources = result.Evaluated && item.Evaluated, append(result.Resources, item)
	}
	result.Evaluated = result.Evaluated && len(result.NotEvaluated) == 0 && ctx.Err() == nil
	return result
}
func verAtLeast(version string, minor, patch int) bool {
	p := strings.Split(version, ".")
	if version == compat.DefaultVersion || len(p) != 3 {
		return version == compat.DefaultVersion
	}
	maj, e0 := strconv.Atoi(p[0])
	m, e1 := strconv.Atoi(p[1])
	pt, e2 := strconv.Atoi(p[2])
	return e0 == nil && e1 == nil && e2 == nil && (maj > 3 || maj == 3 && (m > minor || m == minor && pt >= patch))
}
func versionFeatures(v string) (f semanticFeature) {
	if v == compat.DefaultVersion {
		return argumentValueFrom | templateEmptyArguments | argumentConfigMap | dagOmitted | workflowParametersJSON | externalExit
	}
	each([][3]int{{int(argumentValueFrom), 2, 0}, {int(templateEmptyArguments), 2, 4}, {int(argumentConfigMap), 2, 5}, {int(dagOmitted), 3, 9}, {int(workflowParametersJSON), 4, 2}, {int(externalExit), 4, 6}, {int(argumentOverwritesDefault), 4, 10}}, func(r [3]int) { doIf(verAtLeast(v, r[1], r[2]), func() { f |= semanticFeature(r[0]) }) })
	doIf(verAtLeast(v, 5, 5) || strings.HasPrefix(v, "3.4.") && verAtLeast(v, 4, 17), func() { f |= argumentValueFromRestriction })
	doIf(verAtLeast(v, 7, 16) && !slices.Contains(strings.Fields("4.0.0 4.0.1 4.0.2 4.0.3 4.0.4 4.0.5 4.0.6"), v), func() { f |= absentOutputMarker })
	return f
}
func wfFeat(v string, feat semanticFeature) bool {
	f, ok := featureIndex()[v]
	return pick(ok, f, versionFeatures(v))&feat != 0
}
func argumentValueDecision(argument any, version string, tmplVal bool) (string, bool, []string) {
	name, from := qstr(argument, "name"), qm(argument, "valueFrom")
	if from != nil && wfFeat(version, argumentValueFromRestriction) && (!argVal(from, "configMapKeyRef", "supplied") && qstr(from, "event") == "" || slices.ContainsFunc(strings.Fields("path jsonPath parameter expression"), func(f string) bool { return qstr(from, f) != "" })) {
		return "argument parameter " + name + " has a valueFrom form that is not allowed", true, []string{"argument-value-from-restriction"}
	}
	if tmplVal && wfFeat(version, templateEmptyArguments) || qm(argument, "value") != nil || from != nil && wfFeat(version, argumentValueFrom) {
		return "", false, nil
	}
	var rules []string
	addIf(&rules, from != nil, "argument-value-from")
	addIf(&rules, tmplVal, "template-empty-arguments")
	return "argument parameter " + name + " requires value or an allowed valueFrom", false, rules
}
func missingArguments(version string, callee any, arguments ...any) (missing []missingArgument) {
	for _, k := range argKinds {
		selected := map[string]any{}
		for _, args := range arguments {
			vals, _ := qm(args, k).([]any)
			each(vals, func(a any) { n := qstr(a, "name"); putIf(selected, n, a, selected[n] == nil) })
		}
		inputs, _ := qm(callee, "inputs", k).([]any)
		for _, in := range inputs {
			if name, arg, supplied := qstr(in, "name"), any(nil), false; name != "" {
				arg, supplied = selected[name]
				if k == "artifacts" && (argVal(arg, "from", "fromExpression") || argVal(arg, artifactSources...)) {
					continue
				}
				opt, rules := qm(in, "optional") == true || argVal(in, artifactSources...), []string{}
				if k == "parameters" {
					val := qm(arg, "value")
					opt = argVal(in, "default", "value", "valueFrom")
					if lit, _ := val.(string); wfFeat(version, absentOutputMarker) && lit == "__argo-internal.absent-optional-output__" {
						rules = append(rules, "absent-output-marker")
					} else if val != nil {
						opt = true
					} else if supplied {
						doIf(wfFeat(version, argumentOverwritesDefault), func() { addIf(&rules, opt, "argument-overwrites-default"); opt = false })
						if qm(arg, "valueFrom", "configMapKeyRef") != nil {
							if wfFeat(version, argumentConfigMap) {
								opt = true
							} else {
								rules = append(rules, "argument-configmap")
							}
						}
					}
				}
				addIf(&missing, !opt, missingArgument{k + "." + name, rules})
			}
		}
	}
	return missing
}
func scanWhile(s string, i int, pred func(byte) bool) int {
	for ; i < len(s) && pred(s[i]); i++ {
	}
	return i
}
func parseDepends(text string) (occs []dependsOccurrence, err error) {
	defer acatch(&err)
	off := 0
	space := func() { off = scanWhile(text, off, func(c byte) bool { return unicode.IsSpace(rune(c)) }) }
	take := func(tok string) bool {
		space()
		ok := strings.HasPrefix(text[off:], tok)
		doIf(ok, func() { off += len(tok) })
		return ok
	}
	var atom, expr func()
	chain := func(op string, sub func()) {
		for sub(); take(op); sub() {
		}
	}
	expr = func() { chain("||", func() { chain("&&", atom) }) }
	atom = func() {
		if take("!") {
			atom()
		} else if take("(") {
			expr()
			areqf(take(")"), "missing closing parenthesis")
		} else {
			space()
			start := off
			off = scanWhile(text, off, idByte)
			areqf(start != off, "expected task name")
			occ := dependsOccurrence{name: text[start:off], span: source.Span{Start: start, End: off}}
			if take(".") {
				start, off = off, scanWhile(text, off, func(c byte) bool { return unicode.IsLetter(rune(c)) })
				occ.result = text[start:off]
				areqf(slices.Contains(strings.Fields("Succeeded Failed Errored Skipped Omitted Daemoned AnySucceeded AllFailed"), occ.result), "unknown task result %q", occ.result)
			}
			occs = append(occs, occ)
		}
	}
	expr()
	space()
	areqf(off == len(text), "unexpected depends token")
	return occs, nil
}
func quoted(text string, start int) (string, int, bool) {
	q, v := text[start], strings.Builder{}
	for i := start + 1; i < len(text); i++ {
		if text[i] == q {
			return v.String(), i + 1, true
		}
		if text[i] == '\\' {
			if i++; i >= len(text) || text[i] != '\\' && text[i] != '\'' && text[i] != '"' {
				return "", min(i+1, len(text)), false
			}
		}
		v.WriteByte(text[i])
	}
	return "", len(text), false
}
func memberReferences(text string) (refs []memberReference) {
	ws := func(c byte) bool { return c == ' ' || c == '\t' }
	for i := 0; i < len(text); {
		if text[i] == '\'' || text[i] == '"' {
			_, i, _ = quoted(text, i)
		} else if !idByte(text[i]) {
			i++
		} else {
			start := i
			i = scanWhile(text, i, idByte)
			ref := memberReference{parts: []string{text[start:i]}, spans: []source.Span{{Start: start, End: i}}, dots: []int{-1}}
			for i = scanWhile(text, i, ws); i < len(text); i = scanWhile(text, i, ws) {
				if text[i] == '.' {
					dot, s := i, i+1
					if i = scanWhile(text, s, idByte); s == i {
						break
					}
					ref.parts, ref.spans, ref.dots = append(ref.parts, text[s:i]), append(ref.spans, source.Span{Start: s, End: i}), append(ref.dots, dot)
				} else if text[i] == '[' {
					inS := i + 1
					if i = scanWhile(text, inS, func(c byte) bool { return c == ' ' }); i < len(text) && (text[i] == '\'' || text[i] == '"') {
						qs := i
						val, next, ok := quoted(text, i)
						if i = scanWhile(text, next, func(c byte) bool { return c == ' ' }); ok && i < len(text) && text[i] == ']' {
							i, ref.parts, ref.spans, ref.dots = i+1, append(ref.parts, val), append(ref.spans, source.Span{Start: qs + 1, End: next - 1}), append(ref.dots, -1)
							continue
						}
					}
					ref.dynamic = true
					for depth := 1; i < len(text) && depth > 0; i++ {
						depth += pick(text[i] == '[', 1, pick(text[i] == ']', -1, 0))
					}
					ref.computed, ref.parts, ref.spans, ref.dots = append(ref.computed, source.Span{Start: inS, End: max(inS, i-1)}), append(ref.parts, "*"), append(ref.spans, source.Span{}), append(ref.dots, -1)
				} else {
					break
				}
			}
			refs = append(refs, ref)
			for _, in := range ref.computed {
				for _, n := range memberReferences(text[in.Start:in.End]) {
					for j := range n.spans {
						n.spans[j].Start, n.spans[j].End = n.spans[j].Start+in.Start, n.spans[j].End+in.Start
						setIf(&n.dots[j], n.dots[j] >= 0, n.dots[j]+in.Start)
					}
					refs = append(refs, n)
				}
			}
		}
	}
	return refs
}
func expressionTokens(ctx context.Context, text string) (tokens []lexer.Token, err error) {
	defer acatch(&err)
	areqf(len(text) <= 1024*1024, "expression scalar exceeds 1 MiB")
	areqf(!slices.ContainsFunc(strings.Split(text, "\n"), func(s string) bool { return len(s) > 8192 }), "expression line exceeds 8 KiB")
	acheck(ctx.Err())
	tokens, stack := amust(lexer.Lex(file.NewSource(text))), [][2]int{{}}
	for _, tok := range tokens {
		acheck(ctx.Err())
		at := len(stack) - 1
		switch {
		case tok.Is(lexer.Bracket, "(", "[", "{"):
			stack = append(stack, [2]int{})
			areqf(len(stack)-1 <= 256, "expression syntax depth exceeds 256")
		case tok.Is(lexer.Bracket, ")", "]", "}"):
			setIf(&stack, len(stack) > 1, stack[:at])
		case tok.Is(lexer.Operator, ","):
			stack[at] = [2]int{}
		case tok.Is(lexer.Operator, "let", "**", "^", "?"):
			stack[at][0], stack[at][1] = stack[at][0]+1, 0
		case tok.Is(lexer.Operator, "!", "not", "+", "-"):
			stack[at][1]++
		default:
			stack[at][1] = 0
		}
		rec := 0
		each(stack, func(lv [2]int) { rec += lv[0] + lv[1] })
		areqf(rec <= 256, "expression syntax depth exceeds 256")
	}
	return tokens, ctx.Err()
}
func expressionReferences(ctx context.Context, text string) (refs []memberReference, err error) {
	defer acatch(&err)
	tokens, tree := amust(expressionTokens(ctx, text)), amust(parser.Parse(text))
	acheck(ctx.Err())
	offsets, dots := make([]int, 0, len(text)+1), map[int]int{}
	for at := range text {
		offsets = append(offsets, at)
	}
	offsets = append(offsets, len(text))
	for i, tok := range tokens {
		doIf(i > 0 && tokens[i-1].Is(lexer.Operator, ".", "?."), func() { dots[tok.From] = offsets[tokens[i-1].From] })
	}
	type frame struct {
		node   ast.Node
		depth  int
		bind   string
		unbind bool
	}
	nodes, shadowed, bindings, consumed, stack := []ast.Node{}, map[ast.Node]bool{}, map[string]int{}, map[ast.Node]bool{}, []frame{{node: tree.Node}}
	for len(stack) > 0 {
		acheck(ctx.Err())
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if f.bind != "" {
			bindings[f.bind] += pick(f.unbind, -1, 1)
		} else if f.node != nil {
			areqf(f.depth <= 256, "expression syntax depth exceeds 256")
			nodes = append(nodes, f.node)
			push := func(items ...ast.Node) {
				for i := len(items) - 1; i >= 0; i-- {
					stack = append(stack, frame{node: items[i], depth: f.depth + 1})
				}
			}
			mark := func(n ast.Node, kids ...ast.Node) { consumed[n] = true; push(kids...) }
			switch n := f.node.(type) {
			case *ast.IdentifierNode:
				putIf[ast.Node](shadowed, n, true, bindings[n.Value] > 0)
			case *ast.UnaryNode:
				push(n.Node)
			case *ast.ClosureNode:
				push(n.Node)
			case *ast.BinaryNode:
				push(n.Left, n.Right)
			case *ast.ChainNode:
				mark(n.Node, n.Node)
			case *ast.MemberNode:
				mark(n.Node, n.Node, n.Property)
			case *ast.SliceNode:
				push(n.Node, n.From, n.To)
			case *ast.CallNode:
				push(n.Arguments...)
				push(n.Callee)
			case *ast.BuiltinNode:
				push(n.Arguments...)
			case *ast.VariableDeclaratorNode:
				stack = append(stack, frame{bind: n.Name, unbind: true}, frame{node: n.Expr, depth: f.depth + 1}, frame{bind: n.Name}, frame{node: n.Value, depth: f.depth + 1})
			case *ast.ConditionalNode:
				push(n.Cond, n.Exp1, n.Exp2)
			case *ast.ArrayNode:
				push(n.Nodes...)
			case *ast.MapNode:
				push(n.Pairs...)
			case *ast.PairNode:
				push(n.Key, n.Value)
			}
		}
	}
	var chain func(ast.Node) (memberReference, bool)
	chain = func(node ast.Node) (memberReference, bool) {
		switch n := node.(type) {
		case *ast.IdentifierNode:
			l := n.Location()
			return memberReference{parts: []string{n.Value}, spans: []source.Span{{Start: offsets[l.From], End: offsets[l.To]}}, dots: []int{-1}}, !shadowed[node]
		case *ast.ChainNode:
			return chain(n.Node)
		case *ast.MemberNode:
			ref, ok := chain(n.Node)
			if !ok {
				return ref, false
			}
			name, loc, dot := "*", source.Span{}, -1
			if prop, ok := n.Property.(*ast.StringNode); ok {
				pl := prop.Location()
				name, loc = prop.Value, source.Span{Start: offsets[pl.From], End: offsets[pl.To]}
				if raw := text[loc.Start:loc.End]; len(raw) >= 2 && (raw[0] == '\'' || raw[0] == '"' || raw[0] == '`') {
					loc.Start, loc.End = loc.Start+1, loc.End-1
				} else {
					at, has := dots[pl.From]
					setIf(&dot, has, at)
				}
			}
			ref.dynamic, ref.parts, ref.spans, ref.dots = ref.dynamic || name == "*", append(ref.parts, name), append(ref.spans, loc), append(ref.dots, dot)
			return ref, true
		}
		return memberReference{}, false
	}
	for _, n := range nodes {
		acheck(ctx.Err())
		if !consumed[n] {
			r, ok := chain(n)
			addIf(&refs, ok, r)
		}
	}
	return refs, nil
}
func eachTemplateTag(text string, fn func(string, int, bool) bool) bool {
	for off := 0; off < len(text); {
		a := strings.Index(text[off:], "{{")
		if a < 0 {
			return true
		}
		a += off + 2
		end := strings.Index(text[a:], "}}")
		expr := a < len(text) && text[a] == '='
		if end < 0 || !fn(text[a+pick(expr, 1, 0):a+end], a+pick(expr, 1, 0), expr) {
			return end >= 0
		}
		off = a + end + 2
	}
	return true
}
func scalarReferences(ctx context.Context, text string) (refs []memberReference, err error) {
	eachTemplateTag(text, func(sub string, _ int, expr bool) bool {
		if !expr {
			refs = append(refs, memberReferences(strings.TrimSpace(sub))...)
			return true
		}
		parsed, e := expressionReferences(ctx, sub)
		setIf(&err, e != nil, fmt.Errorf("invalid expression: %w", e))
		addIf(&refs, e == nil, parsed...)
		return e == nil
	})
	return refs, err
}
func namedInputs(n workflowValue, k string) map[string]bool {
	res := map[string]bool{}
	each(wm(n, k).Elements(), func(i workflowValue) { s := wstr(i, "name"); putIf(res, s, true, s != "") })
	return res
}
func analyzeLocal(ctx context.Context, snapshot source.Snapshot, sourceRoot yamlview.Node, value any, shared map[source.Span]bool, kind, version string) (diags []Diagnostic, err error) {
	defer acatch(&err)
	diags = []Diagnostic{}
	astop(schemaOnly(kind))
	worktrace.Inc(ctx, worktrace.DomainPasses, worktrace.DomainLocalPasses, worktrace.DomainResources)
	omittedAvail, paramJSON, tmplKind, root := wfFeat(version, dagOmitted), wfFeat(version, workflowParametersJSON), isTmpl(kind), workflowValue{value, sourceRoot, "exact", true, shared}
	spec, _ := specOf(root, kind)
	templates, byName, specArgs := wm(spec, "templates").Elements(), map[string][]workflowValue{}, wm(spec, "arguments")
	inherited, wfParams := wm(spec, "workflowTemplateRef").present, namedInputs(specArgs, "parameters")
	params, _ := wm(specArgs, "parameters").value.([]any)
	aggAvail, refErr := len(params) > 0, error(nil)
	emit := func(cond bool, node workflowValue, refDiag bool, code, msg string, rules ...string) {
		doIf(cond, func() {
			sev := pick(code == "WF_DYNAMIC_REFERENCE", "Information", pick(code == "WF_REFERENCE_INCOMPLETE", "Warning", "Error"))
			if refDiag {
				loc := nodeLoc(snapshot, node.node)
				diags = append(diags, newDiag(loc.URI, loc.Range, code, sev, msg, version, pick(node.origin == "derived" || sharedAt(shared, node.Span()), "derived", "ambiguous"), rules...))
			} else if r, ok := spanRange(snapshot, node.Span()); ok {
				diags = append(diags, newDiag(string(snapshot.URI()), r, code, sev, msg, version, node.origin, rules...))
			}
		})
	}
	checkDup := func(seen map[string]bool, node workflowValue, label string) bool {
		name := wStr(node)
		emit(name != "" && seen[name], node, false, "WF_DUPLICATE_SYMBOL", "duplicate "+label+" "+name)
		ok := name != "" && !seen[name]
		putIf(seen, name, true, ok)
		return ok
	}
	dupNames := func(seq workflowValue, label string) {
		seen := map[string]bool{}
		each(seq.Elements(), func(i workflowValue) { checkDup(seen, wm(i, "name"), label) })
	}
	emit(inherited && len(templates) > 0, wm(spec, "templates"), false, "WF_TEMPLATE_REF_TEMPLATES", "local templates cannot be combined with workflowTemplateRef")
	seenTemplates := map[string]bool{}
	for _, tmpl := range templates {
		acheck(ctx.Err())
		node := wm(tmpl, "name")
		checkDup(seenTemplates, node, "local template")
		pushMap(byName, wStr(node), tmpl, wStr(node) != "")
		each(ioKinds[:], func(p [2]string) { dupNames(wm(tmpl, p[0], p[1]), "parameter or artifact") })
	}
	each(wm(specArgs, "parameters").Elements(), func(arg workflowValue) {
		msg, atFrom, rules := argumentValueDecision(arg.value, version, tmplKind)
		emit(msg != "", wm(arg, pick(atFrom, "valueFrom", "name")), false, "WF_ARGUMENT_VALUE_INVALID", msg, rules...)
	})
	each(argKinds[:], func(k string) { dupNames(wm(specArgs, k), "parameter or artifact") })
	checkCall := func(ref, args workflowValue, checkMissing bool, rules ...string) {
		switch name := wStr(ref); {
		case name == "":
		case strings.Contains(name, "{{"):
			emit(true, ref, false, "WF_DYNAMIC_REFERENCE", "dynamic template reference is not statically resolved")
		case len(byName[name]) == 0:
			emit(true, ref, false, "WF_LOCAL_TEMPLATE_MISSING", "local template does not exist: "+name, rules...)
		case checkMissing:
			each(argKinds[:], func(k string) { dupNames(wm(args, k), "parameter or artifact") })
			if cs := byName[name]; len(cs) == 1 {
				each(missingArguments(version, cs[0].value, args.value), func(m missingArgument) {
					emit(true, ref, false, "WF_ARGUMENT_MISSING", "required input "+m.name+" was not supplied", append(slices.Clone(rules), m.ruleIDs...)...)
				})
			}
		}
	}
	if !inherited {
		checkCall(wm(spec, "entrypoint"), specArgs, !tmplKind)
		checkCall(wm(spec, "onExit"), specArgs, true)
	} else if !wfFeat(version, externalExit) {
		checkCall(wm(spec, "onExit"), specArgs, true, "external-exit")
	}
	eachSpecCall(spec, func(c workflowValue, _ bool) {
		doIf(wm(c, "templateRef").Kind() == yamlview.Empty, func() { checkCall(wm(c, "template"), wm(c, "arguments"), true) })
	})
	checkWFP := func(node workflowValue, p []string) {
		if len(p) >= 2 && p[0] == "workflow" && p[1] == "parameters" && !inherited && !(paramJSON && tmplKind) {
			plain, name := len(p) == 2, p[min(2, len(p)-1)]
			emit(pick(plain, !aggAvail, !wfParams[name] && !(name == "json" && paramJSON && aggAvail)), node, true, "WF_REFERENCE_SCOPE", pick(plain, "workflow parameters aggregate is not available", "workflow parameter is not declared: "+name), pick(!paramJSON && (tmplKind || !plain && name == "json" && aggAvail), []string{"workflow-parameters-json"}, nil)...)
		}
	}
	for _, tmpl := range templates {
		acheck(ctx.Err())
		checkCall(wm(tmpl, "onExit"), workflowValue{}, false)
		stepNames, tasks, seenTasks, taskNames, depMode, order := map[string]bool{}, dagTasks(tmpl), map[string]bool{}, map[string][]workflowValue{}, false, []string{}
		eachStep(tmpl, func(s workflowValue) { checkDup(stepNames, wm(s, "name"), "parallel step") })
		for _, task := range tasks {
			depMode = depMode || wstr(task, "depends") != ""
			node := wm(task, "name")
			addIf(&order, checkDup(seenTasks, node, "DAG task"), wStr(node))
			pushMap(taskNames, wStr(node), task, wStr(node) != "")
		}
		edges, taskRefs := map[string][]string{}, make([][]string, len(tasks))
		for i, task := range tasks {
			name, deps, depends, refs := wstr(task, "name"), wm(task, "dependencies"), wm(task, "depends"), []string(nil)
			if depMode {
				dv, _ := deps.value.([]any)
				emit(len(dv) > 0, deps, false, "WF_DEPENDENCY_MODE_CONFLICT", "DAG cannot combine nonempty depends with dependencies")
				emit(wm(task, "continueOn").value != nil, wm(task, "continueOn"), false, "WF_DEPENDENCY_MODE_CONFLICT", "DAG cannot combine nonempty depends with continueOn")
			}
			each(deps.Elements(), func(dep workflowValue) {
				dn := wStr(dep)
				addIf(&refs, dn != "", dn)
				emit(dn != "" && len(taskNames[dn]) == 0, dep, false, "WF_DEPENDENCY_MISSING", "DAG task does not exist: "+dn)
			})
			if dt := wStr(depends); dt != "" {
				if strings.Contains(dt, "{{") {
					emit(true, depends, false, "WF_DYNAMIC_REFERENCE", "dynamic depends is not statically resolved")
				} else if parsed, e := parseDepends(dt); e != nil {
					emit(true, depends, false, "WF_DEPENDS_SYNTAX", e.Error())
				} else {
					loopRep, omitRep := map[string]bool{}, false
					for _, occ := range parsed {
						refs = append(refs, occ.name)
						producers := taskNames[occ.name]
						emit(len(producers) == 0, depends, false, "WF_DEPENDENCY_MISSING", "DAG task does not exist: "+occ.name)
						emit(occ.result == "Omitted" && !omittedAvail && !omitRep, depends, false, "WF_DEPENDS_SYNTAX", `task result "Omitted" is not available before 3.3.9`, "dag-omitted")
						omitRep = omitRep || occ.result == "Omitted" && !omittedAvail
						if (occ.result == "AnySucceeded" || occ.result == "AllFailed") && len(producers) == 1 && !loopRep[occ.name] {
							items, _ := wm(producers[0], "withItems").value.([]any)
							noLoop := len(items) == 0 && wstr(producers[0], "withParam") == "" && wm(producers[0], "withSequence").value == nil
							emit(noLoop, depends, false, "WF_DEPENDENCY_LOOP_REQUIRED", "DAG task "+occ.name+" must declare a loop for an items result")
							putIf(loopRep, occ.name, true, noLoop)
						}
					}
				}
			}
			taskRefs[i], edges[name] = refs, append(edges[name], refs...)
		}
		colors, stack, reported := map[string]int{}, []string{}, false
		var visit func(string)
		visit = func(name string) {
			if ctx.Err() == nil && colors[name] != 2 && len(taskNames[name]) > 0 {
				if colors[name] == 1 {
					emit(!reported, wm(taskNames[name][0], "name"), false, "WF_DAG_CYCLE", "DAG dependency cycle: "+strings.Join(append(slices.Clone(stack), name), " -> "))
					reported = true
				} else {
					colors[name], stack = 1, append(stack, name)
					each(edges[name], visit)
					stack, colors[name] = stack[:len(stack)-1], 2
				}
			}
		}
		each(order, visit)
		in := wm(tmpl, "inputs")
		inByKind := map[string]map[string]bool{"parameters": namedInputs(in, "parameters"), "artifacts": namedInputs(in, "artifacts")}
		var scan func(workflowValue, map[string][]workflowValue, map[string][]workflowValue)
		scan = func(node workflowValue, visTasks, visSteps map[string][]workflowValue) {
			if refErr != nil || ctx.Err() != nil {
				setIf(&refErr, refErr == nil, ctx.Err())
			} else if node.Kind() == yamlview.Scalar {
				if refs, e := scalarReferences(ctx, wStr(node)); e != nil {
					refErr = e
					emit(ctx.Err() == nil, node, true, "WF_REFERENCE_INCOMPLETE", "Reference analysis incomplete: "+e.Error())
				} else {
					for _, ref := range refs {
						p := ref.parts
						if ref.dynamic {
							emit(slices.Contains(strings.Fields("inputs workflow tasks steps"), p[0]), node, true, "WF_DYNAMIC_REFERENCE", "dynamic member access is not statically resolved")
						} else if p[0] == "inputs" {
							emit(len(p) >= 3 && inByKind[p[1]] != nil && !inByKind[p[1]][p[2]], node, true, "WF_REFERENCE_SCOPE", "input is not declared: "+strings.Join(p[:min(3, len(p))], "."))
						} else if p[0] == "workflow" {
							checkWFP(node, p)
						} else if (p[0] == "tasks" || p[0] == "steps") && len(p) >= 3 {
							if calls, ok := pick(p[0] == "steps", visSteps, visTasks)[p[1]]; !ok {
								emit(true, node, true, "WF_REFERENCE_SCOPE", p[0]+"."+p[1]+" is not visible in this context")
							} else if len(calls) == 1 && p[2] == "outputs" && len(p) >= 4 && !wm(calls[0], "templateRef").present {
								if name := wstr(calls[0], "template"); !strings.Contains(name, "{{") && len(byName[name]) == 1 {
									callee, outK := byName[name][0], p[3]
									emit(outK == "result" && !wm(callee, "container").present && !wm(callee, "script").present && !wm(callee, "http").present, node, true, "WF_OUTPUT_MISSING", "callee does not expose outputs.result")
									emit(len(p) >= 5 && (outK == "parameters" || outK == "artifacts") && !namedInputs(wm(callee, "outputs"), outK)[p[4]], node, true, "WF_OUTPUT_MISSING", "callee does not declare output "+outK+"."+p[min(4, len(p)-1)])
								}
							}
						}
					}
				}
			} else {
				keyNodes := map[string]yamlview.Node{}
				doIf(node.origin == "exact", func() { each(node.node.Members(), func(m yamlview.Member) { keyNodes[stringValue(m.Key)] = m.Key }) })
				for _, m := range node.Members() {
					key := workflowValue{m.Name, node.node, "derived", true, node.shared}
					d, ok := keyNodes[m.Name]
					set2(&key.node, &key.origin, ok, d, "exact")
					refs, e := scalarReferences(ctx, m.Name)
					if e != nil {
						refErr = e
						return
					}
					each(refs, func(r memberReference) { doIf(!r.dynamic, func() { checkWFP(key, r.parts) }) })
					scan(m.Value, visTasks, visSteps)
				}
				each(node.Elements(), func(c workflowValue) { scan(c, visTasks, visSteps) })
			}
		}
		for i, task := range tasks {
			vis, seen := map[string][]workflowValue{}, map[string]bool{}
			var add func(string, bool)
			add = func(name string, unc bool) {
				calls := taskNames[name]
				unc = unc || len(calls) != 1
				if prev, ok := seen[name]; ctx.Err() == nil && (!ok || prev && !unc) {
					seen[name] = unc
					putIf(vis, name, pick(unc, []workflowValue{}, calls), len(calls) > 0)
					each(edges[name], func(dep string) { add(dep, unc) })
				}
			}
			each(taskRefs[i], func(dep string) { add(dep, false) })
			scan(task, vis, nil)
		}
		visSteps, allSteps := map[string][]workflowValue{}, map[string][]workflowValue{}
		each(wm(tmpl, "steps").Elements(), func(g workflowValue) {
			each(g.Elements(), func(s workflowValue) { scan(s, nil, visSteps) })
			each(g.Elements(), func(s workflowValue) {
				n := wstr(s, "name")
				pushMap(visSteps, n, s, n != "")
				pushMap(allSteps, n, s, n != "")
			})
		})
		each(tmpl.Members(), func(m workflowMemberValue) {
			do3(m.Name != "dag" && m.Name != "steps", scan, m.Value, pick(m.Name == "outputs", taskNames, nil), pick(m.Name == "outputs", allSteps, nil))
		})
	}
	return diags, cmp.Or(refErr, ctx.Err())
}
func (q *externalQuery) suggestMembers(callee resource, t yamlview.Node, tmplIdx int, sec, kind string) {
	eachMap(callee.declarations, func(k renameKey, c int) { putIf(q.names, k.name, c, k.owner == tmplIdx && k.kind == sec+"."+kind) })
	for _, item := range mn(t, sec, kind).Elements() {
		n := member(item, "name")
		_, _, exact := exactName(n)
		if s := stringValue(n); s != "" {
			q.origins[s], q.inexact[s] = extOrig(callee), q.inexact[s] || !exact || sharedAt(callee.shared, n.Span())
		}
	}
}
func refCluster(ref workflowValue) (bool, bool) {
	v := wm(ref, "clusterScope")
	b, ok := v.value.(bool)
	return pick(v.present, b, false), !v.present || ok
}
func candidateIdentity(caller resource, ref workflowValue) (externalIdentity, bool) {
	cluster, ok := refCluster(ref)
	if !ok || !cluster && caller.namespace == "" {
		return externalIdentity{}, false
	}
	return externalIdentity{caller.document.Target.ID, pick(cluster, "ClusterWorkflowTemplate", "WorkflowTemplate"), pick(cluster, "", caller.namespace), wstr(ref, "name")}, true
}
func externalCalls(caller resource, visit func(workflowValue, workflowValue, bool)) {
	doIf(wm(caller.semanticSpec, "workflowTemplateRef").present, func() { visit(wm(caller.semanticSpec, "workflowTemplateRef"), caller.semanticSpec, true) })
	eachSpecCall(caller.semanticSpec, func(call workflowValue, _ bool) {
		doIf(wm(call, "templateRef").present, func() { visit(wm(call, "templateRef"), call, false) })
	})
}
func matchingTemplates(r resource, name string) (out []workflowValue) {
	each(wm(r.semanticSpec, "templates").Elements(), func(t workflowValue) { addIf(&out, wstr(t, "name") == name, t) })
	return out
}
func markProgress(progress map[source.URI]ExternalCompletion, uri source.URI, span source.Span, completed bool) {
	res := progress[uri].Resources
	doIf(res == nil, func() { res = map[source.Span]bool{} })
	res[span] = true
	progress[uri] = ExternalCompletion{Resources: res, Completed: completed}
}
func externalResources(ctx context.Context, w workspace.Workspace, readOnly bool) (resources []resource, complete map[string]bool, progress map[source.URI]ExternalCompletion, remaining map[source.URI]int) {
	defer acatch(nil)
	progress, remaining, resources, complete = map[source.URI]ExternalCompletion{}, map[source.URI]int{}, []resource{}, map[string]bool{}
	each(w.Documents, func(d workspace.Document) { complete[d.Target.ID] = !w.IncompleteScopes[d.Target.ID] })
	for _, d := range w.Documents {
		view, err := parseView(ctx, d.Snapshot)
		astop(ctx.Err() != nil)
		if err != nil {
			complete[d.Target.ID] = false
		} else {
			for _, doc := range view.Documents() {
				astop(ctx.Err() != nil)
				root, proj, pErr := doc.Root(), any(nil), error(nil)
				doIf(doc.Complete(), func() { proj, pErr = project(ctx, d.Snapshot, doc, d.Target.Version) })
				if !doc.Complete() || pErr != nil {
					complete[d.Target.ID] = false
					continue
				}
				_, k, ok := ownedMeta(proj)
				if !ok {
					continue
				}
				if schemaOnly(k) {
					markProgress(progress, d.Snapshot.URI(), root.Span(), false)
				} else {
					decls := map[renameKey]int(nil)
					doIf(readOnly, func() { decls = semanticDeclarations(proj, k) })
					shared := sharedOrigins(ctx, d.Snapshot, doc, d.Target.Version)
					sSpec, _ := specOf(workflowValue{proj, root, "exact", true, shared}, k)
					resources, remaining[d.Snapshot.URI()] = append(resources, resource{d, root, k, qstr(proj, "metadata", "name"), cmp.Or(qstr(proj, "metadata", "namespace"), w.Config.DefaultNamespace), decls, shared, sSpec}), remaining[d.Snapshot.URI()]+1
				}
			}
		}
	}
	each(w.Documents, func(d workspace.Document) {
		u := d.Snapshot.URI()
		progress[u] = ExternalCompletion{Resources: progress[u].Resources, Completed: remaining[u] == 0}
	})
	return
}
func workflowParameterSources(r resource, name string) (result []workflowParameterSource) {
	for i, param := range wm(r.semanticSpec, "arguments", "parameters").Elements() {
		if v := wm(param, "name"); wStr(v) == name {
			_, span, exact := exactName(qNode(v))
			result = append(result, workflowParameterSource{workflowParameterID{r.document.Snapshot.URI(), r.root.Span().Start, i}, spanLocation(r.document.Snapshot, span), exact && !sharedAt(r.shared, span)})
		}
	}
	return result
}
func DefinitionNeedsCallers(ctx context.Context, snapshot source.Snapshot, version string, position source.Position) bool {
	offset, err := snapshot.Offset(position)
	if b, bErr := collectLocalBindings(ctx, snapshot, version, offset, true); err == nil && bErr == nil && b != nil {
		return slices.ContainsFunc(slices.Collect(maps.Keys(b.queryPositions)), func(sp source.Span) bool {
			return offset >= sp.Start && offset <= sp.End && slices.ContainsFunc(slices.Collect(maps.Keys(b.queryPositions[sp])), func(k renameKey) bool { return k.kind == "workflow.parameters" })
		})
	}
	return false
}
func (p *inheritedParameterQuery) add(loc Location, sources []workflowParameterSource, incomplete bool) {
	use := p.uses[loc]
	doIf(use == nil, func() {
		use = &inheritedParameterUse{sources: map[workflowParameterID]workflowParameterSource{}}
		p.uses[loc] = use
	})
	each(sources, func(d workflowParameterSource) { use.sources[d.id] = d })
	use.incomplete = use.incomplete || incomplete
}
func parameterOccurrences(r resource, b *localRenameBindings, name string, bodyTemplates []workflowValue) (result []Location) {
	doIf(b != nil, func() {
		key := renameKey{-1, "workflow.parameters", name}
		for span, keys := range b.queryPositions {
			addIf(&result, keys[key] && !slices.ContainsFunc(b.declarations[key], func(d renameOccurrence) bool { return d.span == span }) && (bodyTemplates == nil || slices.ContainsFunc(bodyTemplates, func(t workflowValue) bool { return span.Start >= t.Span().Start && span.End <= t.Span().End })), spanLocation(r.document.Snapshot, span))
		}
	})
	return result
}
func (p *inheritedParameterQuery) resolve(ctx context.Context, q *externalQuery, caller resource, candidates []resource, complete bool, localFor func(resource) *localRenameBindings) {
	own := workflowParameterSources(caller, p.name)
	for _, loc := range parameterOccurrences(caller, localFor(caller), p.name, nil) {
		if !q.definitions || hasPos(loc, q.uri, q.position) {
			if len(own) > 0 {
				p.add(loc, own, false)
			} else if len(candidates) == 0 {
				p.add(loc, nil, true)
			} else {
				each(candidates, func(c resource) {
					srcs := workflowParameterSources(c, p.name)
					p.add(loc, srcs, !complete || len(candidates) != 1 || len(srcs) == 0 || wm(c.semanticSpec, "workflowTemplateRef").present)
				})
			}
		}
	}
	for _, callee := range candidates {
		for _, loc := range parameterOccurrences(callee, localFor(callee), p.name, inheritedValTemplates(ctx, caller, callee)) {
			if !q.definitions || hasPos(loc, q.uri, q.position) {
				cs := workflowParameterSources(callee, p.name)
				srcs := pick(len(own) > 0, own, cs)
				p.add(loc, cs, false)
				p.add(loc, srcs, !complete || len(candidates) != 1 || len(srcs) == 0 || wm(callee.semanticSpec, "workflowTemplateRef").present)
			}
		}
	}
}
func (p *inheritedParameterQuery) finish(q *externalQuery, bindings []externalBinding) []externalBinding {
	for loc, use := range p.uses {
		if q.definitions {
			eachMap(use.sources, func(_ workflowParameterID, d workflowParameterSource) {
				addIf(&q.candidates, d.exact && !p.localDefinitions[d.location], externalBinding{loc, d.location, loc})
			})
		} else if len(use.sources) != 1 || use.incomplete {
			q.omittedParameterUses[loc] = true
			q.block(loc)
		} else {
			for _, d := range use.sources {
				if !d.exact {
					q.omittedParameterUses[loc] = true
					q.block(loc)
				} else {
					bindings = append(bindings, externalBinding{loc, d.location, loc})
				}
			}
		}
	}
	return bindings
}
func inheritedValTemplates(ctx context.Context, caller, callee resource) []workflowValue {
	if wfFeat(caller.document.Target.Version, externalExit) {
		return wm(callee.semanticSpec, "templates").Elements()
	}
	return inheritedEntryTemplates(ctx, caller, callee)
}
func inheritedEntryTemplates(ctx context.Context, caller, callee resource) (result []workflowValue) {
	defer acatch(nil)
	byName, visited := map[string][]workflowValue{}, map[string]bool{}
	result = []workflowValue{}
	for _, t := range wm(callee.semanticSpec, "templates").Elements() {
		doIf(ctx.Err() != nil, func() { result = nil })
		astop(ctx.Err() != nil)
		byName[wstr(t, "name")] = append(byName[wstr(t, "name")], t)
	}
	var visit func(string)
	visit = func(name string) {
		doIf(ctx.Err() == nil && name != "" && !strings.Contains(name, "{{") && !visited[name] && len(byName[name]) == 1, func() {
			visited[name], result = true, append(result, byName[name][0])
			child := func(call workflowValue) { do1(!wm(call, "templateRef").present, visit, wstr(call, "template")) }
			each(dagTasks(byName[name][0]), child)
			eachStep(byName[name][0], child)
		})
	}
	visit(cmp.Or(wstr(caller.semanticSpec, "entrypoint"), wstr(callee.semanticSpec, "entrypoint")))
	return result
}
func inheritedParameterDiagnostics(ctx context.Context, caller, callee resource, emit func(bool, workflowValue, string, string, string, ...string)) {
	defer acatch(nil)
	astop(isTmpl(caller.kind) || wm(callee.semanticSpec, "workflowTemplateRef").present)
	known := namedInputs(wm(callee.semanticSpec, "arguments"), "parameters")
	maps.Copy(known, namedInputs(wm(caller.semanticSpec, "arguments"), "parameters"))
	cP, _ := wm(caller.semanticSpec, "arguments", "parameters").value.([]any)
	bP, _ := wm(callee.semanticSpec, "arguments", "parameters").value.([]any)
	agg, ref, rep, entryReach := len(cP) > 0 || len(bP) > 0, wm(caller.semanticSpec, "workflowTemplateRef", "name"), map[string]bool{}, map[source.Span]bool{}
	each(inheritedEntryTemplates(ctx, caller, callee), func(t workflowValue) { entryReach[t.Span()] = true })
	for _, tmpl := range inheritedValTemplates(ctx, caller, callee) {
		tName := wstr(tmpl, "name")
		check := func(text string) {
			if refs, e := scalarReferences(ctx, text); e == nil {
				for _, r := range refs {
					p, plain := r.parts, len(r.parts) == 2
					if !(r.dynamic || len(p) < 2 || p[0] != "workflow" || p[1] != "parameters" || plain && agg || !plain && (p[2] == "json" && wfFeat(caller.document.Target.Version, workflowParametersJSON) && agg || known[p[2]])) {
						name := pick(plain, "workflow.parameters", p[min(2, len(p)-1)])
						if key := tName + "\x00" + name; !rep[key] {
							rep[key] = true
							rules := []string(nil)
							addIf(&rules, !entryReach[tmpl.Span()] && wfFeat(caller.document.Target.Version, externalExit), "external-exit")
							addIf(&rules, !plain && p[2] == "json" && agg && !wfFeat(caller.document.Target.Version, workflowParametersJSON), "workflow-parameters-json")
							emit(true, ref, "WF_REFERENCE_SCOPE", "Error", pick(plain, fmt.Sprintf("workflow parameters aggregate is not available for template %s in workflowTemplateRef %s", tName, wStr(ref)), fmt.Sprintf("workflow parameter %s is not declared for template %s in workflowTemplateRef %s", name, tName, wStr(ref))), rules...)
						}
					}
				}
			}
		}
		var scan func(workflowValue)
		scan = func(v workflowValue) {
			doIf(ctx.Err() == nil, func() {
				do1(v.Kind() == yamlview.Scalar, check, wStr(v))
				each(v.Members(), func(m workflowMemberValue) { check(m.Name); scan(m.Value) })
				each(v.Elements(), scan)
			})
		}
		scan(tmpl)
	}
}
func externalExitQueries(ctx context.Context, query *externalQuery, caller resource, candidates []resource, bind func(bool, yamlview.Node, resource, yamlview.Node)) {
	defer acatch(nil)
	astop(query == nil || !query.definitions && !query.references || !wfFeat(caller.document.Target.Version, externalExit) || query.definitions && !query.hasPos(caller.document.Snapshot, caller.root))
	exit, sel := wm(caller.semanticSpec, "onExit"), func(v workflowValue) bool {
		return v.origin == "exact" && query.hasPos(caller.document.Snapshot, v.node)
	}
	exitSel := exit.present && sel(exit)
	type argEntry struct {
		value workflowValue
		kind  string
	}
	arguments := []argEntry(nil)
	for _, k := range argKinds {
		each(wm(caller.semanticSpec, "arguments", k).Elements(), func(item workflowValue) {
			v := wm(item, "name")
			addIf(&arguments, !query.definitions || sel(v), argEntry{v, k})
		})
	}
	astop(query.definitions && !exitSel && len(arguments) == 0)
	for _, callee := range candidates {
		if name := cmp.Or(wStr(exit), wstr(callee.semanticSpec, "onExit")); ctx.Err() == nil && name != "" && !strings.Contains(name, "{{") {
			ts := matchingTemplates(callee, name)
			uniq := len(candidates) == 1 && len(ts) == 1
			do1(!query.definitions && exit.present && len(ts) > 0 && !uniq, query.block, nodeLoc(caller.document.Snapshot, exit.node))
			for _, t := range ts {
				bind(query.definitions && exitSel || !query.definitions && uniq && exit.present, qNode(exit), callee, qNode(wm(t, "name")))
				inNames := map[string]map[string][]workflowValue{"parameters": {}, "artifacts": {}}
				for _, k := range argKinds {
					each(wm(t, "inputs", k).Elements(), func(in workflowValue) { v := wm(in, "name"); pushMap(inNames[k], wStr(v), v, true) })
				}
				for _, arg := range arguments {
					if aname := wStr(arg.value); aname != "" {
						if ins := inNames[arg.kind][aname]; !query.definitions && len(ins) > 0 && (!uniq || len(ins) != 1) {
							query.block(nodeLoc(caller.document.Snapshot, arg.value.node))
						} else if query.definitions || uniq {
							each(ins, func(in workflowValue) { bind(true, qNode(arg.value), callee, qNode(in)) })
						}
					}
				}
			}
		}
	}
}
func external(ctx context.Context, w workspace.Workspace, query *externalQuery) ([]Diagnostic, []externalBinding, map[string]bool, map[source.URI]ExternalCompletion) {
	resources, complete, progress, remaining := externalResources(ctx, w, query != nil)
	return externalPrepared(ctx, w, query, resources, complete, progress, remaining, "")
}
func externalPrepared(ctx context.Context, w workspace.Workspace, query *externalQuery, resources []resource, complete map[string]bool, progress map[source.URI]ExternalCompletion, remaining map[source.URI]int, diagnosticURI source.URI) (diagnostics []Diagnostic, bindings []externalBinding, _ map[string]bool, _ map[source.URI]ExternalCompletion) {
	defer acatch(nil)
	worktrace.Inc(ctx, worktrace.DomainPasses, worktrace.DomainExternalPasses)
	type rPos struct {
		uri   source.URI
		start int
	}
	diagnostics, bindings, byID, localFacts, parameters := []Diagnostic{}, []externalBinding{}, make(map[externalIdentity][]resource, len(resources)), map[rPos]*localRenameBindings{}, (*inheritedParameterQuery)(nil)
	each(resources, func(c resource) { pushMap(byID, resID(c), c, true) })
	localFor := func(r resource) *localRenameBindings {
		if query == nil {
			return nil
		}
		key := rPos{r.document.Snapshot.URI(), r.root.Span().Start}
		b, ok := localFacts[key]
		doIf(!ok, func() {
			b, _ = collectLocalBindings(ctx, r.document.Snapshot, r.document.Target.Version, r.root.Span().Start, true)
			localFacts[key] = b
		})
		return b
	}
	if query != nil && (query.definitions || query.references) {
		query.omittedParameterUses = map[Location]bool{}
		for _, r := range resources {
			if b, s := localFor(r), r.document.Snapshot; string(s.URI()) == query.uri && b != nil {
				for span, keys := range b.queryPositions {
					if hasPos(spanLocation(s, span), query.uri, query.position) {
						for key := range keys {
							if key.kind == "workflow.parameters" && (!query.definitions || !slices.ContainsFunc(b.declarations[key], func(d renameOccurrence) bool { return d.span == span })) {
								parameters = &inheritedParameterQuery{key.name, map[Location]*inheritedParameterUse{}, map[Location]bool{}}
								each(b.declarations[key], func(d renameOccurrence) { parameters.localDefinitions[spanLocation(s, d.span)] = true })
							}
						}
					}
				}
			}
		}
	}
	for _, caller := range resources {
		finish := func() {
			u := caller.document.Snapshot.URI()
			remaining[u]--
			markProgress(progress, u, caller.root.Span(), remaining[u] == 0)
		}
		if diagnosticURI != "" && caller.document.Snapshot.URI() != diagnosticURI || query != nil && query.definitions && parameters == nil && string(caller.document.Snapshot.URI()) != query.uri {
			finish()
			continue
		}
		astop(ctx.Err() != nil)
		worktrace.Inc(ctx, worktrace.DomainResources)
		emit := func(cond bool, node workflowValue, code, sev, msg string, rules ...string) {
			doIf(cond, func() {
				loc := nodeLoc(caller.document.Snapshot, node.node)
				diagnostics = append(diagnostics, newDiag(loc.URI, loc.Range, code, sev, msg, caller.document.Target.ID, node.origin, rules...))
			})
		}
		emitMissing := func(val workflowValue, callee any, pfx []string, a ...any) {
			each(missingArguments(caller.document.Target.Version, callee, a...), func(m missingArgument) {
				emit(true, val, "WF_ARGUMENT_MISSING", "Error", "required input "+m.name+" was not supplied", append(slices.Clone(pfx), m.ruleIDs...)...)
			})
		}
		exactPair := func(from yamlview.Node, callee resource, to yamlview.Node) (externalBinding, bool, bool, source.Span) {
			_, a, fOk := exactName(from)
			_, z, tOk := exactName(to)
			return externalBinding{spanLocation(caller.document.Snapshot, a), spanLocation(callee.document.Snapshot, z), nodeLoc(caller.document.Snapshot, from)}, fOk && !sharedAt(caller.shared, a), tOk && !sharedAt(callee.shared, z), a
		}
		bind := func(cond bool, from yamlview.Node, callee resource, to yamlview.Node) {
			doIf(cond, func() {
				b, fOk, tOk, a := exactPair(from, callee, to)
				do1(query != nil && !query.definitions && fOk && !tOk, query.block, spanLocation(caller.document.Snapshot, a))
				addIf(&bindings, fOk && tOk, b)
			})
		}
		externalCalls(caller, func(semRef, semCall workflowValue, whole bool) {
			defer acatch(nil)
			call, nameVal, tmplVal := semCall.node, wm(semRef, "name"), wm(semRef, "template")
			nameNode, tmplNode, name, tmpl := nameVal.node, tmplVal.node, wStr(nameVal), wStr(tmplVal)
			doIf(whole && parameters != nil && (name == "" || strings.Contains(name, "{{")), func() { parameters.resolve(ctx, query, caller, nil, false, localFor) })
			astop(name == "")
			dyn := strings.Contains(name, "{{") || strings.Contains(tmpl, "{{")
			emit(dyn, nameVal, "WF_DYNAMIC_REFERENCE", "Information", "dynamic external reference is not statically resolved")
			astop(dyn)
			cluster, ok := refCluster(semRef)
			astop(!ok)
			cands := []resource(nil)
			setIf(&cands, cluster || caller.namespace != "", byID[externalIdentity{caller.document.Target.ID, pick(cluster, "ClusterWorkflowTemplate", "WorkflowTemplate"), pick(cluster, "", caller.namespace), name}])
			doIf(whole, func() {
				doIf(parameters != nil, func() { parameters.resolve(ctx, query, caller, cands, complete[caller.document.Target.ID], localFor) })
				externalExitQueries(ctx, query, caller, cands, bind)
			})
			emit(len(cands) == 0, nameVal, "WF_TEMPLATE_REF_UNRESOLVED", pick(w.Config.ReferencePolicy == "closed" && complete[caller.document.Target.ID] && (cluster || caller.namespace != ""), "Error", "Information"), "external template resource is not resolved: "+name)
			astop(len(cands) == 0)
			expTmpl := pick(whole, wstr(semCall, "entrypoint"), tmpl)
			if query != nil && query.definitions && query.hasPos(caller.document.Snapshot, call) {
				fromVal := pick(whole, wm(semCall, "entrypoint"), tmplVal)
				resSel, tmplSel, argKind, argNode := nameVal.origin == "exact" && query.hasPos(caller.document.Snapshot, nameNode), fromVal.origin == "exact" && query.hasPos(caller.document.Snapshot, fromVal.node), "", yamlview.Node{}
				if !resSel && !tmplSel {
					for _, k := range argKinds {
						each(mn(call, "arguments", k).Elements(), func(arg yamlview.Node) {
							n := member(arg, "name")
							set2(&argNode, &argKind, query.hasPos(caller.document.Snapshot, n), n, k)
						})
					}
				}
				addCand := func(from yamlview.Node, callee resource, to yamlview.Node) {
					b, fOk, tOk, _ := exactPair(from, callee, to)
					addIf(&query.candidates, fOk && tOk, b)
				}
				for _, callee := range cands {
					astop(ctx.Err() != nil)
					if resSel {
						addCand(nameNode, callee, mn(callee.root, "metadata", "name"))
					} else if (tmplSel || argKind != "") && expTmpl != "" && !strings.Contains(expTmpl, "{{") {
						for _, ct := range matchingTemplates(callee, expTmpl) {
							if tmplSel {
								addCand(fromVal.node, callee, member(ct.node, "name"))
							} else if aname := stringValue(argNode); aname != "" {
								each(mn(ct.node, "inputs", argKind).Elements(), func(in yamlview.Node) { do3(mstr(in, "name") == aname, addCand, argNode, callee, member(in, "name")) })
							}
						}
					}
				}
			}
			if query != nil && !query.definitions && expTmpl != "" && !strings.Contains(expTmpl, "{{") {
				roleArgs := map[string][]yamlview.Node{}
				for _, k := range argKinds {
					each(mn(call, "arguments", k).Elements(), func(arg yamlview.Node) {
						pushMap(roleArgs, k, arg, !query.references || query.hasPos(caller.document.Snapshot, member(arg, "name")))
					})
				}
				for _, cand := range cands {
					if ctx.Err() == nil && !(len(cands) == 1 && cand.declarations[renameKey{-1, "template", expTmpl}] == 1) {
						for _, ct := range matchingTemplates(cand, expTmpl) {
							for _, k := range argKinds {
								inputs, _ := qm(ct.value, "inputs", k).([]any)
								each(roleArgs[k], func(arg yamlview.Node) {
									an := member(arg, "name")
									do1(stringValue(an) != "" && slices.ContainsFunc(inputs, func(in any) bool { return qm(in, "name") == stringValue(an) }), query.block, nodeLoc(caller.document.Snapshot, an))
								})
							}
						}
					}
				}
			}
			emit(len(cands) > 1, nameVal, "WF_TEMPLATE_REF_AMBIGUOUS", "Warning", "multiple external template resources match "+name)
			astop(len(cands) > 1)
			callee, isT := cands[0], isTmpl(caller.kind)
			if whole && query == nil {
				doIf(complete[caller.document.Target.ID], func() { inheritedParameterDiagnostics(ctx, caller, callee, emit) })
				own, counts, inh := namedInputs(wm(caller.semanticSpec, "arguments"), "parameters"), map[string]int{}, wm(callee.semanticSpec, "arguments", "parameters").Elements()
				each(inh, func(arg workflowValue) { counts[wstr(arg, "name")]++ })
				for _, arg := range inh {
					if aname := wstr(arg, "name"); !own[aname] && counts[aname] == 1 {
						msg, _, rules := argumentValueDecision(arg.value, caller.document.Target.Version, isT)
						emit(msg != "", nameVal, "WF_ARGUMENT_VALUE_INVALID", "Error", msg, rules...)
					}
				}
			}
			bind(true, nameNode, callee, mn(callee.root, "metadata", "name"))
			args := []any{wm(semCall, "arguments").value}
			if whole {
				tmplVal = wm(semCall, "entrypoint")
				tmplNode, tmpl = tmplVal.node, wStr(tmplVal)
				doIf(tmpl == "", func() { tmpl, tmplVal, tmplNode = wstr(callee.semanticSpec, "entrypoint"), nameVal, nameNode })
				args = append(args, wm(callee.semanticSpec, "arguments").value)
				if query == nil && wfFeat(caller.document.Target.Version, externalExit) {
					exitVal := wm(semCall, "onExit")
					exitName := wStr(exitVal)
					set2(&exitName, &exitVal, exitName == "", wstr(callee.semanticSpec, "onExit"), nameVal)
					if strings.Contains(exitName, "{{") {
						emit(true, exitVal, "WF_DYNAMIC_REFERENCE", "Information", "dynamic template reference is not statically resolved")
					} else if exitName != "" {
						exits := matchingTemplates(callee, exitName)
						emit(len(exits) == 0, exitVal, "WF_TEMPLATE_REF_UNRESOLVED", "Error", "resolved resource does not declare template "+exitName, "external-exit")
						doIf(len(exits) == 1, func() {
							emitMissing(exitVal, exits[0].value, []string{"external-exit"}, wm(semCall, "arguments").value)
						})
					}
				}
				astop(query == nil && isT && wstr(semCall, "entrypoint") == "")
			}
			emit(tmpl == "" && whole && query == nil && !isT, nameVal, "WF_TEMPLATE_REF_UNRESOLVED", "Error", "effective entrypoint is required")
			astop(tmpl == "")
			found, tCount := false, callee.declarations[renameKey{-1, "template", tmpl}]
			for tIdx, semT := range wm(callee.semanticSpec, "templates").Elements() {
				if wstr(semT, "name") == tmpl {
					found = true
					t := semT.node
					doIf(query == nil && (!whole || !isT), func() { emitMissing(tmplVal, semT.value, nil, args...) })
					if tCount == 1 {
						bind(!whole || member(call, "entrypoint").Kind() != yamlview.Empty, tmplNode, callee, member(t, "name"))
						for _, k := range argKinds {
							inNames := map[string][]yamlview.Node{}
							each(mn(t, "inputs", k).Elements(), func(in yamlview.Node) { n := member(in, "name"); pushMap(inNames, stringValue(n), n, true) })
							for _, arg := range mn(call, "arguments", k).Elements() {
								if an := member(arg, "name"); query == nil || !query.definitions || query.hasPos(caller.document.Snapshot, an) {
									aname := stringValue(an)
									ms, cnt := inNames[aname], callee.declarations[renameKey{tIdx, "inputs." + k, aname}]
									do1(query != nil && !query.definitions && cnt > 0 && (cnt != 1 || len(ms) != 1), query.block, nodeLoc(caller.document.Snapshot, an))
									doIf(cnt == 1 && len(ms) == 1, func() { bind(true, an, callee, ms[0]) })
									doIf(query.at(caller.document.Snapshot.URI(), an.Span()), func() { query.suggestMembers(callee, t, tIdx, "inputs", k) })
								}
							}
						}
						if local := localFor(caller); local != nil {
							for _, ref := range local.externalOutputs {
								if decl := local.declarations[ref.producer]; len(decl) == 1 && decl[0].span.Start >= call.Span().Start && decl[0].span.End <= call.Span().End {
									doIf(query.at(caller.document.Snapshot.URI(), ref.span), func() { query.suggestMembers(callee, t, tIdx, "outputs", ref.kind) })
									ms := []yamlview.Node{}
									each(mn(t, "outputs", ref.kind).Elements(), func(out yamlview.Node) {
										n := member(out, "name")
										s, _, ex := exactName(n)
										addIf(&ms, ex && !sharedAt(callee.shared, n.Span()) && s == ref.name, n)
									})
									if callee.declarations[renameKey{tIdx, "outputs." + ref.kind, ref.name}] == 1 && len(ms) == 1 {
										_, span, _ := exactName(ms[0])
										bindings = append(bindings, externalBinding{from: spanLocation(caller.document.Snapshot, ref.span), to: spanLocation(callee.document.Snapshot, span)})
									}
								}
							}
						}
					}
				}
			}
			emit(!found, tmplVal, "WF_TEMPLATE_REF_UNRESOLVED", "Error", "resolved resource does not declare template "+tmpl)
		})
		astop(ctx.Err() != nil)
		finish()
	}
	doIf(parameters != nil, func() { bindings = parameters.finish(query, bindings) })
	return diagnostics, bindings, complete, progress
}
func ExternalDefinitions(ctx context.Context, w workspace.Workspace, uri string, pos source.Position) []Location {
	result, seen, query := []Location{}, map[Location]bool{}, &externalQuery{offset: -1, definitions: true, uri: uri, position: pos}
	_, bindings, _, _ := external(ctx, w, query)
	each(append(bindings, query.candidates...), func(b externalBinding) {
		doIf(b.sel(uri, pos) && !seen[b.to], func() { seen[b.to], result = true, append(result, b.to) })
	})
	slices.SortFunc(result, func(a, b Location) int {
		return cmp.Or(cmp.Compare(a.URI, b.URI), cmpPos(a.Range.Start, b.Range.Start), cmpPos(a.Range.End, b.Range.End))
	})
	return result
}
func ScopeReferences(ctx context.Context, w workspace.Workspace, uri string, pos source.Position, includeDecl bool) (result []Location) {
	defer acatch(nil)
	result, query := []Location{}, &externalQuery{offset: -1, references: true, uri: uri, position: pos}
	astop(slices.ContainsFunc(w.Documents, func(d workspace.Document) bool {
		return string(d.Snapshot.URI()) == uri && w.IncompleteScopes[d.Target.ID]
	}))
	_, bindings, _, _ := external(ctx, w, query)
	astop(slices.ContainsFunc(query.blocked, func(sel Location) bool { return hasPos(sel, uri, pos) }))
	targets, localRefs := map[Location]bool{}, []Location{}
	for _, d := range w.Documents {
		if string(d.Snapshot.URI()) == uri {
			defs, blocked := domainDefinitions(ctx, d.Snapshot, d.Target.Version, pos)
			astop(blocked)
			localRefs = append(localRefs, References(ctx, d.Snapshot, d.Target.Version, pos, includeDecl)...)
			each(defs, func(t Location) { targets[t] = true })
		}
	}
	each(bindings, func(b externalBinding) { putIf(targets, b.to, true, b.sel(uri, pos) || hasPos(b.to, uri, pos)) })
	astop(len(targets) != 1)
	seen := map[Location]bool{}
	add := func(l Location) {
		doIf(!query.omittedParameterUses[l] && !seen[l], func() { seen[l], result = true, append(result, l) })
	}
	each(localRefs, add)
	for target := range targets {
		if ctx.Err() != nil {
			return nil
		}
		do1(includeDecl, add, target)
		for _, d := range w.Documents {
			doIf(string(d.Snapshot.URI()) == target.URI, func() { each(References(ctx, d.Snapshot, d.Target.Version, srcPos(target.Range.Start), false), add) })
		}
		each(bindings, func(b externalBinding) { do1(b.to == target, add, b.from) })
	}
	return result
}
func QueryReferenceCandidates(ctx context.Context, document workspace.Document, config workspace.Config, pos source.Position, known *index.Index) (result *ReferenceCandidateExplanation, used []index.Definition, err error) {
	defer acatch(&err)
	offset, name, selection := amust(document.Snapshot.Offset(pos)), "", Location{}
	resources, _, _, _ := externalResources(ctx, workspace.Workspace{Config: config, Documents: []workspace.Document{document}}, true)
	for _, caller := range resources {
		if caller.namespace == "" && spanIn(caller.root.Span(), offset) {
			externalCalls(caller, func(ref, _ workflowValue, _ bool) {
				val, cluster := wm(ref, "name"), wm(ref, "clusterScope")
				cand, span, exact := exactName(val.node)
				doIf(exact && exactResName(val) && len(cand) <= 253 && resourceNamePattern.MatchString(cand) && spanIn(span, offset) && (!cluster.present || cluster.value == false && cluster.origin == "exact"), func() { name, selection = cand, spanLocation(document.Snapshot, span) })
			})
		}
	}
	acheck(ctx.Err())
	astop(name == "")
	result = &ReferenceCandidateExplanation{Label: "Same-name resource candidates; binding unproven", Selection: selection, Items: []ReferenceCandidate{}, Refusal: refCandRef()}
	rows := amust(queryIndexedSymbols(ctx, known, index.Scope(document.Target.ID), index.Key(`["WorkflowTemplate",`), name, refCandQueryLimit))
	result.Complete, result.Truncated, used = rows.Complete && !rows.Truncated, rows.Truncated, []index.Definition{}
	for _, row := range rows.Items {
		acheck(ctx.Err())
		var id [3]string
		if json.Unmarshal([]byte(row.Symbol.Key), &id) != nil {
			result.Complete = false
		} else if id[0] == "WorkflowTemplate" && id[2] == name && row.Symbol.Name == name {
			set2(&result.Truncated, &result.Complete, len(used) == refCandDisplayLimit, true, false)
			addIf(&used, len(used) < refCandDisplayLimit, row)
		}
	}
	return result, used, nil
}
func ReferenceCandidateLocation(ctx context.Context, document workspace.Document, config workspace.Config, row index.Definition) (cand ReferenceCandidate, exact bool, err error) {
	defer acatch(&err)
	areq(document.Snapshot.URI() == row.URI && document.Snapshot.Revision() == row.Revision, Refuse("STALE_INPUT", "resource candidate source changed"))
	resources, _, _, _ := externalResources(ctx, workspace.Workspace{Config: config, Documents: []workspace.Document{document}}, false)
	for _, r := range resources {
		if r.root.Span() != row.Symbol.Span {
			continue
		}
		areq(r.kind == "WorkflowTemplate" && r.name == row.Symbol.Name && resourceIndexKey(r.kind, r.namespace, r.name) == row.Symbol.Key, Refuse("STALE_INPUT", "resource candidate identity changed"))
		name, span, ok := exactName(mn(r.root, "metadata", "name"))
		astop(r.namespace != "" && !staticNS(r.namespace) || !ok || name != r.name || sharedAt(r.shared, span))
		rng, ok := spanRange(document.Snapshot, span)
		areq(ok, Refuse("STALE_INPUT", "resource candidate position is unavailable"))
		return ReferenceCandidate{r.kind, name, r.namespace, Location{string(row.URI), rng}, refCandRef()}, true, ctx.Err()
	}
	acheck(ctx.Err())
	return ReferenceCandidate{}, false, Refuse("STALE_INPUT", "resource candidate declaration changed")
}
func DocumentSymbols(ctx context.Context, s source.Snapshot, version string) []M {
	syms, _ := boundedDomainSymbols(ctx, s, version, 0)
	res := make([]M, 0, len(syms))
	for _, sym := range syms {
		res = append(res, M{"name": sym.Name, "kind": sym.Kind, "detail": sym.Container, "range": sym.Location.Range, "selectionRange": sym.Location.Range})
	}
	return res
}
func wordBounds(text string, off int) (a, z int) {
	for a = off; a > 0 && idByte(text[a-1]); a-- {
	}
	return a, scanWhile(text, off, idByte)
}
func sqLookup(ctx context.Context, s *jsonschema.Schema, p []string, v any) (schemaquery.Result, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaLookups)
	return schemaquery.Lookup(ctx, s, p, v, schemaquery.Limits{})
}
func sqType(ctx context.Context, s *jsonschema.Schema, p []string, v any) (string, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaTypes)
	return schemaquery.Type(ctx, s, p, v, schemaquery.Limits{})
}
func sqValues(ctx context.Context, s *jsonschema.Schema, p []string, v any) ([]any, error) {
	worktrace.SchemaQuery(ctx, worktrace.SchemaValues)
	return schemaquery.Values(ctx, s, p, v, schemaquery.Limits{})
}
func CompleteFields(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []M, err error) {
	defer acatch(&err)
	result, field := []M{}, amust(queryField(ctx, snapshot, version, pos))
	astop(field.schema == nil || field.shared)
	query := amust(sqLookup(ctx, field.schema, field.path, field.value))
	if !field.key {
		each(amust(sqValues(ctx, field.schema, field.path, field.value)), func(v any) {
			n := string(amust(json.Marshal(v)))
			result = append(result, compItem(n, 12, "Argo Workflows "+version, snapshot, field.span, field.before+n+field.after))
		})
		return result, ctx.Err()
	}
	props, raw := map[string]bool{}, snapshot.Text()[field.span.Start:field.span.End]
	each(query.Nodes, func(s *jsonschema.Schema) {
		eachKey(s.Properties, func(n string) { putIf(props, n, true, !field.existing[n] && strings.HasPrefix(n, field.prefix)) })
	})
	q := ""
	doIf(len(raw) >= 2 && (raw[0] == '\'' || raw[0] == '"'), func() { q = raw[:1] })
	for _, name := range slices.Sorted(maps.Keys(props)) {
		path := cpath(field.path, name)
		worktrace.SchemaQuery(ctx, worktrace.SchemaAllowsKey)
		if amust(schemaquery.AllowsKey(ctx, field.schema, path, field.value, schemaquery.Limits{})) {
			result = append(result, compItem(name, 10, amust(sqType(ctx, field.schema, path, field.value))+" \u00b7 Argo Workflows "+version+pick(query.Ambiguous, " \u00b7 candidate (branch unresolved)", ""), snapshot, field.span, q+name+q+field.after))
		}
	}
	return result, ctx.Err()
}
func HoverField(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (res any, err error) {
	defer acatch(&err)
	offset := amust(snapshot.Offset(pos))
	astop(offset < len(snapshot.Text()) && snapshot.Text()[offset] == '#')
	field := amust(queryField(ctx, snapshot, version, pos))
	astop(field.schema == nil || field.key && field.name == "")
	path := pick(field.key, cpath(field.path, field.name), field.path)
	query, qErr := sqLookup(ctx, field.schema, path, field.value)
	if errors.Is(qErr, schemaquery.ErrUnsupported) {
		if node := templateNameDocumentation(field.schema, path); node != nil {
			query, qErr = sqLookup(ctx, node, nil, nil)
			field.schema, path, field.value = node, nil, nil
		}
	}
	acheck(qErr)
	astop(len(query.Nodes) == 0)
	text, seen := fmt.Sprintf("**%s**\n\nType: `%s`\n\nArgo Workflows target: `%s`", field.name, amust(sqType(ctx, field.schema, path, field.value)), version), map[string]bool{}
	add := func(s string) { doIf(s != "" && !seen[s], func() { seen[s], text = true, text+"\n\n"+s }) }
	for _, s := range query.Nodes {
		add(s.Description)
		doIf(s.Default != nil, func() { raw, _ := json.Marshal(*s.Default); add("Default (not inserted): `" + string(raw) + "`") })
	}
	text += pick(query.Ambiguous, "\n\nCandidate: branch selection is unresolved.", "")
	origin, oErr := compat.SchemaSource(version, field.api, field.kind)
	setIf(&text, oErr == nil, text+"\n\nSource: "+origin)
	acheck(ctx.Err())
	r, _ := spanRange(snapshot, field.span)
	return M{"contents": M{"kind": "markdown", "value": text}, "range": r}, nil
}
func templateNameDocumentation(root *jsonschema.Schema, path []string) *jsonschema.Schema {
	p := path
	setIf(&p, len(p) > 1 && p[0] == "spec" && p[1] == "workflowSpec", append([]string{"spec"}, p[min(2, len(p)):]...))
	if len(p) != 4 || p[0] != "spec" || p[1] != "templates" || p[3] != "name" {
		return nil
	}
	var nodes []*jsonschema.Schema
	var visit func(*jsonschema.Schema, []string, int)
	visit = func(s *jsonschema.Schema, p []string, depth int) {
		if s == nil || depth > 256 || len(p) == 0 {
			addIf(&nodes, s != nil && depth <= 256, s)
			return
		}
		visit(s.Ref, p, depth+1)
		each(append(slices.Clone(s.AnyOf), s.AllOf...), func(c *jsonschema.Schema) { visit(c, p, depth+1) })
		if child := s.Properties[p[0]]; child != nil {
			visit(child, p[1:], depth+1)
		} else if _, err := strconv.Atoi(p[0]); err == nil {
			visit(sqItems(s), p[1:], depth+1)
		}
	}
	visit(root, path, 0)
	return pick(len(nodes) == 0, nil, &jsonschema.Schema{AllOf: nodes})
}
func queryField(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (res fieldContext, err error) {
	defer acatch(&err)
	offset, view := amust(snapshot.Offset(pos)), amust(parseView(ctx, snapshot))
	lineStart, flowDepth := strings.LastIndexByte(snapshot.Text()[:offset], '\n')+1, 0
	var depthOf func(yamlview.Node) int
	depthOf = func(node yamlview.Node) int {
		if sp := node.Span(); sp.Start >= lineStart || sp.End < lineStart {
			return 0
		}
		d := pick((node.Kind() == yamlview.Mapping || node.Kind() == yamlview.Sequence) && len(node.Raw()) > 0 && (node.Raw()[0] == '{' || node.Raw()[0] == '['), 1, 0)
		each(node.Members(), func(m yamlview.Member) { d += depthOf(m.Value) })
		each(node.Elements(), func(e yamlview.Node) { d += depthOf(e) })
		return d
	}
	each(view.Documents(), func(doc yamlview.Document) { flowDepth += depthOf(doc.Root()) })
	span, key, prefix, before, after, ok := queryToken(snapshot.Text(), offset, flowDepth)
	astop(!ok)
	shared, keyMarker := false, "__argo_query_key__"
	for _, doc := range view.Documents() {
		if span.Start >= doc.Span().Start && span.End <= doc.Span().End {
			orig, cand := snapshot, doc
			if key && after == ": " && !doc.Complete() {
				orig = amust(source.New(snapshot.URI(), snapshot.Revision(), snapshot.Text()[:span.End]+": null"+snapshot.Text()[span.End:]))
				worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(orig.Text()))
				rds := amust(yamlview.Parse(ctx, orig)).Documents()
				if i := slices.IndexFunc(rds, func(rd yamlview.Document) bool { return span.Start >= rd.Span().Start && span.End <= rd.Span().End }); i >= 0 {
					cand = rds[i]
				}
			}
			shared = sharedAt(amust(projectRaw(ctx, orig, cand)).Shared, span)
			if key {
				keys := map[string]bool{}
				walkNode(doc.Root(), func(n yamlview.Node) bool {
					each(n.Members(), func(m yamlview.Member) { keys[stringValue(m.Key)] = true })
					return ctx.Err() == nil
				})
				for suffix := 1; keys[keyMarker]; suffix++ {
					keyMarker = "__argo_query_key__" + strconv.Itoa(suffix)
				}
			}
		}
	}
	for attempt := range 2 {
		marker, repl := pick(key, keyMarker, "__argo_query_value__"), pick(key, keyMarker+pick(after == ": ", ": null", ""), before+strconv.Quote("__argo_query_value__")+after)
		temp, qCtx, retryVal := amust(source.New(snapshot.URI(), snapshot.Revision(), snapshot.Text()[:span.Start]+repl+snapshot.Text()[span.End:])), resetInv(ctx), false
		worktrace.Parse(qCtx, worktrace.ParseSyntheticCalls, len(temp.Text()))
		for _, doc := range amust(yamlview.Parse(qCtx, temp)).Documents() {
			if path, name, found := markerPath(qCtx, doc.Root(), marker, span.Start+len(before), nil); found {
				val := amust(project(qCtx, temp, doc, version))
				api, k, _ := ownedMeta(val)
				actualName := pick(key, strings.Trim(snapshot.Text()[span.Start:span.End], "\"'"), name)
				if actualName == "apiVersion" || actualName == "kind" {
					for _, pr := range amust(parseView(ctx, snapshot)).Documents() {
						doIf(offset >= pr.Span().Start && offset <= pr.Span().End, func() { api, k, _ = ownedMeta(amust(project(WithLogicalResult(ctx), snapshot, pr, version))) })
					}
				}
				if !owned(api, k) {
					continue
				}
				schema, sErr := assets.Compile(ctx, version, api, k)
				astop(errors.Is(sErr, compat.ErrSchemaUnavailable))
				acheck(sErr)
				if version == compat.DefaultVersion {
					actP, docP := pick(key, cpath(path, marker), path), pick(key, cpath(path, actualName), path)
					worktrace.SchemaQuery(ctx, worktrace.SchemaSelectShapes)
					poss, qErr := schemaquery.SelectShapes(ctx, schema.AnyOf, val, actP, schemaquery.Limits{})
					doIf(errors.Is(qErr, schemaquery.ErrUnsupported) && templateNameDocumentation(schema, docP) != nil, func() { poss, qErr = nil, nil })
					acheck(qErr)
					if len(poss) > 0 && len(poss) < len(schema.AnyOf) {
						sel := *schema
						sel.AnyOf, schema = poss, &sel
					}
				}
				field, parentPath := fieldContext{schema, path, val, span, key, shared, name, prefix, before, after, api, k, map[string]bool{}}, path
				setIf(&parentPath, !key && len(parentPath) > 0, parentPath[:max(0, len(parentPath)-1)])
				props, _ := qm(val, parentPath...).(M)
				eachKey(props, func(pk string) { putIf(field.existing, pk, true, pk != marker) })
				if key {
					field.name = actualName
					putIf(field.existing, field.name, true, field.name != "")
					q, lErr := sqLookup(ctx, schema, path, val)
					setIf(&lErr, errors.Is(lErr, schemaquery.ErrUnsupported) && templateNameDocumentation(schema, cpath(path, field.name)) != nil, nil)
					acheck(lErr)
					if len(path) > 0 && !slices.ContainsFunc(q.Nodes, func(n *jsonschema.Schema) bool { return len(n.Properties) > 0 }) && attempt == 0 && after == ": " {
						if _, e := strconv.Atoi(path[len(path)-1]); e == nil {
							key, retryVal, before, after = false, true, "", ""
							break
						}
					}
				}
				return field, nil
			}
		}
		if !retryVal {
			break
		}
	}
	return fieldContext{}, ctx.Err()
}
func markerPath(ctx context.Context, node yamlview.Node, marker string, markerStart int, path []string) ([]string, string, bool) {
	if ctx.Err() != nil {
		return nil, "", false
	}
	for _, m := range node.Members() {
		name, next := stringValue(m.Key), cpath(path, stringValue(m.Key))
		if name == marker && m.Key.Span().Start == markerStart {
			return path, name, true
		}
		if m.Value.Kind() == yamlview.Scalar && m.Value.Span().Start == markerStart && stringValue(m.Value) == marker {
			return next, name, true
		}
		if p, k, ok := markerPath(ctx, m.Value, marker, markerStart, next); ok {
			return p, k, true
		}
	}
	for i, n := range node.Elements() {
		next := cpath(path, strconv.Itoa(i))
		if n.Kind() == yamlview.Scalar && n.Span().Start == markerStart && stringValue(n) == marker {
			return next, "", true
		}
		if p, k, ok := markerPath(ctx, n, marker, markerStart, next); ok {
			return p, k, true
		}
	}
	return nil, "", false
}
func stepQuote(s string, i int, q *byte) int {
	if *q == '"' && s[i] == '\\' || s[i] == *q && *q == '\'' && i+1 < len(s) && s[i+1] == '\'' {
		return i + 2
	}
	setIf(q, s[i] == *q, 0)
	return i + 1
}
func queryToken(text string, offset, depth int) (span source.Span, key bool, prefix, before, after string, ok bool) {
	defer acatch(nil)
	start, n := strings.LastIndexByte(text[:offset], '\n')+1, strings.IndexByte(text[offset:], '\n')
	end := pick(n >= 0, offset+n, len(text))
	line, cursor, quote, colon, segment, comment := text[start:end], offset-start, byte(0), -1, 0, end-start
	for i := 0; i < len(line); {
		if quote != 0 {
			i = stepQuote(line, i, &quote)
		} else if c := line[i]; c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t' || line[i-1] == ':') {
			comment = i
			break
		} else if c == '\'' || c == '"' {
			quote, i = c, i+1
		} else {
			if i < cursor {
				switch c {
				case '{', '[':
					depth, segment, colon = depth+1, i+1, -1
				case '}', ']':
					depth, segment, colon = depth-1, i+1, -1
				case ',':
					doIf(depth > 0, func() { segment, colon = i+1, -1 })
				case ':':
					colon = pick(colon < 0, i, colon)
				}
			}
			i++
		}
	}
	key = colon < 0
	astop(cursor > comment || cursor == comment && comment < len(line) && key)
	skipWS := func(i, limit int) int {
		return scanWhile(line[:limit], i, func(c byte) bool { return c == ' ' || c == '\t' })
	}
	a := min(skipWS(colon+1, comment), cursor)
	if key {
		a = skipWS(segment, cursor)
		doIf(a+1 < cursor && line[a] == '-' && (line[a+1] == ' ' || line[a+1] == '\t'), func() { a = skipWS(a+2, cursor) })
	}
	b := a
	for quote = 0; b < comment; {
		if quote != 0 {
			b = stepQuote(line, b, &quote)
		} else if c := line[b]; c == '\'' || c == '"' {
			quote, b = c, b+1
		} else if c == '\r' || key && (c == ':' || c == ',' || c == '}' || c == ']') || !key && depth > 0 && (c == ',' || c == '}' || c == ']') {
			break
		} else {
			b++
		}
	}
	for ; b > a && (line[b-1] == ' ' || line[b-1] == '\t'); b-- {
	}
	b = min(b, len(line))
	astop(a > b || key && cursor < a || cursor > b && b > a)
	if key {
		next := skipWS(b, len(line))
		return source.Span{Start: start + a, End: start + b}, true, pick(cursor >= a && cursor <= b, strings.TrimLeft(line[a:cursor], "\"'"), ""), "", pick(next == len(line) || line[next] != ':', ": ", ""), true
	}
	return source.Span{Start: start + a, End: start + b}, false, "", pick(a > 0 && line[a-1] == ':', " ", ""), pick(b < len(line) && line[b] == '#', " ", ""), true
}
func semanticDeclarations(value any, kind string) map[renameKey]int {
	counts := map[renameKey]int{}
	count := func(owner int, k string, val any) {
		items, _ := val.([]any)
		each(items, func(item any) { n := qstr(item, "name"); doIf(n != "", func() { counts[renameKey{owner, k, n}]++ }) })
	}
	spec := pick(kind == "CronWorkflow", qm(value, "spec", "workflowSpec"), qm(value, "spec"))
	count(-1, "workflow.parameters", qm(spec, "arguments", "parameters"))
	templates, _ := qm(spec, "templates").([]any)
	count(-1, "template", templates)
	for i, t := range templates {
		each(ioKinds[:], func(p [2]string) { count(i, p[0]+"."+p[1], qm(t, p[0], p[1])) })
		count(i, "task", qm(t, "dag", "tasks"))
		groups, _ := qm(t, "steps").([]any)
		each(groups, func(g any) { count(i, "step", g) })
	}
	return counts
}
func domainBindings(ctx context.Context, snapshot source.Snapshot, version string) (result []*localRenameBindings) {
	if view, err := parseView(ctx, snapshot); err == nil {
		for _, doc := range view.Documents() {
			if ctx.Err() != nil {
				return nil
			}
			b, err := collectLocalBindings(ctx, snapshot, version, doc.Span().Start, true)
			addIf(&result, err == nil, b)
		}
	}
	return result
}
func selectedDomain(b *localRenameBindings, offset int) (result []renameKey) {
	for span, keys := range b.queryPositions {
		if len(b.queryAmbiguous[span]) == 0 && spanIn(span, offset) {
			visible, constrained := b.visibility[span]
			for k := range keys {
				addIf(&result, len(b.declarations[k]) > 0 && b.declarationCount[k] == len(b.declarations[k]) && (!constrained || visible[k]), k)
			}
		}
	}
	return result
}
func boundedDomainSymbols(ctx context.Context, snapshot source.Snapshot, version string, limit int) (result []DomainSymbol, err error) {
	defer acatch(&err)
	result, bytes := []DomainSymbol{}, 0
	for _, b := range domainBindings(ctx, snapshot, version) {
		for key, decls := range b.declarations {
			acheck(ctx.Err())
			kind, container := pick(isNamedKind(key.kind), 12, 13), key.kind
			doIf(key.owner >= 0 && mstr(b.templates[key.owner], "name") != "", func() { container = mstr(b.templates[key.owner], "name") + " \u00b7 " + key.kind })
			size := len(key.name) + len(container) + len(snapshot.URI()) + 64
			areqf(limit <= 0 || len(decls) <= 100000-len(result) && size <= (limit-bytes)/max(1, len(decls)), "document symbols exceed summary budget")
			bytes += size * len(decls)
			for _, d := range decls {
				result = append(result, DomainSymbol{key.name, container, kind, spanLocation(snapshot, d.span)})
			}
		}
	}
	slices.SortFunc(result, func(a, b DomainSymbol) int { return cmpPos(a.Location.Range.Start, b.Location.Range.Start) })
	return result, nil
}
func domainDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []Location, blocked bool) {
	defer acatch(nil)
	result = []Location{}
	offset, err := snapshot.Offset(pos)
	astop(err != nil)
	for _, b := range domainBindings(ctx, snapshot, version) {
		for span, keys := range b.queryPositions {
			if spanIn(span, offset) {
				blocked = blocked || len(b.queryAmbiguous[span]) > 0
				visible, constrained := b.visibility[span]
				for key := range keys {
					if !constrained || visible[key] {
						blocked = blocked || b.declarationCount[key] != len(b.declarations[key])
						each(b.declarations[key], func(d renameOccurrence) { result = append(result, spanLocation(snapshot, d.span)) })
					}
				}
			}
		}
	}
	return result, blocked
}
func References(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position, includeDecl bool) (result []Location) {
	defer acatch(nil)
	result = []Location{}
	offset, err := snapshot.Offset(pos)
	astop(err != nil)
	for _, b := range domainBindings(ctx, snapshot, version) {
		if keys := selectedDomain(b, offset); len(keys) == 1 && len(b.declarations[keys[0]]) == 1 {
			key, decl := keys[0], b.declarations[keys[0]][0].span
			for span, bound := range b.queryPositions {
				visible, constrained := b.visibility[span]
				addIf(&result, !b.queryAmbiguous[span][key] && bound[key] && (includeDecl || span != decl) && (!constrained || visible[key]), spanLocation(snapshot, span))
			}
		}
	}
	slices.SortFunc(result, func(a, b Location) int { return cmpPos(a.Range.Start, b.Range.Start) })
	return result
}
func CompleteNames(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []M, err error) {
	defer acatch(&err)
	result, offset, text := []M{}, amust(snapshot.Offset(pos)), snapshot.Text()
	a, z := wordBounds(text, offset)
	prefix, marker := text[a:offset], "__argo_domain_query__"
	b, bErr := collectLocalBindings(resetInv(ctx), amust(source.New(snapshot.URI(), snapshot.Revision(), text[:a]+marker+text[z:])), version, a, true)
	acheck(ctx.Err())
	astop(bErr != nil)
	span := source.Span{Start: a, End: a + len(marker)}
	keys, contexts, wfDecl := b.queryPositions[span], b.argumentContexts[span], false
	isDecl := func(k renameKey) bool {
		return slices.ContainsFunc(b.declarations[k], func(d renameOccurrence) bool { return d.span == span })
	}
	wfDecl = slices.ContainsFunc(slices.Collect(maps.Keys(keys)), func(k renameKey) bool { return version == "3.6.0" && k.kind == "workflow.parameters" && isDecl(k) })
	callContext := len(contexts) > 0 && (len(keys) == 0 || wfDecl)
	setIf(&keys, callContext, contexts)
	acheck(ctx.Err())
	astop(len(keys) == 0 || (!callContext || version != "3.6.0") && len(keys) != 1 || slices.ContainsFunc(slices.Collect(maps.Keys(keys)), isDecl))
	details := map[string]string{}
	for cand, decls := range b.declarations {
		acheck(ctx.Err())
		visible, constrained := b.visibility[span]
		validName := pick(isNamedKind(cand.kind), workflowFieldName.MatchString(cand.name) && (cand.kind != "task" || cand.name == "" || cand.name[0] < '0' || cand.name[0] > '9'), parameterName.MatchString(cand.name))
		putIf(details, cand.name, cand.kind+" \u00b7 "+b.queryOrigin+" \u00b7 Argo Workflows "+version, len(decls) == 1 && b.declarationCount[cand] == 1 && validName && strings.HasPrefix(cand.name, prefix) && (!constrained || visible[cand]) && slices.ContainsFunc(slices.Collect(maps.Keys(keys)), func(k renameKey) bool { return cand.owner == k.owner && cand.kind == k.kind }))
	}
	for _, name := range slices.Sorted(maps.Keys(details)) {
		sp := source.Span{Start: a, End: z}
		result = append(result, compItem(name, 6, details[name], snapshot, sp, domainNameText(ctx, snapshot, version, pos, sp, name)))
	}
	return result, ctx.Err()
}
func domainNameText(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position, span source.Span, name string) string {
	if value, err := decode(name); err == nil && value == name {
		return name
	}
	field, err := queryField(ctx, snapshot, version, pos)
	return pick(err == nil && !field.key && field.span == span, strconv.Quote(name), name)
}
func ExternalNamePosition(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) bool {
	if field, err := queryField(ctx, snapshot, version, pos); err == nil && !field.key && !field.shared {
		if n := len(field.path); n >= 2 && (field.path[n-2] == "templateRef" || field.path[n-2] == "workflowTemplateRef") && (field.path[n-1] == "name" || field.path[n-1] == "template") || n > 0 && field.path[n-1] == "name" && slices.Contains(field.path, "arguments") {
			return true
		}
	}
	if offset, err := snapshot.Offset(pos); err == nil {
		b, bErr := collectLocalBindings(ctx, snapshot, version, offset, true)
		return bErr == nil && slices.ContainsFunc(b.externalOutputs, func(ref queryOutputReference) bool { return offset >= ref.span.Start && offset <= ref.span.End })
	}
	return false
}
func CompleteExternalNames(ctx context.Context, w workspace.Workspace, uri string, pos source.Position, known *index.Index) (result []M, used []index.Definition, err error) {
	defer acatch(&err)
	ctx, result = WithInvocation(ctx), []M{}
	resources, _, _, _ := externalResources(ctx, w, true)
	for _, caller := range resources {
		snapshot := caller.document.Snapshot
		if string(snapshot.URI()) != uri {
			continue
		}
		offset := amust(snapshot.Offset(pos))
		if offset < caller.root.Span().Start || offset > caller.root.Span().End {
			continue
		}
		field := amust(queryField(ctx, snapshot, caller.document.Target.Version, pos))
		n := len(field.path)
		if field.key || n < 2 || field.path[n-2] != "templateRef" && field.path[n-2] != "workflowTemplateRef" {
			continue
		}
		leaf := field.path[n-1]
		ref, ok := qm(field.value, field.path[:n-1]...).(M)
		cluster, cOk := false, true
		if v, exists := ref["clusterScope"]; ok && exists {
			cluster, cOk = v.(bool)
		}
		wanted, end := pick(cluster, "ClusterWorkflowTemplate", "WorkflowTemplate"), min(offset, field.span.End)
		if leaf != "name" && leaf != "template" || !ok || !cOk || end < field.span.Start {
			continue
		}
		prefix := strings.Trim(snapshot.Text()[field.span.Start:end], "\"'")
		if strings.Contains(prefix, "{{") {
			continue
		}
		if leaf == "name" {
			scope, ns := index.Scope(caller.document.Target.ID), pick(cluster, "", caller.namespace)
			if known == nil || !cluster && ns == "" {
				return result, []index.Definition{}, nil
			}
			keyPrefix, _ := json.Marshal([2]string{wanted, ns})
			keyPrefix[len(keyPrefix)-1] = ','
			rows := amust(queryIndexedSymbols(ctx, known, scope, index.Key(keyPrefix), prefix, 1000))
			areqf(!rows.Truncated, "resource completion candidates exceed 1000 matching entries")
			seen := map[index.Key]bool{}
			for _, row := range rows.Items {
				acheck(ctx.Err())
				var id [3]string
				if !seen[row.Symbol.Key] && json.Unmarshal([]byte(row.Symbol.Key), &id) == nil {
					seen[row.Symbol.Key] = true
					if k, rns, name := id[0], id[1], id[2]; k == wanted && name != "" && strings.HasPrefix(name, prefix) && (cluster || caller.namespace != "" && rns == caller.namespace) {
						if defs, _ := known.Definitions(scope, row.Symbol.Key); len(defs) == 1 {
							row = defs[0]
							detail := k + " \u00b7 namespace: " + pick(cluster, "cluster", rns) + " \u00b7 source: " + string(row.URI) + " \u00b7 Argo Workflows " + caller.document.Target.Version
							result, used = append(result, compItem(name, 6, detail, snapshot, field.span, field.before+strconv.Quote(name)+field.after)), append(used, row)
						}
					}
				}
			}
			slices.SortFunc(result, func(a, b M) int { return cmp.Compare(a["label"].(string), b["label"].(string)) })
			return result, used, nil
		}
		matches, refName := []resource{}, ""
		refName, _ = ref["name"].(string)
		each(resources, func(c resource) {
			addIf(&matches, c.document.Target.ID == caller.document.Target.ID && c.kind == wanted && c.name == refName && (cluster || caller.namespace != "" && c.namespace == caller.namespace), c)
		})
		if strings.Contains(refName, "{{") || len(matches) != 1 {
			continue
		}
		counts, inexact := map[string]int{}, map[string]bool{}
		eachMap(matches[0].declarations, func(key renameKey, cnt int) {
			doIf(key.owner == -1 && key.kind == "template", func() { counts[key.name], inexact[key.name] = cnt, true })
		})
		each(member(matches[0].semanticSpec.node, "templates").Elements(), func(t yamlview.Node) {
			s, _, exact := exactName(member(t, "name"))
			putIf(inexact, s, false, s != "" && exact)
		})
		for _, name := range slices.Sorted(maps.Keys(counts)) {
			addIf(&result, counts[name] == 1 && !inexact[name] && strings.HasPrefix(name, prefix), compItem(name, 6, extOrig(matches[0])+" \u00b7 Argo Workflows "+caller.document.Target.Version, snapshot, field.span, field.before+strconv.Quote(name)+field.after))
		}
	}
	if len(result) == 0 {
		for idx, d := range w.Documents {
			if string(d.Snapshot.URI()) == uri {
				offset, text := amust(d.Snapshot.Offset(pos)), d.Snapshot.Text()
				a, z := wordBounds(text, offset)
				w.Documents = slices.Clone(w.Documents)
				w.Documents[idx].Snapshot = amust(source.New(d.Snapshot.URI(), d.Snapshot.Revision(), text[:a]+"__argo_domain_query__"+text[z:]))
				query := &externalQuery{uri: uri, offset: a, names: map[string]int{}, origins: map[string]string{}, inexact: map[string]bool{}}
				external(resetInv(ctx), w, query)
				for _, name := range slices.Sorted(maps.Keys(query.names)) {
					if query.names[name] == 1 && query.origins[name] != "" && !query.inexact[name] && parameterName.MatchString(name) && strings.HasPrefix(name, text[a:offset]) {
						sp := source.Span{Start: a, End: z}
						result = append(result, compItem(name, 6, "external template member \u00b7 "+query.origins[name]+" \u00b7 Argo Workflows "+d.Target.Version, d.Snapshot, sp, domainNameText(ctx, d.Snapshot, d.Target.Version, pos, sp, name)))
					}
				}
				break
			}
		}
	}
	return result, nil, ctx.Err()
}
func recoveryDocument(view yamlview.View, offset int) (yamlview.Document, bool) {
	if i := slices.IndexFunc(view.Documents(), func(d yamlview.Document) bool { return spanIn(d.Span(), offset) }); i >= 0 {
		return view.Documents()[i], true
	}
	return yamlview.Document{}, false
}
func RecoverLocalTemplateDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) (result []Location, err error) {
	defer acatch(&err)
	result = []Location{}
	offset, oErr := snapshot.Offset(pos)
	view, vErr := parseView(ctx, snapshot)
	if oErr != nil || vErr != nil {
		return result, pick(oErr != nil, nil, ctx.Err())
	}
	original, found := recoveryDocument(view, offset)
	text, padding, bounded := snapshot.Text(), "", true
	if last := text[strings.LastIndexByte(text, '\n')+1:]; strings.Trim(last, " ") == "" {
		content := strings.TrimRight(text, " \r\n")
		line := content[strings.LastIndexByte(content, '\n')+1:]
		indent := len(line) - len(strings.TrimLeft(line, " "))
		bounded, padding = indent <= 256, strings.Repeat(" ", max(0, min(indent, 256)-len(last)))
	}
	acheck(ctx.Err())
	astop(!found || original.Complete() || !bounded || len(text) > 5*1024*1024-len(padding)-2)
	for _, suffix := range []string{"]", "}", "]]", "]}", "}]", "}}"} {
		acheck(ctx.Err())
		if loc, ok := recoveredTemplateLocation(resetInv(ctx), snapshot, original, amust(source.New(snapshot.URI(), snapshot.Revision(), text+padding+suffix)), version, offset, len(suffix)); ok {
			if len(result) > 0 && result[0] != loc {
				return result[:0], nil
			}
			addIf(&result, len(result) == 0, loc)
		}
	}
	return result, ctx.Err()
}
func recoveredTemplateLocation(ctx context.Context, original source.Snapshot, prior yamlview.Document, candidate source.Snapshot, version string, offset, closers int) (loc Location, ok bool) {
	defer acatch(nil)
	worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(candidate.Text()))
	doc, found := recoveryDocument(amust(yamlview.Parse(ctx, candidate)), offset)
	visits := 0
	astop(!found || !doc.Complete() || doc.Span().Start != prior.Span().Start)
	flows, safe := recoverySyntax(ctx, doc.Root(), len(original.Text()), 0, &visits)
	astop(!safe || flows != closers)
	astop(!recoveryScope(original, doc.Root(), amust(project(ctx, candidate, doc, version)), offset))
	bindings := amust(collectLocalBindings(ctx, candidate, version, offset, true))
	keys := selectedDomain(bindings, offset)
	astop(len(keys) != 1 || keys[0].owner != -1 || keys[0].kind != "template" || !workflowFieldName.MatchString(keys[0].name))
	key, decls, selected := keys[0], bindings.declarations[keys[0]], false
	for sp, ks := range bindings.queryPositions {
		selected = selected || spanIn(sp, offset) && sp.End <= len(original.Text()) && ks[key] && !bindings.queryAmbiguous[sp][key]
	}
	astop(bindings.declarationCount[key] != 1 || len(decls) != 1 || !selected || decls[0].span.Start < prior.Span().Start || decls[0].span.End > len(original.Text()))
	r, ok := spanRange(original, decls[0].span)
	return Location{string(original.URI()), r}, ok
}
func recoverySyntax(ctx context.Context, node yamlview.Node, originalEnd, depth int, visits *int) (int, bool) {
	*visits++
	if ctx.Err() != nil || *visits > 100000 || depth > 256 || node.Damaged() || node.Kind() == yamlview.Error || node.Kind() == yamlview.Alias || node.Span().End > originalEnd && node.Kind() == yamlview.Scalar {
		return 0, false
	}
	flows, kids := pick(node.Span().End > originalEnd && node.Span().Start < originalEnd && (strings.HasPrefix(node.Raw(), "[") || strings.HasPrefix(node.Raw(), "{")), 1, 0), []yamlview.Node(nil)
	for _, m := range node.Members() {
		if stringValue(m.Key) == "<<" {
			return 0, false
		}
		kids = append(kids, m.Key, m.Value)
	}
	for _, child := range append(kids, node.Elements()...) {
		c, safe := recoverySyntax(ctx, child, originalEnd, depth+1, visits)
		if !safe {
			return 0, false
		}
		flows += c
	}
	return flows, true
}
func recoveryScope(original source.Snapshot, root yamlview.Node, value any, offset int) bool {
	_, k, ok := ownedMeta(value)
	isBlock := func(n yamlview.Node) bool { return n.Kind() == yamlview.Mapping && !strings.HasPrefix(n.Raw(), "{") }
	isOrig := func(n yamlview.Node) bool {
		raw, err := original.Slice(n.Span())
		return n.Kind() != yamlview.Empty && !n.Damaged() && n.Span().End <= len(original.Text()) && err == nil && raw == n.Raw()
	}
	origMember := func(parent yamlview.Node, name string) (yamlview.Node, bool) {
		if i := slices.IndexFunc(parent.Members(), func(m yamlview.Member) bool { return stringValue(m.Key) == name }); i >= 0 {
			return parent.Members()[i].Value, isOrig(parent.Members()[i].Key)
		}
		return yamlview.Node{}, false
	}
	if !ok || schemaOnly(k) || !isBlock(root) || slices.ContainsFunc([]string{"apiVersion", "kind"}, func(f string) bool {
		n, ok := origMember(root, f)
		return !ok || n.Kind() != yamlview.Scalar || !isOrig(n)
	}) {
		return false
	}
	spec, ok := origMember(root, "spec")
	doIf(k == "CronWorkflow" && ok && isBlock(spec), func() { spec, ok = origMember(spec, "workflowSpec") })
	_, inherited := origMember(spec, "workflowTemplateRef")
	templates, hasT := origMember(spec, "templates")
	return ok && isBlock(spec) && !inherited && hasT && templates.Kind() == yamlview.Sequence && isOrig(templates) &&
		slices.ContainsFunc(spec.Members(), func(m yamlview.Member) bool {
			return spanIn(m.Value.Span(), offset) && isOrig(m.Key) && isOrig(m.Value)
		})
}
func addSpanKey(m *map[source.Span]map[renameKey]bool, span source.Span, key renameKey) {
	doIf(*m == nil, func() { *m = map[source.Span]map[renameKey]bool{} })
	doIf((*m)[span] == nil, func() { (*m)[span] = map[renameKey]bool{} })
	(*m)[span][key] = true
}
func (b *localRenameBindings) queryReference(k renameKey, sp source.Span) {
	doIf(b.readOnly && sp.End > sp.Start && !sharedAt(b.shared, sp), func() { addSpanKey(&b.queryPositions, sp, k) })
}
func (b *localRenameBindings) add(key renameKey, occ renameOccurrence) {
	switch other, ok := b.positions[occ.span]; {
	case b.err != nil:
	case occ.span.Start == occ.span.End:
		b.fail("empty rename location")
	case ok:
		setIf(&b.err, other != key, error(Refuse("AMBIGUOUS_BINDING", "source location has multiple binding identities")))
	default:
		b.positions[occ.span], b.symbols[key] = key, append(b.symbols[key], occ)
	}
}
func exactName(n yamlview.Node) (string, source.Span, bool) {
	name, raw, span := stringValue(n), n.Raw(), n.Span()
	switch {
	case name == "" || n.Kind() != yamlview.Scalar:
	case raw == name:
		return name, span, true
	case len(raw) >= 2 && (raw[0] == '\'' && raw[len(raw)-1] == '\'' || raw[0] == '"' && raw[len(raw)-1] == '"') && raw[1:len(raw)-1] == name:
		return name, source.Span{Start: span.Start + 1, End: span.End - 1}, true
	}
	return "", span, false
}
func (b *localRenameBindings) declare(owner int, kind string, n yamlview.Node) {
	b.resume()
	name, span, ok := exactName(n)
	if !ok || sharedAt(b.shared, span) {
		b.err = Refuse("DYNAMIC_REFERENCE", "declaration is not an exact static name")
	} else {
		key := renameKey{owner, kind, name}
		doIf(b.readOnly, func() {
			b.declarations[key] = append(b.declarations[key], renameOccurrence{span, -1})
			b.queryReference(key, span)
		})
		if _, exists := b.symbols[key]; exists {
			b.err = Refuse("AMBIGUOUS_BINDING", "duplicate local symbol")
		} else {
			b.symbols[key] = nil
			b.add(key, renameOccurrence{span, -1})
		}
	}
}
func (b *localRenameBindings) reference(owner int, kind string, n yamlview.Node, optional bool) {
	b.resume()
	if n.Kind() != yamlview.Empty {
		if name, span, ok := exactName(n); !ok {
			b.err = Refuse("DYNAMIC_REFERENCE", "reference is not an exact static name")
		} else {
			key := renameKey{owner, kind, name}
			b.queryReference(key, span)
			if _, exists := b.symbols[key]; b.readOnly && !b.uniq(key) {
			} else if !exists {
				do1(!optional, b.fail, "unknown local reference")
			} else {
				b.add(key, renameOccurrence{span, -1})
			}
		}
	}
}
func (b *localRenameBindings) callValue(n workflowValue, field string, args workflowValue, templates []workflowValue) int {
	b.resume()
	target := wm(n, field)
	name := wStr(target)
	if !b.readOnly {
		tn := member(n.node, field)
		if tn.Kind() == yamlview.Empty {
			return -1
		}
		if _, ok := b.symbols[renameKey{-1, "template", stringValue(tn)}]; !ok {
			b.err = Refuse("AMBIGUOUS_BINDING", "callee is not a unique local template")
			return -1
		}
		b.reference(-1, "template", tn, false)
	} else if !target.present || name == "" {
		return -1
	} else {
		b.reference(-1, "template", qNode(target), true)
	}
	cands := []int(nil)
	for i, t := range templates {
		addIf(&cands, wstr(t, "name") == name, i)
	}
	for _, k := range argKinds {
		for _, arg := range wm(args, k).Elements() {
			if !b.readOnly {
				doIf(len(cands) == 1, func() { b.reference(cands[0], "inputs."+k, member(arg.node, "name"), true) })
			} else if aname, span, exact := exactName(qNode(wm(arg, "name"))); exact {
				doIf(len(cands) == 1 && !sharedAt(b.shared, span) && b.declarationCount[renameKey{cands[0], "inputs." + k, aname}] == 0, func() { addSpanKey(&b.argumentContexts, span, renameKey{cands[0], "inputs." + k, ""}) })
				for _, owner := range cands {
					if key := (renameKey{owner, "inputs." + k, aname}); b.declarationCount[key] > 0 {
						doIf(len(cands) != 1, func() { addSpanKey(&b.queryAmbiguous, span, key) })
						b.queryReference(key, span)
					}
				}
			}
		}
	}
	if len(cands) == 1 {
		return cands[0]
	}
	return -1
}
func renameText(n yamlview.Node) (string, int, bool) {
	if n.Kind() != yamlview.Scalar {
		return "", 0, false
	}
	raw, value := n.Raw(), stringValue(n)
	if s, sp, ok := exactName(n); ok {
		return s, sp.Start, true
	}
	if at := strings.IndexByte(raw, '\n'); strings.HasPrefix(raw, "|") && at >= 0 {
		return raw[at+1:], n.Span().Start + at + 1, true
	}
	return "", n.Span().Start + pick(raw == "", 0, 1), value == "" && (raw == "" || raw == `""` || raw == "''")
}
func (b *localRenameBindings) block(o int, p string) {
	eachKey(b.symbols, func(k renameKey) { putIf(b.blocked, k, true, k.owner == o && strings.HasPrefix(k.kind, p)) })
}
func (b *localRenameBindings) blockRoot(owner int, root string) {
	do2(root == "workflow", b.block, -1, "workflow.parameters")
	do2(root == "inputs" || root == "outputs", b.block, owner, root+".")
	if root == "tasks" || root == "steps" {
		k := pick(root == "steps", "step", "task")
		b.block(owner, k)
		eachMap(b.calls, func(key renameKey, callee int) { do2(key.owner == owner && key.kind == k, b.block, callee, "outputs.") })
	}
}
func (b *localRenameBindings) chain(owner int, ref memberReference, base int, expr bool, visible map[renameKey]bool) {
	defer acatch(nil)
	b.resume()
	p := ref.parts
	astop(len(p) == 0)
	if p[0] == "$env" {
		each(pick(len(p) > 1 && p[1] != "*", []string{p[min(1, len(p)-1)]}, strings.Fields("inputs outputs workflow tasks steps")), func(r string) { b.blockRoot(owner, r) })
		return
	}
	bind := func(key renameKey, idx int) {
		span := source.Span{Start: ref.spans[idx].Start + base, End: ref.spans[idx].End + base}
		raw, _ := b.snapshot.Slice(span)
		if raw != p[idx] && b.readOnly {
			return
		}
		b.queryReference(key, span)
		_, ok := b.symbols[key]
		switch {
		case b.readOnly && !b.uniq(key):
		case !ok:
			b.fail("unknown local member")
		case raw != p[idx]:
			b.fail("encoded member is not an exact location")
		case expr && ref.dots[idx] >= 0 && !expressionName.MatchString(p[idx]):
			b.fail("non-identifier expression members require indexing")
		default:
			dot := -1
			doIf(expr && idx < len(ref.dots) && ref.dots[idx] >= 0, func() { dot = base + ref.dots[idx] })
			b.add(key, renameOccurrence{span, dot})
		}
	}
	switch p[0] {
	case "workflow":
		switch {
		case len(p) < 2 || p[1] == "*":
			b.blockRoot(owner, "workflow")
		case p[1] == "parameters" && (len(p) < 3 || p[2] == "*" || p[2] == "json" && !b.readOnly):
			b.block(-1, "workflow.parameters")
		case p[1] == "parameters":
			bind(renameKey{-1, "workflow.parameters", p[2]}, 2)
		case p[1] == "outputs":
			b.fail("global output access is not a local binding")
		}
	case "inputs", "outputs":
		switch {
		case p[0] == "outputs" && len(p) == 2 && p[1] == "result":
		case len(p) < 2 || p[1] == "*":
			b.blockRoot(owner, p[0])
		case p[1] != "parameters" && p[1] != "artifacts":
			b.fail("unknown input/output member")
		case len(p) < 3 || p[2] == "*":
			b.block(owner, p[0]+"."+p[1])
		default:
			bind(renameKey{owner, p[0] + "." + p[1], p[2]}, 2)
			do1(len(p) > 3 && p[3] != "*" && !(len(p) == 4 && p[3] == "path" && (p[1] == "artifacts" || p[0] == "outputs")), b.fail, "unknown local value member")
		}
	case "tasks", "steps":
		astop(len(p) == 2 && p[1] == "name")
		if len(p) < 2 || p[1] == "*" {
			b.blockRoot(owner, p[0])
			return
		}
		key := renameKey{owner, pick(p[0] == "steps", "step", "task"), p[1]}
		if b.readOnly && len(ref.spans) > 1 {
			if span := (source.Span{Start: ref.spans[1].Start + base, End: ref.spans[1].End + base}); sliceEq(b.snapshot, span, p[1]) {
				b.queryReference(key, span)
				b.visibility[span] = maps.Clone(visible)
			}
		}
		if !visible[key] {
			b.fail("task/step is not visible in this context")
			return
		}
		bind(key, 1)
		astop(b.readOnly && !b.uniq(key))
		callee, ok := b.calls[key]
		switch {
		case len(p) < 3 || p[2] == "*":
			do2(ok, b.block, callee, "outputs.")
		case p[2] != "outputs":
			do1(!slices.Contains(strings.Fields("id ip status exitCode startedAt finishedAt hostNodeName"), p[2]) || len(p) != 3, b.fail, "unknown task/step member")
		case !ok || callee < 0:
			if b.readOnly && len(p) >= 5 && (p[3] == "parameters" || p[3] == "artifacts") && p[4] != "*" {
				span := source.Span{Start: ref.spans[4].Start + base, End: ref.spans[4].End + base}
				addIf(&b.externalOutputs, sliceEq(b.snapshot, span, p[4]), queryOutputReference{key, p[3], p[4], span})
			}
			b.fail("unknown output producer")
		case len(p) < 4 || p[3] == "*":
			b.block(callee, "outputs.")
		case p[3] == "result" && len(p) == 4:
		case p[3] != "parameters" && p[3] != "artifacts":
			b.fail("unknown output member")
		case len(p) < 5 || p[4] == "*":
			b.block(callee, "outputs."+p[3])
		default:
			bind(renameKey{callee, "outputs." + p[3], p[4]}, 4)
			do1(len(p) > 5 && p[5] != "*", b.fail, "unknown task output value member")
		}
	}
}
func (b *localRenameBindings) parseTag(owner int, sub string, base int, expr, requireStatic bool, visible map[renameKey]bool) {
	refs, err := []memberReference(nil), error(nil)
	if expr {
		if refs, err = expressionReferences(b.ctx, sub); err != nil {
			setIf(&b.err, !b.readOnly || !requireStatic, fmt.Errorf("invalid expression: %w", err))
			return
		}
	} else {
		refs = memberReferences(sub)
		strict := requireStatic || len(refs) > 0 && (slices.Contains(strings.Fields("inputs outputs tasks steps"), refs[0].parts[0]) || refs[0].parts[0] == "workflow" && len(refs[0].parts) > 1 && refs[0].parts[1] == "parameters")
		if strict && (len(refs) != 1 || strings.Join(refs[0].parts, ".") != strings.TrimSpace(sub)) {
			setIf(&b.err, !b.readOnly || !requireStatic, errors.New("simple tags require a static dotted variable"))
			return
		}
	}
	each(refs, func(ref memberReference) { b.chain(owner, ref, base, expr, visible) })
}
func (b *localRenameBindings) scalar(owner int, n yamlview.Node, expr bool, visible map[renameKey]bool) {
	b.resume()
	if expr || strings.Contains(n.Raw(), "{{") {
		if text, base, ok := renameText(n); !ok {
			b.fail("reference has no exact source mapping")
		} else if expr && !strings.Contains(text, "{{") {
			b.parseTag(owner, text, base, true, false, visible)
		} else if !eachTemplateTag(text, func(sub string, off int, e bool) bool {
			b.parseTag(owner, sub, base+off, e, false, visible)
			return true
		}) {
			b.fail("unfinished template tag")
		}
	}
}
func (b *localRenameBindings) scanValue(owner int, n workflowValue, visible map[renameKey]bool, path []string) {
	b.resume()
	if err := b.ctx.Err(); err != nil || !b.readOnly && b.err != nil {
		setIf(&b.err, err != nil, err)
	} else if mode := renameFieldMode(path); n.Kind() == yamlview.Scalar || mode == renameVariableField && (b.readOnly || !strings.Contains(n.node.Raw(), "{{")) {
		if node := qNode(n); node.Kind() == yamlview.Empty {
		} else if mode != renameVariableField || strings.Contains(node.Raw(), "{{") {
			b.scalar(owner, node, mode == renameExpressionField, visible)
		} else if text, base, ok := renameText(node); !ok {
			setIf(&b.err, !b.readOnly, errors.New("raw variable has no exact location"))
		} else {
			trimmed := strings.TrimLeft(text, " \t\r\n")
			after, expr := strings.CutPrefix(trimmed, "=")
			b.parseTag(owner, after, base+len(text)-len(trimmed)+pick(expr, 1, 0), expr, true, visible)
		}
	} else {
		if values, ok := n.value.(M); n.origin == "exact" && ok {
			each(n.node.Members(), func(m yamlview.Member) {
				_, ex := values[stringValue(m.Key)]
				doIf(!b.readOnly || ex, func() { b.scalar(owner, m.Key, false, visible) })
			})
		}
		each(n.Members(), func(m workflowMemberValue) {
			doIf(!b.readOnly || m.Name != "inline", func() { b.scanValue(owner, m.Value, visible, cpath(path, m.Name)) })
		})
		each(n.Elements(), func(v workflowValue) { b.scanValue(owner, v, visible, cpath(path, "*")) })
	}
}
func (b *localRenameBindings) taskNames(owner int, n yamlview.Node, depends bool) {
	defer acatch(nil)
	b.resume()
	astop(n.Kind() == yamlview.Empty)
	text, base, ok := renameText(n)
	do1(!ok, b.fail, "task selection is not exact")
	astop(!ok)
	occs, err := []dependsOccurrence(nil), error(nil)
	if depends {
		occs, err = parseDepends(text)
		setIf(&b.err, err != nil, err)
		astop(err != nil)
	} else {
		for i := 0; i < len(text); {
			if !idByte(text[i]) {
				i++
			} else {
				start := i
				i = scanWhile(text, i, idByte)
				addIf(&occs, start == 0 || text[start-1] != '.', dependsOccurrence{name: text[start:i], span: source.Span{Start: start, End: i}})
			}
		}
	}
	for _, occ := range occs {
		key, span := renameKey{owner, "task", occ.name}, source.Span{Start: base + occ.span.Start, End: base + occ.span.End}
		b.queryReference(key, span)
		if !b.readOnly || b.uniq(key) {
			_, ok := b.symbols[key]
			do1(!ok, b.fail, "unknown DAG target or dependency")
			astop(!ok)
			b.add(key, renameOccurrence{span, -1})
		}
	}
}
func collectLocalBindings(ctx context.Context, s source.Snapshot, version string, selected int, readOnly bool) (b *localRenameBindings, err error) {
	defer acatch(&err)
	worktrace.Inc(ctx, worktrace.DomainPasses, worktrace.DomainBindingPasses)
	b = &localRenameBindings{ctx: ctx, snapshot: s, readOnly: readOnly, symbols: map[renameKey][]renameOccurrence{}, declarations: map[renameKey][]renameOccurrence{}, positions: map[source.Span]renameKey{}, calls: map[renameKey]int{}, declarationCount: map[renameKey]int{}, blocked: map[renameKey]bool{}, queryPositions: map[source.Span]map[renameKey]bool{}, queryAmbiguous: map[source.Span]map[renameKey]bool{}, visibility: map[source.Span]map[renameKey]bool{}}
	doc, found := recoveryDocument(amust(parseView(ctx, s)), selected)
	areqf(found && doc.Complete(), "resource is incomplete")
	root, projected := doc.Root(), amust(project(ctx, s, doc, version))
	_, k, ok := ownedMeta(projected)
	areq(ok && !schemaOnly(k) && (readOnly || k == "Workflow" || k == "CronWorkflow"), Refuse("UNMODELED_BINDING", "only closed Workflow and CronWorkflow symbols can be renamed"))
	worktrace.Inc(ctx, worktrace.DomainResources)
	if readOnly {
		b.queryOrigin, b.declarationCount, b.shared = k+" \u00b7 document namespace: "+cmp.Or(qstr(projected, "metadata", "namespace"), "unspecified")+" \u00b7 source: "+string(s.URI()), semanticDeclarations(projected, k), sharedOrigins(ctx, s, doc, version)
	}
	var closed func(yamlview.Node, []string) bool
	closed = func(n yamlview.Node, path []string) bool {
		if n.Kind() == yamlview.Alias || n.Damaged() {
			return false
		}
		for _, m := range n.Members() {
			key := stringValue(m.Key)
			next := cpath(path, pick(len(path) > 0 && path[len(path)-1] == "hooks", "*", key))
			if key == "<<" || renameControlPath(next) && (key != "templateRef" || slices.ContainsFunc([]string{"name", "template"}, func(f string) bool {
				v, _, ex := exactName(member(m.Value, f))
				return !ex || strings.Contains(v, "{{")
			})) || !closed(m.Value, next) {
				return false
			}
			b.staticExternalCalls = b.staticExternalCalls || renameControlPath(next)
		}
		return !slices.ContainsFunc(n.Elements(), func(v yamlview.Node) bool { return !closed(v, cpath(path, "*")) })
	}
	areq(readOnly || closed(root, nil), Refuse("UNMODELED_BINDING", "derived, inherited, external or exported bindings prevent local rename"))
	effRoot := workflowValue{projected, root, "exact", true, b.shared}
	spec, specPath := specOf(effRoot, k)
	templates := wm(spec, "templates").Elements()
	each(wm(spec, "arguments", "parameters").Elements(), func(p workflowValue) { b.declare(-1, "workflow.parameters", qNode(wm(p, "name"))) })
	for i, t := range templates {
		b.templates = append(b.templates, t.node)
		b.declare(-1, "template", qNode(wm(t, "name")))
		for _, p := range ioKinds {
			each(wm(t, p[0], p[1]).Elements(), func(v workflowValue) { b.declare(i, p[0]+"."+p[1], qNode(wm(v, "name"))) })
		}
		each(dagTasks(t), func(task workflowValue) { b.declare(i, "task", qNode(wm(task, "name"))) })
		eachStep(t, func(step workflowValue) { b.declare(i, "step", qNode(wm(step, "name"))) })
	}
	hooksValue := func(n workflowValue) {
		each(wm(n, "hooks").Members(), func(h workflowMemberValue) { b.callValue(h.Value, "template", wm(h.Value, "arguments"), templates) })
	}
	noWTR := wm(spec, "workflowTemplateRef").Kind() == yamlview.Empty
	doIf(!readOnly || noWTR, func() { b.callValue(spec, "entrypoint", wm(spec, "arguments"), templates) })
	doIf(!readOnly || noWTR || !wfFeat(version, externalExit), func() { b.callValue(spec, "onExit", wm(spec, "arguments"), templates) })
	hooksValue(spec)
	for i, t := range templates {
		b.callValue(t, "onExit", workflowValue{}, templates)
		hooksValue(t)
		bindCall := func(item workflowValue, kind string) {
			b.calls[renameKey{i, kind, wstr(item, "name")}] = b.callValue(item, "template", wm(item, "arguments"), templates)
			b.callValue(item, "onExit", workflowValue{}, templates)
			hooksValue(item)
		}
		each(dagTasks(t), func(task workflowValue) { bindCall(task, "task") })
		eachStep(t, func(step workflowValue) { bindCall(step, "step") })
	}
	for i, t := range templates {
		all, edges, tPath := map[renameKey]bool{}, map[string][]string{}, cpath(specPath, "templates", "*")
		taskPath, stepPath, tasks := cpath(tPath, "dag", "tasks", "*"), cpath(tPath, "steps", "*", "*"), dagTasks(t)
		b.taskNames(i, qNode(wm(t, "dag", "target")), false)
		for _, task := range tasks {
			name := wstr(task, "name")
			all[renameKey{i, "task", name}] = true
			each(wm(task, "dependencies").Elements(), func(dep workflowValue) {
				b.reference(i, "task", qNode(dep), false)
				edges[name] = append(edges[name], wStr(dep))
			})
			if dep := wm(task, "depends"); dep.Kind() != yamlview.Empty {
				b.taskNames(i, qNode(dep), true)
				occs, _ := parseDepends(wStr(dep))
				each(occs, func(occ dependsOccurrence) { edges[name] = append(edges[name], occ.name) })
			}
		}
		scanMembers := func(holder workflowValue, self renameKey, vis map[renameKey]bool, basePath []string) {
			each(holder.Members(), func(m workflowMemberValue) {
				doIf(!readOnly || m.Name != "inline", func() {
					v := vis
					doIf(m.Name == "hooks", func() { v = pick(vis == nil, map[renameKey]bool{}, maps.Clone(vis)); v[self] = true })
					b.scanValue(i, m.Value, v, cpath(basePath, m.Name))
				})
			})
		}
		for _, task := range tasks {
			visible, name := map[renameKey]bool{}, wstr(task, "name")
			var anc func(string)
			anc = func(n string) {
				each(edges[n], func(dep string) {
					key := renameKey{i, "task", dep}
					doIf(!visible[key], func() { visible[key] = true; anc(dep) })
				})
			}
			anc(name)
			scanMembers(task, renameKey{i, "task", name}, visible, taskPath)
		}
		previous := map[renameKey]bool{}
		each(wm(t, "steps").Elements(), func(group workflowValue) {
			each(group.Elements(), func(step workflowValue) {
				scanMembers(step, renameKey{i, "step", wstr(step, "name")}, previous, stepPath)
			})
			each(group.Elements(), func(step workflowValue) {
				k := renameKey{i, "step", wstr(step, "name")}
				previous[k], all[k] = true, true
			})
		})
		each(t.Members(), func(m workflowMemberValue) {
			doIf(m.Name != "dag" && m.Name != "steps", func() {
				b.scanValue(i, m.Value, pick(m.Name == "outputs", all, map[renameKey]bool{}), cpath(tPath, m.Name))
			})
		})
	}
	each(spec.Members(), func(m workflowMemberValue) {
		doIf(m.Name != "templates", func() { b.scanValue(-1, m.Value, nil, cpath(specPath, m.Name)) })
	})
	each(effRoot.Members(), func(m workflowMemberValue) {
		doIf(m.Name != "spec", func() { b.scanValue(-1, m.Value, nil, []string{m.Name}) })
	})
	return b, pick(readOnly, ctx.Err(), b.err)
}
func renameSelection(ctx context.Context, s source.Snapshot, version string, pos source.Position) (b *localRenameBindings, key renameKey, occ renameOccurrence, err error) {
	defer acatch(&err)
	at := amust(s.Offset(pos))
	b = amust(collectLocalBindings(ctx, s, version, at, false))
	for k, occs := range b.symbols {
		for _, o := range occs {
			if spanIn(o.span, at) {
				areq(!b.staticExternalCalls || k.kind == "template", Refuse("UNMODELED_BINDING", "external call arguments and outputs require a cross-resource binding proof; only independent local template names can be renamed"))
				areq(!b.blocked[k], Refuse("DYNAMIC_REFERENCE", fmt.Sprintf("indirect or dynamic access prevents proving all references to %q", k.name)))
				return b, k, o, nil
			}
		}
	}
	return b, renameKey{}, renameOccurrence{}, Refuse("NO_RENAMABLE_SYMBOL", "position has no unique local symbol")
}
func PrepareRename(ctx context.Context, s source.Snapshot, version string, pos source.Position) (res any, err error) {
	defer acatch(&err)
	_, key, o, sErr := renameSelection(ctx, s, version, pos)
	acheck(sErr)
	return M{"range": spanLocation(s, o.span).Range, "placeholder": key.name}, nil
}
func RenameLocal(ctx context.Context, s source.Snapshot, version string, pos source.Position, newName string) (plan edit.Plan, err error) {
	defer acatch(&err)
	b, key, _, sErr := renameSelection(ctx, s, version, pos)
	acheck(sErr)
	valid, nextKey := pick(isNamedKind(key.kind), len(newName) <= 128 && workflowFieldName.MatchString(newName) && (key.kind != "task" || newName == "" || newName[0] < '0' || newName[0] > '9'), parameterName.MatchString(newName)), renameKey{key.owner, key.kind, newName}
	_, exists := b.symbols[nextKey]
	areqf(valid && newName != key.name, "invalid or unchanged local symbol name")
	areqf(!exists, "new name conflicts with a local symbol")
	plan = edit.Plan{BaseRevision: s.Revision()}
	for _, o := range b.symbols[key] {
		span, val := o.span, newName
		if o.dot >= 0 && !expressionName.MatchString(newName) {
			areqf(o.dot+1 == span.Start, "member conversion would change intervening syntax")
			span.Start, val = o.dot, "['"+newName+"']"
		}
		old, _ := s.Slice(span)
		plan.Replacements = append(plan.Replacements, edit.Replacement{Span: span, ExpectedText: old, NewText: val})
	}
	slices.SortFunc(plan.Replacements, func(a, b edit.Replacement) int { return cmp.Compare(a.Span.Start, b.Span.Start) })
	after := amust(collectLocalBindings(ctx, amust(edit.Apply(s, s.Revision()+1, plan)), version, plan.Replacements[0].Span.Start, false))
	areqf(len(after.symbols[nextKey]) == len(b.symbols[key]), "rename changed the proven reference set")
	return plan, nil
}
func renameFieldMode(p []string) renameFieldKind {
	s, ok := strings.CutPrefix(strings.Join(p, "/"), "spec/")
	if !ok {
		return renameTaggedField
	}
	s = strings.TrimPrefix(s, "workflowSpec/")
	if parts := strings.Split(s, "/"); len(parts) == 4 && parts[0] == "workflowMetadata" && parts[1] == "labelsFrom" && parts[3] == "expression" {
		return renameExpressionField
	}
	art := func(a string) renameFieldKind {
		return pick(a == "fromExpression", renameExpressionField, pick(a == "from", renameVariableField, renameTaggedField))
	}
	coll := func(c string) renameFieldKind {
		return pick(strings.HasPrefix(c, "artifacts/*/"), art(strings.TrimPrefix(c, "artifacts/*/")), pick(c == "parameters/*/valueFrom/expression", renameExpressionField, pick(c == "parameters/*/valueFrom/parameter", renameVariableField, renameTaggedField)))
	}
	inTmpl := strings.HasPrefix(s, "templates/*/") || strings.HasPrefix(s, "templateDefaults/")
	s = strings.TrimPrefix(strings.TrimPrefix(s, "templates/*/"), "templateDefaults/")
	if s == "retryStrategy/expression" || inTmpl && s == "data/transformation/*/expression" {
		return renameExpressionField
	}
	if inTmpl {
		switch {
		case strings.HasPrefix(s, "data/source/artifactPaths/"), strings.HasPrefix(s, "resource/manifestFrom/artifact/"):
			return art(strings.TrimPrefix(strings.TrimPrefix(s, "data/source/artifactPaths/"), "resource/manifestFrom/artifact/"))
		case strings.HasPrefix(s, "inputs/"), strings.HasPrefix(s, "outputs/"):
			return coll(s[strings.IndexByte(s, '/')+1:])
		case strings.HasPrefix(s, "dag/tasks/*/"), strings.HasPrefix(s, "steps/*/*/"):
			s = strings.TrimPrefix(strings.TrimPrefix(s, "dag/tasks/*/"), "steps/*/*/")
		case !strings.HasPrefix(s, "hooks/"):
			return renameTaggedField
		}
	}
	if rest, cut := strings.CutPrefix(s, "hooks/"); cut {
		_, after, ok := strings.Cut(rest, "/")
		s = pick(ok, after, "")
	}
	return pick(s == "expression", renameExpressionField, pick(strings.HasPrefix(s, "arguments/"), coll(strings.TrimPrefix(s, "arguments/")), renameTaggedField))
}
func renameControlPath(path []string) bool {
	p := strings.TrimPrefix(strings.TrimPrefix(strings.Join(path, "/"), "spec/workflowSpec/"), "spec/")
	return p == "workflowTemplateRef" || p == "templates/*/outputs/parameters/*/globalName" || p == "templates/*/outputs/artifacts/*/globalName" ||
		slices.ContainsFunc([]string{"hooks/*/", "templates/*/hooks/*/", "templates/*/dag/tasks/*/", "templates/*/steps/*/*/", "templates/*/dag/tasks/*/hooks/*/", "templates/*/steps/*/*/hooks/*/"}, func(prefix string) bool { return p == prefix+"inline" || p == prefix+"templateRef" })
}
func ResourceRenameAt(ctx context.Context, snapshot source.Snapshot, pos source.Position) (found bool, err error) {
	defer acatch(&err)
	at, view := amust(snapshot.Offset(pos)), amust(parseView(ctx, snapshot))
	contains := func(n yamlview.Node) bool {
		return n.Kind() != yamlview.Empty && at >= n.Span().Start && at <= n.Span().End
	}
	var refAt func(yamlview.Node) bool
	refAt = func(n yamlview.Node) bool {
		return contains(n) && ctx.Err() == nil && (slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool {
			k := stringValue(m.Key)
			return (k == "templateRef" || k == "workflowTemplateRef") && contains(member(m.Value, "name")) || refAt(m.Value)
		}) || slices.ContainsFunc(n.Elements(), refAt))
	}
	for _, doc := range view.Documents() {
		if root := doc.Root(); contains(root) && owned(mstr(root, "apiVersion"), mstr(root, "kind")) {
			return isTmpl(mstr(root, "kind")) && contains(mn(root, "metadata", "name")) || refAt(member(root, "spec")), ctx.Err()
		}
	}
	return false, ctx.Err()
}
func resourceRenameInputs(ctx context.Context, w workspace.Workspace) (resources []resource, uses []resourceNameUse, err error) {
	defer acatch(&err)
	var complete map[string]bool
	resources, complete, _, _ = externalResources(ctx, w, false)
	for _, d := range w.Documents {
		areq(complete[d.Target.ID], Refuse("INDEX_INCOMPLETE", "resource rename requires a complete scope"))
		each(amust(parseView(ctx, d.Snapshot)).Documents(), func(doc yamlview.Document) {
			_, k, ok := ownedMeta(amust(project(ctx, d.Snapshot, doc, d.Target.Version)))
			areq(!ok || !schemaOnly(k), Refuse("UNMODELED_BINDING", "schema-only resources do not have a complete rename binding model"))
		})
	}
	uses = []resourceNameUse{}
	for i, r := range resources {
		acheck(ctx.Err())
		modeled, call := map[source.Span]int{}, 0
		externalCalls(r, func(ref, _ workflowValue, _ bool) {
			name, cluster := wm(ref, "name"), wm(ref, "clusterScope")
			key, known := candidateIdentity(r, ref)
			loc := nodeLoc(r.document.Snapshot, name.node)
			areq(!(r.namespace == "" && (!cluster.present || cluster.value == false)), Refuse("TARGET_UNKNOWN", "unknown namespace prevents proving resource rename", loc))
			areq(known && key.name != "" && !strings.ContainsAny(key.name, "{}"), Refuse("DYNAMIC_REFERENCE", "dynamic reference prevents proving resource rename", loc))
			areq(key.kind != "WorkflowTemplate" || staticNS(key.namespace), Refuse("TARGET_UNKNOWN", "unknown namespace prevents proving resource rename", loc))
			modeled[ref.Span()], uses, call = modeled[ref.Span()]+1, append(uses, resourceNameUse{i, call, name, key}), call+1
		})
		walkWF(r.semanticSpec, func(n workflowValue) {
			acheck(ctx.Err())
			for _, m := range n.Members() {
				areq(m.Name != "inline", Refuse("UNMODELED_BINDING", "inline template bindings are not modeled for resource rename"))
				if m.Name == "templateRef" || m.Name == "workflowTemplateRef" {
					areq(modeled[m.Value.Span()] > 0, Refuse("UNMODELED_BINDING", "nested reference is not modeled for resource rename"))
					modeled[m.Value.Span()]--
				}
			}
		})
		areq(!slices.ContainsFunc(slices.Collect(maps.Values(modeled)), func(n int) bool { return n != 0 }), Refuse("UNMODELED_BINDING", "resource reference walk is incomplete"))
	}
	return resources, uses, ctx.Err()
}
func selectResourceRename(ctx context.Context, w workspace.Workspace, uri string, pos source.Position) (sel resourceRenameSelection, err error) {
	defer acatch(&err)
	areq(w.Config.ReferencePolicy == "closed", Refuse("REFERENCE_POLICY_OPEN", "resource rename requires closed reference policy"))
	idx := slices.IndexFunc(w.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri })
	areq(idx >= 0 && !w.IncompleteScopes[w.Documents[idx].Target.ID], Refuse("INDEX_INCOMPLETE", "resource rename requires the complete selected scope"))
	sel.input = scopeWS(w, w.Documents[idx].Target.ID)
	iErr := error(nil)
	sel.resources, sel.uses, iErr = resourceRenameInputs(WithLogicalResult(ctx), sel.input)
	acheck(iErr)
	selected, decls, exact := false, []Location(nil), []resourceNameUse{}
	choose := func(n workflowValue, r resource, key externalIdentity) {
		loc := nodeLoc(r.document.Snapshot, n.node)
		doIf(hasPos(loc, uri, pos), func() { sel.identity, sel.selection, selected = key, loc, true })
	}
	for i, r := range sel.resources {
		doIf(isTmpl(r.kind), func() {
			name, key := workflowValue{r.name, mn(r.root, "metadata", "name"), "exact", true, r.shared}, resID(r)
			choose(name, r, key)
			sel.occurrences = append(sel.occurrences, resourceNameUse{i, -1, name, key})
		})
	}
	each(sel.uses, func(u resourceNameUse) { choose(u.name, sel.resources[u.resource], u.identity) })
	areq(selected && len(sel.identity.name) <= 253 && resourceNamePattern.MatchString(sel.identity.name), Refuse("NO_RENAMABLE_SYMBOL", "position has no static resource name with known namespace"))
	areq(sel.identity.kind != "WorkflowTemplate" || staticNS(sel.identity.namespace), Refuse("TARGET_UNKNOWN", "position has no static resource name with known namespace", sel.selection))
	each(sel.resources, func(r resource) {
		addIf(&decls, resID(r) == sel.identity, nodeLoc(r.document.Snapshot, mn(r.root, "metadata", "name")))
	})
	areq(len(decls) > 0, Refuse("TARGET_UNKNOWN", "resource name does not have a known declaration", sel.selection))
	areq(len(decls) == 1, Refuse("AMBIGUOUS_BINDING", "resource name does not have a unique declaration", decls...))
	for _, use := range append(sel.occurrences, sel.uses...) {
		doIf(use.identity == sel.identity, func() {
			areq(exactResName(use.name), Refuse("AMBIGUOUS_BINDING", "resource name has shared, derived or ambiguous source"))
			exact = append(exact, use)
		})
	}
	sel.occurrences = exact
	return sel, ctx.Err()
}
func PrepareResourceRename(ctx context.Context, w workspace.Workspace, uri string, pos source.Position) (res any, files []source.URI, err error) {
	defer acatch(&err)
	selected := amust(selectResourceRename(ctx, w, uri, pos))
	acheck(safeScopeChange(ctx, selected.input, selected.input, selected.identity.target))
	seen := map[source.URI]bool{}
	each(selected.occurrences, func(u resourceNameUse) { seen[selected.resources[u.resource].document.Snapshot.URI()] = true })
	return M{"range": selected.selection.Range, "placeholder": selected.identity.name}, slices.Sorted(maps.Keys(seen)), nil
}
func resourceBindings(resources []resource, uses []resourceNameUse) map[string]string {
	decls, ids, ordinals, bindings := map[externalIdentity][]int{}, make([]string, len(resources)), map[source.URI]int{}, map[string]string{}
	for i, r := range resources {
		uri := r.document.Snapshot.URI()
		ids[i], ordinals[uri], decls[resID(r)] = fmt.Sprintf("%s\n%d", uri, ordinals[uri]), ordinals[uri]+1, append(decls[resID(r)], i)
	}
	for _, use := range uses {
		key, cands := fmt.Sprintf("%s\n%d", ids[use.resource], use.call), decls[use.identity]
		bindings[key] = "unresolved"
		doIf(len(cands) == 1, func() { bindings[key] = ids[cands[0]] })
	}
	return bindings
}
func RenameResource(ctx context.Context, w workspace.Workspace, uri string, pos source.Position, newName string) (plans map[source.URI]edit.Plan, err error) {
	defer acatch(&err)
	selected := amust(selectResourceRename(ctx, w, uri, pos))
	areqf(len(newName) <= 253 && resourceNamePattern.MatchString(newName) && newName != selected.identity.name, "invalid or unchanged resource name")
	nextID := selected.identity
	nextID.name = newName
	areqf(!slices.ContainsFunc(selected.resources, func(r resource) bool { return resID(r) == nextID }), "new resource name conflicts with a declaration")
	plans = map[source.URI]edit.Plan{}
	for _, use := range selected.occurrences {
		r := selected.resources[use.resource]
		part, ok := scalarPlan(r.document.Snapshot, use.name.node, newName)
		areqf(ok && use.name.node.Kind() == yamlview.Scalar, "resource name cannot be edited independently")
		key := r.document.Snapshot.URI()
		plan := plans[key]
		plan.BaseRevision, plan.Replacements = part.BaseRevision, append(plan.Replacements, part.Replacements...)
		plans[key] = plan
	}
	after := selected.input
	after.Documents = slices.Clone(selected.input.Documents)
	for i, d := range after.Documents {
		plan, changed := plans[d.Snapshot.URI()]
		doIf(changed, func() { after.Documents[i].Snapshot = amust(edit.Apply(d.Snapshot, d.Snapshot.Revision()+1, plan)) })
	}
	resources, uses, rErr := resourceRenameInputs(WithLogicalResult(ctx), after)
	acheck(rErr)
	areqf(maps.Equal(resourceBindings(selected.resources, selected.uses), resourceBindings(resources, uses)), "rename changed an external binding")
	acheck(safeScopeChange(ctx, selected.input, after, selected.identity.target))
	return plans, ctx.Err()
}
func noNewErrors(before, after []Diagnostic, withURI bool, msg string) error {
	key, counts := func(d Diagnostic) string { return pick(withURI, d.URI+"\n", "") + d.Code + "\n" + d.Message }, map[string]int{}
	each(before, func(d Diagnostic) { doIf(d.Severity == "Error", func() { counts[key(d)]++ }) })
	return pick(slices.ContainsFunc(after, func(d Diagnostic) bool {
		if d.Severity != "Error" {
			return false
		}
		k := key(d)
		counts[k]--
		return counts[k] < 0
	}), errors.New(msg), nil)
}
func safePlan(ctx context.Context, s source.Snapshot, version string, plan edit.Plan) (err error) {
	defer acatch(&err)
	before, after := AnalyzeSchema(WithLogicalResult(ctx), s, version), AnalyzeSchema(WithLogicalResult(ctx), amust(edit.Apply(s, s.Revision()+1, plan)), version)
	areq(len(before.NotEvaluated) == 0 && len(after.NotEvaluated) == 0, Refuse("INDEX_INCOMPLETE", "analysis is incomplete"))
	return noNewErrors(before.Diagnostics, after.Diagnostics, false, "edit introduces an error")
}
func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := range len(a) {
		cur := make([]int, len(b)+1)
		cur[0] = i + 1
		for j := range len(b) {
			cur[j+1] = min(cur[j]+1, prev[j+1]+1, prev[j]+pick(a[i] == b[j], 0, 1))
		}
		prev = cur
	}
	return prev[len(b)]
}
func FieldFixes(ctx context.Context, s source.Snapshot, version string, requested Range) (fixes []Fix) {
	fixes = []Fix{}
	for _, d := range AnalyzeSchema(ctx, s, version).Diagnostics {
		if d.Code != "SCHEMA_UNKNOWN_FIELD" || d.PositionKind != "exact" || d.Range.Start.Line < requested.Start.Line || d.Range.Start.Line > requested.End.Line {
			continue
		}
		field, err := queryField(ctx, s, version, srcPos(d.Range.Start))
		if err != nil || !field.key || field.name == "" || field.schema == nil || s.Text()[field.span.Start:field.span.End] != field.name {
			continue
		}
		query, err := sqLookup(ctx, field.schema, field.path, field.value)
		if err != nil {
			continue
		}
		cands := map[string]bool{}
		each(query.Nodes, func(sch *jsonschema.Schema) {
			eachKey(sch.Properties, func(name string) { putIf(cands, name, true, !field.existing[name] && distance(name, field.name) == 1) })
		})
		for _, name := range slices.Sorted(maps.Keys(cands)) {
			if k, err := sqType(ctx, field.schema, cpath(field.path, name), field.value); err == nil && slices.Contains(strings.Fields("string integer number boolean"), k) {
				plan := edit.Plan{BaseRevision: s.Revision(), Replacements: []edit.Replacement{{Span: field.span, ExpectedText: field.name, NewText: name}}}
				addIf(&fixes, safePlan(ctx, s, version, plan) == nil, Fix{"Replace field with " + name, "FIX_FIELD_NAME", plan})
			}
		}
	}
	return fixes
}
func PlanEdits(s source.Snapshot, plan edit.Plan) []M {
	res := make([]M, 0, len(plan.Replacements))
	for _, r := range plan.Replacements {
		res = append(res, M{"range": spanLocation(s, r.Span).Range, "newText": r.NewText})
	}
	return res
}
func SafeScopePlan(ctx context.Context, w workspace.Workspace, doc workspace.Document, plan edit.Plan) (err error) {
	defer acatch(&err)
	areq(!w.IncompleteScopes[doc.Target.ID], Refuse("INDEX_INCOMPLETE", "scope input is incomplete"))
	before := scopeWS(w, doc.Target.ID)
	return safeScopeChange(ctx, before, replaceSnapshot(before, amust(edit.Apply(doc.Snapshot, doc.Snapshot.Revision()+1, plan))), doc.Target.ID)
}
func safeScopeChange(ctx context.Context, before, after workspace.Workspace, target string) (err error) {
	defer acatch(&err)
	collect := func(input workspace.Workspace) (diags []Diagnostic) {
		ctx := WithLogicalResult(ctx)
		for _, d := range input.Documents {
			res := AnalyzeSchema(ctx, d.Snapshot, d.Target.Version)
			areq(len(res.NotEvaluated) == 0, Refuse("INDEX_INCOMPLETE", "scope analysis is incomplete"))
			diags = append(diags, res.Diagnostics...)
		}
		extDiags, _, complete, _ := external(ctx, input, nil)
		areq(complete[target], Refuse("INDEX_INCOMPLETE", "external scope analysis is incomplete"))
		return append(diags, extDiags...)
	}
	return noNewErrors(collect(before), collect(after), true, "edit introduces a scope error")
}
func SafeLocalPlan(ctx context.Context, w workspace.Workspace, d workspace.Document, plan edit.Plan) (err error) {
	defer acatch(&err)
	after := d
	after.Snapshot = amust(edit.Apply(d.Snapshot, d.Snapshot.Revision()+1, plan))
	acheck(safePlan(ctx, d.Snapshot, d.Target.Version, plan))
	areqf(reflect.DeepEqual(amust(localEditBoundary(WithLogicalResult(ctx), w, d)), amust(localEditBoundary(WithLogicalResult(ctx), w, after))), "edit changes a resource identity, exported template or external call")
	return ctx.Err()
}
func localEditBoundary(ctx context.Context, w workspace.Workspace, d workspace.Document) (result []string, err error) {
	defer acatch(&err)
	result = []string{}
	for _, doc := range amust(parseView(ctx, d.Snapshot)).Documents() {
		value := amust(project(ctx, d.Snapshot, doc, d.Target.Version))
		api, k, ok := ownedMeta(value)
		if !ok {
			continue
		}
		meta := qm(value, "metadata")
		boundary := []any{[]any{api, k, qm(meta, "name"), qm(meta, "generateName"), qm(meta, "namespace"), w.Config.DefaultNamespace}}
		addIf(&boundary, isTmpl(k), qm(value, "spec"))
		var calls func(any)
		calls = func(v any) {
			if n, ok := v.(M); ok {
				addIf(&boundary, n["templateRef"] != nil || n["workflowTemplateRef"] != nil, any(n))
				each(slices.Sorted(maps.Keys(n)), func(key string) { calls(n[key]) })
			} else if n, ok := v.([]any); ok {
				each(n, calls)
			}
		}
		calls(value)
		result = append(result, string(amust(json.Marshal(boundary))))
	}
	return result, ctx.Err()
}
func singleLiteral(n yamlview.Node) bool {
	raw := n.Raw()
	return n.Kind() == yamlview.Scalar && raw != "" && !strings.ContainsAny(raw, "\r\n") && !strings.ContainsAny(raw[:1], "|>&*!") && func() bool { _, e := decode(raw); return e == nil }()
}
func scalarPlan(s source.Snapshot, n yamlview.Node, value any) (edit.Plan, bool) {
	encoded, err := json.Marshal(value)
	ok := singleLiteral(n) && err == nil && !strings.ContainsAny(string(encoded), "\r\n")
	return pick(ok, edit.Plan{BaseRevision: s.Revision(), Replacements: []edit.Replacement{{Span: n.Span(), ExpectedText: n.Raw(), NewText: string(encoded)}}}, edit.Plan{}), ok
}
func replaceSnapshot(w workspace.Workspace, next source.Snapshot) workspace.Workspace {
	w.Documents = slices.Clone(w.Documents)
	for i := range w.Documents {
		setIf(&w.Documents[i].Snapshot, w.Documents[i].Snapshot.URI() == next.URI(), next)
	}
	return w
}
func ValueFixes(ctx context.Context, w workspace.Workspace, d workspace.Document, requested Range) (fixes []Fix) {
	defer acatch(nil)
	fixes, s := []Fix{}, d.Snapshot
	extDiags, _ := ExternalDiagnostics(ctx, w)
	diags, view := append(AnalyzeSchema(ctx, s, d.Target.Version).Diagnostics, extDiags...), amust(parseView(ctx, s))
	astop(ExpansionError(ctx) != nil)
	for _, diag := range diags {
		if diag.URI != string(s.URI()) || diag.PositionKind != "exact" || cmpPos(diag.Range.Start, requested.End) > 0 || cmpPos(diag.Range.End, requested.Start) < 0 || !slices.Contains(strings.Fields("SCHEMA_VALIDATION WF_LOCAL_TEMPLATE_MISSING WF_TEMPLATE_REF_UNRESOLVED"), diag.Code) {
			continue
		}
		pos := srcPos(diag.Range.Start)
		offset, err := s.Offset(pos)
		if err != nil {
			continue
		}
		node, docSpan := yamlview.Node{}, source.Span{}
		each(view.Documents(), func(doc yamlview.Document) {
			doIf(spanIn(doc.Span(), offset), func() {
				docSpan = doc.Span()
				walkNode(doc.Root(), func(n yamlview.Node) bool {
					setIf(&node, n.Kind() == yamlview.Scalar && n.Span().Start == offset, n)
					return true
				})
			})
		})
		if !singleLiteral(node) {
			continue
		}
		values, code := []any{}, "FIX_REFERENCE_CANDIDATE"
		if diag.Code == "SCHEMA_VALIDATION" {
			field, err := queryField(ctx, s, d.Target.Version, pos)
			if err != nil || field.key || field.schema == nil || field.span != node.Span() {
				continue
			}
			if values, err = sqValues(ctx, field.schema, field.path, field.value); err != nil {
				continue
			}
			code = "FIX_ENUM_VALUE"
		} else if diag.Code == "WF_LOCAL_TEMPLATE_MISSING" {
			names, syms := map[string]int{}, []DomainSymbol(nil)
			syms, _ = boundedDomainSymbols(ctx, s, d.Target.Version, 0)
			each(syms, func(sym DomainSymbol) {
				at, err := s.Offset(srcPos(sym.Location.Range.Start))
				doIf(err == nil && sym.Container == "template" && spanIn(docSpan, at), func() { names[sym.Name]++ })
			})
			eachMap(names, func(n string, c int) { addIf(&values, c == 1, any(n)) })
		} else {
			names := map[string]bool{}
			res, _, _, _ := externalResources(ctx, scopeWS(w, d.Target.ID), false)
			each(res, func(r resource) {
				doIf(isTmpl(r.kind), func() {
					names[r.name] = true
					each(mn(r.root, "spec", "templates").Elements(), func(t yamlview.Node) { names[mstr(t, "name")] = true })
				})
			})
			eachMap(names, func(n string, _ bool) { addIf(&values, n != "", any(n)) })
		}
		slices.SortFunc(values, func(a, b any) int {
			aj, _ := json.Marshal(a)
			bj, _ := json.Marshal(b)
			return cmp.Compare(string(aj), string(bj))
		})
		for _, value := range values {
			if plan, ok := scalarPlan(s, node, value); ok && (SafeLocalPlan(ctx, w, d, plan) == nil || SafeScopePlan(ctx, w, d, plan) == nil) {
				if next, err := edit.Apply(s, s.Revision()+1, plan); err == nil {
					checkCtx, afterW := WithLogicalResult(ctx), replaceSnapshot(w, next)
					extAfter, _ := ExternalDiagnostics(checkCtx, afterW)
					addIf(&fixes, ExpansionError(checkCtx) == nil && !slices.ContainsFunc(append(AnalyzeSchema(checkCtx, next, d.Target.Version).Diagnostics, extAfter...), func(v Diagnostic) bool {
						return v.URI == diag.URI && v.Code == diag.Code && v.Range.Start == diag.Range.Start
					}) && (diag.Code != "WF_TEMPLATE_REF_UNRESOLVED" || len(ExternalDefinitions(ctx, afterW, string(s.URI()), pos)) == 1), Fix{code + ": " + plan.Replacements[0].NewText, code, plan})
				}
			}
		}
	}
	return fixes
}
func ConfigPin(ctx context.Context, s source.Snapshot, w workspace.Workspace, override string, requested Range) (fix Fix, err error) {
	defer acatch(&err)
	docs := amust(parseView(ctx, s)).Documents()
	areqf(len(docs) == 1 && docs[0].Complete(), "configuration is not exact")
	root := docs[0].Root()
	safe := walkNode(root, func(n yamlview.Node) bool {
		return n.Kind() != yamlview.Alias && !n.Damaged() && !strings.HasPrefix(n.Raw(), "&") && !strings.HasPrefix(n.Raw(), "!") && !slices.ContainsFunc(n.Members(), func(m yamlview.Member) bool { return stringValue(m.Key) == "<<" || !singleLiteral(m.Key) })
	})
	areqf(root.Kind() == yamlview.Mapping && safe, "configuration is not exact")
	target, version, scope, offset := root, w.Config.TargetVersion, "root", amust(s.Offset(srcPos(requested.Start)))
	for _, item := range member(root, "scopes").Elements() {
		if offset >= item.Span().Start && offset <= item.Span().End {
			target, scope, version = item, mstr(item, "name"), cmp.Or(mstr(item, "targetVersion"), version)
			break
		}
	}
	version = cmp.Or(override, version)
	areqf(version != compat.DefaultVersion && compat.Accepted(version) && compat.Resolve(version) == nil && target.Kind() == yamlview.Mapping && !strings.HasPrefix(target.Raw(), "{"), "no resolved exact pin")
	old := member(target, "targetVersion")
	areqf(stringValue(old) != version, "already pinned")
	plan := edit.Plan{BaseRevision: s.Revision()}
	if old.Kind() != yamlview.Empty {
		var ok bool
		plan, ok = scalarPlan(s, old, version)
		areqf(ok, "pin location is not a literal")
	} else {
		text := s.Text()
		ending, at, indent := pick(strings.Contains(text, "\r\n"), "\r\n", "\n"), len(text), ""
		if target.Span() == root.Span() {
			for start := strings.LastIndex(text[:root.Span().End], "\n") + 1; start < len(text); {
				end := strings.IndexByte(text[start:], '\n')
				setIf(&end, end < 0, len(text)-start)
				if line := strings.TrimSuffix(text[start:start+end], "\r"); strings.HasPrefix(line, "...") && (len(line) == 3 || line[3] == ' ' || line[3] == '\t') {
					at = start
					break
				}
				start += end + 1
			}
		} else {
			members := target.Members()
			areqf(len(members) > 0, "empty scope")
			first, _ := s.Position(members[0].Key.Span().Start)
			indent, at = strings.Repeat(" ", int(first.UTF16Column)), target.Span().End
			if at > 0 && text[at-1] != '\n' {
				next := strings.IndexByte(text[at:], '\n')
				at = pick(next >= 0, at+next+1, len(text))
			}
		}
		plan.Replacements = []edit.Replacement{{Span: source.Span{Start: at, End: at}, NewText: pick(at > 0 && text[at-1] != '\n', ending, "") + indent + `targetVersion: "` + version + `"` + ending}}
	}
	changed, cErr := parseView(ctx, amust(edit.Apply(s, s.Revision()+1, plan)))
	areqf(cErr == nil && len(changed.Documents()) == 1 && changed.Documents()[0].Complete(), "pin must preserve one complete configuration document")
	persisted := changed.Documents()[0].Root()
	if target.Span() != root.Span() {
		items := member(persisted, "scopes").Elements()
		idx := slices.IndexFunc(items, func(item yamlview.Node) bool { return mstr(item, "name") == scope })
		areqf(idx >= 0, "pin lost its target scope")
		persisted = items[idx]
	}
	areqf(mstr(persisted, "targetVersion") == version, "pin was not persisted in the target mapping")
	return Fix{"FIX_PIN_VERSION: " + scope + " = " + version, "FIX_PIN_VERSION", plan}, nil
}
