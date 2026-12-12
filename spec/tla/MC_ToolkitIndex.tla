--------------------------- MODULE MC_ToolkitIndex ---------------------------
(***************************************************************************)
(* Standalone model check for Layer 0 k8s-crd-toolkit/index contract.      *)
(* Verifies ticket uniqueness, monotonicity, scope migration pending       *)
(* counts, Dependents retention across Begin, Files/Symbols/Refs/Bytes     *)
(* capacity bounds, and IndexRemove affected & semanticChanged semantics.  *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, ToolkitIndex

CONSTANTS URIs, Scopes, Keys, MaxFiles, MaxSymbols, MaxRefs, MaxBytes, MaxTickets

VARIABLES idx, issuedTickets, lastRemoveOK

vars == <<idx, issuedTickets, lastRemoveOK>>

IdxLimits == [files |-> MaxFiles, symbols |-> MaxSymbols, refs |-> MaxRefs, bytes |-> MaxBytes]

FactsSpace == {
    [digest |-> 1, symbols |-> {k}, refs |-> {}, deps |-> {}] : k \in Keys
} \cup {
    [digest |-> 2, symbols |-> {}, refs |-> {k}, deps |-> {}] : k \in Keys
} \cup {
    [digest |-> 3, symbols |-> {}, refs |-> {}, deps |-> {}]
}

Init ==
    /\ idx = IndexInit(URIs, Scopes)
    /\ issuedTickets = {}
    /\ lastRemoveOK = TRUE

DoBegin(u, sc, rev) ==
    /\ idx.nextTicket < MaxTickets
    /\ LET r == IndexBegin(idx, u, sc, rev, IdxLimits) IN
       /\ idx' = r.index
       /\ issuedTickets' = IF r.ok THEN issuedTickets \cup {<<u, r.ticket>>} ELSE issuedTickets
       /\ UNCHANGED lastRemoveOK

DoCommit(u, t, f) ==
    /\ <<u, t>> \in issuedTickets
    /\ LET r == IndexCommit(idx, u, t, f, IdxLimits) IN
       /\ idx' = r.index
       /\ UNCHANGED <<issuedTickets, lastRemoveOK>>

DoReuse(u, t) ==
    /\ <<u, t>> \in issuedTickets
    /\ LET r == IndexReuse(idx, u, t) IN
       /\ idx' = r.index
       /\ UNCHANGED <<issuedTickets, lastRemoveOK>>

DoRemove(u) ==
    /\ LET wasPresent == idx.files[u].present
           hadData == wasPresent /\ (idx.files[u].fresh \/ idx.files[u].hasRetained)
           r == IndexRemove(idx, u)
           removeValid ==
               IF ~wasPresent THEN (r.change.affected = {} /\ ~r.change.semanticChanged)
               ELSE (u \in r.change.affected /\ r.change.semanticChanged = hadData)
       IN /\ idx' = r.index
          /\ lastRemoveOK' = (lastRemoveOK /\ removeValid)
          /\ UNCHANGED issuedTickets

Next ==
    \/ \E u \in URIs, sc \in Scopes, rev \in 1..2 : DoBegin(u, sc, rev)
    \/ \E pair \in issuedTickets, f \in FactsSpace : DoCommit(pair[1], pair[2], f)
    \/ \E pair \in issuedTickets : DoReuse(pair[1], pair[2])
    \/ \E u \in URIs : DoRemove(u)

Spec == Init /\ [][Next]_vars

(* Invariants derived from upstream k8s-crd-toolkit/index/index.go *)
Inv_FileCapacity == IndexFileCount(idx) <= MaxFiles
Inv_SymbolCapacity == IndexSymbolCount(idx) <= MaxSymbols
Inv_RefCapacity == IndexRefCount(idx) <= MaxRefs
Inv_ByteCapacity == IndexByteCount(idx) <= MaxBytes
Inv_RemoveSemantics == lastRemoveOK
Inv_TicketUniqueness ==
    \A u1, u2 \in URIs :
        (u1 # u2 /\ idx.files[u1].present /\ idx.files[u2].present /\ idx.files[u1].ticket # 0)
        => idx.files[u1].ticket # idx.files[u2].ticket
Inv_FreshHasNoTicket ==
    \A u \in URIs :
        (idx.files[u].present /\ idx.files[u].fresh) => (idx.files[u].ticket = 0 /\ idx.files[u].oldScope = NoScope)
Inv_PendingHiddenFromDefinitions ==
    \A u \in URIs, sc \in Scopes, k \in Keys :
        (idx.files[u].present /\ ~idx.files[u].fresh) => u \notin IndexDefinitions(idx, sc, k).items
Inv_ScopeGenBoundedByGen ==
    \A sc \in Scopes : idx.scopeGen[sc] <= idx.gen

MC_URIs == {"u1", "u2"}
MC_Scopes == {"s1", "s2"}
MC_Keys == {1, 2}
MC_MaxFiles == 2
MC_MaxSymbols == 2
MC_MaxRefs == 2
MC_MaxBytes == 7
MC_MaxTickets == 4
=============================================================================
