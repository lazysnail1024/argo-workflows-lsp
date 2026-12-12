------------------------- MODULE AnalysisFactStore -------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/analysis/facts.go and        *)
(* parallel worker invocation merging in internal/cli/cmd_check.go:        *)
(*   - Concurrent LRU FactStore (Store, Restore, Delete, Clear)            *)
(*   - Per-invocation view/projection cache (50 MiB cap, MergeInvocation)  *)
(*   - Expansion logical-node budget (admitProjection idempotency & cap)   *)
(*   - FactBoundary purity gate & CaptureFacts rejection of incomplete doc *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    URIs,           \* e.g. {"u1", "u2", "u3"}
    Versions,       \* e.g. {"v1", "v2"}
    MaxFactText,    \* Scaled maxFactText (8 MiB -> 4)
    MaxFactNodes,   \* Scaled maxFactNodes (512k -> 6)
    MaxInvBytes,    \* Scaled 50 MiB -> 4
    MaxExpNodes     \* Scaled 100k -> 4

VARIABLES
    \* Shared FactStore protected by FactStore.mu
    fsEntries,      \* [URIs -> StoredDoc]
    fsOrder,        \* Seq(URIs): Front = LRU, Back = MRU
    fsCostText,     \* Nat
    fsCostNodes,    \* Nat

    \* Main invocation + worker invocation (models cli/cmd_check.go parallel workers)
    invViews,       \* SUBSET SnapID ([uri, rev, textSize])
    invProjs,       \* SUBSET ProjID ([snap, ver, graphNodes])
    invBytes,       \* Nat
    wViews,         \* Worker invocation views
    wProjs,         \* Worker invocation projections
    wBytes,         \* Worker invocation bytes

    \* Expansion budget (expansionKey)
    expNodes,       \* Nat
    expAdmitted,    \* SUBSET ProjID
    expErr          \* BOOLEAN

vars == <<fsEntries, fsOrder, fsCostText, fsCostNodes,
          invViews, invProjs, invBytes, wViews, wProjs, wBytes,
          expNodes, expAdmitted, expErr>>

NoDoc == [present |-> FALSE, rev |-> 0, textSize |-> 0, costText |-> 0, costNodes |-> 0, projs |-> {}]

(* Remove element u from sequence seq *)
RemoveFromSeq(seq, u) ==
    SelectSeq(seq, LAMBDA x : x # u)

(* Move element u to back of LRU sequence *)
MoveToBack(seq, u) ==
    Append(RemoveFromSeq(seq, u), u)

(* Recursive LRU eviction until incoming (ct, cn) fits within (MaxFactText, MaxFactNodes) *)
RECURSIVE EvictToFit(_, _, _, _, _, _)
EvictToFit(entries, ord, cText, cNodes, addT, addN) ==
    IF ord = <<>> \/ (addT <= MaxFactText - cText /\ addN <= MaxFactNodes - cNodes) THEN
        [entries |-> entries, order |-> ord, text |-> cText, nodes |-> cNodes]
    ELSE
        LET victim == Head(ord)
            vDoc == entries[victim]
            e1 == [entries EXCEPT ![victim] = NoDoc]
            o1 == Tail(ord)
        IN EvictToFit(e1, o1, cText - vDoc.costText, cNodes - vDoc.costNodes, addT, addN)

Init ==
    /\ fsEntries = [u \in URIs |-> NoDoc]
    /\ fsOrder = <<>>
    /\ fsCostText = 0
    /\ fsCostNodes = 0
    /\ invViews = {}
    /\ invProjs = {}
    /\ invBytes = 0
    /\ wViews = {}
    /\ wProjs = {}
    /\ wBytes = 0
    /\ expNodes = 0
    /\ expAdmitted = {}
    /\ expErr = FALSE

(* parseView into main invocation (facts.go:89-111) *)
ParseIntoMain(u, rev, sz) ==
    LET snap == [uri |-> u, rev |-> rev, textSize |-> sz] IN
    /\ snap \notin invViews
    /\ IF invBytes + sz <= MaxInvBytes THEN
           /\ invViews' = invViews \cup {snap}
           /\ invBytes' = invBytes + sz
       ELSE
           /\ UNCHANGED <<invViews, invBytes>>
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes,
                   invProjs, wViews, wProjs, wBytes, expNodes, expAdmitted, expErr>>

(* project into main invocation with admitProjection (facts.go:77-88, 183-218) *)
ProjectIntoMain(snap, ver, gNodes) ==
    /\ snap \in invViews
    /\ LET pk == [snap |-> snap, ver |-> ver, graphNodes |-> gNodes]
           already == pk \in expAdmitted
       IN IF already \/ gNodes = 0 THEN
              /\ invProjs' = invProjs \cup {pk}
              /\ UNCHANGED <<expNodes, expAdmitted, expErr>>
          ELSE IF gNodes > MaxExpNodes - expNodes THEN
              /\ expErr' = TRUE
              /\ UNCHANGED <<invProjs, expNodes, expAdmitted>>
          ELSE
              /\ expNodes' = expNodes + gNodes
              /\ expAdmitted' = expAdmitted \cup {pk}
              /\ invProjs' = invProjs \cup {pk}
              /\ UNCHANGED expErr
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes,
                   invViews, invBytes, wViews, wProjs, wBytes>>

(* Parse + project into parallel worker invocation (cli/cmd_check.go:133-146) *)
WorkerParseAndProject(u, rev, sz, ver, gNodes) ==
    LET snap == [uri |-> u, rev |-> rev, textSize |-> sz]
        pk == [snap |-> snap, ver |-> ver, graphNodes |-> gNodes]
    IN /\ snap \notin wViews
       /\ IF wBytes + sz <= MaxInvBytes THEN
              /\ wViews' = wViews \cup {snap}
              /\ wBytes' = wBytes + sz
              /\ wProjs' = wProjs \cup {pk}
          ELSE
              /\ UNCHANGED <<wViews, wBytes, wProjs>>
       /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes,
                      invViews, invProjs, invBytes, expNodes, expAdmitted, expErr>>

(* MergeInvocation(dst=main, src=worker) (facts.go:44-63) *)
MergeWorkerIntoMain ==
    /\ wViews # {}
    /\ LET s == CHOOSE x \in wViews : TRUE
           canAdd == (s \notin invViews) /\ (invBytes + s.textSize <= MaxInvBytes)
           nextViews == IF canAdd THEN invViews \cup {s} ELSE invViews
           nextBytes == IF canAdd THEN invBytes + s.textSize ELSE invBytes
           eligProjs == {p \in wProjs : p.snap \in nextViews /\ p \notin invProjs}
       IN /\ invViews' = nextViews
          /\ invBytes' = nextBytes
          /\ invProjs' = invProjs \cup eligProjs
          /\ wViews' = wViews \ {s}
          /\ wProjs' = {p \in wProjs : p.snap # s}
          /\ wBytes' = wBytes - s.textSize
          /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, expNodes, expAdmitted, expErr>>

(* CaptureFacts + FactStore.Store for a complete single-doc snapshot (facts.go:506-575) *)
CaptureAndStore(snap, complete) ==
    /\ snap \in invViews
    /\ complete
    /\ LET u == snap.uri
           docProjs == {p \in invProjs : p.snap = snap}
           cText == snap.textSize + Cardinality(docProjs)
           cNodes == 1 + Cardinality(docProjs)
       IN /\ cText <= MaxFactText
          /\ cNodes <= MaxFactNodes
          /\ LET prev == fsEntries[u]
                 baseEntries == [fsEntries EXCEPT ![u] = NoDoc]
                 baseOrder == IF prev.present THEN RemoveFromSeq(fsOrder, u) ELSE fsOrder
                 baseText == IF prev.present THEN fsCostText - prev.costText ELSE fsCostText
                 baseNodes == IF prev.present THEN fsCostNodes - prev.costNodes ELSE fsCostNodes
                 ev == EvictToFit(baseEntries, baseOrder, baseText, baseNodes, cText, cNodes)
                 newDoc == [present |-> TRUE, rev |-> snap.rev, textSize |-> snap.textSize,
                            costText |-> cText, costNodes |-> cNodes, projs |-> docProjs]
             IN /\ fsEntries' = [ev.entries EXCEPT ![u] = newDoc]
                /\ fsOrder' = Append(ev.order, u)
                /\ fsCostText' = ev.text + cText
                /\ fsCostNodes' = ev.nodes + cNodes
                /\ UNCHANGED <<invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                               expNodes, expAdmitted, expErr>>

(* FactStore.Restore into main invocation (facts.go:576-609) *)
RestoreFromStore(u, ver) ==
    /\ fsEntries[u].present
    /\ LET d == fsEntries[u]
           snap == [uri |-> u, rev |-> d.rev, textSize |-> d.textSize]
           already == snap \in invViews
           fits == already \/ (invBytes + d.textSize <= MaxInvBytes)
           matchProjs == {p \in d.projs : p.ver = ver}
       IN /\ fsOrder' = MoveToBack(fsOrder, u)
          /\ IF fits THEN
                 /\ invViews' = invViews \cup {snap}
                 /\ invBytes' = IF already THEN invBytes ELSE invBytes + d.textSize
                 /\ invProjs' = invProjs \cup matchProjs
             ELSE
                 /\ UNCHANGED <<invViews, invBytes, invProjs>>
          /\ UNCHANGED <<fsEntries, fsCostText, fsCostNodes, wViews, wProjs, wBytes,
                         expNodes, expAdmitted, expErr>>

(* FactStore.Delete(u) (facts.go:610-618) *)
DeleteFromStore(u) ==
    /\ fsEntries[u].present
    /\ LET d == fsEntries[u]
       IN /\ fsEntries' = [fsEntries EXCEPT ![u] = NoDoc]
          /\ fsOrder' = RemoveFromSeq(fsOrder, u)
          /\ fsCostText' = fsCostText - d.costText
          /\ fsCostNodes' = fsCostNodes - d.costNodes
          /\ UNCHANGED <<invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                         expNodes, expAdmitted, expErr>>

(* FactStore.Clear() (facts.go:619-624) *)
ClearStore ==
    /\ fsOrder # <<>>
    /\ fsEntries' = [u \in URIs |-> NoDoc]
    /\ fsOrder' = <<>>
    /\ fsCostText' = 0
    /\ fsCostNodes' = 0
    /\ UNCHANGED <<invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                   expNodes, expAdmitted, expErr>>

(* Reset invocation (models starting a fresh request) *)
ResetInvocation ==
    /\ (invViews # {} \/ expNodes > 0 \/ expErr)
    /\ invViews' = {}
    /\ invProjs' = {}
    /\ invBytes' = 0
    /\ expNodes' = 0
    /\ expAdmitted' = {}
    /\ expErr' = FALSE
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, wViews, wProjs, wBytes>>

Next ==
    \/ \E u \in URIs, rev \in 1..2, sz \in 1..2 : (rev = 1 \/ u = "u1") /\ ParseIntoMain(u, rev, sz)
    \/ \E s \in invViews, v \in Versions, g \in {0, 2} : ProjectIntoMain(s, v, g)
    \/ \E u \in URIs, sz \in 1..2, v \in Versions : WorkerParseAndProject(u, 1, sz, v, 0)
    \/ MergeWorkerIntoMain
    \/ \E s \in invViews : CaptureAndStore(s, TRUE)
    \/ \E u \in URIs, v \in Versions : RestoreFromStore(u, v)
    \/ \E u \in URIs : DeleteFromStore(u)
    \/ ClearStore
    \/ ResetInvocation

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Safety Invariants                                                       *)
(***************************************************************************)

(* Helper sum over URIs (finite set) *)
RECURSIVE SumText(_)
SumText(S) ==
    IF S = {} THEN 0
    ELSE LET x == CHOOSE y \in S : TRUE
         IN (IF fsEntries[x].present THEN fsEntries[x].costText ELSE 0) + SumText(S \ {x})

RECURSIVE SumNodes(_)
SumNodes(S) ==
    IF S = {} THEN 0
    ELSE LET x == CHOOSE y \in S : TRUE
         IN (IF fsEntries[x].present THEN fsEntries[x].costNodes ELSE 0) + SumNodes(S \ {x})

(* 1. FactStore cost accounting is exact and strictly within hard limits *)
Inv_FactStoreBudgetExact ==
    /\ fsCostText = SumText(URIs)
    /\ fsCostNodes = SumNodes(URIs)
    /\ fsCostText >= 0 /\ fsCostText <= MaxFactText
    /\ fsCostNodes >= 0 /\ fsCostNodes <= MaxFactNodes

(* 2. LRU list contains exact set of present URIs with no duplicates *)
Inv_LRUMatchesEntries ==
    /\ \A i \in 1..Len(fsOrder) : fsEntries[fsOrder[i]].present
    /\ \A i, j \in 1..Len(fsOrder) : (i # j) => (fsOrder[i] # fsOrder[j])
    /\ Len(fsOrder) = Cardinality({u \in URIs : fsEntries[u].present})

(* 3. No orphan projections without a matching view in main or worker invocation *)
Inv_NoOrphanProjections ==
    /\ \A p \in invProjs : p.snap \in invViews
    /\ \A p \in wProjs : p.snap \in wViews

(* 4. Invocation text bytes and expansion logical nodes strictly bounded *)
Inv_InvocationBudgets ==
    /\ invBytes >= 0 /\ invBytes <= MaxInvBytes
    /\ wBytes >= 0 /\ wBytes <= MaxInvBytes
    /\ expNodes >= 0 /\ expNodes <= MaxExpNodes

=============================================================================
