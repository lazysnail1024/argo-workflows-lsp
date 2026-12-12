package analysis

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lazysnail1024/argo-workflows-lsp/compat"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/workspace"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
	"github.com/lazysnail1024/k8s-crd-toolkit/index"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
)

type cstMemberStatus uint8

const (
	cstAbsent cstMemberStatus = iota
	cstUnique
	cstDuplicate
)

type cstField struct {
	node   yamlview.Node
	status cstMemberStatus
}

func (f *cstField) record(val yamlview.Node, exact bool) {
	if !exact || f.status != cstAbsent {
		f.status = cstDuplicate
		f.node = yamlview.Node{}
		return
	}
	f.status = cstUnique
	f.node = val
}

type cstRecoveredDoc struct {
	orig     source.Snapshot
	snap     source.Snapshot
	doc      yamlview.Document
	docStart int
	origEnd  int
}

type cstResource struct {
	rec       cstRecoveredDoc
	root      yamlview.Node
	spec      yamlview.Node
	kind      string
	namespace string
	nsKnown   bool
	inherited bool
}

// ExternalRecoveryQuery describes a static external reference located from
// a read-only CST scan when full workspace/document projection is unavailable.
type ExternalRecoveryQuery struct {
	Key                 index.Key
	TargetID            string
	Kind                string
	Namespace           string
	Name                string
	Template            string
	HasCallerEntrypoint bool
	ExitTemplate        string
	HasCallerExit       bool
	ExternalExit        bool
	Select              string
	ArgKind             string
	ArgName             string
	Whole               bool
}

// HasIncompleteDocument reports whether snapshot contains at least one
// syntactically incomplete YAML document.
func HasIncompleteDocument(ctx context.Context, snapshot source.Snapshot) bool {
	view, err := parseView(ctx, snapshot)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(view.Documents(), func(d yamlview.Document) bool { return !d.Complete() })
}

func recoveryDocumentIndex(docs []yamlview.Document, offset int) int {
	if idx := slices.IndexFunc(docs, func(d yamlview.Document) bool { return spanIn(d.Span(), offset) }); idx >= 0 {
		return idx
	}
	return slices.IndexFunc(docs, func(d yamlview.Document) bool {
		sp := d.Span()
		return offset >= sp.Start && offset <= sp.End
	})
}

func cstDecodeKey(k yamlview.Node) (string, bool) {
	if k.Kind() != yamlview.Scalar {
		return "", false
	}
	raw := k.Raw()
	if isSimplePlainYAMLString(raw) {
		return raw, !k.Damaged()
	}
	if len(raw) > 2 {
		if raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.ContainsAny(raw[1:len(raw)-1], "'\r\n") {
			return raw[1 : len(raw)-1], !k.Damaged()
		}
		if raw[0] == '"' && raw[len(raw)-1] == '"' && !strings.ContainsAny(raw[1:len(raw)-1], "\"\\\r\n") {
			return raw[1 : len(raw)-1], !k.Damaged()
		}
	}
	name := stringValue(k)
	if name == "" {
		return "", false
	}
	isExact := !k.Damaged() && (raw == name || (len(raw) > 2 &&
		((raw[0] == '\'' && raw[len(raw)-1] == '\'') || (raw[0] == '"' && raw[len(raw)-1] == '"')) &&
		raw[1:len(raw)-1] == name))
	return name, isExact
}

func cstMemberState(parent yamlview.Node, key string) (yamlview.Node, cstMemberStatus) {
	if parent.Kind() != yamlview.Mapping {
		return yamlview.Node{}, cstAbsent
	}
	var f cstField
	for i := range parent.MemberCount() {
		m := parent.MemberAt(i)
		if m.Key.Kind() != yamlview.Scalar {
			continue
		}
		raw := m.Key.Raw()
		if isSimplePlainYAMLString(raw) {
			if raw != key {
				continue
			}
			f.record(m.Value, !m.Key.Damaged())
			if f.status == cstDuplicate {
				return yamlview.Node{}, cstDuplicate
			}
			continue
		}
		name, exact := cstDecodeKey(m.Key)
		if name != key {
			continue
		}
		f.record(m.Value, exact)
		if f.status == cstDuplicate {
			return yamlview.Node{}, cstDuplicate
		}
	}
	return f.node, f.status
}

func cstExactScalar(n yamlview.Node) (string, source.Span, bool) {
	if n.Kind() != yamlview.Scalar || n.Damaged() {
		return "", source.Span{}, false
	}
	return exactName(n)
}

func cstTriviaHasTagOrAnchor(text string, from, to int) bool {
	if from < 0 {
		from = 0
	}
	if to > len(text) || from >= to {
		return false
	}
	for i := from; i < to; i++ {
		switch text[i] {
		case '#':
			if i == from || text[i-1] == ' ' || text[i-1] == '\t' || text[i-1] == '\n' || text[i-1] == '\r' || text[i-1] == ':' {
				for i < to && text[i] != '\n' {
					i++
				}
			}
		case '!', '&':
			return true
		}
	}
	return false
}

func cstErrorHasMergeKey(raw string) bool {
	quote := byte(0)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote != 0 {
			if quote == '"' && c == '\\' && i+1 < len(raw) {
				i++
				continue
			}
			if quote == '\'' && c == '\'' && i+1 < len(raw) && raw[i+1] == '\'' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t' || raw[i-1] == '\n' || raw[i-1] == '\r') {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			continue
		}
		if c == '<' && i+1 < len(raw) && raw[i+1] == '<' {
			return true
		}
	}
	return false
}

// cstValidateReadOnly verifies in a single zero-allocation CST pass that root
// is safe for read-only recovery (no aliases, anchors, explicit tags, or merge
// keys). When flowOrigEnd >= 0, it additionally enforces EOF flow-closer
// soundness (no damaged/error nodes, no scalar extending past flowOrigEnd) and
// returns the exact count of flow collections closed across flowOrigEnd.
func cstValidateReadOnly(ctx context.Context, text string, docStart int, root yamlview.Node, flowOrigEnd int) (int, bool) {
	visits, flows := 0, 0
	var walk func(yamlview.Node, int, int) bool
	walk = func(n yamlview.Node, gapStart, depth int) bool {
		visits++
		if ctx.Err() != nil || visits > 100000 || depth > 256 || n.Kind() == yamlview.Alias {
			return false
		}
		if flowOrigEnd >= 0 && (n.Damaged() || n.Kind() == yamlview.Error || (n.Kind() == yamlview.Scalar && n.Span().End > flowOrigEnd)) {
			return false
		}
		if n.Kind() == yamlview.Empty {
			return true
		}
		sp := n.Span()
		if cstTriviaHasTagOrAnchor(text, gapStart, sp.Start) {
			return false
		}
		if n.Kind() == yamlview.Error {
			return !cstErrorHasMergeKey(n.Raw())
		}
		if flowOrigEnd >= 0 && sp.End > flowOrigEnd && sp.Start < flowOrigEnd {
			if raw := n.Raw(); len(raw) > 0 && (raw[0] == '[' || raw[0] == '{') {
				flows++
			}
		}
		prev := sp.Start
		for i := range n.MemberCount() {
			m := n.MemberAt(i)
			if m.Key.Kind() == yamlview.Scalar && (m.Key.Raw() == "<<" || (strings.ContainsAny(m.Key.Raw(), "<\\") && stringValue(m.Key) == "<<")) {
				return false
			}
			if n.Damaged() && m.Key.Kind() != yamlview.Empty && prev < m.Key.Span().Start && cstErrorHasMergeKey(text[prev:min(m.Key.Span().Start, len(text))]) {
				return false
			}
			if !walk(m.Key, prev, depth+1) {
				return false
			}
			valGap := prev
			if m.Key.Kind() != yamlview.Empty {
				valGap = max(prev, m.Key.Span().End)
			}
			if !walk(m.Value, valGap, depth+1) {
				return false
			}
			prev = valGap
			if m.Value.Kind() != yamlview.Empty {
				prev = max(prev, m.Value.Span().End)
			}
		}
		for i := range n.ElementCount() {
			el := n.ElementAt(i)
			if !walk(el, prev, depth+1) {
				return false
			}
			if el.Kind() != yamlview.Empty {
				prev = max(prev, el.Span().End)
			}
		}
		if n.Damaged() && prev < sp.End {
			end := min(sp.End, len(text))
			if cstTriviaHasTagOrAnchor(text, prev, end) || cstErrorHasMergeKey(text[prev:end]) {
				return false
			}
		}
		return true
	}
	if !walk(root, docStart, 0) {
		return 0, false
	}
	return flows, true
}

func parseBlockScalarHeader(s string, start int) (int, bool) {
	indent := 0
	chomp := false
	i := start
	for i < len(s) && s[i] != '\n' && s[i] != '\r' {
		c := s[i]
		if (c == '+' || c == '-') && !chomp {
			chomp = true
			i++
			continue
		}
		if c >= '1' && c <= '9' && indent == 0 {
			indent = int(c - '0')
			i++
			continue
		}
		if c == ' ' || c == '\t' {
			for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
				i++
			}
			if i == len(s) || s[i] == '\n' || s[i] == '\r' || s[i] == '#' {
				return indent, true
			}
			return 0, false
		}
		return 0, false
	}
	return indent, true
}

// eofUnclosedFlowSuffix scans docText in a single zero-allocation pass to
// determine the exact unclosed YAML flow closing suffix at EOF (depth 1..2).
// Mid-file closed flow nesting up to depth 256 is permitted. It returns ("", true)
// when no unclosed flow delimiters exist at EOF, and ("", false) when the
// document ends in an unclosed quote, mismatched closer, or EOF flow depth > 2.
func eofUnclosedFlowSuffix(docText string) (string, bool) {
	var stack [256]byte
	depth := 0
	var quote byte
	inBlockScalar := false
	blockHeaderIndent := 0
	blockMinIndent := -1
	atLineStart := true
	lineIndent := 0
	col := 0
	keyIndent := 0
	hasKeyOnLine := false
	expectNode := true
	justClosed := false
	isSepAfter := func(idx int) bool {
		if idx+1 >= len(docText) {
			return true
		}
		next := docText[idx+1]
		return next == ' ' || next == '\t' || next == '\n' || next == '\r'
	}

	for i := 0; i < len(docText); i++ {
		c := docText[i]
		if quote != 0 {
			if c == '\n' {
				col = 0
			} else {
				col++
			}
			if quote == '"' {
				if c == '\\' && i+1 < len(docText) {
					i++
					if docText[i] == '\n' {
						col = 0
					} else {
						col++
					}
					continue
				}
			} else if c == '\'' && i+1 < len(docText) && docText[i+1] == '\'' {
				i++
				col++
				continue
			}
			if c == quote {
				quote = 0
				expectNode = false
				justClosed = true
			}
			continue
		}
		if atLineStart {
			if c == ' ' {
				lineIndent++
				col++
				continue
			}
			if c == '\r' || c == '\n' {
				lineIndent, col = 0, 0
				continue
			}
			atLineStart = false
			if inBlockScalar {
				if blockMinIndent < 0 {
					if lineIndent > blockHeaderIndent {
						blockMinIndent = lineIndent
					} else {
						inBlockScalar = false
					}
				} else if lineIndent < blockMinIndent {
					inBlockScalar = false
				}
				if inBlockScalar {
					for i < len(docText) && docText[i] != '\n' {
						i++
					}
					atLineStart, lineIndent, col = true, 0, 0
					hasKeyOnLine, keyIndent = false, 0
					expectNode, justClosed = true, false
					continue
				}
			}
			if depth == 0 {
				keyIndent = lineIndent
				hasKeyOnLine = false
				expectNode = true
				justClosed = false
			}
		}
		if c == '\n' {
			atLineStart, lineIndent, col = true, 0, 0
			if depth == 0 {
				hasKeyOnLine, keyIndent = false, 0
				expectNode, justClosed = true, false
			}
			continue
		}
		if c == '#' && (i == 0 || docText[i-1] == ' ' || docText[i-1] == '\t' || docText[i-1] == '\n' || docText[i-1] == '\r') {
			for i < len(docText) && docText[i] != '\n' {
				i++
			}
			atLineStart, lineIndent, col = true, 0, 0
			if depth == 0 {
				hasKeyOnLine, keyIndent = false, 0
				expectNode, justClosed = true, false
			}
			continue
		}
		if c == ' ' || c == '\t' || c == '\r' {
			if c != '\r' {
				col++
			}
			continue
		}
		if c == ':' {
			col++
			flowSep := depth > 0 && i+1 < len(docText) && (docText[i+1] == ',' || docText[i+1] == ']' || docText[i+1] == '}')
			if isSepAfter(i) || flowSep || justClosed {
				expectNode = true
				justClosed = false
				if depth == 0 {
					hasKeyOnLine = true
				}
			} else {
				expectNode = false
				justClosed = false
			}
			continue
		}
		if depth == 0 && (c == '-' || c == '?') && expectNode && isSepAfter(i) {
			col++
			justClosed = false
			continue
		}
		if depth > 0 && c == ',' {
			col++
			expectNode = true
			justClosed = false
			continue
		}
		if depth == 0 && (c == '|' || c == '>') && expectNode {
			if explicitIndent, ok := parseBlockScalarHeader(docText, i+1); ok {
				inBlockScalar = true
				if hasKeyOnLine {
					blockHeaderIndent = keyIndent
				} else {
					blockHeaderIndent = lineIndent
				}
				if explicitIndent > 0 {
					blockMinIndent = blockHeaderIndent + explicitIndent
				} else {
					blockMinIndent = -1
				}
				for i < len(docText) && docText[i] != '\n' {
					i++
				}
				atLineStart, lineIndent, col = true, 0, 0
				hasKeyOnLine, keyIndent = false, 0
				expectNode, justClosed = true, false
				continue
			}
		}
		if (c == '\'' || c == '"') && expectNode {
			if depth == 0 && !hasKeyOnLine {
				keyIndent = col
			}
			col++
			quote = c
			justClosed = false
			continue
		}
		if c == '[' || c == '{' {
			if depth > 0 || expectNode {
				if depth >= len(stack) {
					return "", false
				}
				if depth == 0 && !hasKeyOnLine {
					keyIndent = col
				}
				if c == '[' {
					stack[depth] = ']'
				} else {
					stack[depth] = '}'
				}
				depth++
				col++
				expectNode = true
				justClosed = false
				continue
			}
		}
		if c == ']' || c == '}' {
			if depth > 0 {
				if stack[depth-1] != c {
					return "", false
				}
				depth--
				col++
				expectNode = false
				justClosed = true
				continue
			}
		}
		if depth == 0 && !hasKeyOnLine && expectNode {
			keyIndent = col
		}
		col++
		expectNode = false
		justClosed = false
	}
	if quote != 0 || depth > 2 {
		return "", false
	}
	if depth == 0 {
		return "", true
	}
	if depth == 1 {
		return string(stack[0]), true
	}
	return string([]byte{stack[1], stack[0]}), true
}

func (r cstRecoveredDoc) safeSpan(sp source.Span) bool {
	if sp.Start < r.docStart || sp.End > r.origEnd || sp.Start >= sp.End {
		return false
	}
	if r.orig.Text() == r.snap.Text() {
		return true
	}
	a, e1 := r.orig.Slice(sp)
	b, e2 := r.snap.Slice(sp)
	return e1 == nil && e2 == nil && a == b
}

func (r cstRecoveredDoc) exactScalar(n yamlview.Node) (string, source.Span, bool) {
	name, sp, ok := cstExactScalar(n)
	if !ok || !r.safeSpan(sp) {
		return "", source.Span{}, false
	}
	return name, sp, true
}

func (r cstRecoveredDoc) nodeHit(n yamlview.Node, offset int) bool {
	if n.Kind() != yamlview.Scalar || n.Damaged() {
		return false
	}
	sp := n.Span()
	return r.safeSpan(sp) && offset >= sp.Start && offset <= sp.End
}

func recoverDocForReadOnly(ctx context.Context, original source.Snapshot, prior yamlview.Document, isLast bool) (cstRecoveredDoc, bool) {
	text := original.Text()
	if prior.Root().Kind() == yamlview.Mapping {
		if _, safe := cstValidateReadOnly(ctx, text, prior.Span().Start, prior.Root(), -1); !safe {
			return cstRecoveredDoc{}, false
		}
		return cstRecoveredDoc{
			orig:     original,
			snap:     original,
			doc:      prior,
			docStart: prior.Span().Start,
			origEnd:  len(text),
		}, true
	}
	if prior.Complete() || prior.Root().Kind() != yamlview.Error || !isLast || ctx.Err() != nil {
		return cstRecoveredDoc{}, false
	}
	suffix, flowOK := eofUnclosedFlowSuffix(text[prior.Span().Start:])
	if !flowOK {
		return cstRecoveredDoc{}, false
	}
	if suffix != "" {
		padding, bounded := "", true
		if last := text[strings.LastIndexByte(text, '\n')+1:]; strings.Trim(last, " ") == "" {
			content := strings.TrimRight(text, " \r\n")
			line := content[strings.LastIndexByte(content, '\n')+1:]
			indent := len(line) - len(strings.TrimLeft(line, " "))
			bounded, padding = indent <= 256, strings.Repeat(" ", max(0, min(indent, 256)-len(last)))
		}
		if !bounded || len(text) > 5*1024*1024-len(padding)-len(suffix) {
			return cstRecoveredDoc{}, false
		}
		cand, err := source.New(original.URI(), original.Revision(), text+padding+suffix)
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(cand.Text()))
		view, err := yamlview.Parse(ctx, cand)
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		doc, found := recoveryDocument(view, prior.Span().Start)
		if !found || !doc.Complete() || doc.Span().Start != prior.Span().Start || doc.Root().Kind() != yamlview.Mapping {
			return cstRecoveredDoc{}, false
		}
		flows, safe := cstValidateReadOnly(ctx, cand.Text(), prior.Span().Start, doc.Root(), len(text))
		if safe && flows == len(suffix) {
			return cstRecoveredDoc{
				orig:     original,
				snap:     cand,
				doc:      doc,
				docStart: prior.Span().Start,
				origEnd:  len(text),
			}, true
		}
		return cstRecoveredDoc{}, false
	}
	// No unclosed flow brackets: try trailing bare mapping key at EOF directly (at most 1 parse).
	content := strings.TrimRight(text, " \r\n")
	trimEnd := len(content)
	lineStart := strings.LastIndexByte(content, '\n') + 1
	lastLine := content[lineStart:]
	trimmed := strings.TrimLeft(lastLine, " ")
	if trimmed != "" && isSimplePlainYAMLString(trimmed) && len(text)+6 <= 5*1024*1024 {
		cand, err := source.New(original.URI(), original.Revision(), text[:trimEnd]+": null"+text[trimEnd:])
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		worktrace.Parse(ctx, worktrace.ParseRecoveryCalls, len(cand.Text()))
		view, err := yamlview.Parse(ctx, cand)
		if err != nil {
			return cstRecoveredDoc{}, false
		}
		doc, found := recoveryDocument(view, prior.Span().Start)
		if found && doc.Complete() && doc.Span().Start == prior.Span().Start && doc.Root().Kind() == yamlview.Mapping {
			if _, safe := cstValidateReadOnly(ctx, cand.Text(), prior.Span().Start, doc.Root(), -1); safe {
				return cstRecoveredDoc{
					orig:     original,
					snap:     cand,
					doc:      doc,
					docStart: prior.Span().Start,
					origEnd:  trimEnd - len(trimmed),
				}, true
			}
		}
	}
	return cstRecoveredDoc{}, false
}

func parseCSTResource(rec cstRecoveredDoc, version string) (cstResource, bool) {
	root := rec.doc.Root()
	if root.Kind() != yamlview.Mapping {
		return cstResource{}, false
	}
	var apiF, kindF, metaF, specF cstField
	for i := range root.MemberCount() {
		m := root.MemberAt(i)
		name, exact := cstDecodeKey(m.Key)
		switch name {
		case "apiVersion":
			apiF.record(m.Value, exact)
		case "kind":
			kindF.record(m.Value, exact)
		case "metadata":
			metaF.record(m.Value, exact)
		case "spec":
			specF.record(m.Value, exact)
		}
	}
	if apiF.status != cstUnique || kindF.status != cstUnique || specF.status != cstUnique || specF.node.Kind() != yamlview.Mapping {
		return cstResource{}, false
	}
	api, _, apiOK := rec.exactScalar(apiF.node)
	kind, _, kindOK := rec.exactScalar(kindF.node)
	if !apiOK || !kindOK || !owned(api, kind) || schemaOnly(kind) {
		return cstResource{}, false
	}
	if _, sErr := compat.SchemaFile(version, api, kind); sErr != nil {
		return cstResource{}, false
	}
	spec := specF.node
	if kind == "CronWorkflow" {
		var specSt cstMemberStatus
		spec, specSt = cstMemberState(spec, "workflowSpec")
		if specSt != cstUnique || spec.Kind() != yamlview.Mapping {
			return cstResource{}, false
		}
	}
	ns, nsKnown := "", false
	switch metaF.status {
	case cstAbsent:
		// Only trust absent metadata when the document is complete; in a damaged
		// root mapping, yamlview drops ERROR children (which could be a damaged metadata block).
		nsKnown = rec.doc.Complete()
	case cstUnique:
		if metaF.node.Kind() == yamlview.Mapping && !metaF.node.Damaged() {
			nsNode, nsSt := cstMemberState(metaF.node, "namespace")
			switch nsSt {
			case cstAbsent:
				nsKnown = true
			case cstUnique:
				if val, _, ok := rec.exactScalar(nsNode); ok && !strings.Contains(val, "{{") {
					ns, nsKnown = val, true
				}
			}
		}
	}
	_, wfRefSt := cstMemberState(spec, "workflowTemplateRef")
	return cstResource{
		rec:       rec,
		root:      root,
		spec:      spec,
		kind:      kind,
		namespace: ns,
		nsKnown:   nsKnown,
		inherited: wfRefSt != cstAbsent,
	}, true
}

func damagedDocumentSymbols(ctx context.Context, snapshot source.Snapshot, view yamlview.View, version string) []DomainSymbol {
	result := []DomainSymbol{}
	addDecl := func(rec cstRecoveredDoc, ownerName, declKind string, n yamlview.Node) bool {
		if ctx.Err() != nil || len(result) >= 100000 {
			return false
		}
		name, span, ok := rec.exactScalar(n)
		if !ok {
			return true
		}
		symKind := 13
		if isNamedKind(declKind) {
			symKind = 12
		}
		container := declKind
		if ownerName != "" {
			container = ownerName + " \u00b7 " + declKind
		}
		result = append(result, DomainSymbol{name, container, symKind, spanLocation(snapshot, span)})
		return true
	}
	docs := view.Documents()
	for idx, doc := range docs {
		if ctx.Err() != nil {
			break
		}
		if doc.Complete() {
			continue
		}
		rec, ok := recoverDocForReadOnly(ctx, snapshot, doc, idx == len(docs)-1)
		if !ok {
			continue
		}
		res, ok := parseCSTResource(rec, version)
		if !ok {
			continue
		}
		var argsF, tmplsF cstField
		for i := range res.spec.MemberCount() {
			m := res.spec.MemberAt(i)
			k, exact := cstDecodeKey(m.Key)
			switch k {
			case "arguments":
				argsF.record(m.Value, exact)
			case "templates":
				tmplsF.record(m.Value, exact)
			}
		}
		if argsF.status == cstUnique && argsF.node.Kind() == yamlview.Mapping {
			if params, pst := cstMemberState(argsF.node, "parameters"); pst == cstUnique && params.Kind() == yamlview.Sequence {
				for i := range params.ElementCount() {
					p := params.ElementAt(i)
					if n, nst := cstMemberState(p, "name"); nst == cstUnique {
						if !addDecl(rec, "", "workflow.parameters", n) {
							return result
						}
					}
				}
			}
		}
		if tmplsF.status != cstUnique || tmplsF.node.Kind() != yamlview.Sequence {
			continue
		}
		tmpls := tmplsF.node
		for i := range tmpls.ElementCount() {
			if ctx.Err() != nil {
				return result
			}
			t := tmpls.ElementAt(i)
			if t.Kind() != yamlview.Mapping {
				continue
			}
			var nameF, inputsF, outputsF, dagF, stepsF cstField
			for j := range t.MemberCount() {
				m := t.MemberAt(j)
				k, exact := cstDecodeKey(m.Key)
				switch k {
				case "name":
					nameF.record(m.Value, exact)
				case "inputs":
					inputsF.record(m.Value, exact)
				case "outputs":
					outputsF.record(m.Value, exact)
				case "dag":
					dagF.record(m.Value, exact)
				case "steps":
					stepsF.record(m.Value, exact)
				}
			}
			ownerName := ""
			if nameF.status == cstUnique {
				if v, _, ok := rec.exactScalar(nameF.node); ok {
					ownerName = v
				}
				if !addDecl(rec, "", "template", nameF.node) {
					return result
				}
			}
			for _, sec := range [2]struct {
				prefix string
				field  cstField
			}{{"inputs", inputsF}, {"outputs", outputsF}} {
				if sec.field.status != cstUnique || sec.field.node.Kind() != yamlview.Mapping {
					continue
				}
				var paramsF, artsF cstField
				for j := range sec.field.node.MemberCount() {
					m := sec.field.node.MemberAt(j)
					k, exact := cstDecodeKey(m.Key)
					switch k {
					case "parameters":
						paramsF.record(m.Value, exact)
					case "artifacts":
						artsF.record(m.Value, exact)
					}
				}
				for _, sub := range [2]struct {
					suffix string
					field  cstField
				}{{"parameters", paramsF}, {"artifacts", artsF}} {
					if sub.field.status != cstUnique || sub.field.node.Kind() != yamlview.Sequence {
						continue
					}
					dk := sec.prefix + "." + sub.suffix
					for j := range sub.field.node.ElementCount() {
						item := sub.field.node.ElementAt(j)
						if n, nst := cstMemberState(item, "name"); nst == cstUnique {
							if !addDecl(rec, ownerName, dk, n) {
								return result
							}
						}
					}
				}
			}
			if dagF.status == cstUnique && dagF.node.Kind() == yamlview.Mapping {
				if tasks, tkst := cstMemberState(dagF.node, "tasks"); tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
					for j := range tasks.ElementCount() {
						task := tasks.ElementAt(j)
						if n, nst := cstMemberState(task, "name"); nst == cstUnique {
							if !addDecl(rec, ownerName, "task", n) {
								return result
							}
						}
					}
				}
			}
			if stepsF.status == cstUnique && stepsF.node.Kind() == yamlview.Sequence {
				for j := range stepsF.node.ElementCount() {
					group := stepsF.node.ElementAt(j)
					if group.Kind() != yamlview.Sequence {
						continue
					}
					for k := range group.ElementCount() {
						step := group.ElementAt(k)
						if n, nst := cstMemberState(step, "name"); nst == cstUnique {
							if !addDecl(rec, ownerName, "step", n) {
								return result
							}
						}
					}
				}
			}
		}
	}
	return result
}

// RecoverDefinition performs a single read-only CST recovery pass for
// textDocument/definition when the file contains syntax damage. defaultNS is
// invoked lazily only when an external non-clusterScope reference omits
// metadata.namespace, avoiding workspace header I/O on local jumps.
func RecoverDefinition(ctx context.Context, snapshot source.Snapshot, defaultNS func() (string, error), targetID, version string, pos source.Position, wantLocal, allowCompleteExternal bool) ([]Location, *ExternalRecoveryQuery, error) {
	offset, oErr := snapshot.Offset(pos)
	if oErr != nil {
		return []Location{}, nil, nil
	}
	view, vErr := parseView(ctx, snapshot)
	if vErr != nil {
		return []Location{}, nil, ctx.Err()
	}
	docs := view.Documents()
	priorIdx := recoveryDocumentIndex(docs, offset)
	if priorIdx < 0 {
		return []Location{}, nil, nil
	}
	prior := docs[priorIdx]
	if prior.Complete() {
		if !allowCompleteExternal {
			return []Location{}, nil, nil
		}
		// Never bypass strict projection on a complete document.
		if _, pErr := project(ctx, snapshot, prior, version); pErr != nil {
			return []Location{}, nil, nil
		}
	}
	rec, ok := recoverDocForReadOnly(ctx, snapshot, prior, priorIdx == len(docs)-1)
	if !ok {
		return []Location{}, nil, ctx.Err()
	}
	res, ok := parseCSTResource(rec, version)
	if !ok {
		return []Location{}, nil, ctx.Err()
	}
	if wantLocal && !prior.Complete() {
		locs := cstLocalDefinitions(ctx, snapshot, res, version, offset)
		if len(locs) > 0 {
			return locs, nil, ctx.Err()
		}
	}
	query, qErr := cstExternalQuery(ctx, res, defaultNS, targetID, version, offset)
	if qErr != nil {
		return []Location{}, nil, qErr
	}
	return []Location{}, query, ctx.Err()
}

// RecoverLocalDefinitions resolves read-only Go to Definition targets directly
// from intact CST subtrees when the containing YAML document is incomplete.
func RecoverLocalDefinitions(ctx context.Context, snapshot source.Snapshot, version string, pos source.Position) ([]Location, error) {
	locs, _, err := RecoverDefinition(ctx, snapshot, nil, "", version, pos, true, false)
	return locs, err
}

// RecoverExternalQuery extracts an exact static external reference target from
// the CST at pos so Go to Definition can still look up indexed target resources
// while the caller file contains syntax damage elsewhere.
func RecoverExternalQuery(ctx context.Context, snapshot source.Snapshot, defaultNamespace, targetID, version string, pos source.Position, allowComplete bool) (*ExternalRecoveryQuery, error) {
	var resolveNS func() (string, error)
	if defaultNamespace != "" {
		resolveNS = func() (string, error) { return defaultNamespace, nil }
	}
	_, q, err := RecoverDefinition(ctx, snapshot, resolveNS, targetID, version, pos, false, allowComplete)
	return q, err
}

func cstLocalDefinitions(ctx context.Context, snapshot source.Snapshot, res cstResource, version string, offset int) []Location {
	result := []Location{}
	rec := res.rec
	tmplTotal := map[string]int{}
	tmplDecls := map[string][]source.Span{}
	tmplNodes := map[string]yamlview.Node{}
	tmpls, hasTemplates := cstMemberState(res.spec, "templates")
	if hasTemplates == cstUnique && tmpls.Kind() == yamlview.Sequence {
		for i := range tmpls.ElementCount() {
			t := tmpls.ElementAt(i)
			if t.Kind() != yamlview.Mapping {
				continue
			}
			if n, st := cstMemberState(t, "name"); st == cstUnique {
				if v := stringValue(n); v != "" {
					tmplTotal[v]++
				}
				if name, sp, ok := rec.exactScalar(n); ok {
					tmplDecls[name] = append(tmplDecls[name], sp)
					tmplNodes[name] = t
				}
			}
		}
	}
	resolveTemplate := func(name string) []Location {
		if name == "" || strings.Contains(name, "{{") || tmplTotal[name] != 1 {
			return []Location{}
		}
		decls := tmplDecls[name]
		if len(decls) != 1 {
			return []Location{}
		}
		return []Location{spanLocation(snapshot, decls[0])}
	}
	resolveInputArg := func(callee yamlview.Node, argKind, argName string) []Location {
		if argName == "" || strings.Contains(argName, "{{") {
			return []Location{}
		}
		inputs, ist := cstMemberState(callee, "inputs")
		if ist != cstUnique || inputs.Kind() != yamlview.Mapping {
			return []Location{}
		}
		items, kst := cstMemberState(inputs, argKind)
		if kst != cstUnique || items.Kind() != yamlview.Sequence {
			return []Location{}
		}
		total := 0
		var matches []source.Span
		for i := range items.ElementCount() {
			item := items.ElementAt(i)
			if n, st := cstMemberState(item, "name"); st == cstUnique {
				if stringValue(n) == argName {
					total++
				}
				if name, sp, ok := rec.exactScalar(n); ok && name == argName {
					matches = append(matches, sp)
				}
			}
		}
		if total != 1 || len(matches) != 1 {
			return []Location{}
		}
		return []Location{spanLocation(snapshot, matches[0])}
	}
	checkLocalCall := func(tmplNode, argsNode yamlview.Node) ([]Location, bool) {
		tmplName, tmplSp, tmplOK := rec.exactScalar(tmplNode)
		if tmplOK && spanIn(tmplSp, offset) {
			return resolveTemplate(tmplName), true
		}
		if !tmplOK || strings.Contains(tmplName, "{{") || tmplTotal[tmplName] != 1 || len(tmplDecls[tmplName]) != 1 || argsNode.Kind() != yamlview.Mapping {
			return nil, false
		}
		if offset < argsNode.Span().Start || offset > argsNode.Span().End {
			return nil, false
		}
		callee := tmplNodes[tmplName]
		for _, k := range argKinds {
			items, kst := cstMemberState(argsNode, k)
			if kst != cstUnique || items.Kind() != yamlview.Sequence {
				continue
			}
			for i := range items.ElementCount() {
				item := items.ElementAt(i)
				if n, st := cstMemberState(item, "name"); st == cstUnique {
					if argName, sp, ok := rec.exactScalar(n); ok && spanIn(sp, offset) {
						return resolveInputArg(callee, k, argName), true
					}
				}
			}
		}
		return nil, false
	}
	checkLocalHooks := func(holder yamlview.Node) ([]Location, bool) {
		hooks, hst := cstMemberState(holder, "hooks")
		if hst != cstUnique || hooks.Kind() != yamlview.Mapping {
			return nil, false
		}
		for i := range hooks.MemberCount() {
			h := hooks.MemberAt(i).Value
			if h.Kind() != yamlview.Mapping {
				continue
			}
			if _, refSt := cstMemberState(h, "templateRef"); refSt != cstAbsent {
				continue
			}
			if tNode, tst := cstMemberState(h, "template"); tst == cstUnique {
				aNode, _ := cstMemberState(h, "arguments")
				if locs, hit := checkLocalCall(tNode, aNode); hit {
					return locs, true
				}
			}
		}
		return nil, false
	}
	specArgs, _ := cstMemberState(res.spec, "arguments")
	var specLocs []Location
	specHit := false
	seen := map[Location]bool{}
	addSpec := func(locs []Location) {
		for _, loc := range locs {
			if !seen[loc] {
				seen[loc] = true
				specLocs = append(specLocs, loc)
			}
		}
	}
	if !res.inherited {
		if ep, st := cstMemberState(res.spec, "entrypoint"); st == cstUnique {
			if locs, hit := checkLocalCall(ep, specArgs); hit {
				specHit = true
				addSpec(locs)
			}
		}
	}
	if !res.inherited || !wfFeat(version, externalExit) {
		if ex, st := cstMemberState(res.spec, "onExit"); st == cstUnique {
			if locs, hit := checkLocalCall(ex, specArgs); hit {
				specHit = true
				addSpec(locs)
			}
		}
	}
	if specHit {
		if specLocs == nil {
			specLocs = []Location{}
		}
		slices.SortFunc(specLocs, func(a, b Location) int { return cmpPos(a.Range.Start, b.Range.Start) })
		return specLocs
	}
	if locs, hit := checkLocalHooks(res.spec); hit {
		return locs
	}
	if hasTemplates != cstUnique || tmpls.Kind() != yamlview.Sequence {
		return result
	}
	for i := range tmpls.ElementCount() {
		if ctx.Err() != nil {
			return result
		}
		t := tmpls.ElementAt(i)
		if t.Kind() != yamlview.Mapping || offset < t.Span().Start || offset > t.Span().End {
			continue
		}
		if ex, st := cstMemberState(t, "onExit"); st == cstUnique {
			if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
				return locs
			}
		}
		if locs, hit := checkLocalHooks(t); hit {
			return locs
		}
		if steps, sst := cstMemberState(t, "steps"); sst == cstUnique && steps.Kind() == yamlview.Sequence {
			for j := range steps.ElementCount() {
				group := steps.ElementAt(j)
				if group.Kind() != yamlview.Sequence {
					continue
				}
				for k := range group.ElementCount() {
					step := group.ElementAt(k)
					if step.Kind() != yamlview.Mapping {
						continue
					}
					if _, refSt := cstMemberState(step, "templateRef"); refSt == cstAbsent {
						if tNode, tst := cstMemberState(step, "template"); tst == cstUnique {
							aNode, _ := cstMemberState(step, "arguments")
							if locs, hit := checkLocalCall(tNode, aNode); hit {
								return locs
							}
						}
					}
					if ex, st := cstMemberState(step, "onExit"); st == cstUnique {
						if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
							return locs
						}
					}
					if locs, hit := checkLocalHooks(step); hit {
						return locs
					}
				}
			}
		}
		if dag, dst := cstMemberState(t, "dag"); dst == cstUnique && dag.Kind() == yamlview.Mapping {
			taskTotal := map[string]int{}
			taskDecls := map[string][]source.Span{}
			tasks, tkst := cstMemberState(dag, "tasks")
			if tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping {
						continue
					}
					if n, st := cstMemberState(task, "name"); st == cstUnique {
						if v := stringValue(n); v != "" {
							taskTotal[v]++
						}
						if name, sp, ok := rec.exactScalar(n); ok {
							taskDecls[name] = append(taskDecls[name], sp)
						}
					}
				}
			}
			resolveTask := func(name string) []Location {
				if name == "" || strings.Contains(name, "{{") || taskTotal[name] != 1 {
					return []Location{}
				}
				decls := taskDecls[name]
				if len(decls) != 1 {
					return []Location{}
				}
				return []Location{spanLocation(snapshot, decls[0])}
			}
			if target, st := cstMemberState(dag, "target"); st == cstUnique && !target.Damaged() {
				if text, base, ok := renameText(target); ok && !strings.Contains(text, "{{") {
					for idx := 0; idx < len(text); {
						if !idByte(text[idx]) {
							idx++
							continue
						}
						start := idx
						idx = scanWhile(text, idx, idByte)
						if start == 0 || text[start-1] != '.' {
							sp := source.Span{Start: base + start, End: base + idx}
							if rec.safeSpan(sp) && spanIn(sp, offset) {
								return resolveTask(text[start:idx])
							}
						}
					}
				}
			}
			if tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping {
						continue
					}
					if _, refSt := cstMemberState(task, "templateRef"); refSt == cstAbsent {
						if tNode, tst := cstMemberState(task, "template"); tst == cstUnique {
							aNode, _ := cstMemberState(task, "arguments")
							if locs, hit := checkLocalCall(tNode, aNode); hit {
								return locs
							}
						}
					}
					if ex, st := cstMemberState(task, "onExit"); st == cstUnique {
						if locs, hit := checkLocalCall(ex, yamlview.Node{}); hit {
							return locs
						}
					}
					if locs, hit := checkLocalHooks(task); hit {
						return locs
					}
					if deps, depSt := cstMemberState(task, "dependencies"); depSt == cstUnique && deps.Kind() == yamlview.Sequence {
						for k := range deps.ElementCount() {
							dep := deps.ElementAt(k)
							if name, sp, ok := rec.exactScalar(dep); ok && spanIn(sp, offset) {
								return resolveTask(name)
							}
						}
					}
					if dep, depSt := cstMemberState(task, "depends"); depSt == cstUnique && !dep.Damaged() {
						if text, base, ok := renameText(dep); ok && !strings.Contains(text, "{{") {
							if occs, err := parseDepends(text); err == nil {
								for _, occ := range occs {
									sp := source.Span{Start: base + occ.span.Start, End: base + occ.span.End}
									if rec.safeSpan(sp) && spanIn(sp, offset) {
										return resolveTask(occ.name)
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return result
}

func cstExternalQuery(ctx context.Context, res cstResource, defaultNS func() (string, error), targetID, version string, offset int) (*ExternalRecoveryQuery, error) {
	rec := res.rec
	argAtCursor := func(callNode yamlview.Node) (string, string, bool) {
		args, ast := cstMemberState(callNode, "arguments")
		if ast != cstUnique || args.Kind() != yamlview.Mapping {
			return "", "", false
		}
		if offset < args.Span().Start || offset > args.Span().End {
			return "", "", false
		}
		for _, k := range argKinds {
			items, kst := cstMemberState(args, k)
			if kst != cstUnique || items.Kind() != yamlview.Sequence {
				continue
			}
			for i := range items.ElementCount() {
				item := items.ElementAt(i)
				if n, nst := cstMemberState(item, "name"); nst == cstUnique && rec.nodeHit(n, offset) {
					if name, _, ok := rec.exactScalar(n); ok && !strings.Contains(name, "{{") {
						return k, name, true
					}
				}
			}
		}
		return "", "", false
	}
	buildQuery := func(refNode, callNode yamlview.Node, whole bool) (*ExternalRecoveryQuery, error) {
		if refNode.Kind() != yamlview.Mapping || refNode.Damaged() {
			return nil, nil
		}
		nameNode, nst := cstMemberState(refNode, "name")
		if nst != cstUnique {
			return nil, nil
		}
		refName, _, nameOK := rec.exactScalar(nameNode)
		if !nameOK || strings.Contains(refName, "{{") {
			return nil, nil
		}
		// Match cursor position BEFORE resolving namespace/header so non-matching
		// references never trigger workspace header I/O.
		var sel, tmplName, epName, exName, argKind, argName string
		var hasCallerEP, hasCallerEX, extExit bool
		if rec.nodeHit(nameNode, offset) {
			sel = "resource"
		} else if !whole {
			tmplNode, tst := cstMemberState(refNode, "template")
			if tst != cstUnique {
				return nil, nil
			}
			v, _, tmplOK := rec.exactScalar(tmplNode)
			if !tmplOK || strings.Contains(v, "{{") {
				return nil, nil
			}
			tmplName = v
			if rec.nodeHit(tmplNode, offset) {
				sel = "template"
			} else if ak, an, hit := argAtCursor(callNode); hit {
				sel, argKind, argName = "argument", ak, an
			} else {
				return nil, nil
			}
		} else {
			extExit = wfFeat(version, externalExit)
			epNode, epSt := cstMemberState(callNode, "entrypoint")
			if epSt == cstUnique {
				if v, _, ok := rec.exactScalar(epNode); ok && !strings.Contains(v, "{{") {
					epName = v
					if rec.nodeHit(epNode, offset) {
						sel, tmplName = "template", epName
					}
				}
			}
			if sel == "" {
				exNode, exSt := cstMemberState(callNode, "onExit")
				if extExit && exSt == cstUnique {
					if v, _, ok := rec.exactScalar(exNode); ok && !strings.Contains(v, "{{") {
						exName = v
						if rec.nodeHit(exNode, offset) {
							sel, tmplName = "template", exName
						}
					}
				}
				if sel == "" {
					ak, an, hit := argAtCursor(callNode)
					if !hit {
						return nil, nil
					}
					sel, tmplName, argKind, argName = "argument", epName, ak, an
					hasCallerEP = epSt != cstAbsent || callNode.Damaged()
					hasCallerEX = exSt != cstAbsent || callNode.Damaged()
				}
			}
		}
		cluster := false
		if clNode, cst := cstMemberState(refNode, "clusterScope"); cst == cstDuplicate {
			return nil, nil
		} else if cst == cstUnique {
			if clNode.Kind() != yamlview.Scalar || clNode.Damaged() || !rec.safeSpan(clNode.Span()) {
				return nil, nil
			}
			v, err := decode(clNode.Raw())
			b, isBool := v.(bool)
			if err != nil || !isBool {
				return nil, nil
			}
			cluster = b
		}
		targetKind, targetNS := "WorkflowTemplate", ""
		if cluster {
			targetKind = "ClusterWorkflowTemplate"
		} else {
			if !res.nsKnown {
				return nil, nil
			}
			targetNS = res.namespace
			if targetNS == "" && defaultNS != nil {
				ns, err := defaultNS()
				if err != nil {
					return nil, err
				}
				targetNS = ns
			}
			if targetNS == "" {
				return nil, nil
			}
		}
		return &ExternalRecoveryQuery{
			Key:                 resourceIndexKey(targetKind, targetNS, refName),
			TargetID:            targetID,
			Kind:                targetKind,
			Namespace:           targetNS,
			Name:                refName,
			Template:            tmplName,
			HasCallerEntrypoint: hasCallerEP,
			ExitTemplate:        exName,
			HasCallerExit:       hasCallerEX,
			ExternalExit:        extExit,
			Select:              sel,
			ArgKind:             argKind,
			ArgName:             argName,
			Whole:               whole,
		}, nil
	}
	checkHooks := func(holder yamlview.Node) (*ExternalRecoveryQuery, error) {
		hooks, hst := cstMemberState(holder, "hooks")
		if hst != cstUnique || hooks.Kind() != yamlview.Mapping {
			return nil, nil
		}
		for i := range hooks.MemberCount() {
			h := hooks.MemberAt(i).Value
			if h.Kind() != yamlview.Mapping || offset < h.Span().Start || offset > h.Span().End {
				continue
			}
			if ref, rst := cstMemberState(h, "templateRef"); rst == cstUnique {
				if q, err := buildQuery(ref, h, false); q != nil || err != nil {
					return q, err
				}
			}
		}
		return nil, nil
	}
	if wfRef, st := cstMemberState(res.spec, "workflowTemplateRef"); st == cstUnique {
		if q, err := buildQuery(wfRef, res.spec, true); q != nil || err != nil {
			return q, err
		}
	}
	if q, err := checkHooks(res.spec); q != nil || err != nil {
		return q, err
	}
	tmpls, tst := cstMemberState(res.spec, "templates")
	if tst != cstUnique || tmpls.Kind() != yamlview.Sequence {
		return nil, nil
	}
	for i := range tmpls.ElementCount() {
		if ctx.Err() != nil {
			return nil, nil
		}
		t := tmpls.ElementAt(i)
		if t.Kind() != yamlview.Mapping || offset < t.Span().Start || offset > t.Span().End {
			continue
		}
		if q, err := checkHooks(t); q != nil || err != nil {
			return q, err
		}
		if steps, sst := cstMemberState(t, "steps"); sst == cstUnique && steps.Kind() == yamlview.Sequence {
			for j := range steps.ElementCount() {
				group := steps.ElementAt(j)
				if group.Kind() != yamlview.Sequence {
					continue
				}
				for k := range group.ElementCount() {
					step := group.ElementAt(k)
					if step.Kind() != yamlview.Mapping || offset < step.Span().Start || offset > step.Span().End {
						continue
					}
					if ref, rst := cstMemberState(step, "templateRef"); rst == cstUnique {
						if q, err := buildQuery(ref, step, false); q != nil || err != nil {
							return q, err
						}
					}
					if q, err := checkHooks(step); q != nil || err != nil {
						return q, err
					}
				}
			}
		}
		if dag, dst := cstMemberState(t, "dag"); dst == cstUnique && dag.Kind() == yamlview.Mapping {
			if tasks, tkst := cstMemberState(dag, "tasks"); tkst == cstUnique && tasks.Kind() == yamlview.Sequence {
				for j := range tasks.ElementCount() {
					task := tasks.ElementAt(j)
					if task.Kind() != yamlview.Mapping || offset < task.Span().Start || offset > task.Span().End {
						continue
					}
					if ref, rst := cstMemberState(task, "templateRef"); rst == cstUnique {
						if q, err := buildQuery(ref, task, false); q != nil || err != nil {
							return q, err
						}
					}
					if q, err := checkHooks(task); q != nil || err != nil {
						return q, err
					}
				}
			}
		}
	}
	return nil, nil
}

// ResolveRecoveredExternalDefinitions resolves an ExternalRecoveryQuery against
// complete target resources in the caller's workspace scope.
func ResolveRecoveredExternalDefinitions(ctx context.Context, query *ExternalRecoveryQuery, w workspace.Workspace) []Location {
	result := []Location{}
	if query == nil {
		return result
	}
	ctx = WithInvocation(ctx)
	resources, _, _, _ := externalResources(ctx, w, true)
	seen := map[Location]bool{}
	addTarget := func(callee resource, node yamlview.Node) {
		_, sp, ok := exactName(node)
		if !ok || sharedAt(callee.shared, sp) {
			return
		}
		loc := spanLocation(callee.document.Snapshot, sp)
		if !seen[loc] {
			seen[loc] = true
			result = append(result, loc)
		}
	}
	addArgs := func(callee resource, tmplName string) {
		if tmplName == "" || strings.Contains(tmplName, "{{") {
			return
		}
		for _, ct := range matchingTemplates(callee, tmplName) {
			items := mn(ct.node, "inputs", query.ArgKind)
			for i := range items.ElementCount() {
				in := items.ElementAt(i)
				if mstr(in, "name") == query.ArgName {
					addTarget(callee, member(in, "name"))
				}
			}
		}
	}
	for _, callee := range resources {
		if ctx.Err() != nil {
			break
		}
		if query.TargetID != "" && callee.document.Target.ID != query.TargetID {
			continue
		}
		if callee.kind != query.Kind || callee.name != query.Name {
			continue
		}
		if query.Kind != "ClusterWorkflowTemplate" && callee.namespace != query.Namespace {
			continue
		}
		switch query.Select {
		case "resource":
			addTarget(callee, mn(callee.root, "metadata", "name"))
		case "template":
			for _, ct := range matchingTemplates(callee, query.Template) {
				addTarget(callee, member(ct.node, "name"))
			}
		case "argument":
			tmpl := query.Template
			if query.Whole && !query.HasCallerEntrypoint {
				tmpl = wstr(callee.semanticSpec, "entrypoint")
			}
			addArgs(callee, tmpl)
			if query.Whole && query.ExternalExit {
				exTmpl := query.ExitTemplate
				if !query.HasCallerExit {
					exTmpl = wstr(callee.semanticSpec, "onExit")
				}
				addArgs(callee, exTmpl)
			}
		}
	}
	slices.SortFunc(result, func(a, b Location) int {
		return cmp.Or(cmp.Compare(a.URI, b.URI), cmpPos(a.Range.Start, b.Range.Start), cmpPos(a.Range.End, b.Range.End))
	})
	return result
}
