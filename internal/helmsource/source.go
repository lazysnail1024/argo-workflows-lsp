package helmsource

import (
	"context"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

type action struct {
	start, end int
	body       string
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
		out, at = append(out, action{i, j + 2, strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(text[i+2:j]), "-"), "-"))}), j+2
	}
	return out, true
}

var argoPrefixes = [9]string{"workflow.", "inputs.", "outputs.", "tasks.", "steps.", "item", "=", "pod.", "retries"}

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
			seg, line := text[a.start:a.end], text[strings.LastIndex(text[:a.start], "\n")+1:a.start]
			if strings.ContainsAny(seg, "\r\n") || slices.ContainsFunc([]byte(seg), func(b byte) bool { return b > 127 }) || !strings.Contains(line, ":") && !strings.Contains(line, "- ") {
				return s, false
			}
			_, quoted := scanQuote(line, "'\"", nil)
			copy(raw[a.start:a.end], strings.Repeat(" ", a.end-a.start))
			if len(a.body) >= 2 && a.body[0] == '`' && a.body[len(a.body)-1] == '`' {
				lit := a.body[1 : len(a.body)-1]
				if strings.ContainsAny(lit, "\r\n`") || quoted == 0 {
					return s, false
				}
				copy(raw[a.start+strings.Index(seg, "`")+1:], lit)
			} else {
				parts := strings.Split(a.body, "|")
				rep := "'{{x}}'"
				if quoted != 0 {
					rep = "{{x}}"
				}
				if !strings.HasPrefix(a.body, ".Values.") && !strings.HasPrefix(a.body, ".Release.") && !strings.HasPrefix(a.body, ".Chart.") || len(parts) > 2 || len(parts) == 2 && strings.TrimSpace(parts[1]) != "quote" || len(rep) > a.end-a.start || strings.ContainsFunc(strings.TrimSpace(parts[0]), func(r rune) bool {
					return !(r == '.' || r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
				}) {
					return s, false
				}
				copy(raw[a.start:], rep)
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
