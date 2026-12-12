package analysis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/edit"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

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
func (b *localRenameBindings) callValue(n workflowValue, field string, args workflowValue) int {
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
	cands := b.tmplByName[name]
	for _, k := range argKinds {
		wm(args, k).forEachElement(func(arg workflowValue) {
			if !b.readOnly {
				if len(cands) == 1 {
					b.reference(cands[0], "inputs."+k, member(arg.node, "name"), true)
				}
			} else if aname, span, exact := exactName(qNode(wm(arg, "name"))); exact {
				if len(cands) == 1 && !sharedAt(b.shared, span) && b.declarationCount[renameKey{cands[0], "inputs." + k, aname}] == 0 {
					addSpanKey(&b.argumentContexts, span, renameKey{cands[0], "inputs." + k, ""})
				}
				for _, owner := range cands {
					if key := (renameKey{owner, "inputs." + k, aname}); b.declarationCount[key] > 0 {
						if len(cands) != 1 {
							addSpanKey(&b.queryAmbiguous, span, key)
						}
						b.queryReference(key, span)
					}
				}
			}
		})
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
	eachKey(b.symbols, func(k renameKey) {
		matchOwner := k.owner == o || (o < 0 && p != "workflow.parameters" && k.owner >= 0)
		putIf(b.blocked, k, true, matchOwner && strings.HasPrefix(k.kind, p))
	})
}
func (b *localRenameBindings) blockRoot(owner int, root string) {
	do2(root == "workflow", b.block, -1, "workflow.parameters")
	do2(root == "inputs" || root == "outputs", b.block, owner, root+".")
	if root == "tasks" || root == "steps" {
		k := pick(root == "steps", "step", "task")
		b.block(owner, k)
		eachMap(b.calls, func(key renameKey, callee int) {
			matchOwner := key.owner == owner || owner < 0
			do2(matchOwner && key.kind == k, b.block, callee, "outputs.")
		})
	}
}
func (b *localRenameBindings) chain(owner int, ref memberReference, base int, expr bool, visible visSet) {
	b.resume()
	p := ref.parts
	if len(p) == 0 {
		return
	}
	if p[0] == "$env" {
		if len(p) > 1 && p[1] != "*" {
			b.blockRoot(owner, p[1])
		} else {
			for _, r := range [5]string{"inputs", "outputs", "workflow", "tasks", "steps"} {
				b.blockRoot(owner, r)
			}
		}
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
		if len(p) == 2 && p[1] == "name" {
			return
		}
		if len(p) < 2 || p[1] == "*" {
			b.blockRoot(owner, p[0])
			return
		}
		key := renameKey{owner, pick(p[0] == "steps", "step", "task"), p[1]}
		if b.readOnly && len(ref.spans) > 1 {
			if span := (source.Span{Start: ref.spans[1].Start + base, End: ref.spans[1].End + base}); sliceEq(b.snapshot, span, p[1]) {
				b.queryReference(key, span)
				b.visibility[span] = visible
			}
		}
		if !visible.has(key) {
			b.fail("task/step is not visible in this context")
			return
		}
		bind(key, 1)
		if b.readOnly && !b.uniq(key) {
			return
		}
		callee, ok := b.calls[key]
		switch {
		case len(p) < 3 || p[2] == "*":
			do2(ok, b.block, callee, "outputs.")
		case p[2] != "outputs":
			validProp := false
			switch p[2] {
			case "id", "ip", "status", "exitCode", "startedAt", "finishedAt", "hostNodeName":
				validProp = true
			}
			do1(!validProp || len(p) != 3, b.fail, "unknown task/step member")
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
func (b *localRenameBindings) parseTag(owner int, sub string, base int, expr, requireStatic bool, visible visSet) {
	refs, err := []memberReference(nil), error(nil)
	if expr {
		if refs, err = expressionReferences(b.ctx, sub); err != nil {
			setIf(&b.err, !b.readOnly || !requireStatic, fmt.Errorf("invalid expression: %w", err))
			return
		}
	} else {
		refs = memberReferences(sub)
		strict := requireStatic
		if !strict && len(refs) > 0 {
			switch refs[0].parts[0] {
			case "inputs", "outputs", "tasks", "steps":
				strict = true
			case "workflow":
				strict = len(refs[0].parts) > 1 && refs[0].parts[1] == "parameters"
			}
		}
		if strict && (len(refs) != 1 || strings.Join(refs[0].parts, ".") != strings.TrimSpace(sub)) {
			setIf(&b.err, !b.readOnly || !requireStatic, errors.New("simple tags require a static dotted variable"))
			return
		}
	}
	for _, ref := range refs {
		b.chain(owner, ref, base, expr, visible)
	}
}
func (b *localRenameBindings) scalar(owner int, n yamlview.Node, expr bool, visible visSet) {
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
func (b *localRenameBindings) scanValue(owner int, n workflowValue, visible visSet, path []string) {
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
		n.forEachMember(func(mName string, mKey yamlview.Node, hasKey bool, mVal workflowValue) {
			if hasKey && strings.Contains(mKey.Raw(), "{{") {
				b.scalar(owner, mKey, false, visible)
			}
			if !b.readOnly || mName != "inline" {
				b.scanValue(owner, mVal, visible, append(path, mName))
			}
		})
		if !b.readOnly && n.origin == "exact" {
			if values, ok := n.value.(M); ok && n.node.MemberCount() != len(values) {
				for i := range n.node.MemberCount() {
					m := n.node.MemberAt(i)
					if _, ex := values[stringValue(m.Key)]; !ex && strings.Contains(m.Key.Raw(), "{{") {
						b.scalar(owner, m.Key, false, visible)
					}
				}
			}
		}
		n.forEachElement(func(v workflowValue) { b.scanValue(owner, v, visible, append(path, "*")) })
	}
}
func (b *localRenameBindings) taskNames(owner int, n yamlview.Node, depends bool) {
	b.resume()
	if n.Kind() == yamlview.Empty {
		return
	}
	text, base, ok := renameText(n)
	if !ok {
		b.fail("task selection is not exact")
		return
	}
	occs, err := []dependsOccurrence(nil), error(nil)
	if depends {
		occs, err = parseDepends(text)
		if err != nil {
			b.err = err
			return
		}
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
			if _, ok := b.symbols[key]; !ok {
				b.fail("unknown DAG target or dependency")
				return
			}
			b.add(key, renameOccurrence{span, -1})
		}
	}
}
func collectLocalBindings(ctx context.Context, s source.Snapshot, version string, selected int, readOnly bool) (b *localRenameBindings, err error) {
	worktrace.Inc(ctx, worktrace.DomainPasses, worktrace.DomainBindingPasses)
	b = &localRenameBindings{ctx: ctx, snapshot: s, readOnly: readOnly, symbols: map[renameKey][]renameOccurrence{}, declarations: map[renameKey][]renameOccurrence{}, positions: map[source.Span]renameKey{}, calls: map[renameKey]int{}, declarationCount: map[renameKey]int{}, blocked: map[renameKey]bool{}, queryPositions: map[source.Span]map[renameKey]bool{}, queryAmbiguous: map[source.Span]map[renameKey]bool{}, visibility: map[source.Span]visSet{}}
	view, err := parseView(ctx, s)
	if err != nil {
		return b, err
	}
	doc, found := recoveryDocument(view, selected)
	if !found || !doc.Complete() {
		return b, errors.New("resource is incomplete")
	}
	root := doc.Root()
	projected, err := project(ctx, s, doc, version)
	if err != nil {
		return b, err
	}
	_, k, ok := ownedMeta(projected)
	if !(ok && !schemaOnly(k) && (readOnly || k == "Workflow" || k == "CronWorkflow")) {
		return b, Refuse("UNMODELED_BINDING", "only closed Workflow and CronWorkflow symbols can be renamed")
	}
	worktrace.Inc(ctx, worktrace.DomainResources)
	if readOnly {
		b.queryOrigin, b.declarationCount, b.shared = k+" \u00b7 document namespace: "+cmp.Or(qstr(projected, "metadata", "namespace"), "unspecified")+" \u00b7 source: "+string(s.URI()), semanticDeclarations(projected, k), sharedOrigins(ctx, s, doc, version)
	}
	if !readOnly {
		closedPath := make([]string, 0, 16)
		var closed func(yamlview.Node) bool
		closed = func(n yamlview.Node) bool {
			if n.Kind() == yamlview.Alias || n.Damaged() {
				return false
			}
			for i := range n.MemberCount() {
				m := n.MemberAt(i)
				key := stringValue(m.Key)
				seg := key
				if len(closedPath) > 0 && closedPath[len(closedPath)-1] == "hooks" {
					seg = "*"
				}
				closedPath = append(closedPath, seg)
				isCtrl := renameControlPath(closedPath)
				inTemplateDefaults := len(closedPath) >= 2 && closedPath[len(closedPath)-2] == "templateDefaults"
				if key == "<<" || isCtrl && (key != "templateRef" || inTemplateDefaults || func() bool {
					for _, f := range [2]string{"name", "template"} {
						v, _, ex := exactName(member(m.Value, f))
						if !ex || strings.Contains(v, "{{") {
							return true
						}
					}
					return false
				}()) || !closed(m.Value) {
					closedPath = closedPath[:len(closedPath)-1]
					return false
				}
				b.staticExternalCalls = b.staticExternalCalls || isCtrl
				closedPath = closedPath[:len(closedPath)-1]
			}
			for i := range n.ElementCount() {
				closedPath = append(closedPath, "*")
				ok := closed(n.ElementAt(i))
				closedPath = closedPath[:len(closedPath)-1]
				if !ok {
					return false
				}
			}
			return true
		}
		if !closed(root) {
			return b, Refuse("UNMODELED_BINDING", "derived, inherited, external or exported bindings prevent local rename")
		}
	}
	effRoot := workflowValue{projected, root, "exact", true, b.shared}
	spec, specPath := specOf(effRoot, k)
	templates := wm(spec, "templates").Elements()
	b.tmplByName = make(map[string][]int, len(templates))
	wm(spec, "arguments", "parameters").forEachElement(func(p workflowValue) { b.declare(-1, "workflow.parameters", qNode(wm(p, "name"))) })
	for i, t := range templates {
		b.templates = append(b.templates, t.node)
		tn := wstr(t, "name")
		b.tmplByName[tn] = append(b.tmplByName[tn], i)
		b.declare(-1, "template", qNode(wm(t, "name")))
		for _, p := range ioKinds {
			dk := p[0] + "." + p[1]
			wm(t, p[0], p[1]).forEachElement(func(v workflowValue) { b.declare(i, dk, qNode(wm(v, "name"))) })
		}
		wm(t, "dag", "tasks").forEachElement(func(task workflowValue) { b.declare(i, "task", qNode(wm(task, "name"))) })
		wm(t, "steps").forEachElement(func(g workflowValue) {
			g.forEachElement(func(step workflowValue) { b.declare(i, "step", qNode(wm(step, "name"))) })
		})
	}
	hooksValue := func(n workflowValue) {
		wm(n, "hooks").forEachMember(func(_ string, _ yamlview.Node, _ bool, hVal workflowValue) {
			b.callValue(hVal, "template", wm(hVal, "arguments"))
		})
	}
	noWTR := wm(spec, "workflowTemplateRef").Kind() == yamlview.Empty
	if !readOnly || noWTR {
		b.callValue(spec, "entrypoint", wm(spec, "arguments"))
	}
	if !readOnly || noWTR || !wfFeat(version, externalExit) {
		b.callValue(spec, "onExit", wm(spec, "arguments"))
	}
	hooksValue(spec)
	for i, t := range templates {
		b.callValue(t, "onExit", workflowValue{})
		hooksValue(t)
		bindCall := func(item workflowValue, kind string) {
			b.calls[renameKey{i, kind, wstr(item, "name")}] = b.callValue(item, "template", wm(item, "arguments"))
			b.callValue(item, "onExit", workflowValue{})
			hooksValue(item)
		}
		wm(t, "dag", "tasks").forEachElement(func(task workflowValue) { bindCall(task, "task") })
		wm(t, "steps").forEachElement(func(g workflowValue) {
			g.forEachElement(func(step workflowValue) { bindCall(step, "step") })
		})
	}
	pathBuf := make([]string, 0, 20)
	for i, t := range templates {
		all, edges := map[renameKey]bool{}, map[string][]string{}
		tasks := dagTasks(t)
		taskRefs := make([][]string, len(tasks))
		b.taskNames(i, qNode(wm(t, "dag", "target")), false)
		for ti, task := range tasks {
			name := wstr(task, "name")
			all[renameKey{i, "task", name}] = true
			var refs []string
			wm(task, "dependencies").forEachElement(func(dep workflowValue) {
				b.reference(i, "task", qNode(dep), false)
				if dn := wStr(dep); dn != "" {
					refs = append(refs, dn)
				}
			})
			if dep := wm(task, "depends"); dep.Kind() != yamlview.Empty {
				b.taskNames(i, qNode(dep), true)
				if dt := wStr(dep); !strings.Contains(dt, "{{") {
					if occs, pErr := parseDepends(dt); pErr == nil {
						for _, occ := range occs {
							refs = append(refs, occ.name)
						}
					}
				}
			}
			taskRefs[ti], edges[name] = refs, append(edges[name], refs...)
		}
		scanMembers := func(holder workflowValue, self renameKey, vis visSet, basePath []string) {
			holder.forEachMember(func(mName string, _ yamlview.Node, _ bool, mVal workflowValue) {
				if !readOnly || mName != "inline" {
					v := vis
					if mName == "hooks" {
						v = vis.withExtra(self)
					}
					b.scanValue(i, mVal, v, append(basePath, mName))
				}
			})
		}
		pathBuf = append(pathBuf[:0], specPath...)
		pathBuf = append(pathBuf, "templates", "*")
		tPathLen := len(pathBuf)

		if len(tasks) > 0 {
			// Build compact integer IDs and bitsets for DAG task ancestor sets,
			// matching semantics.go per-occurrence taskRefs[ti] visibility.
			nameID := make(map[string]int, len(tasks))
			for _, task := range tasks {
				if nm := wstr(task, "name"); nm != "" {
					if _, ok := nameID[nm]; !ok {
						nameID[nm] = len(nameID)
					}
				}
			}
			numNodes := len(nameID)
			words := (numNodes + 63) / 64
			edgeIDs := make([][]int, numNodes)
			for uName, deps := range edges {
				u, ok := nameID[uName]
				if !ok || len(deps) == 0 {
					continue
				}
				for _, d := range deps {
					if v, exists := nameID[d]; exists {
						edgeIDs[u] = append(edgeIDs[u], v)
					}
				}
			}
			// Detect cycles & compute ancestor bitsets in O(E * N/64) when acyclic.
			state := make([]uint8, numNodes) // 0=unvisited, 1=visiting, 2=done
			hasCycle := false
			ancSlab := make([]uint64, numNodes*words)
			var dfs func(int)
			dfs = func(u int) {
				state[u] = 1
				au := ancSlab[u*words : (u+1)*words]
				for _, v := range edgeIDs[u] {
					if state[v] == 1 {
						hasCycle = true
						continue
					}
					if state[v] == 0 {
						dfs(v)
					}
					if !hasCycle {
						au[v/64] |= uint64(1) << uint(v%64)
						av := ancSlab[v*words : (v+1)*words]
						for w := range words {
							au[w] |= av[w]
						}
					}
				}
				state[u] = 2
			}
			for u := range numNodes {
				if state[u] == 0 {
					dfs(u)
				}
			}
			if hasCycle {
				// Cycle-safe exact per-node reachability into the same bitset slab.
				clear(ancSlab)
				stack := make([]int, 0, numNodes)
				for u := range numNodes {
					au := ancSlab[u*words : (u+1)*words]
					stack = stack[:0]
					for _, v := range edgeIDs[u] {
						if au[v/64]&(uint64(1)<<uint(v%64)) == 0 {
							au[v/64] |= uint64(1) << uint(v%64)
							stack = append(stack, v)
						}
					}
					for len(stack) > 0 {
						cur := stack[len(stack)-1]
						stack = stack[:len(stack)-1]
						for _, nxt := range edgeIDs[cur] {
							if au[nxt/64]&(uint64(1)<<uint(nxt%64)) == 0 {
								au[nxt/64] |= uint64(1) << uint(nxt%64)
								stack = append(stack, nxt)
							}
						}
					}
				}
			}
			dagData := &dagVisData{owner: i, kind: "task", nameID: nameID}
			taskBase := append(pathBuf[:tPathLen:tPathLen], "dag", "tasks", "*")
			taskVisSlab := make([]uint64, len(tasks)*words)
			for ti, task := range tasks {
				visBits := taskVisSlab[ti*words : (ti+1)*words]
				for _, dep := range taskRefs[ti] {
					v, exists := nameID[dep]
					if !exists {
						continue
					}
					visBits[v/64] |= uint64(1) << uint(v%64)
					av := ancSlab[v*words : (v+1)*words]
					for w := range words {
						visBits[w] |= av[w]
					}
				}
				vis := visSet{dag: dagData, bits: visBits}
				scanMembers(task, renameKey{i, "task", wstr(task, "name")}, vis, taskBase)
			}
		}

		previous := map[renameKey]bool{}
		stepBase := append(pathBuf[:tPathLen:tPathLen], "steps", "*", "*")
		wm(t, "steps").forEachElement(func(group workflowValue) {
			var groupVis visSet
			if len(previous) > 0 {
				groupVis = visSet{m: maps.Clone(previous)}
			}
			group.forEachElement(func(step workflowValue) {
				scanMembers(step, renameKey{i, "step", wstr(step, "name")}, groupVis, stepBase)
			})
			group.forEachElement(func(step workflowValue) {
				k := renameKey{i, "step", wstr(step, "name")}
				previous[k], all[k] = true, true
			})
		})
		allVis := visSet{m: all}
		tBase := pathBuf[:tPathLen:tPathLen]
		t.forEachMember(func(mName string, _ yamlview.Node, _ bool, mVal workflowValue) {
			if mName != "dag" && mName != "steps" {
				var v visSet
				if mName == "outputs" {
					v = allVis
				}
				b.scanValue(i, mVal, v, append(tBase, mName))
			}
		})
	}
	specBase := append(pathBuf[:0], specPath...)
	specBase = specBase[:len(specBase):len(specBase)]
	spec.forEachMember(func(mName string, _ yamlview.Node, _ bool, mVal workflowValue) {
		if mName != "templates" {
			b.scanValue(-1, mVal, visSet{}, append(specBase, mName))
		}
	})
	effRoot.forEachMember(func(mName string, _ yamlview.Node, _ bool, mVal workflowValue) {
		if mName != "spec" {
			b.scanValue(-1, mVal, visSet{}, append(pathBuf[:0], mName))
		}
	})
	return b, pick(readOnly, ctx.Err(), b.err)
}
func renameSelection(ctx context.Context, s source.Snapshot, version string, pos source.Position) (b *localRenameBindings, key renameKey, occ renameOccurrence, err error) {
	at, err := s.Offset(pos)
	if err != nil {
		return nil, renameKey{}, renameOccurrence{}, err
	}
	b, err = collectLocalBindings(ctx, s, version, at, false)
	if err != nil {
		return b, renameKey{}, renameOccurrence{}, err
	}
	for k, occs := range b.symbols {
		for _, o := range occs {
			if spanIn(o.span, at) {
				if b.staticExternalCalls && k.kind != "template" {
					return b, renameKey{}, renameOccurrence{}, Refuse("UNMODELED_BINDING", "external call arguments and outputs require a cross-resource binding proof; only independent local template names can be renamed")
				}
				if b.blocked[k] {
					return b, renameKey{}, renameOccurrence{}, Refuse("DYNAMIC_REFERENCE", fmt.Sprintf("indirect or dynamic access prevents proving all references to %q", k.name))
				}
				return b, k, o, nil
			}
		}
	}
	return b, renameKey{}, renameOccurrence{}, Refuse("NO_RENAMABLE_SYMBOL", "position has no unique local symbol")
}
func PrepareRename(ctx context.Context, s source.Snapshot, version string, pos source.Position) (res any, err error) {
	_, key, o, err := renameSelection(ctx, s, version, pos)
	if err != nil {
		return nil, err
	}
	return M{"range": spanLocation(s, o.span).Range, "placeholder": key.name}, nil
}
func RenameLocal(ctx context.Context, s source.Snapshot, version string, pos source.Position, newName string) (plan edit.Plan, err error) {
	b, key, _, err := renameSelection(ctx, s, version, pos)
	if err != nil {
		return edit.Plan{}, err
	}
	valid, nextKey := pick(isNamedKind(key.kind), len(newName) <= 128 && workflowFieldName.MatchString(newName) && (key.kind != "task" || newName == "" || newName[0] < '0' || newName[0] > '9'), parameterName.MatchString(newName)), renameKey{key.owner, key.kind, newName}
	_, exists := b.symbols[nextKey]
	if !valid || newName == key.name {
		return edit.Plan{}, errors.New("invalid or unchanged local symbol name")
	}
	if exists {
		return edit.Plan{}, errors.New("new name conflicts with a local symbol")
	}
	plan = edit.Plan{BaseRevision: s.Revision()}
	for _, o := range b.symbols[key] {
		span, val := o.span, newName
		if o.dot >= 0 && !expressionName.MatchString(newName) {
			if o.dot+1 != span.Start {
				return edit.Plan{}, errors.New("member conversion would change intervening syntax")
			}
			span.Start, val = o.dot, "['"+newName+"']"
		}
		old, _ := s.Slice(span)
		plan.Replacements = append(plan.Replacements, edit.Replacement{Span: span, ExpectedText: old, NewText: val})
	}
	slices.SortFunc(plan.Replacements, func(a, b edit.Replacement) int { return cmp.Compare(a.Span.Start, b.Span.Start) })
	applied, err := edit.Apply(s, s.Revision()+1, plan)
	if err != nil {
		return edit.Plan{}, err
	}
	after, err := collectLocalBindings(ctx, applied, version, plan.Replacements[0].Span.Start, false)
	if err != nil {
		return edit.Plan{}, err
	}
	if len(after.symbols[nextKey]) != len(b.symbols[key]) {
		return edit.Plan{}, errors.New("rename changed the proven reference set")
	}
	return plan, nil
}
func renameFieldMode(p []string) renameFieldKind {
	if len(p) < 2 || p[0] != "spec" {
		return renameTaggedField
	}
	p = p[1:]
	if len(p) > 0 && p[0] == "workflowSpec" {
		p = p[1:]
	}
	if len(p) == 4 && p[0] == "workflowMetadata" && p[1] == "labelsFrom" && p[3] == "expression" {
		return renameExpressionField
	}
	art := func(s []string) renameFieldKind {
		if len(s) == 1 {
			if s[0] == "fromExpression" {
				return renameExpressionField
			}
			if s[0] == "from" {
				return renameVariableField
			}
		}
		return renameTaggedField
	}
	coll := func(c []string) renameFieldKind {
		if len(c) >= 3 && c[0] == "artifacts" && c[1] == "*" {
			return art(c[2:])
		}
		if len(c) == 4 && c[0] == "parameters" && c[1] == "*" && c[2] == "valueFrom" {
			if c[3] == "expression" {
				return renameExpressionField
			}
			if c[3] == "parameter" {
				return renameVariableField
			}
		}
		return renameTaggedField
	}
	inTmpl := false
	if len(p) >= 3 && p[0] == "templates" && p[1] == "*" {
		inTmpl = true
		p = p[2:]
	} else if len(p) >= 2 && p[0] == "templateDefaults" {
		inTmpl = true
		p = p[1:]
	}
	if len(p) == 2 && p[0] == "retryStrategy" && p[1] == "expression" {
		return renameExpressionField
	}
	if inTmpl && len(p) == 4 && p[0] == "data" && p[1] == "transformation" && p[2] == "*" && p[3] == "expression" {
		return renameExpressionField
	}
	if inTmpl {
		switch {
		case len(p) >= 4 && p[0] == "data" && p[1] == "source" && p[2] == "artifactPaths":
			return art(p[3:])
		case len(p) >= 4 && p[0] == "resource" && p[1] == "manifestFrom" && p[2] == "artifact":
			return art(p[3:])
		case len(p) >= 2 && (p[0] == "inputs" || p[0] == "outputs"):
			return coll(p[1:])
		case len(p) >= 4 && p[0] == "dag" && p[1] == "tasks" && p[2] == "*":
			p = p[3:]
		case len(p) >= 4 && p[0] == "steps" && p[1] == "*" && p[2] == "*":
			p = p[3:]
		case len(p) == 0 || p[0] != "hooks":
			return renameTaggedField
		}
	}
	if len(p) >= 2 && p[0] == "hooks" {
		p = p[2:]
	}
	if len(p) == 1 && p[0] == "expression" {
		return renameExpressionField
	}
	if len(p) >= 2 && p[0] == "arguments" {
		return coll(p[1:])
	}
	return renameTaggedField
}
func renameControlPath(p []string) bool {
	if len(p) < 2 || p[0] != "spec" {
		return false
	}
	p = p[1:]
	if len(p) > 0 && p[0] == "workflowSpec" {
		p = p[1:]
	}
	if len(p) == 0 {
		return false
	}
	if len(p) == 1 && p[0] == "workflowTemplateRef" {
		return true
	}
	if len(p) == 2 && p[0] == "templateDefaults" {
		switch p[1] {
		case "dag", "steps", "inputs", "outputs", "hooks", "onExit", "inline", "templateRef",
			"container", "script", "retryStrategy", "data", "resource",
			"containerSet", "http", "suspend", "plugin",
			"sidecars", "initContainers", "podSpecPatch", "memoize", "metrics", "archiveLocation":
			return true
		}
	}
	if len(p) == 6 && p[0] == "templates" && p[1] == "*" && p[2] == "outputs" && (p[3] == "parameters" || p[3] == "artifacts") && p[4] == "*" && p[5] == "globalName" {
		return true
	}
	last := p[len(p)-1]
	if last != "inline" && last != "templateRef" {
		return false
	}
	prefix := p[:len(p)-1]
	if len(prefix) == 2 && prefix[0] == "hooks" && prefix[1] == "*" {
		return true
	}
	if len(prefix) >= 2 && prefix[0] == "templates" && prefix[1] == "*" {
		rest := prefix[2:]
		if len(rest) == 2 && rest[0] == "hooks" && rest[1] == "*" {
			return true
		}
		if len(rest) == 3 && ((rest[0] == "dag" && rest[1] == "tasks" && rest[2] == "*") || (rest[0] == "steps" && rest[1] == "*" && rest[2] == "*")) {
			return true
		}
		if len(rest) == 5 && rest[3] == "hooks" && rest[4] == "*" && ((rest[0] == "dag" && rest[1] == "tasks" && rest[2] == "*") || (rest[0] == "steps" && rest[1] == "*" && rest[2] == "*")) {
			return true
		}
	}
	return false
}
func ResourceRenameAt(ctx context.Context, snapshot source.Snapshot, pos source.Position) (found bool, err error) {
	at, err := snapshot.Offset(pos)
	if err != nil {
		return false, err
	}
	view, err := parseView(ctx, snapshot)
	if err != nil {
		return false, err
	}
	contains := func(n yamlview.Node) bool {
		return n.Kind() != yamlview.Empty && at >= n.Span().Start && at <= n.Span().End
	}
	var refAt func(yamlview.Node) bool
	refAt = func(n yamlview.Node) bool {
		if !contains(n) || ctx.Err() != nil {
			return false
		}
		for i := range n.MemberCount() {
			m := n.MemberAt(i)
			k := stringValue(m.Key)
			if (k == "templateRef" || k == "workflowTemplateRef") && contains(member(m.Value, "name")) || refAt(m.Value) {
				return true
			}
		}
		for i := range n.ElementCount() {
			if refAt(n.ElementAt(i)) {
				return true
			}
		}
		return false
	}
	for _, doc := range view.Documents() {
		if root := doc.Root(); contains(root) && owned(mstr(root, "apiVersion"), mstr(root, "kind")) {
			return isTmpl(mstr(root, "kind")) && contains(mn(root, "metadata", "name")) || refAt(member(root, "spec")), ctx.Err()
		}
	}
	return false, ctx.Err()
}
func resourceRenameInputs(ctx context.Context, w workspace.Workspace) (resources []resource, uses []resourceNameUse, err error) {
	var complete map[string]bool
	resources, complete, _, _ = externalResources(ctx, w, false)
	for _, d := range w.Documents {
		if !complete[d.Target.ID] {
			return nil, nil, Refuse("INDEX_INCOMPLETE", "resource rename requires a complete scope")
		}
		view, vErr := parseView(ctx, d.Snapshot)
		if vErr != nil {
			return nil, nil, vErr
		}
		for _, doc := range view.Documents() {
			proj, pErr := project(ctx, d.Snapshot, doc, d.Target.Version)
			if pErr != nil {
				return nil, nil, pErr
			}
			_, k, ok := ownedMeta(proj)
			if ok && schemaOnly(k) {
				return nil, nil, Refuse("UNMODELED_BINDING", "schema-only resources do not have a complete rename binding model")
			}
		}
	}
	uses = []resourceNameUse{}
	for i, r := range resources {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		modeled, call := map[source.Span]int{}, 0
		var walkErr error
		externalCalls(r, func(ref, _ workflowValue, _ bool) {
			if walkErr != nil {
				return
			}
			name, cluster := wm(ref, "name"), wm(ref, "clusterScope")
			key, known := candidateIdentity(r, ref)
			loc := nodeLoc(r.document.Snapshot, name.node)
			if r.namespace == "" && (!cluster.present || cluster.value == false) {
				walkErr = Refuse("TARGET_UNKNOWN", "unknown namespace prevents proving resource rename", loc)
				return
			}
			if !(known && key.name != "" && !strings.ContainsAny(key.name, "{}")) {
				walkErr = Refuse("DYNAMIC_REFERENCE", "dynamic reference prevents proving resource rename", loc)
				return
			}
			if key.kind == "WorkflowTemplate" && !staticNS(key.namespace) {
				walkErr = Refuse("TARGET_UNKNOWN", "unknown namespace prevents proving resource rename", loc)
				return
			}
			modeled[ref.Span()], uses, call = modeled[ref.Span()]+1, append(uses, resourceNameUse{i, call, name, key}), call+1
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
		walkWF(r.semanticSpec, func(n workflowValue) {
			if walkErr != nil {
				return
			}
			if cErr := ctx.Err(); cErr != nil {
				walkErr = cErr
				return
			}
			for _, m := range n.Members() {
				if m.Name == "inline" {
					walkErr = Refuse("UNMODELED_BINDING", "inline template bindings are not modeled for resource rename")
					return
				}
				if m.Name == "templateRef" || m.Name == "workflowTemplateRef" {
					if modeled[m.Value.Span()] <= 0 {
						walkErr = Refuse("UNMODELED_BINDING", "nested reference is not modeled for resource rename")
						return
					}
					modeled[m.Value.Span()]--
				}
			}
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
		if slices.ContainsFunc(slices.Collect(maps.Values(modeled)), func(n int) bool { return n != 0 }) {
			return nil, nil, Refuse("UNMODELED_BINDING", "resource reference walk is incomplete")
		}
	}
	return resources, uses, ctx.Err()
}
func selectResourceRename(ctx context.Context, w workspace.Workspace, uri string, pos source.Position) (sel resourceRenameSelection, err error) {
	if w.Config.ReferencePolicy != "closed" {
		return sel, Refuse("REFERENCE_POLICY_OPEN", "resource rename requires closed reference policy")
	}
	idx := slices.IndexFunc(w.Documents, func(d workspace.Document) bool { return string(d.Snapshot.URI()) == uri })
	if idx < 0 || w.IncompleteScopes[w.Documents[idx].Target.ID] {
		return sel, Refuse("INDEX_INCOMPLETE", "resource rename requires the complete selected scope")
	}
	sel.input = scopeWS(w, w.Documents[idx].Target.ID)
	sel.resources, sel.uses, err = resourceRenameInputs(WithLogicalResult(ctx), sel.input)
	if err != nil {
		return sel, err
	}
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
	if !selected || len(sel.identity.name) > 253 || !resourceNamePattern.MatchString(sel.identity.name) {
		return sel, Refuse("NO_RENAMABLE_SYMBOL", "position has no static resource name with known namespace")
	}
	if sel.identity.kind == "WorkflowTemplate" && !staticNS(sel.identity.namespace) {
		return sel, Refuse("TARGET_UNKNOWN", "position has no static resource name with known namespace", sel.selection)
	}
	var unknownNSDecls []Location
	each(sel.resources, func(r resource) {
		addIf(&decls, resID(r) == sel.identity, nodeLoc(r.document.Snapshot, mn(r.root, "metadata", "name")))
		addIf(&unknownNSDecls, sel.identity.kind == "WorkflowTemplate" && r.kind == "WorkflowTemplate" && r.name == sel.identity.name && !staticNS(r.namespace), nodeLoc(r.document.Snapshot, mn(r.root, "metadata", "name")))
	})
	if len(unknownNSDecls) > 0 {
		return sel, Refuse("TARGET_UNKNOWN", "unknown namespace on same-name WorkflowTemplate prevents proving resource rename", unknownNSDecls...)
	}
	if len(decls) == 0 {
		return sel, Refuse("TARGET_UNKNOWN", "resource name does not have a known declaration", sel.selection)
	}
	if len(decls) != 1 {
		return sel, Refuse("AMBIGUOUS_BINDING", "resource name does not have a unique declaration", decls...)
	}
	for _, use := range append(sel.occurrences, sel.uses...) {
		if use.identity == sel.identity {
			if !exactResName(use.name) {
				return sel, Refuse("AMBIGUOUS_BINDING", "resource name has shared, derived or ambiguous source")
			}
			exact = append(exact, use)
		}
	}
	sel.occurrences = exact
	return sel, ctx.Err()
}
func PrepareResourceRename(ctx context.Context, w workspace.Workspace, uri string, pos source.Position) (res any, files []source.URI, err error) {
	selected, err := selectResourceRename(ctx, w, uri, pos)
	if err != nil {
		return nil, nil, err
	}
	if err := safeScopeChange(ctx, selected.input, selected.input, selected.identity.target); err != nil {
		return nil, nil, err
	}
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
	selected, err := selectResourceRename(ctx, w, uri, pos)
	if err != nil {
		return nil, err
	}
	if len(newName) > 253 || !resourceNamePattern.MatchString(newName) || newName == selected.identity.name {
		return nil, errors.New("invalid or unchanged resource name")
	}
	nextID := selected.identity
	nextID.name = newName
	if slices.ContainsFunc(selected.resources, func(r resource) bool { return resID(r) == nextID }) {
		return nil, errors.New("new resource name conflicts with a declaration")
	}
	var unknownNewDecls []Location
	each(selected.resources, func(r resource) {
		addIf(&unknownNewDecls, selected.identity.kind == "WorkflowTemplate" && r.kind == "WorkflowTemplate" && r.name == newName && !staticNS(r.namespace), nodeLoc(r.document.Snapshot, mn(r.root, "metadata", "name")))
	})
	if len(unknownNewDecls) > 0 {
		return nil, Refuse("TARGET_UNKNOWN", "unknown namespace on same-name WorkflowTemplate prevents proving conflict-free rename", unknownNewDecls...)
	}
	plans = map[source.URI]edit.Plan{}
	for _, use := range selected.occurrences {
		r := selected.resources[use.resource]
		part, ok := scalarPlan(r.document.Snapshot, use.name.node, newName)
		if !ok || use.name.node.Kind() != yamlview.Scalar {
			return nil, errors.New("resource name cannot be edited independently")
		}
		key := r.document.Snapshot.URI()
		plan := plans[key]
		plan.BaseRevision, plan.Replacements = part.BaseRevision, append(plan.Replacements, part.Replacements...)
		plans[key] = plan
	}
	for uri, plan := range plans {
		slices.SortFunc(plan.Replacements, func(a, b edit.Replacement) int { return cmp.Compare(a.Span.Start, b.Span.Start) })
		plans[uri] = plan
	}
	after := selected.input
	after.Documents = slices.Clone(selected.input.Documents)
	for i, d := range after.Documents {
		if plan, changed := plans[d.Snapshot.URI()]; changed {
			applied, aErr := edit.Apply(d.Snapshot, d.Snapshot.Revision()+1, plan)
			if aErr != nil {
				return nil, aErr
			}
			after.Documents[i].Snapshot = applied
		}
	}
	resources, uses, rErr := resourceRenameInputs(WithLogicalResult(ctx), after)
	if rErr != nil {
		return nil, rErr
	}
	if !maps.Equal(resourceBindings(selected.resources, selected.uses), resourceBindings(resources, uses)) {
		return nil, errors.New("rename changed an external binding")
	}
	if err := safeScopeChange(ctx, selected.input, after, selected.identity.target); err != nil {
		return nil, err
	}
	return plans, ctx.Err()
}
