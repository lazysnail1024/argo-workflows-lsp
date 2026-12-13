package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

func analyzeLocal(ctx context.Context, snapshot source.Snapshot, sourceRoot yamlview.Node, value any, shared map[source.Span]bool, kind, version string) ([]Diagnostic, error) {
	all, err := analyzeLocalMulti(ctx, snapshot, sourceRoot, value, shared, kind, []string{version})
	if len(all) == 0 {
		return []Diagnostic{}, err
	}
	return all[0], err
}
func analyzeLocalMulti(ctx context.Context, snapshot source.Snapshot, sourceRoot yamlview.Node, value any, shared map[source.Span]bool, kind string, versions []string) ([][]Diagnostic, error) {
	allDiags := make([][]Diagnostic, len(versions))
	for i := range allDiags {
		allDiags[i] = []Diagnostic{}
	}
	if len(versions) == 0 || schemaOnly(kind) {
		return allDiags, nil
	}
	for range versions {
		worktrace.Inc(ctx, worktrace.DomainPasses, worktrace.DomainLocalPasses, worktrace.DomainResources)
	}
	nVer := len(versions)
	omittedAvails := make([]bool, nVer)
	paramJSONs := make([]bool, nVer)
	for vi, ver := range versions {
		omittedAvails[vi] = wfFeat(ver, dagOmitted)
		paramJSONs[vi] = wfFeat(ver, workflowParametersJSON)
	}
	tmplKind, root := isTmpl(kind), workflowValue{value, sourceRoot, "exact", true, shared}
	spec, specPath := specOf(root, kind)
	tBase := append(append([]string(nil), specPath...), "templates", "*")
	tBase = tBase[:len(tBase):len(tBase)]
	taskBase := append(slices.Clone(tBase), "dag", "tasks", "*")
	taskBase = taskBase[:len(taskBase):len(taskBase)]
	stepBase := append(slices.Clone(tBase), "steps", "*", "*")
	stepBase = stepBase[:len(stepBase):len(stepBase)]
	templates, byName, specArgs := wm(spec, "templates").Elements(), map[string][]workflowValue{}, wm(spec, "arguments")
	inherited, wfParams := wm(spec, "workflowTemplateRef").present, namedInputs(specArgs, "parameters")
	params, _ := wm(specArgs, "parameters").value.([]any)
	aggAvail, refErr := len(params) > 0, error(nil)
	emitVer := func(vi int, cond bool, node workflowValue, refDiag bool, code, msg string, rules ...string) {
		if !cond {
			return
		}
		sev := pick(code == "WF_DYNAMIC_REFERENCE", "Information", pick(code == "WF_REFERENCE_INCOMPLETE", "Warning", "Error"))
		var d Diagnostic
		if refDiag {
			loc := nodeLoc(snapshot, node.node)
			d = newDiag(loc.URI, loc.Range, code, sev, msg, "", pick(node.origin == "derived" || sharedAt(shared, node.Span()), "derived", "ambiguous"), rules...)
		} else if r, ok := spanRange(snapshot, node.Span()); ok {
			d = newDiag(string(snapshot.URI()), r, code, sev, msg, "", node.origin, rules...)
		} else {
			return
		}
		if vi >= 0 {
			d.TargetID = versions[vi]
			allDiags[vi] = append(allDiags[vi], d)
			return
		}
		for vj := range versions {
			dc := d
			dc.TargetID = versions[vj]
			allDiags[vj] = append(allDiags[vj], dc)
		}
	}
	emit := func(cond bool, node workflowValue, refDiag bool, code, msg string, rules ...string) {
		emitVer(-1, cond, node, refDiag, code, msg, rules...)
	}
	checkDup := func(seen map[string]bool, node workflowValue, label string) bool {
		name := wStr(node)
		emit(name != "" && seen[name], node, false, "WF_DUPLICATE_SYMBOL", "duplicate "+label+" "+name)
		ok := name != "" && !seen[name]
		putIf(seen, name, true, ok)
		return ok
	}
	dupNames := func(seq workflowValue, label string) {
		vals, _ := seq.value.([]any)
		if len(vals) <= 1 {
			return
		}
		seen := make(map[string]bool, len(vals))
		seq.forEachElement(func(i workflowValue) { checkDup(seen, wm(i, "name"), label) })
	}
	emit(inherited && len(templates) > 0, wm(spec, "templates"), false, "WF_TEMPLATE_REF_TEMPLATES", "local templates cannot be combined with workflowTemplateRef")
	seenTemplates := make(map[string]bool, len(templates))
	for _, tmpl := range templates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node := wm(tmpl, "name")
		checkDup(seenTemplates, node, "local template")
		if tn := wStr(node); tn != "" {
			byName[tn] = append(byName[tn], tmpl)
		}
		for _, p := range ioKinds {
			dupNames(wm(tmpl, p[0], p[1]), "parameter or artifact")
		}
	}
	wm(specArgs, "parameters").forEachElement(func(arg workflowValue) {
		for vi, ver := range versions {
			msg, atFrom, rules := argumentValueDecision(arg.value, ver, tmplKind)
			if msg != "" {
				emitVer(vi, true, wm(arg, pick(atFrom, "valueFrom", "name")), false, "WF_ARGUMENT_VALUE_INVALID", msg, rules...)
			}
		}
	})
	for _, k := range argKinds {
		dupNames(wm(specArgs, k), "parameter or artifact")
	}
	checkCallFor := func(viOnly int, ref, args workflowValue, checkMissing bool, rules ...string) {
		switch name := wStr(ref); {
		case name == "":
		case strings.Contains(name, "{{"):
			emitVer(viOnly, true, ref, false, "WF_DYNAMIC_REFERENCE", "dynamic template reference is not statically resolved")
		case len(byName[name]) == 0:
			emitVer(viOnly, true, ref, false, "WF_LOCAL_TEMPLATE_MISSING", "local template does not exist: "+name, rules...)
		case checkMissing:
			if viOnly < 0 {
				for _, k := range argKinds {
					dupNames(wm(args, k), "parameter or artifact")
				}
			} else {
				for _, k := range argKinds {
					vals, _ := wm(args, k).value.([]any)
					if len(vals) > 1 {
						seen := make(map[string]bool, len(vals))
						wm(args, k).forEachElement(func(i workflowValue) {
							nm := wm(i, "name")
							s := wStr(nm)
							if s != "" {
								if seen[s] {
									emitVer(viOnly, true, nm, false, "WF_DUPLICATE_SYMBOL", "duplicate parameter or artifact "+s)
								} else {
									seen[s] = true
								}
							}
						})
					}
				}
			}
			if cs := byName[name]; len(cs) == 1 {
				if viOnly >= 0 {
					for _, m := range missingArguments(versions[viOnly], cs[0].value, args.value) {
						emitVer(viOnly, true, ref, false, "WF_ARGUMENT_MISSING", "required input "+m.name+" was not supplied", append(slices.Clone(rules), m.ruleIDs...)...)
					}
				} else {
					for vi, ver := range versions {
						for _, m := range missingArguments(ver, cs[0].value, args.value) {
							emitVer(vi, true, ref, false, "WF_ARGUMENT_MISSING", "required input "+m.name+" was not supplied", append(slices.Clone(rules), m.ruleIDs...)...)
						}
					}
				}
			}
		}
	}
	checkCall := func(ref, args workflowValue, checkMissing bool, rules ...string) {
		checkCallFor(-1, ref, args, checkMissing, rules...)
	}
	if !inherited {
		checkCall(wm(spec, "entrypoint"), specArgs, !tmplKind)
		checkCall(wm(spec, "onExit"), specArgs, true)
	} else {
		onExit := wm(spec, "onExit")
		for vi, ver := range versions {
			if !wfFeat(ver, externalExit) {
				checkCallFor(vi, onExit, specArgs, true, "external-exit")
			}
		}
	}
	eachSpecCall(spec, func(c workflowValue, _ bool) {
		if wm(c, "templateRef").Kind() == yamlview.Empty {
			checkCall(wm(c, "template"), wm(c, "arguments"), true)
		}
	})
	checkWFP := func(node workflowValue, p []string) {
		if len(p) >= 2 && p[0] == "workflow" && p[1] == "parameters" && !inherited {
			plain, name := len(p) == 2, p[min(2, len(p)-1)]
			for vi := range versions {
				paramJSON := paramJSONs[vi]
				if paramJSON && tmplKind {
					continue
				}
				if pick(plain, !aggAvail, !wfParams[name] && !(name == "json" && paramJSON && aggAvail)) {
					var rs []string
					if !paramJSON && (tmplKind || !plain && name == "json" && aggAvail) {
						rs = []string{"workflow-parameters-json"}
					}
					emitVer(vi, true, node, true, "WF_REFERENCE_SCOPE", pick(plain, "workflow parameters aggregate is not available", "workflow parameter is not declared: "+name), rs...)
				}
			}
		}
	}
	type tmplOutCacheEntry struct {
		hasResult  bool
		parameters map[string]bool
		artifacts  map[string]bool
	}
	outCache := make(map[string]tmplOutCacheEntry, len(byName))
	getOutInfo := func(name string, callee workflowValue) tmplOutCacheEntry {
		if info, ok := outCache[name]; ok {
			return info
		}
		outs := wm(callee, "outputs")
		info := tmplOutCacheEntry{
			hasResult:  wm(callee, "container").present || wm(callee, "script").present || wm(callee, "http").present,
			parameters: namedInputs(outs, "parameters"),
			artifacts:  namedInputs(outs, "artifacts"),
		}
		outCache[name] = info
		return info
	}

	var inParams, inArts map[string]bool
	var curReach, curCertain []uint64
	var curTaskMap map[string][]workflowValue
	var curStepMap map[string][]workflowValue
	lookupTaskVis := func(string) ([]workflowValue, bool) { return nil, false }

	var scan func(workflowValue, []string)
	scan = func(node workflowValue, path []string) {
		if refErr != nil || ctx.Err() != nil {
			if refErr == nil {
				refErr = ctx.Err()
			}
			return
		}
		if node.Kind() == yamlview.Scalar {
			sv := wStr(node)
			mode := renameFieldMode(path)
			var refs []memberReference
			var e error
			switch {
			case strings.Contains(sv, "{{"):
				refs, e = scalarReferences(ctx, sv)
			case mode == renameExpressionField && strings.TrimSpace(sv) != "":
				refs, e = expressionReferences(ctx, sv)
			case mode == renameVariableField && strings.TrimSpace(sv) != "":
				trimmed := strings.TrimSpace(sv)
				if after, expr := strings.CutPrefix(trimmed, "="); expr {
					refs, e = expressionReferences(ctx, after)
				} else {
					refs = memberReferences(trimmed)
				}
			default:
				return
			}
			if e != nil {
				refErr = e
				emit(ctx.Err() == nil, node, true, "WF_REFERENCE_INCOMPLETE", "Reference analysis incomplete: "+e.Error())
				return
			}
			for _, ref := range refs {
				p := ref.parts
				if ref.dynamic {
					switch p[0] {
					case "inputs", "workflow", "tasks", "steps":
						emit(true, node, true, "WF_DYNAMIC_REFERENCE", "dynamic member access is not statically resolved")
					}
				} else if p[0] == "inputs" {
					if len(p) >= 3 {
						var known map[string]bool
						if p[1] == "parameters" {
							known = inParams
						} else if p[1] == "artifacts" {
							known = inArts
						}
						if known != nil && !known[p[2]] {
							emit(true, node, true, "WF_REFERENCE_SCOPE", "input is not declared: "+p[0]+"."+p[1]+"."+p[2])
						}
					}
				} else if p[0] == "workflow" {
					checkWFP(node, p)
				} else if (p[0] == "tasks" || p[0] == "steps") && len(p) >= 3 {
					var calls []workflowValue
					var ok bool
					if p[0] == "steps" {
						calls, ok = curStepMap[p[1]]
					} else {
						calls, ok = lookupTaskVis(p[1])
					}
					if !ok {
						emit(true, node, true, "WF_REFERENCE_SCOPE", p[0]+"."+p[1]+" is not visible in this context")
					} else if len(calls) == 1 && p[2] == "outputs" && len(p) >= 4 && !wm(calls[0], "templateRef").present {
						if name := wstr(calls[0], "template"); !strings.Contains(name, "{{") && len(byName[name]) == 1 {
							info := getOutInfo(name, byName[name][0])
							outK := p[3]
							if outK == "result" && !info.hasResult {
								emit(true, node, true, "WF_OUTPUT_MISSING", "callee does not expose outputs.result")
							}
							if len(p) >= 5 {
								if outK == "parameters" && !info.parameters[p[4]] {
									emit(true, node, true, "WF_OUTPUT_MISSING", "callee does not declare output parameters."+p[4])
								} else if outK == "artifacts" && !info.artifacts[p[4]] {
									emit(true, node, true, "WF_OUTPUT_MISSING", "callee does not declare output artifacts."+p[4])
								}
							}
						}
					}
				}
			}
			return
		}
		p := path[:len(path):len(path)]
		node.forEachMember(func(k string, kn yamlview.Node, hasKey bool, val workflowValue) {
			if refErr != nil {
				return
			}
			if strings.Contains(k, "{{") {
				key := workflowValue{k, node.node, "derived", true, node.shared}
				if hasKey {
					key.node, key.origin = kn, "exact"
				}
				refs, e := scalarReferences(ctx, k)
				if e != nil {
					refErr = e
					return
				}
				for _, r := range refs {
					if !r.dynamic {
						checkWFP(key, r.parts)
					}
				}
			}
			scan(val, append(p, k))
		})
		node.forEachElement(func(c workflowValue) {
			if refErr == nil {
				scan(c, append(p, "*"))
			}
		})
	}

	scanHolder := func(holder workflowValue, basePath []string, withSelf func(func())) {
		if holder.Kind() != yamlview.Mapping {
			scan(holder, basePath)
			return
		}
		bp := basePath[:len(basePath):len(basePath)]
		holder.forEachMember(func(k string, kn yamlview.Node, hasKey bool, val workflowValue) {
			if refErr != nil {
				return
			}
			if strings.Contains(k, "{{") {
				key := workflowValue{k, holder.node, "derived", true, holder.shared}
				if hasKey {
					key.node, key.origin = kn, "exact"
				}
				refs, e := scalarReferences(ctx, k)
				if e != nil {
					refErr = e
					return
				}
				for _, r := range refs {
					if !r.dynamic {
						checkWFP(key, r.parts)
					}
				}
			}
			nextPath := append(bp, k)
			if k == "hooks" && withSelf != nil {
				withSelf(func() { scan(val, nextPath) })
				return
			}
			scan(val, nextPath)
		})
	}

	for _, tmpl := range templates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
			deps.forEachElement(func(dep workflowValue) {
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
					var loopRep map[string]bool
					var omitRep []bool
					for _, occ := range parsed {
						refs = append(refs, occ.name)
						producers := taskNames[occ.name]
						emit(len(producers) == 0, depends, false, "WF_DEPENDENCY_MISSING", "DAG task does not exist: "+occ.name)
						if occ.result == "Omitted" {
							if omitRep == nil {
								omitRep = make([]bool, nVer)
							}
							for vi := range versions {
								if !omittedAvails[vi] && !omitRep[vi] {
									emitVer(vi, true, depends, false, "WF_DEPENDS_SYNTAX", `task result "Omitted" is not available before 3.3.9`, "dag-omitted")
									omitRep[vi] = true
								}
							}
						}
						if (occ.result == "AnySucceeded" || occ.result == "AllFailed") && len(producers) == 1 && !loopRep[occ.name] {
							items, _ := wm(producers[0], "withItems").value.([]any)
							noLoop := len(items) == 0 && wstr(producers[0], "withParam") == "" && wm(producers[0], "withSequence").value == nil
							if noLoop {
								emit(true, depends, false, "WF_DEPENDENCY_LOOP_REQUIRED", "DAG task "+occ.name+" must declare a loop for an items result")
								if loopRep == nil {
									loopRep = map[string]bool{}
								}
								loopRep[occ.name] = true
							}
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
		// Build compact integer IDs and bitsets for DAG task reachability.
		taskNameID := make(map[string]int, len(taskNames))
		idCalls := make([][]workflowValue, 0, len(taskNames))
		idAmbig := make([]bool, 0, len(taskNames))
		for name, calls := range taskNames {
			taskNameID[name] = len(idCalls)
			idCalls = append(idCalls, calls)
			idAmbig = append(idAmbig, len(calls) != 1)
		}
		numIDs := len(idCalls)
		words := (numIDs + 63) / 64

		curReach, curCertain, curTaskMap, curStepMap = nil, nil, nil, nil
		lookupTaskVis = func(name string) ([]workflowValue, bool) {
			if curReach != nil {
				id, ok := taskNameID[name]
				if !ok {
					return nil, false
				}
				w, bit := id/64, uint64(1)<<uint(id%64)
				if curReach[w]&bit == 0 {
					return nil, false
				}
				if curCertain[w]&bit != 0 {
					return idCalls[id], true
				}
				return nil, true
			}
			if curTaskMap != nil {
				calls, ok := curTaskMap[name]
				return calls, ok
			}
			return nil, false
		}

		in := wm(tmpl, "inputs")
		inParams = namedInputs(in, "parameters")
		inArts = namedInputs(in, "artifacts")

		if len(tasks) > 0 {
			if !reported && numIDs > 0 {
				// Acyclic DAG: memoized post-order bitset reachability in O(E * N/64).
				reachAll := make([]uint64, numIDs*words)
				certainAll := make([]uint64, numIDs*words)
				done := make([]bool, numIDs)
				edgeIDs := make([][]int, numIDs)
				for name, deps := range edges {
					u, ok := taskNameID[name]
					if !ok || len(deps) == 0 {
						continue
					}
					for _, d := range deps {
						if v, exists := taskNameID[d]; exists {
							edgeIDs[u] = append(edgeIDs[u], v)
						}
					}
				}
				var compute func(int)
				compute = func(u int) {
					if done[u] {
						return
					}
					done[u] = true
					ru := reachAll[u*words : (u+1)*words]
					cu := certainAll[u*words : (u+1)*words]
					for _, v := range edgeIDs[u] {
						compute(v)
						vw, vbit := v/64, uint64(1)<<uint(v%64)
						ru[vw] |= vbit
						rv := reachAll[v*words : (v+1)*words]
						for w := range words {
							ru[w] |= rv[w]
						}
						if !idAmbig[v] {
							cu[vw] |= vbit
							cv := certainAll[v*words : (v+1)*words]
							for w := range words {
								cu[w] |= cv[w]
							}
						}
					}
				}
				for u := range numIDs {
					compute(u)
				}
				taskReach := make([]uint64, words)
				taskCertain := make([]uint64, words)
				curReach, curCertain, curTaskMap, curStepMap = taskReach, taskCertain, nil, nil
				for i, task := range tasks {
					clear(taskReach)
					clear(taskCertain)
					for _, dep := range taskRefs[i] {
						v, exists := taskNameID[dep]
						if !exists {
							continue
						}
						vw, vbit := v/64, uint64(1)<<uint(v%64)
						taskReach[vw] |= vbit
						rv := reachAll[v*words : (v+1)*words]
						for w := range words {
							taskReach[w] |= rv[w]
						}
						if !idAmbig[v] {
							taskCertain[vw] |= vbit
							cv := certainAll[v*words : (v+1)*words]
							for w := range words {
								taskCertain[w] |= cv[w]
							}
						}
					}
					selfID, hasSelf := taskNameID[wstr(task, "name")]
					scanHolder(task, taskBase, func(run func()) {
						if !hasSelf {
							run()
							return
						}
						sw, sbit := selfID/64, uint64(1)<<uint(selfID%64)
						prevR, prevC := taskReach[sw], taskCertain[sw]
						taskReach[sw] |= sbit
						if !idAmbig[selfID] {
							taskCertain[sw] |= sbit
						}
						run()
						taskReach[sw], taskCertain[sw] = prevR, prevC
					})
				}
			} else {
				// Cyclic DAG fallback: exact per-task DFS matching original semantics.
				curReach, curCertain, curStepMap = nil, nil, nil
				for i, task := range tasks {
					vis, seen := map[string][]workflowValue{}, map[string]bool{}
					var add func(string, bool)
					add = func(name string, unc bool) {
						calls := taskNames[name]
						unc = unc || len(calls) != 1
						if prev, ok := seen[name]; ctx.Err() == nil && (!ok || prev && !unc) {
							seen[name] = unc
							if len(calls) > 0 {
								if unc {
									vis[name] = []workflowValue{}
								} else {
									vis[name] = calls
								}
							}
							for _, dep := range edges[name] {
								add(dep, unc)
							}
						}
					}
					for _, dep := range taskRefs[i] {
						add(dep, false)
					}
					curTaskMap = vis
					selfName := wstr(task, "name")
					scanHolder(task, taskBase, func(run func()) {
						if calls := taskNames[selfName]; len(calls) > 0 {
							prev, had := vis[selfName]
							if len(calls) == 1 {
								vis[selfName] = calls
							} else {
								vis[selfName] = []workflowValue{}
							}
							run()
							if had {
								vis[selfName] = prev
							} else {
								delete(vis, selfName)
							}
							return
						}
						run()
					})
				}
			}
		}
		curReach, curCertain, curTaskMap = nil, nil, nil
		visSteps, allSteps := map[string][]workflowValue{}, map[string][]workflowValue{}
		curStepMap = visSteps
		wm(tmpl, "steps").forEachElement(func(g workflowValue) {
			g.forEachElement(func(s workflowValue) {
				selfName := wstr(s, "name")
				scanHolder(s, stepBase, func(run func()) {
					if selfName != "" {
						prev, had := visSteps[selfName]
						visSteps[selfName] = append(slices.Clone(prev), s)
						run()
						if had {
							visSteps[selfName] = prev
						} else {
							delete(visSteps, selfName)
						}
						return
					}
					run()
				})
			})
			g.forEachElement(func(s workflowValue) {
				n := wstr(s, "name")
				if n != "" {
					visSteps[n] = append(visSteps[n], s)
					allSteps[n] = append(allSteps[n], s)
				}
			})
		})
		tmpl.forEachMember(func(mName string, _ yamlview.Node, _ bool, mVal workflowValue) {
			if mName != "dag" && mName != "steps" {
				if mName == "outputs" {
					curTaskMap, curStepMap = taskNames, allSteps
				} else {
					curTaskMap, curStepMap = nil, nil
				}
				scan(mVal, append(tBase, mName))
			}
		})
	}
	inParams, inArts = nil, nil
	curReach, curCertain, curTaskMap, curStepMap = nil, nil, nil, nil
	lookupTaskVis = func(string) ([]workflowValue, bool) { return nil, false }
	specBase := append([]string(nil), specPath...)
	specBase = specBase[:len(specBase):len(specBase)]
	spec.forEachMember(func(mName string, kn yamlview.Node, hasKey bool, mVal workflowValue) {
		if refErr != nil || ctx.Err() != nil {
			if refErr == nil {
				refErr = ctx.Err()
			}
			return
		}
		if mName == "templates" {
			return
		}
		if strings.Contains(mName, "{{") {
			key := workflowValue{mName, spec.node, "derived", true, spec.shared}
			if hasKey {
				key.node, key.origin = kn, "exact"
			}
			refs, e := scalarReferences(ctx, mName)
			if e != nil {
				refErr = e
				return
			}
			for _, r := range refs {
				if !r.dynamic {
					checkWFP(key, r.parts)
				}
			}
		}
		scan(mVal, append(specBase, mName))
	})
	return allDiags, cmp.Or(refErr, ctx.Err())
}
