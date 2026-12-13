------------------------- MODULE MC_ToolkitWorkspace -------------------------
(***************************************************************************)
(* Standalone model check for Layer 0 k8s-crd-toolkit/workspace contract.  *)
(* Mode="docs" exercises Documents (single serial, PublishRead ticket rev);*)
(* Mode="wq" exercises WorkQueue (ready/overflow lanes, refill, wake);     *)
(* Mode="mem" exercises Membership (scan pass start/observe/finish).       *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, ToolkitWorkspace

CONSTANTS URIs, Contents, MaxSerial, MaxExec, MaxPasses

VARIABLES mode, docs, wq, mem, obsMap, startedPasses, activeReads, activeWork

vars == <<mode, docs, wq, mem, obsMap, startedPasses, activeReads, activeWork>>

Limits == [entries |-> 2, fileBytes |-> 2, openBytes |-> 3]
ReadyCap == 1
MaxOut == 2

Init ==
    /\ mode \in {"docs", "wq", "mem"}
    /\ docs = DocsInit(URIs)
    /\ wq = WQInit(URIs, ReadyCap)
    /\ mem = MemInit
    /\ obsMap = [u \in URIs |-> 0]
    /\ startedPasses = {}
    /\ activeReads = {}
    /\ activeWork = {}

(* --- Mode "docs": workspace.Documents --- *)
DoOpen(u, c, sz) ==
    /\ mode = "docs"
    /\ docs.serial < MaxSerial
    /\ LET r == DocsOpen(docs, u, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeReads, activeWork>>

DoChange(u, c, sz) ==
    /\ mode = "docs"
    /\ docs.serial < MaxSerial
    /\ docs.open[u].present
    /\ LET r == DocsChange(docs, u, docs.open[u].rev, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeReads, activeWork>>

DoClose(u) ==
    /\ mode = "docs"
    /\ LET r == DocsClose(docs, u) IN
       /\ docs' = r.docs
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeReads, activeWork>>

DoBeginRead(u) ==
    /\ mode = "docs"
    /\ docs.serial < MaxSerial
    /\ LET r == DocsBeginRead(docs, u, Limits) IN
       /\ docs' = r.docs
       /\ activeReads' = IF r.ok THEN activeReads \cup {<<u, r.ticket>>} ELSE activeReads
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeWork>>

DoPublishRead(u, t, c, sz) ==
    /\ mode = "docs"
    /\ <<u, t>> \in activeReads
    /\ LET r == DocsPublishRead(docs, u, t, c, sz, Limits) IN
       /\ docs' = r.docs
       /\ activeReads' = activeReads \ {<<u, t>>}
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeWork>>

DoDiscardRead(u, t) ==
    /\ mode = "docs"
    /\ <<u, t>> \in activeReads
    /\ LET r == DocsDiscardRead(docs, u, t) IN
       /\ docs' = r.docs
       /\ activeReads' = activeReads \ {<<u, t>>}
       /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeWork>>

DoInvalidate(u) ==
    /\ mode = "docs"
    /\ docs' = DocsInvalidate(docs, u)
    /\ UNCHANGED <<mode, wq, mem, obsMap, startedPasses, activeReads, activeWork>>

(* --- Mode "wq": workspace.WorkQueue --- *)
DoWQPut(u, pri) ==
    /\ mode = "wq"
    /\ LET r == WQPut(wq, u, pri, MaxOut) IN
       /\ wq' = r.wq
       /\ UNCHANGED <<mode, docs, mem, obsMap, startedPasses, activeReads, activeWork>>

DoWQPop(u) ==
    /\ mode = "wq"
    /\ wq.nextExec < MaxExec
    /\ u \in WQReadyURIs(wq)
    /\ LET r == WQPop(wq, u) IN
       /\ wq' = r.wq
       /\ activeWork' = activeWork \cup {r.ticket}
       /\ UNCHANGED <<mode, docs, mem, obsMap, startedPasses, activeReads>>

DoWQComplete(t) ==
    /\ mode = "wq"
    /\ t \in activeWork
    /\ LET r == WQComplete(wq, t) IN
       /\ wq' = r.wq
       /\ activeWork' = activeWork \ {t}
       /\ UNCHANGED <<mode, docs, mem, obsMap, startedPasses, activeReads>>

DoWQRemove(u) ==
    /\ mode = "wq"
    /\ wq' = WQRemove(wq, u)
    /\ UNCHANGED <<mode, docs, mem, obsMap, startedPasses, activeReads, activeWork>>

DoWQConsumeWake ==
    /\ mode = "wq"
    /\ wq.wake
    /\ wq' = WQConsumeWake(wq)
    /\ UNCHANGED <<mode, docs, mem, obsMap, startedPasses, activeReads, activeWork>>

(* --- Mode "mem": workspace.Membership --- *)
DoMemStart ==
    /\ mode = "mem"
    /\ mem.pass < MaxPasses
    /\ LET next == MemStart(mem) IN
       /\ mem' = next
       /\ startedPasses' = startedPasses \cup {next.pass}
       /\ UNCHANGED <<mode, docs, wq, obsMap, activeReads, activeWork>>

DoMemObserve(u) ==
    /\ mode = "mem"
    /\ mem.pass > 0
    /\ obsMap' = [obsMap EXCEPT ![u] = MemObserve(mem)]
    /\ UNCHANGED <<mode, docs, wq, mem, startedPasses, activeReads, activeWork>>

DoMemFinish(p, comp) ==
    /\ mode = "mem"
    /\ p \in startedPasses
    /\ mem' = MemFinish(mem, p, comp)
    /\ UNCHANGED <<mode, docs, wq, obsMap, startedPasses, activeReads, activeWork>>

Done ==
    /\ \/ (mode = "docs" /\ docs.serial >= MaxSerial /\ activeReads = {})
       \/ (mode = "wq" /\ wq.nextExec >= MaxExec /\ activeWork = {})
       \/ (mode = "mem" /\ mem.pass >= MaxPasses)
    /\ UNCHANGED vars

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
    \/ DoWQConsumeWake
    \/ DoMemStart
    \/ \E u \in URIs : DoMemObserve(u)
    \/ \E p \in startedPasses, comp \in BOOLEAN : DoMemFinish(p, comp)
    \/ Done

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

Inv_SerialMonotonic ==
    \A u \in URIs :
        /\ docs.open[u].rev <= docs.serial
        /\ docs.pendingRead[u] <= docs.serial

Inv_WorkQueueSingleExecutionPerURI ==
    \A t1, t2 \in activeWork : (t1 # t2) => (t1.uri # t2.uri)

Inv_WorkQueueOutstandingBounded ==
    WQOutstandingCount(wq) <= MaxOut

Inv_WorkQueueLanesConsistent ==
    /\ wq.inReady \cap wq.inOverflow = {}
    /\ WQLen(wq) <= ReadyCap
    /\ \A u \in wq.inReady \cup wq.inOverflow : WQWaiting(wq, u) /\ ~WQRunning(wq, u)
    /\ \A u \in URIs : (WQWaiting(wq, u) /\ ~WQRunning(wq, u)) => (u \in wq.inReady \/ u \in wq.inOverflow)
    \* Priority dominance: no overflow item has strictly higher priority (smaller number) than any ready item.
    /\ \A r \in wq.inReady, o \in wq.inOverflow : wq.waiting[r] <= wq.waiting[o]

Inv_MembershipSafe ==
    /\ mem.finishedPass <= mem.pass
    /\ mem.active => (mem.finishedPass = 0 /\ ~mem.finishedComplete)
    /\ (~mem.finishedComplete) =>
           \A p \in startedPasses, u \in URIs : ~MemMissing(mem, p, obsMap[u])
    /\ \A u \in URIs :
           (mem.pass > 0 /\ MemSeen(mem, obsMap[u])) => ~MemMissing(mem, mem.pass, obsMap[u])
    /\ \A p \in startedPasses :
           (p < mem.pass) => \A u \in URIs : ~MemMissing(mem, p, obsMap[u])

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_MaxSerial == 3
MC_MaxExec == 3
MC_MaxPasses == 3
=============================================================================
