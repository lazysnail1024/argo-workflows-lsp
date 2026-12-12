---- MODULE Trace_LSPScheduler ----
\* Concrete Go-to-TLA+ trace validation for LSPScheduler.
\* Replays a recorded execution trace matching internal/lsp/tla_conformance_test.go
\* (concurrent helmDefinition vs didChange on another buffer, proof-fenced rejection,
\* fresh retry, edit rename, and shutdown) and checks that every step is an admitted
\* transition of LSPScheduler and preserves all safety invariants and expected outcomes.

EXTENDS LSPScheduler

VARIABLE traceIdx

traceVars == <<vars, traceIdx>>

Trace == <<
    [op |-> "enqueue",  m |-> "helmDefinition", u |-> "u1", l |-> 1, c |-> 0],
    [op |-> "dispatch", m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "execute",  m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "change",   m |-> "",               u |-> "u2", l |-> 0, c |-> 2],
    [op |-> "finish",   m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "enqueue",  m |-> "helmDefinition", u |-> "u1", l |-> 1, c |-> 0],
    [op |-> "dispatch", m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "execute",  m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "finish",   m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "enqueue",  m |-> "rename",         u |-> "u1", l |-> 1, c |-> 0],
    [op |-> "dispatch", m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "execute",  m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "finish",   m |-> "",               u |-> "",   l |-> 1, c |-> 0],
    [op |-> "shutdown", m |-> "",               u |-> "",   l |-> 0, c |-> 0]
>>

TraceInit ==
    /\ Init
    /\ traceIdx = 1

StepEvent(e) ==
    CASE e.op = "enqueue"  -> EnqueueRequest(e.m, e.u)
      [] e.op = "dispatch" -> DispatchLane(e.l)
      [] e.op = "execute"  -> WorkerExecute(e.l)
      [] e.op = "change"   -> AcceptChange(e.u, e.c)
      [] e.op = "finish"   -> FinishLane(e.l)
      [] e.op = "shutdown" -> AcceptShutdown

TraceStep ==
    /\ traceIdx <= Len(Trace)
    /\ StepEvent(Trace[traceIdx])
    /\ traceIdx' = traceIdx + 1

TraceDone ==
    /\ traceIdx = Len(Trace) + 1
    /\ UNCHANGED traceVars

TraceNext == TraceStep \/ TraceDone

TraceSpec == TraceInit /\ [][TraceNext]_traceVars /\ WF_traceVars(TraceStep)

\* Trace reaches completion and produces exact Go-verified outcomes:
\*   req 1 (stale helmDefinition after concurrent didChange(u2)): error -32801
\*   req 2 (fresh helmDefinition after didChange(u2)):            result 0
\*   req 3 (rename on u1):                                        result 0
Inv_TraceOutcomesMatch ==
    (traceIdx = Len(Trace) + 1) =>
        /\ responses[1].count = 1 /\ responses[1].lastKind = "error"  /\ responses[1].lastCode = -32801
        /\ responses[2].count = 1 /\ responses[2].lastKind = "result" /\ responses[2].lastCode = 0
        /\ responses[3].count = 1 /\ responses[3].lastKind = "result" /\ responses[3].lastCode = 0
        /\ sShutdown = TRUE

Prop_TraceCompletes == <>(traceIdx = Len(Trace) + 1)

====
