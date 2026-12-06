package analysis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/assets"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/k8s-crd-toolkit/schemavalidate"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

func unknownFields(snapshot source.Snapshot, root yamlview.Node, value any, schema *jsonschema.Schema, preserved map[string]bool, version string, shared map[source.Span]bool) (result []Diagnostic) {
	path := make([]string, 0, 16)
	var walk func(any, *jsonschema.Schema)
	walk = func(val any, sch *jsonschema.Schema) {
		for sch != nil && sch.Ref != nil {
			sch = sch.Ref
		}
		if sch == nil {
			return
		}
		switch obj := val.(type) {
		case M:
			if len(obj) == 0 {
				return
			}
			for key, childVal := range obj {
				if child := sch.Properties[key]; child != nil {
					path = append(path, key)
					walk(childVal, child)
					path = path[:len(path)-1]
				} else if child, ok := sch.AdditionalProperties.(*jsonschema.Schema); ok && child != nil {
					path = append(path, key)
					walk(childVal, child)
					path = path[:len(path)-1]
				} else if !preserved[sch.Location] && sch.AdditionalProperties != true && (len(sch.Properties) > 0 || sch.AdditionalProperties != nil) {
					node, posKind := location(root, path)
					if posKind == "exact" {
						posKind = "derived"
						for i := range node.MemberCount() {
							m := node.MemberAt(i)
							if stringValue(m.Key) == key {
								node, posKind = m.Key, "exact"
								break
							}
						}
					}
					if r, ok := spanRange(snapshot, node.Span()); ok {
						result = append(result, newDiag(string(snapshot.URI()), r, "SCHEMA_UNKNOWN_FIELD", pick(sch.AdditionalProperties == false, "Error", "Warning"), fmt.Sprintf("field %q is not defined for target %s", key, version), version, exOrDer(shared, node.Span(), posKind)))
					}
				}
			}
		case []any:
			if len(obj) == 0 {
				return
			}
			if items := sqItems(sch); items != nil {
				for i, item := range obj {
					path = append(path, strconv.Itoa(i))
					walk(item, items)
					path = path[:len(path)-1]
				}
			}
		}
	}
	walk(value, schema)
	return result
}
func AnalyzeSchema(ctx context.Context, snapshot source.Snapshot, version string) Result {
	ctx, result, auto := WithInvocation(ctx), Result{Diagnostics: []Diagnostic{}, NotEvaluated: []string{}}, version == compat.DefaultVersion
	note := func(err error) bool { addIf(&result.NotEvaluated, err != nil, fmt.Sprint(err)); return err != nil }
	view, err := parseView(ctx, snapshot)
	if note(err) {
		return result
	}
	for _, doc := range view.Documents() {
		if note(ctx.Err()) {
			return result
		}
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
		vErr := schemavalidate.Validate(schema, value)
		if vErr != nil {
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
	hasDocExternalCalls := false
	for _, r := range resources {
		if r.document.Snapshot.URI() == document.Snapshot.URI() {
			externalCalls(r, func(_, _ workflowValue, _ bool) { hasDocExternalCalls = true })
			if hasDocExternalCalls {
				break
			}
		}
	}
	if hasDocExternalCalls && result.ScopeComplete {
		for i, group := range inv.groups {
			if ctx.Err() == nil {
				prepared := slices.Clone(resources)
				for j := range prepared {
					setIf(&prepared[j].document.Target.Version, prepared[j].document.Snapshot.URI() == document.Snapshot.URI(), group.version)
				}
				externalByGroup[i], _, _, _ = externalPrepared(ctx, selected, nil, prepared, complete, map[source.URI]ExternalCompletion{}, map[source.URI]int{}, document.Snapshot.URI())
			}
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
		type unknownDedupKey struct {
			code, msg string
			loc       Location
		}
		type excludeDedupKey struct {
			code, msg, rules string
			loc              Location
		}
		item, exclusions, unknowns, schemaSet, available, semanticSet := ResourceCompatibility{DocumentIndex: docIndex, APIVersion: api, Kind: k, Name: qstr(value, "metadata", "name"), Location: nodeLoc(document.Snapshot, doc.Root()), Evaluated: true, ModeledComplete: true, Exclusions: []*CompatibilityExclusion{}, Unknowns: []*Refusal{}}, map[excludeDedupKey]*CompatibilityExclusion{}, map[unknownDedupKey]bool{}, versionSet{}, versionSet{}, inv.all
		unknown := func(cond bool, code, msg string, loc Location) {
			if !cond {
				return
			}
			key := unknownDedupKey{code, msg, loc}
			if !unknowns[key] {
				unknowns[key] = true
				item.Unknowns = append(item.Unknowns, Refuse(code, msg, loc))
			}
			item.ModeledComplete = false
		}
		exclude := func(cond bool, code, msg string, loc Location, rules []string, versions versionSet) {
			if !cond {
				return
			}
			if len(rules) == 0 {
				rules = []string{code}
			}
			rk := rules[0]
			if len(rules) > 1 {
				rk = strings.Join(rules, "\x00")
			}
			key := excludeDedupKey{code, msg, rk, loc}
			entry := exclusions[key]
			if entry == nil {
				entry = &CompatibilityExclusion{Code: code, RuleIDs: rules, Message: msg, Location: loc}
				exclusions[key], item.Exclusions = entry, append(item.Exclusions, entry)
			}
			entry.versions.bitop(versions, 0)
		}
		schema, schemaErr := assets.Compile(ctx, compat.DefaultVersion, api, k)
		branchVersions, mapErr := compat.SchemaBranchVersions(api, k)
		if schemaErr != nil || mapErr != nil || len(schema.AnyOf) != len(branchVersions) {
			item.Evaluated = false
			unknown(true, "ANALYSIS_UNAVAILABLE", fmt.Sprintf("automatic schema or branch mapping unavailable: %v / %v", schemaErr, mapErr), item.Location)
		} else {
			memo := schemavalidate.NewMemo()
			for i, branch := range schema.AnyOf {
				if ctx.Err() != nil {
					item.Evaluated = false
					break
				}
				versions := versionSet{}
				for _, v := range branchVersions[i] {
					if n, ok := inv.index[v]; ok {
						versions.add(n)
					}
				}
				available.bitop(versions, 0)
				item.Work.SchemaBranches++
				if err := schemavalidate.ValidateMemo(branch, value, memo); err == nil {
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
		groupVersions := make([]string, len(inv.groups))
		for i, group := range inv.groups {
			groupVersions[i] = group.version
		}
		var localByGroup [][]Diagnostic
		var localErr error
		if ctx.Err() == nil {
			localByGroup, localErr = analyzeLocalMulti(ctx, document.Snapshot, doc.Root(), value, shared, k, groupVersions)
		}
		for i, group := range inv.groups {
			if ctx.Err() != nil {
				item.Evaluated = false
				break
			}
			item.Work.SemanticProfiles++
			diags := []Diagnostic{}
			if i < len(localByGroup) {
				diags = localByGroup[i]
			}
			doIf(localErr != nil, func() { item.Evaluated = false; unknown(true, "ANALYSIS_UNAVAILABLE", localErr.Error(), item.Location) })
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
