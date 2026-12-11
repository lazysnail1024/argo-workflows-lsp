package analysis

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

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
	progress, remaining, resources, complete = map[source.URI]ExternalCompletion{}, map[source.URI]int{}, []resource{}, map[string]bool{}
	each(w.Documents, func(d workspace.Document) { complete[d.Target.ID] = !w.IncompleteScopes[d.Target.ID] })
	for _, d := range w.Documents {
		view, err := parseView(ctx, d.Snapshot)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			complete[d.Target.ID] = false
		} else {
			for _, doc := range view.Documents() {
				if ctx.Err() != nil {
					return
				}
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
	_, needs := DefinitionsWithCallers(ctx, snapshot, version, position)
	return needs
}
func DefinitionsWithCallers(ctx context.Context, snapshot source.Snapshot, version string, position source.Position) (result []Location, needsCallers bool) {
	result = []Location{}
	offset, err := snapshot.Offset(position)
	if err != nil {
		return result, needsCallers
	}
	b, bErr := collectLocalBindings(ctx, snapshot, version, offset, true)
	if bErr != nil || b == nil {
		return result, needsCallers
	}
	for span, keys := range b.queryPositions {
		if offset >= span.Start && offset <= span.End {
			for k := range keys {
				if k.kind == "workflow.parameters" {
					needsCallers = true
					break
				}
			}
		}
		if spanIn(span, offset) {
			visible, constrained := b.visibility[span]
			for key := range keys {
				if !constrained || visible.has(key) {
					for _, d := range b.declarations[key] {
						result = append(result, spanLocation(snapshot, d.span))
					}
				}
			}
		}
	}
	return result, needsCallers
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
	byName, visited := map[string][]workflowValue{}, map[string]bool{}
	result = []workflowValue{}
	for _, t := range wm(callee.semanticSpec, "templates").Elements() {
		if ctx.Err() != nil {
			return nil
		}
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
	if isTmpl(caller.kind) || wm(callee.semanticSpec, "workflowTemplateRef").present {
		return
	}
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
	if query == nil || !query.definitions && !query.references || !wfFeat(caller.document.Target.Version, externalExit) || query.definitions && !query.hasPos(caller.document.Snapshot, caller.root) {
		return
	}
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
	if query.definitions && !exitSel && len(arguments) == 0 {
		return
	}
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
		if ctx.Err() != nil {
			return diagnostics, bindings, complete, progress
		}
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
			call, nameVal, tmplVal := semCall.node, wm(semRef, "name"), wm(semRef, "template")
			nameNode, tmplNode, name, tmpl := nameVal.node, tmplVal.node, wStr(nameVal), wStr(tmplVal)
			doIf(whole && parameters != nil && (name == "" || strings.Contains(name, "{{")), func() { parameters.resolve(ctx, query, caller, nil, false, localFor) })
			if name == "" {
				return
			}
			dyn := strings.Contains(name, "{{") || strings.Contains(tmpl, "{{")
			emit(dyn, nameVal, "WF_DYNAMIC_REFERENCE", "Information", "dynamic external reference is not statically resolved")
			if dyn {
				return
			}
			cluster, ok := refCluster(semRef)
			if !ok {
				return
			}
			cands := []resource(nil)
			setIf(&cands, cluster || caller.namespace != "", byID[externalIdentity{caller.document.Target.ID, pick(cluster, "ClusterWorkflowTemplate", "WorkflowTemplate"), pick(cluster, "", caller.namespace), name}])
			doIf(whole, func() {
				doIf(parameters != nil, func() { parameters.resolve(ctx, query, caller, cands, complete[caller.document.Target.ID], localFor) })
				externalExitQueries(ctx, query, caller, cands, bind)
			})
			emit(len(cands) == 0, nameVal, "WF_TEMPLATE_REF_UNRESOLVED", pick(w.Config.ReferencePolicy == "closed" && complete[caller.document.Target.ID] && (cluster || caller.namespace != ""), "Error", "Information"), "external template resource is not resolved: "+name)
			if len(cands) == 0 {
				return
			}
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
					if ctx.Err() != nil {
						return
					}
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
			if len(cands) > 1 {
				return
			}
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
				if query == nil && isT && wstr(semCall, "entrypoint") == "" {
					return
				}
			}
			emit(tmpl == "" && whole && query == nil && !isT, nameVal, "WF_TEMPLATE_REF_UNRESOLVED", "Error", "effective entrypoint is required")
			if tmpl == "" {
				return
			}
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
		if ctx.Err() != nil {
			return diagnostics, bindings, complete, progress
		}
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
	result, query := []Location{}, &externalQuery{offset: -1, references: true, uri: uri, position: pos}
	if slices.ContainsFunc(w.Documents, func(d workspace.Document) bool {
		return string(d.Snapshot.URI()) == uri && w.IncompleteScopes[d.Target.ID]
	}) {
		return result
	}
	_, bindings, _, _ := external(ctx, w, query)
	if slices.ContainsFunc(query.blocked, func(sel Location) bool { return hasPos(sel, uri, pos) }) {
		return result
	}
	targets, localRefs := map[Location]bool{}, []Location{}
	for _, d := range w.Documents {
		if string(d.Snapshot.URI()) == uri {
			defs, blocked := domainDefinitions(ctx, d.Snapshot, d.Target.Version, pos)
			if blocked {
				return result
			}
			localRefs = append(localRefs, References(ctx, d.Snapshot, d.Target.Version, pos, includeDecl)...)
			each(defs, func(t Location) { targets[t] = true })
		}
	}
	each(bindings, func(b externalBinding) { putIf(targets, b.to, true, b.sel(uri, pos) || hasPos(b.to, uri, pos)) })
	if len(targets) != 1 {
		return result
	}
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
	offset, err := document.Snapshot.Offset(pos)
	if err != nil {
		return nil, nil, err
	}
	name, selection := "", Location{}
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
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if name == "" {
		return nil, nil, nil
	}
	result = &ReferenceCandidateExplanation{Label: "Same-name resource candidates; binding unproven", Selection: selection, Items: []ReferenceCandidate{}, Refusal: refCandRef()}
	rows, err := queryIndexedSymbols(ctx, known, index.Scope(document.Target.ID), index.Key(`["WorkflowTemplate",`), name, refCandQueryLimit)
	if err != nil {
		return result, nil, err
	}
	result.Complete, result.Truncated, used = rows.Complete && !rows.Truncated, rows.Truncated, []index.Definition{}
	for _, row := range rows.Items {
		if err := ctx.Err(); err != nil {
			return result, used, err
		}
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
	if document.Snapshot.URI() != row.URI || document.Snapshot.Revision() != row.Revision {
		return ReferenceCandidate{}, false, Refuse("STALE_INPUT", "resource candidate source changed")
	}
	resources, _, _, _ := externalResources(ctx, workspace.Workspace{Config: config, Documents: []workspace.Document{document}}, false)
	for _, r := range resources {
		if r.root.Span() != row.Symbol.Span {
			continue
		}
		if r.kind != "WorkflowTemplate" || r.name != row.Symbol.Name || resourceIndexKey(r.kind, r.namespace, r.name) != row.Symbol.Key {
			return ReferenceCandidate{}, false, Refuse("STALE_INPUT", "resource candidate identity changed")
		}
		name, span, ok := exactName(mn(r.root, "metadata", "name"))
		if r.namespace != "" && !staticNS(r.namespace) || !ok || name != r.name || sharedAt(r.shared, span) {
			return ReferenceCandidate{}, false, nil
		}
		rng, ok := spanRange(document.Snapshot, span)
		if !ok {
			return ReferenceCandidate{}, false, Refuse("STALE_INPUT", "resource candidate position is unavailable")
		}
		return ReferenceCandidate{r.kind, name, r.namespace, Location{string(row.URI), rng}, refCandRef()}, true, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return ReferenceCandidate{}, false, err
	}
	return ReferenceCandidate{}, false, Refuse("STALE_INPUT", "resource candidate declaration changed")
}
func DocumentSymbols(ctx context.Context, s source.Snapshot, version string) []M {
	ctx = WithInvocation(ctx)
	syms, _ := boundedDomainSymbols(ctx, s, version, 0)
	if view, err := parseView(ctx, s); err == nil && slices.ContainsFunc(view.Documents(), func(d yamlview.Document) bool { return !d.Complete() }) {
		if extra := damagedDocumentSymbols(ctx, s, view, version); len(extra) > 0 {
			syms = append(syms, extra...)
			slices.SortFunc(syms, func(a, b DomainSymbol) int { return cmpPos(a.Location.Range.Start, b.Location.Range.Start) })
		}
	}
	res := make([]M, 0, len(syms))
	for _, sym := range syms {
		res = append(res, M{"name": sym.Name, "kind": sym.Kind, "detail": sym.Container, "range": sym.Location.Range, "selectionRange": sym.Location.Range})
	}
	return res
}
