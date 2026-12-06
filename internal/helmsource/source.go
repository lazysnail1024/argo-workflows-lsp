package helmsource

import (
	"context"
	"slices"
	"strings"
	"text/template/parse"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

type action struct {
	start, end int
	body       string
	rawBody    string
}

func scanQuote(s, quotes string, stop func(int) bool) (int, byte) {
	q := byte(0)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case q != 0 && c == '\\' && q == '"':
			i++
		case q != 0 && c == q:
			q = 0
		case q == 0 && strings.IndexByte(quotes, c) >= 0:
			q = c
		case q == 0 && stop != nil && stop(i):
			return i, 0
		}
	}
	return len(s), q
}
func actions(text string) (out []action, ok bool) {
	for at := 0; at < len(text); {
		rel := strings.Index(text[at:], "{{")
		if rel < 0 {
			return out, true
		}
		i := at + rel
		k, _ := scanQuote(text[i+2:], "`\"'", func(k int) bool { return i+2+k < len(text)-1 && text[i+2+k] == '}' && text[i+3+k] == '}' })
		j := i + 2 + k
		if j >= len(text)-1 {
			return out, false
		}
		rawInner := text[i+2 : j]
		out, at = append(out, action{i, j + 2, strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(rawInner), "-"), "-")), rawInner}), j+2
	}
	return out, true
}

var (
	argoPrefixes       = [9]string{"workflow.", "inputs.", "outputs.", "tasks.", "steps.", "item", "=", "pod.", "retries"}
	allowedScalarRoots = map[string]bool{
		"Values":       true,
		"Release":      true,
		"Chart":        true,
		"Capabilities": true,
		"Template":     true,
	}
	allowedScalarFuncs = map[string]bool{
		// Go text/template builtins.
		"and": true, "eq": true, "ge": true, "gt": true, "html": true,
		"index": true, "js": true, "le": true, "len": true, "lt": true,
		"ne": true, "not": true, "or": true, "print": true, "printf": true,
		"println": true, "urlquery": true,
		// Single-line Helm builtins (structural emitters like toYaml/toJson/indent/nindent/tpl are excluded).
		"include": true, "required": true,
		// Single-line Sprig scalar functions.
		"abbrev": true, "abbrevboth": true, "adler32sum": true,
		"b32dec": true, "b32enc": true, "b64dec": true, "b64enc": true,
		"camelcase": true, "cat": true, "contains": true,
		"hasPrefix": true, "hasSuffix": true, "initials": true,
		"join": true, "kebabcase": true, "lower": true, "nospace": true,
		"plural": true, "quote": true, "regexFind": true, "regexMatch": true,
		"regexQuoteMeta": true, "regexReplaceAll": true, "regexReplaceAllLiteral": true,
		"repeat": true, "replace": true, "sha1sum": true, "sha256sum": true,
		"snakecase": true, "squote": true, "substr": true, "swapcase": true,
		"title": true, "toString": true, "trim": true, "trimAll": true,
		"trimPrefix": true, "trimSuffix": true, "trunc": true, "untitle": true,
		"upper": true,
		"all": true, "any": true, "coalesce": true, "compact": true,
		"default": true, "empty": true, "kindIs": true, "kindOf": true,
		"ternary": true, "typeIs": true, "typeIsLike": true, "typeOf": true,
		"add": true, "add1": true, "atoi": true, "ceil": true, "div": true,
		"float64": true, "floor": true, "int": true, "int64": true,
		"max": true, "min": true, "mod": true, "mul": true, "round": true,
		"sub": true,
		"dict": true, "dig": true, "first": true, "get": true, "has": true,
		"hasKey": true, "last": true, "list": true, "splitList": true,
		"base": true, "clean": true, "dir": true, "ext": true,
		"semverCompare": true,
	}
)

func safeScalarAction(rawBody string) bool {
	tree := parse.New("helm")
	tree.Mode = parse.SkipFuncCheck
	parsed, err := tree.Parse("{{"+rawBody+"}}", "{{", "}}", map[string]*parse.Tree{})
	if err != nil || parsed == nil || parsed.Root == nil || len(parsed.Root.Nodes) != 1 {
		return false
	}
	act, ok := parsed.Root.Nodes[0].(*parse.ActionNode)
	if !ok {
		return false
	}
	return safePipe(act.Pipe, 0)
}

func safePipe(pipe *parse.PipeNode, depth int) bool {
	if pipe == nil || depth > 16 || len(pipe.Decl) != 0 || len(pipe.Cmds) == 0 {
		return false
	}
	for _, cmd := range pipe.Cmds {
		if !safeCommand(cmd, depth+1) {
			return false
		}
	}
	return true
}

func safeCommand(cmd *parse.CommandNode, depth int) bool {
	if cmd == nil || len(cmd.Args) == 0 {
		return false
	}
	switch head := cmd.Args[0].(type) {
	case *parse.IdentifierNode:
		if !allowedScalarFuncs[head.Ident] {
			return false
		}
		for _, arg := range cmd.Args[1:] {
			if !safeArg(arg, depth+1) {
				return false
			}
		}
		return true
	case *parse.FieldNode:
		return len(cmd.Args) == 1 && len(head.Ident) >= 2 && allowedScalarRoots[head.Ident[0]]
	case *parse.VariableNode:
		return len(cmd.Args) == 1 && len(head.Ident) >= 3 && head.Ident[0] == "$" && allowedScalarRoots[head.Ident[1]]
	case *parse.ChainNode:
		return len(cmd.Args) == 1 && safeChain(head, depth+1)
	case *parse.PipeNode:
		return len(cmd.Args) == 1 && safePipe(head, depth+1)
	case *parse.StringNode:
		return len(cmd.Args) == 1 && !strings.ContainsAny(head.Text, "\r\n")
	case *parse.NumberNode, *parse.BoolNode:
		return len(cmd.Args) == 1
	default:
		return false
	}
}

func safeChain(ch *parse.ChainNode, depth int) bool {
	if ch == nil || depth > 16 || len(ch.Field) == 0 {
		return false
	}
	return safeArg(ch.Node, depth+1)
}

func safeArg(arg parse.Node, depth int) bool {
	if depth > 16 {
		return false
	}
	switch n := arg.(type) {
	case *parse.StringNode:
		return !strings.ContainsAny(n.Text, "\r\n")
	case *parse.NumberNode, *parse.BoolNode, *parse.NilNode, *parse.DotNode:
		return true
	case *parse.FieldNode:
		return len(n.Ident) >= 1 && allowedScalarRoots[n.Ident[0]]
	case *parse.VariableNode:
		return len(n.Ident) >= 1 && n.Ident[0] == "$" && (len(n.Ident) == 1 || allowedScalarRoots[n.Ident[1]])
	case *parse.IdentifierNode:
		return allowedScalarFuncs[n.Ident]
	case *parse.PipeNode:
		return safePipe(n, depth+1)
	case *parse.ChainNode:
		return safeChain(n, depth+1)
	default:
		return false
	}
}

func argo(body string) bool {
	for _, p := range argoPrefixes {
		if strings.HasPrefix(body, p) {
			return true
		}
	}
	return false
}
func HasActions(text string) bool {
	aa, ok := actions(text)
	return !ok && strings.Contains(text, "{{") || ok && slices.ContainsFunc(aa, func(a action) bool { return !argo(a.body) })
}
func Project(ctx context.Context, s source.Snapshot) (source.Snapshot, bool) {
	text := s.Text()
	aa, parsed := actions(text)
	if !parsed {
		return s, false
	}
	raw := []byte(text)
	for _, a := range aa {
		if !argo(a.body) {
			lineStart := strings.LastIndex(text[:a.start], "\n") + 1
			lineEnd := strings.IndexByte(text[a.end:], '\n')
			if lineEnd < 0 {
				lineEnd = len(text)
			} else {
				lineEnd += a.end
			}
			seg, line := text[a.start:a.end], string(raw[lineStart:a.start])
			if strings.ContainsAny(seg, "\r\n") || slices.ContainsFunc([]byte(seg), func(b byte) bool { return b > 127 }) || !strings.Contains(line, ":") && !strings.Contains(line, "- ") {
				return s, false
			}
			_, quoted := scanQuote(line, "'\"", nil)
			copy(raw[a.start:a.end], strings.Repeat(" ", a.end-a.start))
			if len(a.body) >= 2 && a.body[0] == '`' && a.body[len(a.body)-1] == '`' && !strings.ContainsRune(a.body[1:len(a.body)-1], '`') {
				lit := a.body[1 : len(a.body)-1]
				if strings.ContainsAny(lit, "\r\n") || quoted == 0 {
					return s, false
				}
				copy(raw[a.start+strings.Index(seg, "`")+1:], lit)
			} else {
				rep := "'{{x}}'"
				if quoted != 0 {
					rep = "{{x}}"
				} else if after := strings.TrimLeft(strings.TrimRight(text[a.end:lineEnd], "\r"), " \t"); after != "" && after[0] != '#' && after[0] != ',' && after[0] != ']' && after[0] != '}' {
					rep = "x{{x}}"
				}
				if len(rep) > a.end-a.start || !safeScalarAction(a.rawBody) {
					return s, false
				}
				copy(raw[a.start:a.end], rep)
			}
		}
	}
	projected, err := source.New(s.URI(), s.Revision(), string(raw))
	if err != nil {
		return s, false
	}
	worktrace.Parse(ctx, worktrace.ParseHelmCalls, len(projected.Text()))
	view, err := yamlview.Parse(ctx, projected)
	if err != nil {
		return s, false
	}
	values, valid := []source.Span{}, true
	var visit func(yamlview.Node, bool)
	visit = func(n yamlview.Node, value bool) {
		if n.Kind() == yamlview.Scalar && value {
			values = append(values, n.Span())
		} else if n.Kind() == yamlview.Scalar {
			valid = valid && !slices.ContainsFunc(aa, func(a action) bool { return a.start >= n.Span().Start && a.start < n.Span().End })
		}
		for i := range n.MemberCount() {
			m := n.MemberAt(i)
			visit(m.Key, false)
			visit(m.Value, true)
		}
		for i := range n.ElementCount() {
			visit(n.ElementAt(i), true)
		}
	}
	for _, doc := range view.Documents() {
		if !doc.Complete() {
			return s, false
		}
		visit(doc.Root(), false)
	}
	return projected, valid && !slices.ContainsFunc(aa, func(a action) bool {
		return !argo(a.body) && !slices.ContainsFunc(values, func(sp source.Span) bool { return a.start >= sp.Start && a.start < sp.End })
	})
}
func Identity(s source.Snapshot) (source.Snapshot, bool) {
	aa, ok := actions(s.Text())
	if !ok {
		return s, false
	}
	raw := []byte(s.Text())
	for _, a := range aa {
		for i := a.start; i < a.end; i++ {
			raw[i] = map[bool]byte{true: raw[i], false: ' '}[raw[i] == '\r' || raw[i] == '\n']
		}
	}
	res, err := source.New(s.URI(), s.Revision(), string(raw))
	return res, err == nil
}
