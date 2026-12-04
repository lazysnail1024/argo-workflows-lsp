package analysis

import (
	"context"
	"github.com/lazysnail1024/k8s-crd-toolkit/source"
	"github.com/lazysnail1024/k8s-crd-toolkit/yamlview"
	"github.com/lazysnail1024/argo-workflows-lsp/internal/worktrace"
)

type snapshotIdentity struct {
	uri      source.URI
	revision source.Revision
	text     string
}
type projectionIdentity struct {
	snapshotIdentity
	version string
	span    source.Span
}
type projectionContentIdentity struct {
	text, version string
	span          source.Span
}

func (k projectionIdentity) content() projectionContentIdentity {
	return projectionContentIdentity{k.text, k.version, k.span}
}

type invocationKey struct{}
type invocation struct {
	imported          *Facts
	views             map[snapshotIdentity]yamlview.View
	sharedViews       map[string]yamlview.View
	projections       map[projectionIdentity]projectedDocument
	sharedProjections map[projectionContentIdentity]projectedDocument
	bytes             int
}

// WithInvocation reuses immutable parsing/projection results only inside one
// sequential analysis. Exact text is part of identity, including simulated edits.
func WithInvocation(ctx context.Context) context.Context {
	if _, ok := ctx.Value(symbolQueryKey{}).(*symbolQueryBudget); !ok {
		ctx = context.WithValue(ctx, symbolQueryKey{}, &symbolQueryBudget{remaining: symbolQueryWorkLimit})
	}
	if _, ok := ctx.Value(expansionKey{}).(*expansionBudget); !ok {
		ctx = WithLogicalResult(ctx)
	}
	if _, ok := ctx.Value(invocationKey{}).(*invocation); ok {
		return ctx
	}
	return context.WithValue(ctx, invocationKey{}, &invocation{views: map[snapshotIdentity]yamlview.View{}, sharedViews: map[string]yamlview.View{}, projections: map[projectionIdentity]projectedDocument{}, sharedProjections: map[projectionContentIdentity]projectedDocument{}})
}

// Projection values and source-sharing spans depend only on exact document
// bytes, the document span and the release. URI/revision remain in each logical
// result's admission key; no previous admission or source location is reused.
func (s *invocation) projection(key projectionIdentity) (projectedDocument, bool) {
	if value, ok := s.projections[key]; ok {
		return value, true
	}
	value, ok := s.sharedProjections[key.content()]
	return value, ok
}
func snapshotKey(s source.Snapshot) snapshotIdentity {
	return snapshotIdentity{s.URI(), s.Revision(), s.Text()}
}
func parseView(ctx context.Context, s source.Snapshot) (yamlview.View, error) {
	if err := ctx.Err(); err != nil {
		return yamlview.View{}, err
	}
	worktrace.Add(ctx, worktrace.ViewLookups, 1)
	state, _ := ctx.Value(invocationKey{}).(*invocation)
	key := snapshotKey(s)
	if state != nil {
		if v, ok := state.views[key]; ok {
			worktrace.Add(ctx, worktrace.ViewHits, 1)
			return v, nil
		}
		// Views contain immutable bytes and spans, not URI/revision/target state.
		// Reuse only byte-identical input; keep projection and fact identities
		// separate. Do not retain another identity key (and its text backing
		// storage) for this hit: the original 50 MiB cache budget still applies.
		if v, ok := state.sharedViews[key.text]; ok {
			worktrace.Add(ctx, worktrace.ViewHits, 1)
			return v, nil
		}
	}
	worktrace.Parse(ctx, worktrace.ParseSourceCalls, len(s.Text()))
	v, err := yamlview.Parse(ctx, s)
	if err == nil && ctx.Err() == nil && state != nil && state.bytes+len(s.Text()) <= 50*1024*1024 {
		state.views[key] = v
		state.sharedViews[key.text] = v
		state.bytes += len(s.Text())
	}
	return v, err
}
