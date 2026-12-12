------------------------- MODULE AnalysisFactStore -------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/analysis/facts.go and        *)
(* parallel worker invocation merging in internal/cli/cmd_check.go:        *)
(*   - Concurrent LRU FactStore (Store, Restore, Delete, Clear) with       *)
(*     non-atomic CaptureFacts -> s.mu.Lock() StoreCommit interleaving     *)
(*   - Exact (URI, Revision, Text) snapshot identity matching in Restore   *)
(*   - Per-invocation view/projection cache (50 MiB cap, MergeInvocation)  *)
(*   - Expansion logical-node budget (admitProjection on BOTH miss AND     *)
(*     cache-hit paths after Restore / MergeInvocation)                    *)
(*   - Non-zero worker graphNodes and complete=FALSE capture rejection     *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"}
    Versions,       \* e.g. {"v1", "v2"}
    Texts,          \* Abstract text identities, e.g. {1, 2}
    MaxFactText,    \* Scaled maxFactText (8 MiB -> 3)
    MaxFactNodes,   \* Scaled maxFactNodes (512k -> 3)
    MaxInvBytes,    \* Scaled 50 MiB -> 2
    MaxExpNodes     \* Scaled 100k -> 2

VARIABLES
    \* Shared FactStore protected by FactStore.mu
    fsEntries,      \* [URIs -> StoredDoc]
    fsOrder,        \* Seq(URIs): Front = LRU, Back = MRU
    fsCostText,     \* Nat
    fsCostNodes,    \* Nat

    \* In-flight captured facts waiting to acquire FactStore.mu in Store()
    pendingStore,   \* Set of CapturedDoc records built outside s.mu

    \* Main invocation + worker invocation (models cli/cmd_check.go parallel workers)
    invViews,       \* SUBSET SnapID ([uri, rev, text, textSize, complete])
    invProjs,       \* SUBSET ProjID ([snap, ver, graphNodes])
    invBytes,       \* Nat
    wViews,         \* Worker invocation views
    wProjs,         \* Worker invocation projections
    wBytes,         \* Worker invocation bytes

    \* Expansion budget (expansionKey)
    expNodes,       \* Nat
    expAdmitted,    \* SUBSET ProjID
    expErr          \* BOOLEAN

vars == <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
          invViews, invProjs, invBytes, wViews, wProjs, wBytes,
          expNodes, expAdmitted, expErr>>

NoDoc == [present |-> FALSE, rev |-> 0, text |-> 0, textSize |-> 0,
          complete |-> TRUE, costText |-> 0, costNodes |-> 0, projs |-> {}]

RemoveFromSeq(seq, u) ==
    SelectSeq(seq, LAMBDA x : x # u)

MoveToBack(seq, u) ==
    Append(RemoveFromSeq(seq, u), u)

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
    /\ pendingStore = {}
    /\ invViews = {}
    /\ invProjs = {}
    /\ invBytes = 0
    /\ wViews = {}
    /\ wProjs = {}
    /\ wBytes = 0
    /\ expNodes = 0
    /\ expAdmitted = {}
    /\ expErr = FALSE

(* parseView into main invocation (facts.go:89-111); documents may be incomplete *)
ParseIntoMain(u, rev, txt, sz, comp) ==
    LET snap == [uri |-> u, rev |-> rev, text |-> txt, textSize |-> sz, complete |-> comp] IN
    /\ snap \notin invViews
    /\ IF invBytes + sz <= MaxInvBytes THEN
           /\ invViews' = invViews \cup {snap}
           /\ invBytes' = invBytes + sz
       ELSE
           /\ UNCHANGED <<invViews, invBytes>>
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
                   invProjs, wViews, wProjs, wBytes, expNodes, expAdmitted, expErr>>

(* Deterministic graphNodes cost for (snap, ver), matching Go's projKey{snap, ver} *)
ProjGraphNodes(snap, ver) ==
    IF ~snap.complete THEN 0
    ELSE IF snap.uri = "u1" /\ ver = "v1" THEN 2
    ELSE IF snap.uri = "u1" /\ ver = "v2" THEN 1
    ELSE IF ver = "v1" THEN 1
    ELSE 0

(* project cache-miss into main invocation with admitProjection (facts.go:196-218) *)
ProjectIntoMain(snap, ver) ==
    /\ snap \in invViews
    /\ LET gNodes == ProjGraphNodes(snap, ver)
           pk == [snap |-> snap, ver |-> ver, graphNodes |-> gNodes]
           already == pk \in expAdmitted
       IN /\ pk \notin invProjs
          /\ IF already \/ gNodes = 0 THEN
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
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
                   invViews, invBytes, wViews, wProjs, wBytes>>

(* project cache-hit path (facts.go:190-195): restored or merged projections *)
(* STILL invoke admitProjection(ctx, key, v.graphNodes) and enforce budget!  *)
ProjectHitMain(pk) ==
    /\ pk \in invProjs
    /\ pk \notin expAdmitted
    /\ IF pk.graphNodes = 0 THEN
           /\ UNCHANGED <<expNodes, expAdmitted, expErr>>
       ELSE IF pk.graphNodes > MaxExpNodes - expNodes THEN
           /\ expErr' = TRUE
           /\ UNCHANGED <<expNodes, expAdmitted>>
       ELSE
           /\ expNodes' = expNodes + pk.graphNodes
           /\ expAdmitted' = expAdmitted \cup {pk}
           /\ UNCHANGED expErr
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
                   invViews, invProjs, invBytes, wViews, wProjs, wBytes>>

(* Parse + project into parallel worker invocation with non-zero gNodes      *)
(* (cli/cmd_check.go:133-146); note worker does not share main expAdmitted.  *)
WorkerParseAndProject(u, rev, txt, sz, comp, ver) ==
    LET snap == [uri |-> u, rev |-> rev, text |-> txt, textSize |-> sz, complete |-> comp]
        pk == [snap |-> snap, ver |-> ver, graphNodes |-> ProjGraphNodes(snap, ver)]
    IN /\ snap \notin wViews
       /\ IF wBytes + sz <= MaxInvBytes THEN
              /\ wViews' = wViews \cup {snap}
              /\ wBytes' = wBytes + sz
              /\ wProjs' = wProjs \cup {pk}
          ELSE
              /\ UNCHANGED <<wViews, wBytes, wProjs>>
       /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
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
          /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore,
                         expNodes, expAdmitted, expErr>>

(* Phase 1 of CaptureFacts -> Store (outside s.mu): facts.go:506-562.       *)
(* Rejects incomplete documents (complete = FALSE) and oversized costs.      *)
CaptureStart(snap) ==
    /\ snap \in invViews
    /\ Cardinality(pendingStore) < 2
    /\ IF ~snap.complete THEN
           \* CaptureFacts refuses incomplete YAML documents -> returns nil
           UNCHANGED vars
       ELSE
           LET u == snap.uri
               docProjs == {p \in invProjs : p.snap = snap}
               cText == snap.textSize + Cardinality(docProjs)
               cNodes == 1 + Cardinality(docProjs)
               rec == [uri |-> u, rev |-> snap.rev, text |-> snap.text, textSize |-> snap.textSize,
                       complete |-> snap.complete, costText |-> cText, costNodes |-> cNodes, projs |-> docProjs]
           IN IF cText <= MaxFactText /\ cNodes <= MaxFactNodes THEN
                  /\ pendingStore' = pendingStore \cup {rec}
                  /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes,
                                 invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                                 expNodes, expAdmitted, expErr>>
              ELSE
                  UNCHANGED vars

(* Phase 2 of FactStore.Store (acquires s.mu): facts.go:563-575.            *)
(* Concurrent Delete/Clear/Restore/Store may interleave before this step.    *)
StoreCommit(rec) ==
    /\ rec \in pendingStore
    /\ LET u == rec.uri
           prev == fsEntries[u]
           baseEntries == [fsEntries EXCEPT ![u] = NoDoc]
           baseOrder == IF prev.present THEN RemoveFromSeq(fsOrder, u) ELSE fsOrder
           baseText == IF prev.present THEN fsCostText - prev.costText ELSE fsCostText
           baseNodes == IF prev.present THEN fsCostNodes - prev.costNodes ELSE fsCostNodes
           ev == EvictToFit(baseEntries, baseOrder, baseText, baseNodes, rec.costText, rec.costNodes)
           newDoc == [present |-> TRUE, rev |-> rec.rev, text |-> rec.text, textSize |-> rec.textSize,
                      complete |-> rec.complete, costText |-> rec.costText, costNodes |-> rec.costNodes, projs |-> rec.projs]
       IN /\ fsEntries' = [ev.entries EXCEPT ![u] = newDoc]
          /\ fsOrder' = Append(ev.order, u)
          /\ fsCostText' = ev.text + rec.costText
          /\ fsCostNodes' = ev.nodes + rec.costNodes
          /\ pendingStore' = pendingStore \ {rec}
          /\ UNCHANGED <<invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                         expNodes, expAdmitted, expErr>>

(* FactStore.Restore (acquires s.mu): facts.go:576-609.                     *)
(* Matches exact (uri, reqRev, reqText) identity before restoring view or   *)
(* projections; projections are NOT auto-admitted to expAdmitted here.       *)
RestoreFromStore(u, reqRev, reqText, ver) ==
    /\ fsEntries[u].present
    /\ LET d == fsEntries[u]
           idMatch == (d.rev = reqRev /\ d.text = reqText)
       IN IF ~idMatch THEN
              \* Identity mismatch: Restore must NOT touch LRU or invocation
              UNCHANGED vars
          ELSE
              LET snap == [uri |-> u, rev |-> d.rev, text |-> d.text, textSize |-> d.textSize, complete |-> d.complete]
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
                 /\ UNCHANGED <<fsEntries, fsCostText, fsCostNodes, pendingStore,
                                wViews, wProjs, wBytes, expNodes, expAdmitted, expErr>>

DeleteFromStore(u) ==
    /\ fsEntries[u].present
    /\ LET d == fsEntries[u]
       IN /\ fsEntries' = [fsEntries EXCEPT ![u] = NoDoc]
          /\ fsOrder' = RemoveFromSeq(fsOrder, u)
          /\ fsCostText' = fsCostText - d.costText
          /\ fsCostNodes' = fsCostNodes - d.costNodes
          /\ UNCHANGED <<pendingStore, invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                         expNodes, expAdmitted, expErr>>

ClearStore ==
    /\ fsOrder # <<>>
    /\ fsEntries' = [u \in URIs |-> NoDoc]
    /\ fsOrder' = <<>>
    /\ fsCostText' = 0
    /\ fsCostNodes' = 0
    /\ UNCHANGED <<pendingStore, invViews, invProjs, invBytes, wViews, wProjs, wBytes,
                   expNodes, expAdmitted, expErr>>

ResetInvocation ==
    /\ (invViews # {} \/ expNodes > 0 \/ expErr)
    /\ invViews' = {}
    /\ invProjs' = {}
    /\ invBytes' = 0
    /\ expNodes' = 0
    /\ expAdmitted' = {}
    /\ expErr' = FALSE
    /\ UNCHANGED <<fsEntries, fsOrder, fsCostText, fsCostNodes, pendingStore, wViews, wProjs, wBytes>>

Next ==
    \/ \E u \in URIs, rev \in 1..2, txt \in Texts, sz \in 1..2, comp \in BOOLEAN :
         /\ (u = "u1" => (sz = 1 /\ comp = TRUE /\ <<rev, txt>> \in {<<1, 1>>, <<2, 2>>}))
         /\ (u # "u1" => (rev = 1 /\ txt = 1 /\ ((comp /\ sz = 2) \/ (~comp /\ sz = 1))))
         /\ ParseIntoMain(u, rev, txt, sz, comp)
    \/ \E s \in invViews, v \in Versions : ProjectIntoMain(s, v)
    \/ \E pk \in invProjs : ProjectHitMain(pk)
    \/ \E u \in URIs, comp \in BOOLEAN, v \in Versions :
         /\ ((u = "u1" /\ comp = TRUE /\ v = "v1") \/
             (u # "u1" /\ comp = FALSE /\ v = "v2"))
         /\ WorkerParseAndProject(u, 1, 1, 1, comp, v)
    \/ MergeWorkerIntoMain
    \/ \E s \in invViews : CaptureStart(s)
    \/ \E rec \in pendingStore : StoreCommit(rec)
    \/ \E u \in URIs, r \in 1..2, txt \in Texts, v \in Versions : RestoreFromStore(u, r, txt, v)
    \/ \E u \in URIs : DeleteFromStore(u)
    \/ ClearStore
    \/ ResetInvocation

Spec == Init /\ [][Next]_vars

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

Inv_FactStoreBudgetExact ==
    /\ fsCostText = SumText(URIs)
    /\ fsCostNodes = SumNodes(URIs)
    /\ fsCostText >= 0 /\ fsCostText <= MaxFactText
    /\ fsCostNodes >= 0 /\ fsCostNodes <= MaxFactNodes

Inv_LRUMatchesEntries ==
    /\ \A i \in 1..Len(fsOrder) : fsEntries[fsOrder[i]].present
    /\ \A i, j \in 1..Len(fsOrder) : (i # j) => (fsOrder[i] # fsOrder[j])
    /\ Len(fsOrder) = Cardinality({u \in URIs : fsEntries[u].present})

Inv_NoOrphanProjections ==
    /\ \A p \in invProjs : p.snap \in invViews
    /\ \A p \in wProjs : p.snap \in wViews

RECURSIVE SumViewBytes(_)
SumViewBytes(S) ==
    IF S = {} THEN 0
    ELSE LET x == CHOOSE y \in S : TRUE
         IN x.textSize + SumViewBytes(S \ {x})

RECURSIVE SumExpNodes(_)
SumExpNodes(S) ==
    IF S = {} THEN 0
    ELSE LET x == CHOOSE y \in S : TRUE
         IN x.graphNodes + SumExpNodes(S \ {x})

Inv_InvocationBudgets ==
    /\ invBytes = SumViewBytes(invViews)
    /\ invBytes >= 0 /\ invBytes <= MaxInvBytes
    /\ wBytes = SumViewBytes(wViews)
    /\ wBytes >= 0 /\ wBytes <= MaxInvBytes
    /\ expNodes = SumExpNodes(expAdmitted)
    /\ expNodes >= 0 /\ expNodes <= MaxExpNodes

Inv_StoredAlwaysComplete ==
    /\ \A u \in URIs : fsEntries[u].present =>
           /\ fsEntries[u].complete
           /\ \A p \in fsEntries[u].projs :
                  /\ p.snap.uri = u
                  /\ p.snap.rev = fsEntries[u].rev
                  /\ p.snap.text = fsEntries[u].text
                  /\ p.snap.textSize = fsEntries[u].textSize
                  /\ p.snap.complete
                  /\ p.graphNodes = ProjGraphNodes(p.snap, p.ver)
    /\ \A rec \in pendingStore :
           /\ rec.complete
           /\ \A p \in rec.projs :
                  /\ p.snap.uri = rec.uri
                  /\ p.snap.rev = rec.rev
                  /\ p.snap.text = rec.text
                  /\ p.snap.complete
    /\ \A p \in invProjs : p.graphNodes = ProjGraphNodes(p.snap, p.ver)
    /\ \A p \in wProjs : p.graphNodes = ProjGraphNodes(p.snap, p.ver)

=============================================================================
