---------------------------- MODULE LSPScheduler ----------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/lsp/scheduler.go,            *)
(* internal/lsp/handlers.go (didOpen/didChange/empty didChange/didClose/   *)
(* refuseBuffer/helmQuery), internal/lsp/actions.go (codeAction/resolve),  *)
(* and internal/lsp/catalog.go (documentsForKeys fallback).                *)
(*                                                                         *)
(* Models:                                                                 *)
(*   - Main event loop (s.epoch, s.shutdown, s.buffers, s.actions,         *)
(*     s.pending, cleared, due, lanes[0..1], bgRun)                        *)
(*   - Buffer lifecycle: didOpen, didChange (normal, empty version bump,   *)
(*     >5 MiB refuseBuffer unavailable, full-text recovery), didClose      *)
(*   - Concurrent disk chart file edits while helmDefinition executes      *)
(*   - Asymmetric requestCurrent(q) for readOnly vs edit methods           *)
(*   - Cloned worker buffers + pendingAction token fencing                 *)
(*   - Proof validation: catalog proofs, bufferProof (opened/unavailable/  *)
(*     version/rev), diskFileProof (content hash), checkEditConfiguration  *)
(*   - Streaming background diagnostic publication                         *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"}
    Contents,       \* e.g. {1, 2}
    MaxEpoch,       \* Bound on s.epoch
    MaxReqID,       \* Bound on total requests
    MaxLaneQueue,   \* Bound on per-lane queue length
    MaxActions      \* Bound on pending codeAction tokens

VARIABLES
    \* Main coordinator state (scheduler.go + handlers.go + actions.go)
    sEpoch,
    sShutdown,
    sBuffers,       \* [URIs -> [opened, rev, version, content, unavailable]]
    nextRev,        \* Monotonic snapshot revision allocator
    diskContent,    \* [URIs -> Contents] (authoritative when buffer is closed)
    sActions,       \* Set of [id, uri, version, rev, content]
    nextActID,      \* Monotonic pendingAction token counter
    sPending,       \* SUBSET URIs
    cleared,        \* SUBSET URIs
    due,            \* BOOLEAN

    \* Shared catalog fencing state observed under c.mu
    rootEpoch,
    rootInputEpoch,
    rootReady,
    catStamp,       \* [URIs -> Nat]
    catHash,        \* [URIs -> Nat]
    catAwaiting,    \* [URIs -> BOOLEAN]
    catPubs,        \* SUBSET URIs

    \* Request lanes [0..1]
    lanes,          \* [0..1 -> [running, canceled, active, queue]]
    laneW,          \* [0..1 -> worker execution state]

    \* Background diagnostic publication worker
    bgRun,
    bgW,

    \* Wire output & response tracking
    nextReqID,
    responses,      \* [1..MaxReqID -> [count, lastKind, lastCode]]
    lastDiag        \* [URIs -> [version, content, local]]

vars == <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
          sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
          catStamp, catHash, catAwaiting, catPubs, lanes, laneW, bgRun, bgW,
          nextReqID, responses, lastDiag>>

NoURI == "NONE_URI"
Methods == {"hover", "definition", "helmDefinition", "rename", "codeAction", "codeActionResolve"}

ReadOnlyMethod(m) == m \in {"hover", "definition", "helmDefinition"}
EditMethod(m) == m \in {"rename", "codeAction", "codeActionResolve"}
LaneFor(m) == IF m = "hover" THEN 0 ELSE 1

EmptyBuf == [opened |-> FALSE, rev |-> 0, version |-> 0, content |-> 0, unavailable |-> FALSE, openEpoch |-> 0]
InitDiag == [epoch |-> 0, rev |-> 0, version |-> 0, content |-> 0, local |-> FALSE]
NoAction == [id |-> 0, uri |-> NoURI, version |-> 0, rev |-> 0, content |-> 0]
NoReq == [
    id |-> 0, method |-> "", epoch |-> 0,
    readOnly |-> FALSE, uri |-> NoURI, opened |-> FALSE,
    rev |-> 0, version |-> 0, unavailable |-> FALSE, rootInputEpoch |-> 0
]

IdleLaneWorker == [
    phase |-> "Idle",       \* "Idle" | "Running" | "Finished"
    req |-> NoReq,
    epoch |-> 0,
    snapBufs |-> [u \in URIs |-> EmptyBuf],
    snapActions |-> {},
    proofs |-> {},          \* Set of [uri, stamp, hash, rootEpoch]
    bufDeps |-> {},         \* Set of [uri, opened, unavailable, version, rev]
    diskDeps |-> {},        \* Set of [uri, content]
    readDeps |-> {},        \* Set of [kind, uri, version, rev, content]
    hasEditCfg |-> FALSE,
    editRootEpoch |-> 0,
    hasNewAction |-> FALSE,
    newAction |-> NoAction,
    failed |-> FALSE,
    failCode |-> 0,
    canceled |-> FALSE
]

IdleBGWorker == [
    phase |-> "Idle",       \* "Idle" | "Running" | "Finishing"
    epoch |-> 0,
    snapBufs |-> [u \in URIs |-> EmptyBuf],
    localSnap |-> FALSE,    \* Snapshot of ~rootReady when worker computed res.local
    todo |-> {},
    canceled |-> FALSE
]

(* Exact mirror of scheduler.go:58-70 requestCurrent(q) *)
RequestCurrentAt(shut, ep, bufs, rInEp, q) ==
    IF shut \/ (~q.readOnly /\ q.epoch # ep) THEN FALSE
    ELSE IF ~q.readOnly THEN TRUE
    ELSE
        LET b == bufs[q.uri] IN
        /\ b.opened = q.opened
        /\ (~q.opened \/ (b.rev = q.rev /\ b.version = q.version /\ b.unavailable = q.unavailable))
        /\ rInEp = q.rootInputEpoch

RequestCurrent(q) ==
    RequestCurrentAt(sShutdown, sEpoch, sBuffers, rootInputEpoch, q)

(* Exact mirror of catalog.go:1083-1104 validLocked(proofs) *)
ProofsValid(proofs) ==
    \A p \in proofs :
        /\ rootEpoch = p.rootEpoch
        /\ catStamp[p.uri] = p.stamp
        /\ catHash[p.uri] = p.hash

(* Exact mirror of scheduler.go:72-91 proofsValid for bufferProof *)
BuffersCurrent(bufDeps) ==
    \A d \in bufDeps :
        LET b == sBuffers[d.uri] IN
        IF ~d.opened THEN ~b.opened
        ELSE b.opened /\ b.unavailable = d.unavailable /\ b.version = d.version /\ b.rev = d.rev

(* Exact mirror of scheduler.go diskFileUnchanged for diskFileProof *)
DiskFilesCurrent(diskDeps) ==
    \A d \in diskDeps : diskContent[d.uri] = d.content

CancelLaneState(l, code) ==
    IF ~l.running \/ l.canceled THEN [lane |-> l, emit |-> FALSE, reqID |-> 0]
    ELSE [lane |-> [l EXCEPT !.canceled = TRUE], emit |-> TRUE, reqID |-> l.active.id]

AppendResp(resps, id, kind, code) ==
    IF id = 0 THEN resps
    ELSE [resps EXCEPT ![id] = [count |-> @.count + 1, lastKind |-> kind, lastCode |-> code]]

(* Helper: apply abort(-32801, ..., false) against new coordinator state *)
AbortAfterInput(nextEp, nextBufs, nextRInEp) ==
    LET c0 == IF lanes[0].running /\ ~RequestCurrentAt(sShutdown, nextEp, nextBufs, nextRInEp, lanes[0].active) /\ ~lanes[0].canceled
              THEN [lane |-> [lanes[0] EXCEPT !.canceled = TRUE], wCancel |-> TRUE, id |-> lanes[0].active.id]
              ELSE [lane |-> lanes[0], wCancel |-> (lanes[0].running /\ ~RequestCurrentAt(sShutdown, nextEp, nextBufs, nextRInEp, lanes[0].active)), id |-> 0]
        c1 == IF lanes[1].running /\ ~RequestCurrentAt(sShutdown, nextEp, nextBufs, nextRInEp, lanes[1].active) /\ ~lanes[1].canceled
              THEN [lane |-> [lanes[1] EXCEPT !.canceled = TRUE], wCancel |-> TRUE, id |-> lanes[1].active.id]
              ELSE [lane |-> lanes[1], wCancel |-> (lanes[1].running /\ ~RequestCurrentAt(sShutdown, nextEp, nextBufs, nextRInEp, lanes[1].active)), id |-> 0]
        r1 == AppendResp(responses, c0.id, "error", -32801)
        r2 == AppendResp(r1, c1.id, "error", -32801)
    IN [
        lanes |-> [i \in {0, 1} |-> IF i = 0 THEN c0.lane ELSE c1.lane],
        laneW |-> [i \in {0, 1} |->
            IF i = 0 /\ c0.wCancel THEN [laneW[0] EXCEPT !.canceled = TRUE]
            ELSE IF i = 1 /\ c1.wCancel THEN [laneW[1] EXCEPT !.canceled = TRUE]
            ELSE laneW[i]
        ],
        bgW |-> IF bgRun THEN [bgW EXCEPT !.canceled = TRUE] ELSE bgW,
        responses |-> r2
    ]

InitBufFor(mode) ==
    CASE mode = "open"        -> [opened |-> TRUE, rev |-> 1, version |-> 1, content |-> 1, unavailable |-> FALSE, openEpoch |-> 1]
      [] mode = "unavailable" -> [opened |-> TRUE, rev |-> 0, version |-> 1, content |-> 0, unavailable |-> TRUE, openEpoch |-> 1]
      [] OTHER                -> EmptyBuf

Init ==
    /\ sEpoch = 1
    /\ sShutdown = FALSE
    /\ \E mode \in {"open", "unavailable", "closed"} :
           sBuffers = [u \in URIs |-> IF u = "u1" THEN InitBufFor("open") ELSE InitBufFor(mode)]
    /\ nextRev = 2
    /\ diskContent = [u \in URIs |-> 1]
    /\ sActions = {}
    /\ nextActID = 1
    /\ sPending = {}
    /\ cleared = {}
    /\ due = FALSE
    /\ rootEpoch = 1
    /\ rootInputEpoch = 1
    /\ rootReady = TRUE
    /\ catStamp = [u \in URIs |-> 1]
    /\ catHash = [u \in URIs |-> 1]
    /\ catAwaiting = [u \in URIs |-> FALSE]
    /\ catPubs = {}
    /\ lanes = [i \in {0, 1} |-> [running |-> FALSE, canceled |-> FALSE, active |-> NoReq, queue |-> <<>>]]
    /\ laneW = [i \in {0, 1} |-> IdleLaneWorker]
    /\ bgRun = FALSE
    /\ bgW = IdleBGWorker
    /\ nextReqID = 1
    /\ responses = [id \in 1..MaxReqID |-> [count |-> 0, lastKind |-> "", lastCode |-> 0]]
    /\ lastDiag = [u \in URIs |-> InitDiag]

(***************************************************************************)
(* 1. Incoming Editor & Disk Mutations                                     *)
(***************************************************************************)

(* handlers.go:924-940 textDocument/didOpen *)
AcceptOpen(u, c, overBudget) ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ ~sBuffers[u].opened
    /\ LET nextEp == sEpoch + 1
           newRev == IF overBudget THEN 0 ELSE nextRev
           nextBuf == [opened |-> TRUE, rev |-> newRev, version |-> 1,
                       content |-> IF overBudget THEN 0 ELSE c, unavailable |-> overBudget,
                       openEpoch |-> nextEp]
           nextBufs == [sBuffers EXCEPT ![u] = nextBuf]
           ab == AbortAfterInput(nextEp, nextBufs, rootInputEpoch)
       IN /\ sEpoch' = nextEp
          /\ sBuffers' = nextBufs
          /\ nextRev' = IF overBudget THEN nextRev ELSE nextRev + 1
          /\ sActions' = {a \in sActions : a.uri # u}
          /\ catStamp' = [catStamp EXCEPT ![u] = @ + 1]
          /\ catHash' = [catHash EXCEPT ![u] = IF overBudget THEN 0 ELSE c]
          /\ cleared' = {}
          /\ sPending' = sPending \cup {u}
          /\ due' = TRUE
          /\ lanes' = ab.lanes
          /\ laneW' = ab.laneW
          /\ bgW' = ab.bgW
          /\ responses' = ab.responses
          /\ UNCHANGED <<sShutdown, diskContent, nextActID, rootEpoch, rootInputEpoch,
                         rootReady, catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* handlers.go:954-958 empty textDocument/didChange (Bug #1 fix: bumps sEpoch!) *)
AcceptEmptyChange(u) ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ sBuffers[u].opened
    /\ LET nextEp == sEpoch + 1
           nextBuf == [sBuffers[u] EXCEPT !.version = @ + 1]
           nextBufs == [sBuffers EXCEPT ![u] = nextBuf]
           ab == AbortAfterInput(nextEp, nextBufs, rootInputEpoch)
       IN /\ sEpoch' = nextEp
          /\ sBuffers' = nextBufs
          /\ sActions' = {a \in sActions : a.uri # u}
          /\ cleared' = {}
          /\ due' = TRUE
          /\ lanes' = ab.lanes
          /\ laneW' = ab.laneW
          /\ bgW' = ab.bgW
          /\ responses' = ab.responses
          /\ UNCHANGED <<sShutdown, nextRev, diskContent, nextActID, sPending,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* handlers.go:959-997 non-empty didChange: normal edit, >5 MiB refuseBuffer, *)
(* incremental refusal on unavailable, or whole-text recovery from unavailable *)
AcceptChange(u, c, whole, overBudget) ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ sBuffers[u].opened
    /\ LET b == sBuffers[u]
           nextEp == sEpoch + 1
           nextVer == b.version + 1
           refused == overBudget \/ (~whole /\ b.unavailable)
           nextBuf == IF refused
                      THEN [b EXCEPT !.version = nextVer, !.unavailable = TRUE]
                      ELSE [opened |-> TRUE, rev |-> nextRev, version |-> nextVer, content |-> c,
                            unavailable |-> FALSE, openEpoch |-> b.openEpoch]
           nextBufs == [sBuffers EXCEPT ![u] = nextBuf]
           ab == AbortAfterInput(nextEp, nextBufs, rootInputEpoch)
       IN /\ (refused \/ b.unavailable \/ b.content # c)
          /\ sEpoch' = nextEp
          /\ sBuffers' = nextBufs
          /\ nextRev' = IF refused THEN nextRev ELSE nextRev + 1
          \* Faithful to handlers.go: refuseBuffer deletes s.actions for u, while
          \* commitBuffer retains s.actions and actions.go:189 rejects stale tokens
          \* via docVersion/revision mismatch.
          /\ sActions' = IF refused THEN {a \in sActions : a.uri # u} ELSE sActions
          /\ catStamp' = [catStamp EXCEPT ![u] = @ + 1]
          /\ catHash' = IF refused THEN catHash ELSE [catHash EXCEPT ![u] = c]
          /\ cleared' = {}
          /\ sPending' = sPending \cup {u}
          /\ due' = TRUE
          /\ lanes' = ab.lanes
          /\ laneW' = ab.laneW
          /\ bgW' = ab.bgW
          /\ responses' = ab.responses
          /\ UNCHANGED <<sShutdown, diskContent, nextActID, rootEpoch, rootInputEpoch,
                         rootReady, catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* handlers.go:998-1006 textDocument/didClose *)
AcceptClose(u) ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ sBuffers[u].opened
    /\ LET nextEp == sEpoch + 1
           nextBufs == [sBuffers EXCEPT ![u] = EmptyBuf]
           ab == AbortAfterInput(nextEp, nextBufs, rootInputEpoch)
       IN /\ sEpoch' = nextEp
          /\ sBuffers' = nextBufs
          /\ sActions' = {a \in sActions : a.uri # u}
          /\ catStamp' = [catStamp EXCEPT ![u] = @ + 1]
          /\ catHash' = [catHash EXCEPT ![u] = diskContent[u]]
          /\ cleared' = {}
          /\ sPending' = sPending \cup {u}
          /\ due' = TRUE
          /\ lanes' = ab.lanes
          /\ laneW' = ab.laneW
          /\ bgW' = ab.bgW
          /\ responses' = ab.responses
          /\ UNCHANGED <<sShutdown, nextRev, diskContent, nextActID, rootEpoch, rootInputEpoch,
                         rootReady, catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* External concurrent disk mutation of an unopened chart template file (Bug #4b) *)
DiskModify(u, c) ==
    /\ ~sShutdown
    /\ ~sBuffers[u].opened
    /\ diskContent[u] # c
    /\ diskContent' = [diskContent EXCEPT ![u] = c]
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, sActions, nextActID,
                   sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
                   catStamp, catHash, catAwaiting, catPubs, lanes, laneW,
                   bgRun, bgW, nextReqID, responses, lastDiag>>

AcceptConfigChange ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ LET nextEp == sEpoch + 1
           nextRootEp == rootEpoch + 1
           nextRootInEp == rootInputEpoch + 1
           ab == AbortAfterInput(nextEp, sBuffers, nextRootInEp)
       IN /\ sEpoch' = nextEp
          /\ rootEpoch' = nextRootEp
          /\ rootInputEpoch' = nextRootInEp
          /\ rootReady' = ~rootReady
          /\ cleared' = {}
          /\ sPending' = {u \in URIs : sBuffers[u].opened}
          /\ due' = TRUE
          /\ lanes' = ab.lanes
          /\ laneW' = ab.laneW
          /\ bgW' = ab.bgW
          /\ responses' = ab.responses
          /\ UNCHANGED <<sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                         catStamp, catHash, catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* Background catalog readiness completes without bumping sEpoch (scheduler.go:801-820) *)
CatalogBecomeReady ==
    /\ ~sShutdown
    /\ ~rootReady
    /\ LET wakeURIs == {u \in URIs : sBuffers[u].opened /\ catAwaiting[u]} IN
       /\ rootReady' = TRUE
       /\ sPending' = sPending \cup wakeURIs
       /\ catAwaiting' = [u \in URIs |-> FALSE]
       /\ due' = IF wakeURIs # {} THEN TRUE ELSE due
       /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                      cleared, rootEpoch, rootInputEpoch, catStamp, catHash, catPubs,
                      lanes, laneW, bgRun, bgW, nextReqID, responses, lastDiag>>

AcceptShutdown ==
    /\ ~sShutdown
    /\ LET c0 == CancelLaneState(lanes[0], -32800)
           c1 == CancelLaneState(lanes[1], -32800)
           r1 == AppendResp(responses, c0.reqID, "error", -32800)
           r2 == AppendResp(r1, c1.reqID, "error", -32800)
           queuedIDs == {lanes[0].queue[k].id : k \in 1..Len(lanes[0].queue)}
                        \cup {lanes[1].queue[k].id : k \in 1..Len(lanes[1].queue)}
           r3 == [id \in 1..MaxReqID |->
                    IF id \in queuedIDs
                    THEN [count |-> r2[id].count + 1, lastKind |-> "error", lastCode |-> -32800]
                    ELSE r2[id]
                 ]
       IN /\ sShutdown' = TRUE
          /\ sPending' = {}
          /\ due' = FALSE
          /\ lanes' = [i \in {0, 1} |->
                IF i = 0 THEN [c0.lane EXCEPT !.queue = <<>>]
                ELSE [c1.lane EXCEPT !.queue = <<>>]
             ]
          /\ laneW' = [i \in {0, 1} |-> IF lanes[i].running THEN [laneW[i] EXCEPT !.canceled = TRUE] ELSE laneW[i]]
          /\ bgW' = IF bgRun THEN [bgW EXCEPT !.canceled = TRUE] ELSE bgW
          /\ responses' = r3
          /\ UNCHANGED <<sEpoch, sBuffers, nextRev, diskContent, sActions, nextActID,
                         cleared, rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(***************************************************************************)
(* 2. Request Enqueue, Cancel, Dispatch, Execution & Delivery              *)
(***************************************************************************)

EnqueueRequest(m, u) ==
    /\ nextReqID <= MaxReqID
    /\ LET id == nextReqID
           l == LaneFor(m)
           ro == ReadOnlyMethod(m)
           b == sBuffers[u]
           q == [
               id |-> id, method |-> m, epoch |-> sEpoch,
               readOnly |-> ro, uri |-> u, opened |-> b.opened,
               rev |-> b.rev, version |-> b.version, unavailable |-> b.unavailable,
               rootInputEpoch |-> rootInputEpoch
           ]
       IN /\ nextReqID' = id + 1
          /\ IF sShutdown \/ Len(lanes[l].queue) >= MaxLaneQueue THEN
                 LET code == IF sShutdown THEN -32600 ELSE -32803
                 IN /\ responses' = AppendResp(responses, id, "error", code)
                    /\ UNCHANGED lanes
             ELSE
                 /\ lanes' = [lanes EXCEPT ![l].queue = Append(@, q)]
                 /\ UNCHANGED responses
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                         sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
                         catStamp, catHash, catAwaiting, catPubs, laneW, bgRun, bgW, lastDiag>>

CancelActiveRequest(l) ==
    /\ lanes[l].running
    /\ ~lanes[l].canceled
    /\ LET c == CancelLaneState(lanes[l], -32800)
       IN /\ lanes' = [lanes EXCEPT ![l] = c.lane]
          /\ laneW' = [laneW EXCEPT ![l].canceled = TRUE]
          /\ responses' = AppendResp(responses, c.reqID, "error", -32800)
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                         sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
                         catStamp, catHash, catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

DispatchLane(l) ==
    /\ ~sShutdown
    /\ ~lanes[l].running
    /\ Len(lanes[l].queue) > 0
    /\ LET q == Head(lanes[l].queue)
           rest == Tail(lanes[l].queue)
       IN IF ~RequestCurrent(q) THEN
              /\ lanes' = [lanes EXCEPT ![l].queue = rest]
              /\ responses' = AppendResp(responses, q.id, "error", -32801)
              /\ UNCHANGED laneW
          ELSE
              /\ lanes' = [lanes EXCEPT ![l].queue = rest, ![l].running = TRUE, ![l].canceled = FALSE, ![l].active = q]
              /\ laneW' = [laneW EXCEPT ![l] = [
                    phase |-> "Running",
                    req |-> q,
                    epoch |-> sEpoch,
                    snapBufs |-> sBuffers,
                    snapActions |-> sActions,
                    proofs |-> {},
                    bufDeps |-> {},
                    diskDeps |-> {},
                    readDeps |-> {},
                    hasEditCfg |-> FALSE,
                    editRootEpoch |-> 0,
                    hasNewAction |-> FALSE,
                    newAction |-> NoAction,
                    failed |-> FALSE,
                    failCode |-> 0,
                    canceled |-> FALSE
                 ]]
              /\ UNCHANGED responses
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                   sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
                   catStamp, catHash, catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

(* Worker executes hover / definition / helmDefinition / rename / codeAction / codeActionResolve *)
WorkerExecute(l) ==
    /\ laneW[l].phase = "Running"
    /\ LET w == laneW[l]
           u == w.req.uri
           m == w.req.method
           otherSet == URIs \ {u}
           other == CHOOSE x \in otherSet : TRUE
           bufU == w.snapBufs[u]
           bufO == w.snapBufs[other]
           depU == [kind |-> "buf", uri |-> u, version |-> bufU.version, rev |-> bufU.rev, content |-> bufU.content]
       IN IF m = "hover" THEN
              IF ~bufU.opened \/ bufU.unavailable THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32602]
              ELSE
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].readDeps = {depU}]
          ELSE IF m = "definition" THEN
              IF ~bufU.opened \/ bufU.unavailable THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32602]
              ELSE IF rootReady THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].proofs = {[uri |-> other, stamp |-> catStamp[other], hash |-> catHash[other], rootEpoch |-> rootEpoch]},
                            ![l].readDeps = {depU}]
              ELSE
                  (* !rootReady fallback: records bufferProof for BOTH available and unavailable open buffers *)
                  LET bDep == [uri |-> other, opened |-> bufO.opened, unavailable |-> bufO.unavailable,
                               version |-> bufO.version, rev |-> bufO.rev]
                      rDep == IF ~bufO.opened THEN {}
                              ELSE IF bufO.unavailable THEN {[kind |-> "unavail", uri |-> other, version |-> bufO.version, rev |-> bufO.rev, content |-> 0]}
                              ELSE {[kind |-> "buf", uri |-> other, version |-> bufO.version, rev |-> bufO.rev, content |-> bufO.content]}
                  IN laneW' = [laneW EXCEPT ![l].phase = "Finished",
                               ![l].bufDeps = IF bufO.opened THEN {bDep} ELSE {},
                               ![l].readDeps = {depU} \cup rDep]
          ELSE IF m = "helmDefinition" THEN
              IF ~bufU.opened \/ bufU.unavailable THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32602]
              ELSE IF bufO.opened /\ bufO.unavailable THEN
                  (* Bug #4a fix: record bufferProof even when sibling buffer is unavailable *)
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].bufDeps = {[uri |-> other, opened |-> TRUE, unavailable |-> TRUE, version |-> bufO.version, rev |-> bufO.rev]},
                            ![l].readDeps = {depU, [kind |-> "unavail", uri |-> other, version |-> bufO.version, rev |-> bufO.rev, content |-> 0]}]
              ELSE IF bufO.opened THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].bufDeps = {[uri |-> other, opened |-> TRUE, unavailable |-> FALSE, version |-> bufO.version, rev |-> bufO.rev]},
                            ![l].readDeps = {depU, [kind |-> "buf", uri |-> other, version |-> bufO.version, rev |-> bufO.rev, content |-> bufO.content]}]
              ELSE
                  (* Bug #4b fix: record both opened=FALSE bufferProof AND diskFileProof content hash *)
                  LET dc == diskContent[other] IN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].bufDeps = {[uri |-> other, opened |-> FALSE, unavailable |-> FALSE, version |-> 0, rev |-> 0]},
                            ![l].diskDeps = {[uri |-> other, content |-> dc]},
                            ![l].readDeps = {depU, [kind |-> "disk", uri |-> other, version |-> 0, rev |-> 0, content |-> dc]}]
          ELSE IF m = "rename" THEN
              IF ~bufU.opened \/ bufU.unavailable THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32602]
              ELSE
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].hasEditCfg = TRUE,
                            ![l].editRootEpoch = rootEpoch,
                            ![l].proofs = {[uri |-> u, stamp |-> catStamp[u], hash |-> catHash[u], rootEpoch |-> rootEpoch]},
                            ![l].readDeps = {[kind |-> "edit", uri |-> u, version |-> bufU.version, rev |-> bufU.rev, content |-> bufU.content]}]
          ELSE IF m = "codeAction" THEN
              IF ~bufU.opened \/ bufU.unavailable THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32602]
              ELSE IF nextActID <= MaxActions THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].hasNewAction = TRUE,
                            ![l].newAction = [id |-> nextActID, uri |-> u, version |-> bufU.version, rev |-> bufU.rev, content |-> bufU.content],
                            ![l].readDeps = {depU}]
              ELSE
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].readDeps = {depU}]
          ELSE
              (* m = "codeActionResolve" *)
              LET matchActs == {a \in w.snapActions : a.uri = u} IN
              IF matchActs = {} THEN
                  laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32801]
              ELSE
                  LET act == CHOOSE a \in matchActs : TRUE IN
                  IF ~bufU.opened \/ bufU.unavailable \/ bufU.version # act.version \/ bufU.rev # act.rev THEN
                      laneW' = [laneW EXCEPT ![l].phase = "Finished", ![l].failed = TRUE, ![l].failCode = -32801]
                  ELSE
                      laneW' = [laneW EXCEPT ![l].phase = "Finished",
                                ![l].hasEditCfg = TRUE,
                                ![l].editRootEpoch = rootEpoch,
                                ![l].readDeps = {[kind |-> "edit", uri |-> u, version |-> bufU.version, rev |-> bufU.rev, content |-> bufU.content]}]
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                   sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
                   catStamp, catHash, catAwaiting, catPubs, lanes, bgRun, bgW, nextReqID, responses, lastDiag>>

(* scheduler.go:491-552 workerResult delivery & stale/cancel fallback *)
FinishLane(l) ==
    /\ lanes[l].running
    /\ laneW[l].phase = "Finished"
    /\ LET w == laneW[l]
           cur == RequestCurrent(lanes[l].active)
           editOK == (~w.hasEditCfg) \/ (rootEpoch = w.editRootEpoch)
           valid == editOK /\ ProofsValid(w.proofs) /\ BuffersCurrent(w.bufDeps) /\ DiskFilesCurrent(w.diskDeps)
           deliver == cur /\ valid /\ ~w.canceled /\ ~lanes[l].canceled
           nextResps ==
               IF deliver THEN
                   IF w.failed THEN AppendResp(responses, lanes[l].active.id, "error", w.failCode)
                   ELSE AppendResp(responses, lanes[l].active.id, "result", 0)
               ELSE IF ~lanes[l].canceled THEN
                   LET code == IF (~cur \/ ~valid) THEN -32801 ELSE -32800
                   IN AppendResp(responses, lanes[l].active.id, "error", code)
               ELSE responses
           addAct == deliver /\ ~w.failed /\ w.hasNewAction
       IN /\ lanes' = [lanes EXCEPT ![l].running = FALSE, ![l].active = NoReq]
          /\ laneW' = [laneW EXCEPT ![l] = IdleLaneWorker]
          /\ responses' = nextResps
          /\ sActions' = IF addAct THEN sActions \cup {w.newAction} ELSE sActions
          /\ nextActID' = IF addAct THEN nextActID + 1 ELSE nextActID
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sPending, cleared, due,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

(***************************************************************************)
(* 3. Background Diagnostic Publication Loop                               *)
(***************************************************************************)

LaunchBG ==
    /\ ~sShutdown
    /\ ~bgRun
    /\ sPending # {}
    /\ due
    /\ bgRun' = TRUE
    /\ due' = FALSE
    /\ bgW' = [phase |-> "Running", epoch |-> sEpoch, snapBufs |-> sBuffers, localSnap |-> ~rootReady, todo |-> sPending, canceled |-> FALSE]
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                   sPending, cleared, rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, lanes, laneW, nextReqID, responses, lastDiag>>

(* scheduler.go:676-684: compare worker's snapshotted res.local (bgW.localSnap)
   against live rootReady at delivery time so keep = accept /\ localPub /\ rootReady
   can legitimately fire when catalog becomes ready during local publication. *)
BGEmitURI(u) ==
    /\ bgRun
    /\ bgW.phase = "Running"
    /\ u \in bgW.todo
    /\ LET localPub == bgW.localSnap
           accept == (~sShutdown) /\ (bgW.epoch = sEpoch)
           keep == accept /\ localPub /\ rootReady
           nextPending == IF accept /\ ~keep THEN sPending \ {u} ELSE sPending
           nextAwait == IF accept THEN [catAwaiting EXCEPT ![u] = localPub /\ ~rootReady] ELSE catAwaiting
           nextDiag == IF accept
                       THEN [lastDiag EXCEPT ![u] = [epoch |-> bgW.epoch, rev |-> bgW.snapBufs[u].rev,
                                                     version |-> bgW.snapBufs[u].version,
                                                     content |-> bgW.snapBufs[u].content, local |-> localPub]]
                       ELSE lastDiag
           rem == bgW.todo \ {u}
       IN /\ sPending' = nextPending
          /\ catAwaiting' = nextAwait
          /\ lastDiag' = nextDiag
          /\ bgW' = [bgW EXCEPT !.todo = rem, !.phase = IF rem = {} THEN "Finishing" ELSE "Running"]
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                         cleared, due, rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catPubs, lanes, laneW, bgRun, nextReqID, responses>>

BGFinish ==
    /\ bgRun
    /\ bgW.phase = "Finishing"
    /\ bgRun' = FALSE
    /\ bgW' = IdleBGWorker
    /\ due' = IF ~sShutdown /\ sPending # {} /\ ~due THEN TRUE ELSE due
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
                   sPending, cleared, rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, lanes, laneW, nextReqID, responses, lastDiag>>

Done ==
    /\ sShutdown
    /\ ~lanes[0].running /\ ~lanes[1].running /\ ~bgRun
    /\ UNCHANGED vars

Next ==
    \/ \E u \in URIs, c \in Contents, ob \in BOOLEAN : (~ob \/ c = 1) /\ AcceptOpen(u, c, ob)
    \/ \E u \in URIs : AcceptEmptyChange(u)
    \/ \E u \in URIs, c \in Contents, wh \in BOOLEAN, ob \in BOOLEAN :
           ((ob \/ (~wh /\ sBuffers[u].unavailable)) => c = 1) /\ AcceptChange(u, c, wh, ob)
    \/ \E u \in URIs : AcceptClose(u)
    \/ \E u \in URIs, c \in Contents : DiskModify(u, c)
    \/ AcceptConfigChange
    \/ CatalogBecomeReady
    \/ AcceptShutdown
    \/ \E m \in Methods, u \in URIs : EnqueueRequest(m, u)
    \/ \E l \in {0, 1} : CancelActiveRequest(l)
    \/ \E l \in {0, 1} : DispatchLane(l)
    \/ \E l \in {0, 1} : WorkerExecute(l)
    \/ \E l \in {0, 1} : FinishLane(l)
    \/ LaunchBG
    \/ \E u \in URIs : BGEmitURI(u)
    \/ BGFinish
    \/ Done

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Safety Invariants                                                       *)
(***************************************************************************)

(* 1. Every JSON-RPC request ID receives at most one response *)
Inv_SingleResponsePerRequest ==
    \A id \in 1..MaxReqID : responses[id].count <= 1

(* 2. Published diagnostics are monotonic in epoch, revision, and within-session version *)
Inv_DiagnosticVersionMonotonic ==
    \A u \in URIs :
        /\ lastDiag[u].epoch <= sEpoch
        /\ (sBuffers[u].opened /\ lastDiag[u].epoch >= sBuffers[u].openEpoch) =>
               (lastDiag[u].version <= sBuffers[u].version)
        /\ (sBuffers[u].opened /\ ~sBuffers[u].unavailable) =>
               (lastDiag[u].rev <= sBuffers[u].rev)

(* 3. No pendingAction survives buffer close or unavailable refusal *)
Inv_ClosedBufferHasNoPendingActions ==
    \A a \in sActions : sBuffers[a.uri].opened /\ ~sBuffers[a.uri].unavailable

(* 4. No stale or corrupted result/edit is ever delivered across:           *)
(*    - empty didChange version bump (Bug #1)                               *)
(*    - unavailable sibling buffer recovery (Bug #4a)                       *)
(*    - concurrent disk modification of unopened chart file (Bug #4b)       *)
(*    - oversized refusal / codeActionResolve version mismatch              *)
Inv_NoStaleDeliveredResult ==
    \A l \in {0, 1} :
        (lanes[l].running /\ laneW[l].phase = "Finished" /\ ~laneW[l].failed /\
         RequestCurrent(lanes[l].active) /\
         ((~laneW[l].hasEditCfg) \/ (rootEpoch = laneW[l].editRootEpoch)) /\
         ProofsValid(laneW[l].proofs) /\
         BuffersCurrent(laneW[l].bufDeps) /\
         DiskFilesCurrent(laneW[l].diskDeps) /\
         ~laneW[l].canceled /\ ~lanes[l].canceled)
        =>
        \A d \in laneW[l].readDeps :
            LET b == sBuffers[d.uri] IN
            CASE d.kind = "edit"    -> b.opened /\ ~b.unavailable /\ b.version = d.version /\ b.rev = d.rev /\ b.content = d.content
              [] d.kind = "buf"     -> b.opened /\ ~b.unavailable /\ b.version = d.version /\ b.rev = d.rev /\ b.content = d.content
              [] d.kind = "unavail" -> b.opened /\ b.unavailable /\ b.version = d.version /\ b.rev = d.rev
              [] d.kind = "disk"    -> ~b.opened /\ diskContent[d.uri] = d.content

=============================================================================
