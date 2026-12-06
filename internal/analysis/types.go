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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlvalue"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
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
	dagVisData struct {
		owner  int
		kind   string
		nameID map[string]int
	}
	visSet struct {
		dag   *dagVisData
		bits  []uint64
		extra renameKey
		m     map[renameKey]bool
	}
	localRenameBindings struct {
		staticExternalCalls, readOnly                    bool
		ctx                                              context.Context
		shared                                           map[source.Span]bool
		symbols, declarations                            map[renameKey][]renameOccurrence
		positions                                        map[source.Span]renameKey
		templates                                        []yamlview.Node
		tmplByName                                       map[string][]int
		calls, declarationCount                          map[renameKey]int
		snapshot                                         source.Snapshot
		err                                              error
		blocked                                          map[renameKey]bool
		visibility                                       map[source.Span]visSet
		queryPositions, queryAmbiguous, argumentContexts map[source.Span]map[renameKey]bool
		externalOutputs                                  []queryOutputReference
		queryOrigin                                      string
	}
)

var (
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
func pick[T any](c bool, a, b T) T {
	if c {
		return a
	}
	return b
}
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
func (r *Refusal) Error() string                               { return r.Message }
func (s *versionSet) add(i int)                                { s[i/64] |= 1 << (i % 64) }
func (s versionSet) has(i int) bool                            { return s[i/64]&(1<<(i%64)) != 0 }
func srcPos(p Position) source.Position {
	return source.Position{Line: p.Line, UTF16Column: p.Character}
}
func isTmpl(k string) bool { return k == "WorkflowTemplate" || k == "ClusterWorkflowTemplate" }
func schemaOnly(k string) bool {
	switch k {
	case "WorkflowEventBinding", "WorkflowArtifactGCTask", "WorkflowTaskResult", "WorkflowTaskSet":
		return true
	}
	return false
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
	for _, k := range ks {
		n = member(n, k)
	}
	return n
}
func wm(n workflowValue, ks ...string) workflowValue {
	for _, k := range ks {
		n = workflowMember(n, k)
	}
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
	if !fn(n) {
		return false
	}
	for i := range n.MemberCount() {
		if !walkNode(n.MemberAt(i).Value, fn) {
			return false
		}
	}
	for i := range n.ElementCount() {
		if !walkNode(n.ElementAt(i), fn) {
			return false
		}
	}
	return true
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
	jb, err := yaml.YAMLToJSONStrict([]byte(raw))
	if err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(jb))
	d.UseNumber()
	return v, d.Decode(&v)
}
func isYAML11AmbiguousKeyword(raw string) bool {
	if len(raw) > 5 {
		return false
	}
	switch strings.ToLower(raw) {
	case "y", "n", "yes", "no", "on", "off", "true", "false", "null":
		return true
	}
	return false
}
func isSimplePlainYAMLString(raw string) bool {
	if raw == "" || !(raw[0] >= 'a' && raw[0] <= 'z' || raw[0] >= 'A' && raw[0] <= 'Z' || raw[0] == '_') {
		return false
	}
	for i := 1; i < len(raw); i++ {
		c := raw[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == '/') {
			return false
		}
	}
	return !isYAML11AmbiguousKeyword(raw)
}
func stringValue(n yamlview.Node) string {
	raw := n.Raw()
	if n.Kind() == yamlview.Scalar && isSimplePlainYAMLString(raw) {
		return raw
	}
	v, _ := decode(raw)
	s, _ := v.(string)
	return s
}
func member(n yamlview.Node, key string) yamlview.Node {
	for i := range n.MemberCount() {
		m := n.MemberAt(i)
		if stringValue(m.Key) == key {
			return m.Value
		}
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
