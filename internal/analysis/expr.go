package analysis

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/expr-lang/expr/ast"
	"github.com/expr-lang/expr/file"
	"github.com/expr-lang/expr/parser"
	"github.com/expr-lang/expr/parser/lexer"
	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
)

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
	if f, ok := featureIndex()[v]; ok {
		return f&feat != 0
	}
	return versionFeatures(v)&feat != 0
}
func argumentValueDecision(argument any, version string, tmplVal bool) (string, bool, []string) {
	name, from := qstr(argument, "name"), qm(argument, "valueFrom")
	if from != nil && wfFeat(version, argumentValueFromRestriction) && (!argVal(from, "configMapKeyRef", "supplied") && qstr(from, "event") == "" || qstr(from, "path") != "" || qstr(from, "jsonPath") != "" || qstr(from, "parameter") != "" || qstr(from, "expression") != "") {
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
		inputs, _ := qm(callee, "inputs", k).([]any)
		if len(inputs) == 0 {
			continue
		}
		var selected map[string]any
		for _, args := range arguments {
			vals, _ := qm(args, k).([]any)
			for _, a := range vals {
				n := qstr(a, "name")
				if selected == nil {
					selected = make(map[string]any, len(vals))
				}
				if selected[n] == nil {
					selected[n] = a
				}
			}
		}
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
func parseDepends(text string) ([]dependsOccurrence, error) {
	var occs []dependsOccurrence
	off := 0
	space := func() { off = scanWhile(text, off, func(c byte) bool { return unicode.IsSpace(rune(c)) }) }
	take := func(tok string) bool {
		space()
		ok := strings.HasPrefix(text[off:], tok)
		if ok {
			off += len(tok)
		}
		return ok
	}
	var atom, expr func() error
	chain := func(op string, sub func() error) error {
		if err := sub(); err != nil {
			return err
		}
		for take(op) {
			if err := sub(); err != nil {
				return err
			}
		}
		return nil
	}
	expr = func() error { return chain("||", func() error { return chain("&&", atom) }) }
	atom = func() error {
		if take("!") {
			return atom()
		}
		if take("(") {
			if err := expr(); err != nil {
				return err
			}
			if !take(")") {
				return fmt.Errorf("missing closing parenthesis")
			}
			return nil
		}
		space()
		start := off
		off = scanWhile(text, off, idByte)
		if start == off {
			return fmt.Errorf("expected task name")
		}
		occ := dependsOccurrence{name: text[start:off], span: source.Span{Start: start, End: off}}
		if take(".") {
			start, off = off, scanWhile(text, off, func(c byte) bool { return unicode.IsLetter(rune(c)) })
			occ.result = text[start:off]
			validRes := false
			switch occ.result {
			case "Succeeded", "Failed", "Errored", "Skipped", "Omitted", "Daemoned", "AnySucceeded", "AllFailed":
				validRes = true
			}
			if !validRes {
				return fmt.Errorf("unknown task result %q", occ.result)
			}
		}
		occs = append(occs, occ)
		return nil
	}
	if err := expr(); err != nil {
		return nil, err
	}
	space()
	if off != len(text) {
		return nil, fmt.Errorf("unexpected depends token")
	}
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
func expressionTokens(ctx context.Context, text string) ([]lexer.Token, error) {
	if len(text) > 1024*1024 {
		return nil, fmt.Errorf("expression scalar exceeds 1 MiB")
	}
	if slices.ContainsFunc(strings.Split(text, "\n"), func(s string) bool { return len(s) > 8192 }) {
		return nil, fmt.Errorf("expression line exceeds 8 KiB")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tokens, err := lexer.Lex(file.NewSource(text))
	if err != nil {
		return nil, err
	}
	stack := [][2]int{{}}
	for _, tok := range tokens {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		at := len(stack) - 1
		switch {
		case tok.Is(lexer.Bracket, "(", "[", "{"):
			stack = append(stack, [2]int{})
			if len(stack)-1 > 256 {
				return nil, fmt.Errorf("expression syntax depth exceeds 256")
			}
		case tok.Is(lexer.Bracket, ")", "]", "}"):
			if len(stack) > 1 {
				stack = stack[:at]
			}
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
		for _, lv := range stack {
			rec += lv[0] + lv[1]
		}
		if rec > 256 {
			return nil, fmt.Errorf("expression syntax depth exceeds 256")
		}
	}
	return tokens, ctx.Err()
}
func expressionReferences(ctx context.Context, text string) ([]memberReference, error) {
	tokens, err := expressionTokens(ctx, text)
	if err != nil {
		return nil, err
	}
	tree, err := parser.Parse(text)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	offsets, dots := make([]int, 0, len(text)+1), map[int]int{}
	for at := range text {
		offsets = append(offsets, at)
	}
	offsets = append(offsets, len(text))
	for i, tok := range tokens {
		if i > 0 && tokens[i-1].Is(lexer.Operator, ".", "?.") {
			dots[tok.From] = offsets[tokens[i-1].From]
		}
	}
	type frame struct {
		node   ast.Node
		depth  int
		bind   string
		unbind bool
	}
	nodes, shadowed, bindings, consumed, stack := []ast.Node{}, map[ast.Node]bool{}, map[string]int{}, map[ast.Node]bool{}, []frame{{node: tree.Node}}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if f.bind != "" {
			bindings[f.bind] += pick(f.unbind, -1, 1)
		} else if f.node != nil {
			if f.depth > 256 {
				return nil, fmt.Errorf("expression syntax depth exceeds 256")
			}
			nodes = append(nodes, f.node)
			push := func(items ...ast.Node) {
				for i := len(items) - 1; i >= 0; i-- {
					stack = append(stack, frame{node: items[i], depth: f.depth + 1})
				}
			}
			mark := func(n ast.Node, kids ...ast.Node) { consumed[n] = true; push(kids...) }
			switch n := f.node.(type) {
			case *ast.IdentifierNode:
				if bindings[n.Value] > 0 {
					shadowed[n] = true
				}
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
				} else if at, has := dots[pl.From]; has {
					dot = at
				}
			}
			ref.dynamic, ref.parts, ref.spans, ref.dots = ref.dynamic || name == "*", append(ref.parts, name), append(ref.spans, loc), append(ref.dots, dot)
			return ref, true
		}
		return memberReference{}, false
	}
	var refs []memberReference
	for _, n := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !consumed[n] {
			if r, ok := chain(n); ok {
				refs = append(refs, r)
			}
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
	if !strings.Contains(text, "{{") {
		return nil, nil
	}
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
