------------------------- MODULE MC_ToolkitWorkspace -------------------------
(***************************************************************************)
(* Standalone model check for Layer 0 k8s-crd-toolkit/workspace contract.  *)
(* Mode="docs" exercises Documents; Mode="wq" exercises WorkQueue &        *)
(* Membership independently so exhaustive BFS avoids Cartesian blowup.     *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, ToolkitWorkspace

CONSTANTS URIs, Contents, MaxRev, MaxTickets, MaxExec

VARIABLES mode, docs, wq, mem, activeReads, activeWork

vars == <<mode, docs, wq, mem, activeReads, activeWork>>

Limits == [entries |-> 2, fileBytes |-> 2, openBytes |-> 3]
MaxOut == 2

Init ==
    /\ mode \in {"docs", "wq"}
    /\ docs = DocsInit(URIs)
    /\ wq = WQInit(URIs)
    /\ mem = MemInit
    /\ activeReads = {}
    /\ activeWork = {}

DoOpen(u, c, sz) ==
    /\ mode = "docs"
    /\ docs.nextRev < MaxRev
    /\ LET r == DocsOpen(docs, u, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, activeReads, activeWork>>

DoChange(u, c, sz) ==
    /\ mode = "docs"
    /\ docs.nextRev < MaxRev
    /\ docs.open[u].present
    /\ LET r == DocsChange(docs, u, docs.open[u].rev, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, activeReads, activeWork>>

DoClose(u) ==
    /\ mode = "docs"
    /\ LET r == DocsClose(docs, u) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, activeReads, activeWork>>

DoBeginRead(u) ==
    /\ mode = "docs"
    /\ docs.nextTicket < MaxTickets
    /\ LET r == DocsBeginRead(docs, u, Limits) IN
       /\ docs' = r.docs
       /\ activeReads' = IF r.ok THEN activeReads \cup {<<u, r.ticket>>} ELSE activeReads
       /\ UNCHANGED <<mode, wq, mem, activeWork>>

DoPublishRead(u, t, c, sz) ==
    /\ mode = "docs"
    /\ <<u, t>> \in activeReads
    /\ docs.nextRev < MaxRev
    /\ LET r == DocsPublishRead(docs, u, t, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ activeReads' = activeReads \ {<<u, t>>}
       /\ UNCHANGED <<mode, wq, mem, activeWork>>

DoDiscardRead(u, t) ==
    /\ mode = "docs"
    /\ <<u, t>> \in activeReads
    /\ LET r == DocsDiscardRead(docs, u, t) IN
       /\ docs' = r.docs
       /\ activeReads' = activeReads \ {<<u, t>>}
       /\ UNCHANGED <<mode, wq, mem, activeWork>>

DoInvalidate(u) ==
    /\ mode = "docs"
    /\ docs' = DocsInvalidate(docs, u)
    /\ UNCHANGED <<mode, wq, mem, activeReads, activeWork>>

DoWQPut(u, pri) ==
    /\ mode = "wq"
    /\ LET r == WQPut(wq, u, pri, MaxOut) IN
       /\ wq' = r.wq
       /\ UNCHANGED <<mode, docs, mem, activeReads, activeWork>>

DoWQPop(u) ==
    /\ mode = "wq"
    /\ wq.nextExec < MaxExec
    /\ u \in WQReadyURIs(wq)
    /\ LET r == WQPop(wq, u) IN
       /\ wq' = r.wq
       /\ activeWork' = activeWork \cup {r.ticket}
       /\ UNCHANGED <<mode, docs, mem, activeReads>>

DoWQComplete(t) ==
    /\ mode = "wq"
    /\ t \in activeWork
    /\ LET r == WQComplete(wq, t) IN
       /\ wq' = r.wq
       /\ activeWork' = activeWork \ {t}
       /\ UNCHANGED <<mode, docs, mem, activeReads>>

DoWQRemove(u) ==
    /\ mode = "wq"
    /\ wq' = WQRemove(wq, u)
    /\ UNCHANGED <<mode, docs, mem, activeReads, activeWork>>

Next ==
    \/ \E u \in URIs, c \in Contents, sz \in 1..2 : DoOpen(u, c, sz)
    \/ \E u \in URIs, c \in Contents, sz \in 1..2 : DoChange(u, c, sz)
    \/ \E u \in URIs : DoClose(u)
    \/ \E u \in URIs : DoBeginRead(u)
    \/ \E p \in activeReads, c \in Contents, sz \in 1..3 : DoPublishRead(p[1], p[2], c, sz)
    \/ \E p \in activeReads : DoDiscardRead(p[1], p[2])
    \/ \E u \in URIs : DoInvalidate(u)
    \/ \E u \in URIs, pri \in {PriCurrent, PriRelated, PriBackground} : DoWQPut(u, pri)
    \/ \E u \in URIs : DoWQPop(u)
    \/ \E t \in activeWork : DoWQComplete(t)
    \/ \E u \in URIs : DoWQRemove(u)

Spec == Init /\ [][Next]_vars

(* Contract safety invariants *)
Inv_OpenBytesExact ==
    LET SumOpen ==
        (IF docs.open["u1"].present THEN docs.open["u1"].size ELSE 0) +
        (IF docs.open["u2"].present THEN docs.open["u2"].size ELSE 0)
    IN docs.openBytes = SumOpen /\ docs.openBytes <= Limits.openBytes

Inv_OpenExcludesPendingRead ==
    \A u \in URIs : docs.open[u].present => docs.pendingRead[u] = 0

Inv_EntriesBounded ==
    DocsEntriesCount(docs) <= Limits.entries

Inv_WorkQueueSingleExecutionPerURI ==
    \A t1, t2 \in activeWork : (t1 # t2) => (t1.uri # t2.uri)

Inv_WorkQueueOutstandingBounded ==
    WQOutstandingCount(wq) <= MaxOut

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_MaxRev == 3
MC_MaxTickets == 3
MC_MaxExec == 3
=============================================================================
