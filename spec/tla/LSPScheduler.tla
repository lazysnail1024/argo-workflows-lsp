---------------------------- MODULE LSPScheduler ----------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/lsp/scheduler.go +           *)
(* request fencing in handlers.go (helmQuery) and catalog.go               *)
(* (documentsForKeys).                                                     *)
(*                                                                         *)
(* Models:                                                                 *)
(*   - Main event loop (s.epoch, s.shutdown, s.buffers, s.pending,         *)
(*     cleared, due, lanes[0..1], bgRun)                                   *)
(*   - Asymmetric requestCurrent(q) for readOnly vs edit methods           *)
(*   - Cloned worker buffers (st.buffers = maps.Clone(s.buffers))          *)
(*   - Catalog proof validation (validLocked) & checkEditConfiguration     *)
(*   - Streaming background diagnostic publication & catalog.events drain  *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"}
    Contents,       \* e.g. {1, 2}
    MaxEpoch,       \* Bound on s.epoch
    MaxReqID,       \* Bound on total requests
    MaxLaneQueue    \* Bound on per-lane queue length (8 in Go, scaled to 2)

VARIABLES
    \* Main coordinator state (scheduler.go)
    sEpoch,
    sShutdown,
    sBuffers,       \* [URIs -> [opened, rev, version, content]]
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

vars == <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
          rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
          catAwaiting, catPubs, lanes, laneW, bgRun, bgW,
          nextReqID, responses, lastDiag>>

NoURI == "NONE_URI"
Methods == {"hover", "definition", "helmDefinition", "rename"}

ReadOnlyMethod(m) == m \in {"hover", "definition", "helmDefinition"}
LaneFor(m) == IF m = "hover" THEN 0 ELSE 1

EmptyBuf == [opened |-> FALSE, rev |-> 0, version |-> 0, content |-> 0]
NoReq == [
    id |-> 0, method |-> "", epoch |-> 0,
    readOnly |-> FALSE, uri |-> NoURI, opened |-> FALSE,
    rev |-> 0, version |-> 0, rootInputEpoch |-> 0
]

IdleLaneWorker == [
    phase |-> "Idle",       \* "Idle" | "Running" | "Finished"
    req |-> NoReq,
    epoch |-> 0,
    snapBufs |-> [u \in URIs |-> EmptyBuf],
    proofs |-> {},          \* Set of [uri, stamp, hash, rootEpoch]
    bufDeps |-> {},         \* Set of [uri, opened, rev] recorded when reading cloned s.buffers
    readDeps |-> {},        \* Actual [uri, content, rev] pairs used to compute reply
    hasEditCfg |-> FALSE,
    editRootEpoch |-> 0,
    canceled |-> FALSE
]

IdleBGWorker == [
    phase |-> "Idle",       \* "Idle" | "Running" | "Finishing"
    epoch |-> 0,
    snapBufs |-> [u \in URIs |-> EmptyBuf],
    todo |-> {},
    canceled |-> FALSE
]

(* Exact mirror of scheduler.go:58-70 requestCurrent(q) *)
RequestCurrent(q) ==
    IF sShutdown \/ (~q.readOnly /\ q.epoch # sEpoch) THEN FALSE
    ELSE IF ~q.readOnly THEN TRUE
    ELSE
        LET b == sBuffers[q.uri] IN
        /\ b.opened = q.opened
        /\ (~q.opened \/ (b.rev = q.rev /\ b.version = q.version))
        /\ rootInputEpoch = q.rootInputEpoch

(* Exact mirror of catalog.go:1082-1100 validLocked(proofs) *)
ProofsValid(proofs) ==
    \A p \in proofs :
        /\ rootEpoch = p.rootEpoch
        /\ catStamp[p.uri] = p.stamp
        /\ catHash[p.uri] = p.hash

(* Buffer dependency fence: every cloned s.buffers[u] read must still match *)
BuffersCurrent(bufDeps) ==
    \A d \in bufDeps :
        /\ sBuffers[d.uri].opened = d.opened
        /\ (~d.opened \/ sBuffers[d.uri].rev = d.rev)

(* Helper: cancel active lane if not already canceled (scheduler.go:181-193) *)
CancelLaneState(l, code) ==
    IF ~l.running \/ l.canceled THEN [lane |-> l, emit |-> FALSE, reqID |-> 0]
    ELSE [lane |-> [l EXCEPT !.canceled = TRUE], emit |-> TRUE, reqID |-> l.active.id]

AppendResp(resps, id, kind, code, deps) ==
    IF id = 0 THEN resps
    ELSE [resps EXCEPT ![id] = [count |-> @.count + 1, lastKind |-> kind, lastCode |-> code]]

Init ==
    /\ sEpoch = 1
    /\ sShutdown = FALSE
    /\ sBuffers = [u \in URIs |-> [opened |-> TRUE, rev |-> 1, version |-> 1, content |-> 1]]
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
    /\ lastDiag = [u \in URIs |-> [version |-> 0, content |-> 0, local |-> FALSE]]

(***************************************************************************)
(* 1. Incoming Editor Mutation Events (didChange / didClose / config)      *)
(***************************************************************************)

(* scheduler.go:412-435 + handlers.go:931-988 textDocument/didChange *)
AcceptChange(u, c) ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ sBuffers[u].opened
    /\ sBuffers[u].content # c
    /\ LET nextEp == sEpoch + 1
           nextBuf == [sBuffers[u] EXCEPT !.rev = @ + 1, !.version = @ + 1, !.content = c]
           nextBufs == [sBuffers EXCEPT ![u] = nextBuf]
           nextStamp == [catStamp EXCEPT ![u] = @ + 1]
           nextHash == [catHash EXCEPT ![u] = c]
           (* abort(-32801, ..., false) checks requestCurrent against NEW state *)
           reqCurr(q) ==
               IF ~q.readOnly /\ q.epoch # nextEp THEN FALSE
               ELSE IF ~q.readOnly THEN TRUE
               ELSE
                   LET b == nextBufs[q.uri] IN
                   /\ b.opened = q.opened
                   /\ (~q.opened \/ (b.rev = q.rev /\ b.version = q.version))
                   /\ rootInputEpoch = q.rootInputEpoch
           c0 == IF lanes[0].running /\ ~reqCurr(lanes[0].active) /\ ~lanes[0].canceled
                 THEN [lane |-> [lanes[0] EXCEPT !.canceled = TRUE], wCancel |-> TRUE, id |-> lanes[0].active.id]
                 ELSE [lane |-> lanes[0], wCancel |-> (lanes[0].running /\ ~reqCurr(lanes[0].active)), id |-> 0]
           c1 == IF lanes[1].running /\ ~reqCurr(lanes[1].active) /\ ~lanes[1].canceled
                 THEN [lane |-> [lanes[1] EXCEPT !.canceled = TRUE], wCancel |-> TRUE, id |-> lanes[1].active.id]
                 ELSE [lane |-> lanes[1], wCancel |-> (lanes[1].running /\ ~reqCurr(lanes[1].active)), id |-> 0]
           r1 == AppendResp(responses, c0.id, "error", -32801, {})
           r2 == AppendResp(r1, c1.id, "error", -32801, {})
       IN /\ sEpoch' = nextEp
          /\ sBuffers' = nextBufs
          /\ catStamp' = nextStamp
          /\ catHash' = nextHash
          /\ cleared' = {}
          /\ sPending' = sPending \cup {u}
          /\ due' = TRUE
          /\ lanes' = [i \in {0, 1} |-> IF i = 0 THEN c0.lane ELSE c1.lane]
          /\ laneW' = [i \in {0, 1} |->
                IF i = 0 /\ c0.wCancel THEN [laneW[0] EXCEPT !.canceled = TRUE]
                ELSE IF i = 1 /\ c1.wCancel THEN [laneW[1] EXCEPT !.canceled = TRUE]
                ELSE laneW[i]
             ]
          /\ bgW' = IF bgRun THEN [bgW EXCEPT !.canceled = TRUE] ELSE bgW
          /\ responses' = r2
          /\ UNCHANGED <<sShutdown, rootEpoch, rootInputEpoch, rootReady,
                         catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(* Config change toggles rootReady and bumps rootEpoch + rootInputEpoch *)
AcceptConfigChange ==
    /\ ~sShutdown
    /\ sEpoch < MaxEpoch
    /\ LET nextEp == sEpoch + 1
           nextRootEp == rootEpoch + 1
           nextRootInEp == rootInputEpoch + 1
           (* abort(-32801, ..., false) invalidates ALL active lanes since rootInputEpoch changed *)
           c0 == CancelLaneState(lanes[0], -32801)
           c1 == CancelLaneState(lanes[1], -32801)
           r1 == AppendResp(responses, c0.reqID, "error", -32801, {})
           r2 == AppendResp(r1, c1.reqID, "error", -32801, {})
       IN /\ sEpoch' = nextEp
          /\ rootEpoch' = nextRootEp
          /\ rootInputEpoch' = nextRootInEp
          /\ rootReady' = ~rootReady
          /\ cleared' = {}
          /\ sPending' = {u \in URIs : sBuffers[u].opened}
          /\ due' = TRUE
          /\ lanes' = [i \in {0, 1} |-> IF i = 0 THEN c0.lane ELSE c1.lane]
          /\ laneW' = [i \in {0, 1} |-> IF lanes[i].running THEN [laneW[i] EXCEPT !.canceled = TRUE] ELSE laneW[i]]
          /\ bgW' = IF bgRun THEN [bgW EXCEPT !.canceled = TRUE] ELSE bgW
          /\ responses' = r2
          /\ UNCHANGED <<sShutdown, sBuffers, catStamp, catHash, catAwaiting,
                         catPubs, bgRun, nextReqID, lastDiag>>

(* scheduler.go:402-411 shutdown *)
AcceptShutdown ==
    /\ ~sShutdown
    /\ LET c0 == CancelLaneState(lanes[0], -32800)
           c1 == CancelLaneState(lanes[1], -32800)
           r1 == AppendResp(responses, c0.reqID, "error", -32800, {})
           r2 == AppendResp(r1, c1.reqID, "error", -32800, {})
           \* Also fail every queued request in both lanes with -32800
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
          /\ UNCHANGED <<sEpoch, sBuffers, cleared, rootEpoch, rootInputEpoch,
                         rootReady, catStamp, catHash, catAwaiting, catPubs, bgRun, nextReqID, lastDiag>>

(***************************************************************************)
(* 2. Request Enqueue, Cancel, Dispatch, Execution & Delivery              *)
(***************************************************************************)

(* scheduler.go:390-401 enqueue request into lane[0] or lane[1] *)
EnqueueRequest(m, u) ==
    /\ nextReqID <= MaxReqID
    /\ LET id == nextReqID
           l == LaneFor(m)
           ro == ReadOnlyMethod(m)
           b == sBuffers[u]
           q == [
               id |-> id, method |-> m, epoch |-> sEpoch,
               readOnly |-> ro, uri |-> u, opened |-> b.opened,
               rev |-> b.rev, version |-> b.version, rootInputEpoch |-> rootInputEpoch
           ]
       IN /\ nextReqID' = id + 1
          /\ IF sShutdown \/ Len(lanes[l].queue) >= MaxLaneQueue THEN
                 LET code == IF sShutdown THEN -32600 ELSE -32803
                 IN /\ responses' = AppendResp(responses, id, "error", code, {})
                    /\ UNCHANGED lanes
             ELSE
                 /\ lanes' = [lanes EXCEPT ![l].queue = Append(@, q)]
                 /\ UNCHANGED responses
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, laneW, bgRun, bgW, lastDiag>>

(* scheduler.go:371-387 $/cancelRequest on active lane *)
CancelActiveRequest(l) ==
    /\ lanes[l].running
    /\ ~lanes[l].canceled
    /\ LET c == CancelLaneState(lanes[l], -32800)
       IN /\ lanes' = [lanes EXCEPT ![l] = c.lane]
          /\ laneW' = [laneW EXCEPT ![l].canceled = TRUE]
          /\ responses' = AppendResp(responses, c.reqID, "error", -32800, {})
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

(* scheduler.go:336-347 dispatch head of lane queue *)
DispatchLane(l) ==
    /\ ~sShutdown
    /\ ~lanes[l].running
    /\ Len(lanes[l].queue) > 0
    /\ LET q == Head(lanes[l].queue)
           rest == Tail(lanes[l].queue)
       IN IF ~RequestCurrent(q) THEN
              /\ lanes' = [lanes EXCEPT ![l].queue = rest]
              /\ responses' = AppendResp(responses, q.id, "error", -32801, {})
              /\ UNCHANGED laneW
          ELSE
              /\ lanes' = [lanes EXCEPT ![l].queue = rest, ![l].running = TRUE, ![l].canceled = FALSE, ![l].active = q]
              /\ laneW' = [laneW EXCEPT ![l] = [
                    phase |-> "Running",
                    req |-> q,
                    epoch |-> sEpoch,
                    snapBufs |-> sBuffers,
                    proofs |-> {},
                    bufDeps |-> {},
                    readDeps |-> {},
                    hasEditCfg |-> FALSE,
                    editRootEpoch |-> 0,
                    canceled |-> FALSE
                 ]]
              /\ UNCHANGED responses
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
                   rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

(* Worker executes hover / definition / helmDefinition / rename *)
(* Mirrors handlers.go:494-499 (helmQuery) & catalog.go:1071-1077 (!rootReady fallback) *)
WorkerExecute(l) ==
    /\ laneW[l].phase = "Running"
    /\ LET w == laneW[l]
           u == w.req.uri
           m == w.req.method
           otherSet == URIs \ {u}
           other == CHOOSE x \in otherSet : TRUE
           bufU == w.snapBufs[u]
           bufO == w.snapBufs[other]
       IN IF m = "hover" THEN
              laneW' = [laneW EXCEPT ![l].phase = "Finished",
                        ![l].readDeps = {[uri |-> u, content |-> bufU.content, rev |-> bufU.rev]}]
          ELSE IF m = "definition" THEN
              IF rootReady THEN
                  (* Proved catalog read of other file *)
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].proofs = {[uri |-> other, stamp |-> catStamp[other], hash |-> catHash[other], rootEpoch |-> rootEpoch]},
                            ![l].readDeps = {[uri |-> u, content |-> bufU.content, rev |-> bufU.rev],
                                             [uri |-> other, content |-> catHash[other], rev |-> sBuffers[other].rev]}]
              ELSE
                  (* catalog.go:1071-1077: !rootReady fallback records bufDeps for cloned buffers[other] *)
                  laneW' = [laneW EXCEPT ![l].phase = "Finished",
                            ![l].proofs = {},
                            ![l].bufDeps = {[uri |-> other, opened |-> bufO.opened, rev |-> bufO.rev]},
                            ![l].readDeps = {[uri |-> u, content |-> bufU.content, rev |-> bufU.rev],
                                             [uri |-> other, content |-> bufO.content, rev |-> bufO.rev]}]
          ELSE IF m = "helmDefinition" THEN
              (* handlers.go:494-499: helmQuery records bufDeps for cloned s.buffers[other] *)
              laneW' = [laneW EXCEPT ![l].phase = "Finished",
                        ![l].proofs = {},
                        ![l].bufDeps = {[uri |-> other, opened |-> bufO.opened, rev |-> bufO.rev]},
                        ![l].readDeps = {[uri |-> u, content |-> bufU.content, rev |-> bufU.rev],
                                         [uri |-> other, content |-> bufO.content, rev |-> bufO.rev]}]
          ELSE
              (* m = "rename": edit method with editConfiguration check *)
              laneW' = [laneW EXCEPT ![l].phase = "Finished",
                        ![l].hasEditCfg = TRUE,
                        ![l].editRootEpoch = rootEpoch,
                        ![l].proofs = {[uri |-> u, stamp |-> catStamp[u], hash |-> catHash[u], rootEpoch |-> rootEpoch]},
                        ![l].readDeps = {[uri |-> u, content |-> bufU.content, rev |-> bufU.rev]}]
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
                   rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, lanes, bgRun, bgW, nextReqID, responses, lastDiag>>

(* scheduler.go:461-534 workerResult delivery & stale/cancel fallback *)
FinishLane(l) ==
    /\ lanes[l].running
    /\ laneW[l].phase = "Finished"
    /\ LET w == laneW[l]
           cur == RequestCurrent(lanes[l].active)
           editOK == (~w.hasEditCfg) \/ (rootEpoch = w.editRootEpoch)
           valid == editOK /\ ProofsValid(w.proofs) /\ BuffersCurrent(w.bufDeps)
           deliver == cur /\ valid /\ ~w.canceled /\ ~lanes[l].canceled
           nextResps ==
               IF deliver THEN
                   AppendResp(responses, lanes[l].active.id, "result", 0, w.readDeps)
               ELSE IF ~lanes[l].canceled THEN
                   LET code == IF (~cur \/ ~valid) THEN -32801 ELSE -32800
                   IN AppendResp(responses, lanes[l].active.id, "error", code, {})
               ELSE responses
       IN /\ lanes' = [lanes EXCEPT ![l].running = FALSE, ![l].active = NoReq]
          /\ laneW' = [laneW EXCEPT ![l] = IdleLaneWorker]
          /\ responses' = nextResps
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared, due,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catAwaiting, catPubs, bgRun, bgW, nextReqID, lastDiag>>

(***************************************************************************)
(* 3. Background Diagnostic Publication Loop (scheduler.go:348-352,440-460)*)
(***************************************************************************)

LaunchBG ==
    /\ ~sShutdown
    /\ ~bgRun
    /\ sPending # {}
    /\ due
    /\ bgRun' = TRUE
    /\ due' = FALSE
    /\ bgW' = [phase |-> "Running", epoch |-> sEpoch, snapBufs |-> sBuffers, todo |-> sPending, canceled |-> FALSE]
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared,
                   rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, lanes, laneW, nextReqID, responses, lastDiag>>

BGEmitURI(u) ==
    /\ bgRun
    /\ bgW.phase = "Running"
    /\ u \in bgW.todo
    /\ LET localPub == ~rootReady
           accept == (~sShutdown) /\ (bgW.epoch = sEpoch)
           keep == accept /\ localPub /\ rootReady
           nextPending == IF accept /\ ~keep THEN sPending \ {u} ELSE sPending
           nextAwait == IF accept THEN [catAwaiting EXCEPT ![u] = localPub /\ ~rootReady] ELSE catAwaiting
           nextDiag == IF accept
                       THEN [lastDiag EXCEPT ![u] = [version |-> bgW.snapBufs[u].version, content |-> bgW.snapBufs[u].content, local |-> localPub]]
                       ELSE lastDiag
           rem == bgW.todo \ {u}
       IN /\ sPending' = nextPending
          /\ catAwaiting' = nextAwait
          /\ lastDiag' = nextDiag
          /\ bgW' = [bgW EXCEPT !.todo = rem, !.phase = IF rem = {} THEN "Finishing" ELSE "Running"]
          /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, cleared, due,
                         rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                         catPubs, lanes, laneW, bgRun, nextReqID, responses>>

BGFinish ==
    /\ bgRun
    /\ bgW.phase = "Finishing"
    /\ bgRun' = FALSE
    /\ bgW' = IdleBGWorker
    /\ due' = IF ~sShutdown /\ sPending # {} /\ ~due THEN TRUE ELSE due
    /\ UNCHANGED <<sEpoch, sShutdown, sBuffers, sPending, cleared,
                   rootEpoch, rootInputEpoch, rootReady, catStamp, catHash,
                   catAwaiting, catPubs, lanes, laneW, nextReqID, responses, lastDiag>>

Next ==
    \/ \E u \in URIs, c \in Contents : AcceptChange(u, c)
    \/ AcceptConfigChange
    \/ AcceptShutdown
    \/ \E m \in Methods, u \in URIs : EnqueueRequest(m, u)
    \/ \E l \in {0, 1} : CancelActiveRequest(l)
    \/ \E l \in {0, 1} : DispatchLane(l)
    \/ \E l \in {0, 1} : WorkerExecute(l)
    \/ \E l \in {0, 1} : FinishLane(l)
    \/ LaunchBG
    \/ \E u \in URIs : BGEmitURI(u)
    \/ BGFinish

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Safety Invariants                                                       *)
(***************************************************************************)

(* 1. Every JSON-RPC request ID receives at most one response *)
Inv_SingleResponsePerRequest ==
    \A id \in 1..MaxReqID : responses[id].count <= 1

(* 1b. Last published diagnostic never has a version newer than current buffer *)
Inv_DiagnosticVersionMonotonic ==
    \A u \in URIs : lastDiag[u].version <= sBuffers[u].version

(* 2. No response delivered with content/rev older than current accepted buffer *)
(*    AT THE MOMENT OF DELIVERY!                                             *)
(*    We check this on every result entry: if a request result was computed  *)
(*    from a dependency [uri, content, rev], the server must not have        *)
(*    delivered it after a newer edit to that dependency was already active! *)
(*    (Checked directly at delivery by verifying no delivered result has     *)
(*     stale deps; wait - after delivery later edits can occur, so we track  *)
(*     staleDelivery directly via an action-checked invariant variable OR    *)
(*     check that FinishLane only delivers current deps!)                    *)
Inv_NoStaleDeliveredResult ==
    (* Note: we check stale delivery on every step via a history-free witness: *)
    (* For any currently Finished lane that WOULD be delivered (cur & valid &  *)
    (* !canceled), every dependency in laneW[l].readDeps MUST match sBuffers!  *)
    \A l \in {0, 1} :
        (lanes[l].running /\ laneW[l].phase = "Finished" /\
         RequestCurrent(lanes[l].active) /\
         ((~laneW[l].hasEditCfg) \/ (rootEpoch = laneW[l].editRootEpoch)) /\
         ProofsValid(laneW[l].proofs) /\
         BuffersCurrent(laneW[l].bufDeps) /\
         ~laneW[l].canceled /\ ~lanes[l].canceled)
        =>
        \A d \in laneW[l].readDeps :
            sBuffers[d.uri].opened /\ sBuffers[d.uri].rev = d.rev /\ sBuffers[d.uri].content = d.content

=============================================================================
