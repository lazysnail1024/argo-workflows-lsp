package worktrace

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

type Counter string

const (
	ReadAttempts, ReadFiles, ReadBytes, ReadFailures                                                          Counter = "readAttempts", "readFiles", "readBytes", "readFailures"
	ParseCalls, ParseBytes, ParseSourceCalls, ParseRecoveryCalls, ParseSyntheticCalls, ParseHelmCalls         Counter = "parseCalls", "parseBytes", "parseSourceCalls", "parseRecoveryCalls", "parseSyntheticCalls", "parseHelmCalls"
	ProjectionCalls, ConfigDecodes, SchemaLoads                                                               Counter = "projectionCalls", "configDecodes", "schemaLoads"
	SchemaCompileCalls, SchemaCompiles, SchemaCompileHits, SchemaCompileWaitNanoseconds                       Counter = "schemaCompileCalls", "schemaCompiles", "schemaCompileHits", "schemaCompileWaitNanoseconds"
	SchemaQueries, SchemaLookups, SchemaTypes, SchemaValues, SchemaAllowsKey, SchemaSelectShapes              Counter = "schemaQueries", "schemaLookups", "schemaTypes", "schemaValues", "schemaAllowsKey", "schemaSelectShapes"
	DomainPasses, DomainResources, DomainLocalPasses, DomainExternalPasses, DomainBindingPasses               Counter = "domainPasses", "domainResources", "domainLocalPasses", "domainExternalPasses", "domainBindingPasses"
	ViewLookups, ViewHits, ProjectionLookups, ProjectionHits, FactLookups, FactsRestored, ProjectionsRestored Counter = "viewLookups", "viewHits", "projectionLookups", "projectionHits", "factLookups", "factsRestored", "projectionsRestored"
)

var (
	enabled       = os.Getenv("ARGO_WORKFLOWS_LS_TRACE") == "1"
	activeTracers atomic.Int32
)

type (
	key          struct{}
	lockedWriter struct {
		mu sync.Mutex
		w  io.Writer
	}
	Tracer struct {
		w        io.Writer
		sequence atomic.Uint64
	}
	Span struct {
		tracer                                      *Tracer
		sequence                                    uint64
		origin, method, outcome                     string
		id                                          json.RawMessage
		parseStarted                                atomic.Bool
		mu                                          sync.Mutex
		work                                        map[Counter]int64
		admitted, started, done, cancelled, replied time.Time
	}
)

func pick[T any](c bool, a, b T) T {
	if c {
		return a
	}
	return b
}
func doIf(ok bool, fn func()) {
	if ok {
		fn()
	}
}
func spanOf(ctx context.Context) *Span {
	if (!enabled && activeTracers.Load() == 0) || ctx == nil {
		return nil
	}
	s, _ := ctx.Value(key{}).(*Span)
	return s
}
func Add(ctx context.Context, c Counter, n int64) {
	if n == 0 {
		return
	}
	if s := spanOf(ctx); s != nil {
		s.mu.Lock()
		s.add(c, n)
		s.mu.Unlock()
	}
}
func Inc(ctx context.Context, cs ...Counter) {
	if s := spanOf(ctx); s != nil {
		s.mu.Lock()
		for _, c := range cs {
			s.add(c, 1)
		}
		s.mu.Unlock()
	}
}
func Parse(ctx context.Context, purpose Counter, bytes int) {
	if s := spanOf(ctx); s != nil {
		s.withLock(func(s *Span) { s.add(ParseCalls, 1); s.add(ParseBytes, int64(bytes)); s.add(purpose, 1) })
		doIf(s.origin == "request" && s.parseStarted.CompareAndSwap(false, true), func() {
			v := s.base("parse-start")
			v["purpose"], v["inputBytes"] = string(purpose), bytes
			s.emit(v)
		})
	}
}
func SchemaQuery(ctx context.Context, op Counter) { Inc(ctx, SchemaQueries, op) }
func Now(ctx context.Context) time.Time {
	if spanOf(ctx) != nil {
		return time.Now()
	}
	return time.Time{}
}
func Elapsed(ctx context.Context, c Counter, s time.Time) {
	doIf(!s.IsZero(), func() { Add(ctx, c, time.Since(s).Nanoseconds()) })
}
func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}
func LockedWriter(w io.Writer) io.Writer { return &lockedWriter{w: w} }
func Writer(w io.Writer) io.Writer       { return pick[io.Writer](enabled, &lockedWriter{w: w}, w) }
func New(w io.Writer) *Tracer            { return pick(enabled, &Tracer{w: w}, nil) }
func NewEnabled(w io.Writer) (*Tracer, func()) {
	activeTracers.Add(1)
	var once sync.Once
	return &Tracer{w: &lockedWriter{w: w}}, func() { once.Do(func() { activeTracers.Add(-1) }) }
}
func (t *Tracer) Begin(origin, method string, id json.RawMessage) *Span {
	if t == nil {
		return nil
	}
	return &Span{tracer: t, sequence: t.sequence.Add(1), origin: origin, method: method, id: append(json.RawMessage(nil), id...), admitted: time.Now()}
}
func (s *Span) Context(ctx context.Context) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, key{}, s)
}
func (s *Span) add(c Counter, n int64) {
	doIf(s.work == nil, func() { s.work = map[Counter]int64{} })
	s.work[c] += n
}
func (s *Span) base(event string) map[string]any {
	v := map[string]any{"phase": "work", "origin": s.origin, "sequence": s.sequence, "event": event}
	doIf(s.method != "", func() { v["method"] = s.method })
	doIf(len(s.id) != 0, func() { v["requestId"] = s.id })
	return v
}
func (s *Span) emit(v map[string]any) {
	if data, err := json.Marshal(v); err == nil {
		_, _ = s.tracer.w.Write(append(data, '\n'))
	}
}
func (s *Span) withLock(fn func(*Span)) {
	doIf(s != nil, func() { s.mu.Lock(); fn(s); s.mu.Unlock() })
}
func (s *Span) Start() {
	s.withLock(func(s *Span) { s.started = time.Now() })
	doIf(s != nil && s.origin == "request", func() { s.emit(s.base("start")) })
}
func (s *Span) Done() { s.withLock(func(s *Span) { s.done = time.Now() }) }
func (s *Span) Cancel() {
	s.withLock(func(s *Span) { s.cancelled = pick(s.cancelled.IsZero(), time.Now(), s.cancelled) })
}
func (s *Span) Reply(out string) {
	s.withLock(func(s *Span) { doIf(s.replied.IsZero(), func() { s.replied, s.outcome = time.Now(), out }) })
}
func (s *Span) Finish(out string) {
	s.withLock(func(s *Span) {
		now, v := time.Now(), s.base("finish")
		v["outcome"], v["releaseNanoseconds"], v["work"] = pick(s.outcome != "", s.outcome, out), now.Sub(s.admitted).Nanoseconds(), pick(s.work == nil, map[Counter]int64{}, maps.Clone(s.work))
		for k, p := range map[string][2]time.Time{"queueNanoseconds": {s.admitted, s.started}, "serviceNanoseconds": {s.started, s.done}, "replyNanoseconds": {s.admitted, s.replied}, "cancelToReleaseNanoseconds": {s.cancelled, now}, "cancelToReplyNanoseconds": {s.cancelled, s.replied}} {
			doIf(!p[0].IsZero() && !p[1].IsZero(), func() { v[k] = p[1].Sub(p[0]).Nanoseconds() })
		}
		s.emit(v)
	})
}
