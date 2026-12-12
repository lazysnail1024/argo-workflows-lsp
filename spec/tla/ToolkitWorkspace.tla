-------------------------- MODULE ToolkitWorkspace --------------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit/workspace            *)
(* Covers Documents, WorkQueue, and Membership from                        *)
(* contracts/toolkit-design-8.md (workspace section).                      *)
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
    nextRev |-> 0,
    nextTicket |-> 0,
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
        LET rev == docs.nextRev + 1
            snap == [present |-> TRUE, rev |-> rev, content |-> content, size |-> size]
            nextDocs == [
                nextRev |-> rev,
                nextTicket |-> docs.nextTicket,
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
        LET rev == docs.nextRev + 1
            snap == [present |-> TRUE, rev |-> rev, content |-> content, size |-> size]
            nextDocs == [
                nextRev |-> rev,
                nextTicket |-> docs.nextTicket,
                open |-> [docs.open EXCEPT ![uri] = snap],
                pendingRead |-> docs.pendingRead,
                openBytes |-> docs.openBytes - cur.size + size
            ]
        IN [ok |-> TRUE, err |-> "", snap |-> snap, docs |-> nextDocs]

DocsClose(docs, uri) ==
    LET cur == docs.open[uri]
        existed == cur.present
        nextDocs == [
            nextRev |-> docs.nextRev,
            nextTicket |-> docs.nextTicket,
            open |-> [docs.open EXCEPT ![uri] = NoSnap],
            pendingRead |-> [docs.pendingRead EXCEPT ![uri] = 0],
            openBytes |-> IF existed THEN docs.openBytes - cur.size ELSE docs.openBytes
        ]
    IN [existed |-> existed, docs |-> nextDocs]

DocsBeginRead(docs, uri, limits) ==
    IF docs.open[uri].present THEN
        [ok |-> FALSE, err |-> "ErrOverlay", ticket |-> 0, docs |-> docs]
    ELSE IF docs.pendingRead[uri] = 0 /\ DocsEntriesCount(docs) >= limits.entries THEN
        [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, docs |-> docs]
    ELSE
        LET ticket == docs.nextTicket + 1
            nextDocs == [
                nextRev |-> docs.nextRev,
                nextTicket |-> ticket,
                open |-> docs.open,
                pendingRead |-> [docs.pendingRead EXCEPT ![uri] = ticket],
                openBytes |-> docs.openBytes
            ]
        IN [ok |-> TRUE, err |-> "", ticket |-> ticket, docs |-> nextDocs]

(* PublishRead consumes a valid ticket even if FileBytes is exceeded, and *)
(* never retains closed-file text in openBytes.                           *)
DocsPublishRead(docs, uri, ticket, content, size, limits) ==
    IF docs.open[uri].present \/ ticket = 0 \/ docs.pendingRead[uri] # ticket THEN
        [ok |-> FALSE, err |-> "ErrStale", snap |-> NoSnap, docs |-> docs]
    ELSE
        LET consumed == [docs EXCEPT !.pendingRead[uri] = 0] IN
        IF size > limits.fileBytes THEN
            [ok |-> FALSE, err |-> "ErrLimit", snap |-> NoSnap, docs |-> consumed]
        ELSE
            LET rev == docs.nextRev + 1
                snap == [present |-> TRUE, rev |-> rev, content |-> content, size |-> size]
                nextDocs == [consumed EXCEPT !.nextRev = rev]
            IN [ok |-> TRUE, err |-> "", snap |-> snap, docs |-> nextDocs]

(* DiscardRead releases only a still-matching pending read; never clobbers a *)
(* newer worker's read or an open buffer.                                    *)
DocsDiscardRead(docs, uri, ticket) ==
    IF ticket # 0 /\ docs.pendingRead[uri] = ticket THEN
        [released |-> TRUE, docs |-> [docs EXCEPT !.pendingRead[uri] = 0]]
    ELSE
        [released |-> FALSE, docs |-> docs]

(* Invalidate revokes a pending disk read; an open buffer stays authoritative. *)
DocsInvalidate(docs, uri) ==
    [docs EXCEPT !.pendingRead[uri] = 0]

(***************************************************************************)
(* 2. Bounded WorkQueue with Running & Retired Execution Reservations      *)
(***************************************************************************)
WQInit(URIs) == [
    nextExec |-> 0,
    waiting |-> [u \in URIs |-> NoPri],
    running |-> [u \in URIs |-> 0],
    retired |-> [u \in URIs |-> {}],
    wake |-> FALSE
]

WQWaiting(wq, uri) == wq.waiting[uri] # NoPri
WQRunning(wq, uri) == wq.running[uri] # 0 \/ wq.retired[uri] # {}
WQPending(wq, uri) == WQWaiting(wq, uri) \/ WQRunning(wq, uri)

WQOutstandingCount(wq) ==
    Cardinality({u \in DOMAIN wq.waiting : WQPending(wq, u)})

(* Ready queue holds unstarted URIs that are not currently running/retired. *)
WQReadyURIs(wq) ==
    {u \in DOMAIN wq.waiting : wq.waiting[u] # NoPri /\ ~WQRunning(wq, u)}

WQPut(wq, uri, pri, maxOutstanding) ==
    IF ~WQPending(wq, uri) /\ WQOutstandingCount(wq) >= maxOutstanding THEN
        [ok |-> FALSE, err |-> "ErrLimit", wq |-> wq]
    ELSE
        LET nextPri == MinPri(wq.waiting[uri], pri)
            nextWQ == [wq EXCEPT !.waiting[uri] = nextPri, !.wake = TRUE]
        IN [ok |-> TRUE, err |-> "", wq |-> nextWQ]

(* Pop reserves a single active execution for uri; no second worker can pop *)
(* the same URI until Complete releases both active and retired executions. *)
WQPop(wq, uri) ==
    IF uri \notin WQReadyURIs(wq) THEN
        [ok |-> FALSE, ticket |-> [uri |-> uri, pri |-> NoPri, exec |-> 0], wq |-> wq]
    ELSE
        LET exec == wq.nextExec + 1
            pri == wq.waiting[uri]
            nextWQ == [
                nextExec |-> exec,
                waiting |-> [wq.waiting EXCEPT ![uri] = NoPri],
                running |-> [wq.running EXCEPT ![uri] = exec],
                retired |-> wq.retired,
                wake |-> wq.wake
            ]
        IN [ok |-> TRUE, ticket |-> [uri |-> uri, pri |-> pri, exec |-> exec], wq |-> nextWQ]

(* Complete releases the exact execution reservation and admits deferred reruns. *)
WQComplete(wq, ticket) ==
    LET u == ticket.uri
        e == ticket.exec
    IN IF e = 0 THEN
        [active |-> FALSE, wq |-> wq]
    ELSE IF wq.running[u] = e THEN
        LET hasRerun == wq.waiting[u] # NoPri
            nextWQ == [wq EXCEPT !.running[u] = 0, !.wake = wq.wake \/ hasRerun]
        IN [active |-> TRUE, wq |-> nextWQ]
    ELSE IF e \in wq.retired[u] THEN
        LET hasRerun == wq.waiting[u] # NoPri
            nextWQ == [wq EXCEPT !.retired[u] = @ \ {e}, !.wake = wq.wake \/ hasRerun]
        IN [active |-> FALSE, wq |-> nextWQ]
    ELSE
        [active |-> FALSE, wq |-> wq]

(* Remove discards unstarted notifications, but retires any active execution *)
(* so no second worker receives the URI until the retired worker exits.      *)
WQRemove(wq, uri) ==
    LET r == wq.running[uri] IN
    [wq EXCEPT
        !.waiting[uri] = NoPri,
        !.running[uri] = 0,
        !.retired[uri] = IF r # 0 THEN @ \cup {r} ELSE @
    ]

(***************************************************************************)
(* 3. Scan Pass Membership (workspace.Membership)                          *)
(***************************************************************************)
MemInit == [pass |-> 0, finishedPass |-> 0, finishedComplete |-> FALSE]

MemStart(m) == [pass |-> m.pass + 1, finishedPass |-> 0, finishedComplete |-> FALSE]

MemObserve(m) == m.pass

MemSeen(m, obs) == m.pass > 0 /\ obs = m.pass

MemFinish(m, scanPass, complete) ==
    IF scanPass = m.pass /\ scanPass > 0 THEN
        [m EXCEPT !.finishedPass = scanPass, !.finishedComplete = complete]
    ELSE m

MemMissing(m, scanPass, obs) ==
    m.finishedComplete /\ scanPass > 0 /\ scanPass = m.pass /\ m.finishedPass = scanPass /\ obs # scanPass

=============================================================================
