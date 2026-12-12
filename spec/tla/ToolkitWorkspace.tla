-------------------------- MODULE ToolkitWorkspace --------------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit/workspace            *)
(* Aligned directly with upstream workspace/documents.go, workqueue.go,    *)
(* and membership.go (v0.0.1-alpha.7):                                     *)
(*   - Documents uses a single monotonic `serial` allocated in Open,       *)
(*     Change, and BeginRead; PublishRead reuses ticket.read as revision.  *)
(*   - WorkQueue models ready vs overflow lanes, readyCapacity displacement*)
(*     refill, retired running execution, and wake channel notification.   *)
(*   - Membership models monotonic scan pass reconciliation.               *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

NoSnap == [present |-> FALSE, rev |-> 0, content |-> 0, size |-> 0]
PriCurrent == 0
PriRelated == 1
PriBackground == 2
NoPri == 99

MinPri(a, b) == IF a <= b THEN a ELSE b

(***************************************************************************)
(* 1. Authoritative Input Store (workspace.Documents)                      *)
(***************************************************************************)
DocsInit(URIs) == [
    serial |-> 0,
    open |-> [u \in URIs |-> NoSnap],
    pendingRead |-> [u \in URIs |-> 0],
    openBytes |-> 0
]

DocsEntriesCount(docs) ==
    Cardinality({u \in DOMAIN docs.open : docs.open[u].present \/ docs.pendingRead[u] # 0})

DocsSnapshot(docs, uri) ==
    docs.open[uri]

DocsOpen(docs, uri, content, size, limits) ==
    IF docs.open[uri].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", snap |-> NoSnap, docs |-> docs]
    ELSE IF size > limits.fileBytes \/ docs.openBytes + size > limits.openBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", snap |-> NoSnap, docs |-> docs]
    ELSE IF docs.pendingRead[uri] = 0 /\ DocsEntriesCount(docs) >= limits.entries THEN
        [ok |-> FALSE, err |-> "ErrLimit", snap |-> NoSnap, docs |-> docs]
    ELSE
        LET next == docs.serial + 1
            snap == [present |-> TRUE, rev |-> next, content |-> content, size |-> size]
            nextDocs == [
                serial |-> next,
                open |-> [docs.open EXCEPT ![uri] = snap],
                pendingRead |-> [docs.pendingRead EXCEPT ![uri] = 0],
                openBytes |-> docs.openBytes + size
            ]
        IN [ok |-> TRUE, err |-> "", snap |-> snap, docs |-> nextDocs]

DocsChange(docs, uri, baseRev, content, size, limits) ==
    LET cur == docs.open[uri] IN
    IF ~cur.present \/ cur.rev # baseRev THEN
        [ok |-> FALSE, err |-> "ErrStale", snap |-> NoSnap, docs |-> docs]
    ELSE IF size > limits.fileBytes \/ (docs.openBytes - cur.size + size) > limits.openBytes THEN
        [ok |-> FALSE, err |-> "ErrLimit", snap |-> NoSnap, docs |-> docs]
    ELSE
        LET next == docs.serial + 1
            snap == [present |-> TRUE, rev |-> next, content |-> content, size |-> size]
            nextDocs == [
                serial |-> next,
                open |-> [docs.open EXCEPT ![uri] = snap],
                pendingRead |-> docs.pendingRead,
                openBytes |-> docs.openBytes - cur.size + size
            ]
        IN [ok |-> TRUE, err |-> "", snap |-> snap, docs |-> nextDocs]

DocsClose(docs, uri) ==
    LET cur == docs.open[uri]
        existed == cur.present
        nextDocs == [
            serial |-> docs.serial,
            open |-> [docs.open EXCEPT ![uri] = NoSnap],
            pendingRead |-> [docs.pendingRead EXCEPT ![uri] = 0],
            openBytes |-> IF existed THEN docs.openBytes - cur.size ELSE docs.openBytes
        ]
    IN [existed |-> existed, docs |-> nextDocs]

(* BeginRead allocates from the single `serial` counter (documents.go:128). *)
DocsBeginRead(docs, uri, limits) ==
    IF docs.open[uri].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", ticket |-> 0, docs |-> docs]
    ELSE IF docs.pendingRead[uri] = 0 /\ DocsEntriesCount(docs) >= limits.entries THEN
        [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, docs |-> docs]
    ELSE
        LET next == docs.serial + 1
            nextDocs == [
                serial |-> next,
                open |-> docs.open,
                pendingRead |-> [docs.pendingRead EXCEPT ![uri] = next],
                openBytes |-> docs.openBytes
            ]
        IN [ok |-> TRUE, err |-> "", ticket |-> next, docs |-> nextDocs]

(* PublishRead consumes a valid ticket unconditionally and publishes with   *)
(* revision = ticket (NO second serial allocation; documents.go:135-147).   *)
DocsPublishRead(docs, uri, ticket, content, size, limits) ==
    IF docs.open[uri].present \/ ticket = 0 \/ docs.pendingRead[uri] # ticket THEN
        [ok |-> FALSE, err |-> "ErrStale", snap |-> NoSnap, docs |-> docs]
    ELSE
        LET consumed == [docs EXCEPT !.pendingRead[uri] = 0] IN
        IF size > limits.fileBytes THEN
            [ok |-> FALSE, err |-> "ErrLimit", snap |-> NoSnap, docs |-> consumed]
        ELSE
            LET snap == [present |-> TRUE, rev |-> ticket, content |-> content, size |-> size]
            IN [ok |-> TRUE, err |-> "", snap |-> snap, docs |-> consumed]

DocsDiscardRead(docs, uri, ticket) ==
    IF ticket # 0 /\ docs.pendingRead[uri] = ticket THEN
        [released |-> TRUE, docs |-> [docs EXCEPT !.pendingRead[uri] = 0]]
    ELSE
        [released |-> FALSE, docs |-> docs]

DocsInvalidate(docs, uri) ==
    [docs EXCEPT !.pendingRead[uri] = 0]

(***************************************************************************)
(* 2. Bounded WorkQueue with Ready/Overflow Lanes, Retired Runs & Wake     *)
(***************************************************************************)
WQInit(URIs, readyCap) == [
    readyCap |-> readyCap,
    nextExec |-> 0,
    waiting |-> [u \in URIs |-> NoPri],
    inReady |-> {},
    inOverflow |-> {},
    running |-> [u \in URIs |-> 0],
    retired |-> [u \in URIs |-> FALSE],
    wake |-> FALSE
]

WQWaiting(wq, uri) == wq.waiting[uri] # NoPri
WQRunning(wq, uri) == wq.running[uri] # 0
WQPending(wq, uri) == WQWaiting(wq, uri) \/ WQRunning(wq, uri)

WQOutstandingCount(wq) ==
    Cardinality({u \in DOMAIN wq.waiting : WQPending(wq, u)})

WQLen(wq) == Cardinality(wq.inReady)
WQBacklog(wq) == Cardinality(wq.inOverflow)

(* Refill promotes highest-priority overflow items into ready (up to        *)
(* readyCap), displacing strictly lower-priority ready items back to        *)
(* overflow, and sets wake when ready is non-empty (workqueue.go:172-200).  *)
RECURSIVE WQRefillLoop(_, _, _, _)
WQRefillLoop(waitMap, rdy, ovf, cap) ==
    IF ovf = {} THEN [inReady |-> rdy, inOverflow |-> ovf]
    ELSE
        LET bestOvf == CHOOSE u \in ovf : \A v \in ovf : waitMap[u] <= waitMap[v]
            bestPri == waitMap[bestOvf]
        IN IF Cardinality(rdy) < cap THEN
               WQRefillLoop(waitMap, rdy \cup {bestOvf}, ovf \ {bestOvf}, cap)
           ELSE
               LET lowerReady == {d \in rdy : waitMap[d] > bestPri}
               IN IF lowerReady = {} THEN
                      [inReady |-> rdy, inOverflow |-> ovf]
                  ELSE
                      LET victim == CHOOSE d \in lowerReady : \A x \in lowerReady : waitMap[d] >= waitMap[x]
                      IN WQRefillLoop(waitMap, (rdy \ {victim}) \cup {bestOvf}, (ovf \ {bestOvf}) \cup {victim}, cap)

WQRefill(wq) ==
    LET res == WQRefillLoop(wq.waiting, wq.inReady, wq.inOverflow, wq.readyCap)
    IN [wq EXCEPT
            !.inReady = res.inReady,
            !.inOverflow = res.inOverflow,
            !.wake = wq.wake \/ (res.inReady # {})
       ]

(* Poppable URIs are all items in ready or overflow lanes (workqueue.go:78) *)
WQReadyURIs(wq) == wq.inReady \cup wq.inOverflow

WQPut(wq, uri, pri, maxOutstanding) ==
    IF ~WQPending(wq, uri) /\ WQOutstandingCount(wq) >= maxOutstanding THEN
        [ok |-> FALSE, err |-> "ErrLimit", wq |-> wq]
    ELSE IF WQWaiting(wq, uri) /\ pri >= wq.waiting[uri] THEN
        [ok |-> TRUE, err |-> "", wq |-> wq]
    ELSE
        LET rdy0 == wq.inReady \ {uri}
            ovf0 == wq.inOverflow \ {uri}
            ovf1 == IF wq.running[uri] = 0 THEN ovf0 \cup {uri} ELSE ovf0
            w1 == [wq EXCEPT !.waiting[uri] = pri, !.inReady = rdy0, !.inOverflow = ovf1]
        IN [ok |-> TRUE, err |-> "", wq |-> WQRefill(w1)]

WQPop(wq, uri) ==
    IF uri \notin WQReadyURIs(wq) THEN
        [ok |-> FALSE, ticket |-> [uri |-> uri, pri |-> NoPri, exec |-> 0], wq |-> wq]
    ELSE
        LET exec == wq.nextExec + 1
            pri == wq.waiting[uri]
            w1 == [wq EXCEPT
                    !.nextExec = exec,
                    !.waiting[uri] = NoPri,
                    !.inReady = wq.inReady \ {uri},
                    !.inOverflow = wq.inOverflow \ {uri},
                    !.running[uri] = exec,
                    !.retired[uri] = FALSE
                  ]
        IN [ok |-> TRUE, ticket |-> [uri |-> uri, pri |-> pri, exec |-> exec], wq |-> WQRefill(w1)]

WQComplete(wq, ticket) ==
    LET u == ticket.uri
        e == ticket.exec
    IN IF e = 0 \/ wq.running[u] # e THEN
        [active |-> FALSE, wq |-> wq]
    ELSE
        LET accepted == ~wq.retired[u]
            hasRerun == wq.waiting[u] # NoPri
            ovf1 == IF hasRerun THEN wq.inOverflow \cup {u} ELSE wq.inOverflow
            w1 == [wq EXCEPT
                    !.running[u] = 0,
                    !.retired[u] = FALSE,
                    !.inOverflow = ovf1
                  ]
        IN [active |-> accepted, wq |-> WQRefill(w1)]

WQRemove(wq, uri) ==
    LET w1 == [wq EXCEPT
                !.waiting[uri] = NoPri,
                !.inReady = wq.inReady \ {uri},
                !.inOverflow = wq.inOverflow \ {uri},
                !.retired[uri] = (wq.running[uri] # 0)
              ]
    IN WQRefill(w1)

WQConsumeWake(wq) == [wq EXCEPT !.wake = FALSE]

(***************************************************************************)
(* 3. Scan Pass Membership (workspace.Membership)                          *)
(***************************************************************************)
MemInit == [pass |-> 0, active |-> FALSE, finishedPass |-> 0, finishedComplete |-> FALSE]

MemStart(m) == [pass |-> m.pass + 1, active |-> TRUE, finishedPass |-> 0, finishedComplete |-> FALSE]

MemObserve(m) == m.pass

MemSeen(m, obs) == m.pass > 0 /\ obs = m.pass

MemFinish(m, scanPass, complete) ==
    IF m.active /\ scanPass = m.pass /\ scanPass > 0 THEN
        [m EXCEPT !.active = FALSE, !.finishedPass = scanPass, !.finishedComplete = complete]
    ELSE m

MemMissing(m, scanPass, obs) ==
    ~m.active /\ m.finishedComplete /\ scanPass > 0 /\ scanPass = m.pass /\ m.finishedPass = scanPass /\ obs # scanPass

=============================================================================
