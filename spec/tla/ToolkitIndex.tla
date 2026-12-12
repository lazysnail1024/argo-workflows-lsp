---------------------------- MODULE ToolkitIndex ----------------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit/index                *)
(* Derived directly from contracts/toolkit-design-8.md (index section).    *)
(* Pure functional state-transition library used by Layer 1 LSP specs and  *)
(* standalone contract verification (MC_ToolkitIndex).                     *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, Sequences

NoScope == "NONE_SCOPE"
NoFacts == [digest |-> 0, symbols |-> {}, refs |-> {}, deps |-> {}]
NoEntry == [
    present |-> FALSE,
    scope |-> NoScope,
    oldScope |-> NoScope,
    rev |-> 0,
    fresh |-> FALSE,
    ticket |-> 0,
    facts |-> NoFacts,
    hasRetained |-> FALSE,
    retainedFacts |-> NoFacts
]

(* Construct initial empty Index over finite domains URIs and Scopes. *)
IndexInit(URIs, Scopes) == [
    gen |-> 0,
    scopeGen |-> [s \in Scopes |-> 0],
    nextTicket |-> 0,
    files |-> [u \in URIs |-> NoEntry]
]

IndexFileCount(idx) ==
    Cardinality({u \in DOMAIN idx.files : idx.files[u].present})

IndexSymbolCount(idx) ==
    LET Count(u) ==
        IF ~idx.files[u].present THEN 0
        ELSE IF idx.files[u].fresh THEN Cardinality(idx.files[u].facts.symbols)
        ELSE IF idx.files[u].hasRetained THEN Cardinality(idx.files[u].retainedFacts.symbols)
        ELSE 0
    IN Cardinality(UNION {
        IF ~idx.files[u].present THEN {}
        ELSE IF idx.files[u].fresh THEN {<<u, k>> : k \in idx.files[u].facts.symbols}
        ELSE IF idx.files[u].hasRetained THEN {<<u, k>> : k \in idx.files[u].retainedFacts.symbols}
        ELSE {}
        : u \in DOMAIN idx.files
    })

IndexScopeGen(idx, scope) ==
    IF scope \in DOMAIN idx.scopeGen THEN idx.scopeGen[scope] ELSE idx.gen

IndexScopePending(idx, scope) ==
    Cardinality({
        u \in DOMAIN idx.files :
            idx.files[u].present /\ ~idx.files[u].fresh /\
            (idx.files[u].scope = scope \/ idx.files[u].oldScope = scope)
    })

(* Definitions returns only fresh symbols in the requested scope. *)
IndexDefinitions(idx, scope, key) ==
    [
        items |-> {
            u \in DOMAIN idx.files :
                idx.files[u].present /\ idx.files[u].fresh /\
                idx.files[u].scope = scope /\ key \in idx.files[u].facts.symbols
        },
        state |-> [gen |-> IndexScopeGen(idx, scope), pending |-> IndexScopePending(idx, scope)]
    ]

(* Dependents intentionally includes old pending retained summaries so target *)
(* changes can still schedule callers during pending updates.                *)
IndexDependents(idx, scope, key) ==
    [
        uris |-> {
            u \in DOMAIN idx.files :
                idx.files[u].present /\
                (
                    (idx.files[u].fresh /\ idx.files[u].scope = scope /\
                        key \in (idx.files[u].facts.refs \cup idx.files[u].facts.deps))
                    \/
                    (~idx.files[u].fresh /\ idx.files[u].hasRetained /\
                        idx.files[u].oldScope = scope /\
                        key \in (idx.files[u].retainedFacts.refs \cup idx.files[u].retainedFacts.deps))
                )
        },
        state |-> [gen |-> IndexScopeGen(idx, scope), pending |-> IndexScopePending(idx, scope)]
    ]

IndexGetFile(idx, uri) ==
    LET e == idx.files[uri] IN
    [
        found |-> e.present,
        fresh |-> e.present /\ e.fresh,
        scope |-> e.scope,
        rev |-> e.rev,
        facts |-> IF e.present /\ e.fresh THEN e.facts ELSE NoFacts
    ]

(* Begin announces a new analysis input before queuing/computing it. *)
(* Existing fresh locations immediately cease to appear; old summaries *)
(* remain privately retained for semantic comparison and Dependents.   *)
IndexBegin(idx, uri, scope, rev, maxFiles) ==
    LET e == idx.files[uri] IN
    IF e.present /\ rev < e.rev THEN
        [ok |-> FALSE, err |-> "ErrRevision", ticket |-> 0, index |-> idx]
    ELSE IF ~e.present /\ IndexFileCount(idx) >= maxFiles THEN
        [ok |-> FALSE, err |-> "ErrLimit", ticket |-> 0, index |-> idx]
    ELSE
        LET newTicket == idx.nextTicket + 1
            newGen == idx.gen + 1
            keepRetained == e.present /\ (e.fresh \/ e.hasRetained)
            retFacts == IF e.present /\ e.fresh THEN e.facts
                        ELSE IF e.present /\ e.hasRetained THEN e.retainedFacts
                        ELSE NoFacts
            retScope == IF e.present /\ e.fresh THEN e.scope
                        ELSE IF e.present /\ e.hasRetained THEN e.oldScope
                        ELSE NoScope
            oldDest == IF e.present /\ ~e.fresh THEN e.scope ELSE NoScope
            newEntry == [
                present |-> TRUE,
                scope |-> scope,
                oldScope |-> retScope,
                rev |-> rev,
                fresh |-> FALSE,
                ticket |-> newTicket,
                facts |-> NoFacts,
                hasRetained |-> keepRetained,
                retainedFacts |-> retFacts
            ]
            touchedScopes == {s \in {scope, retScope, oldDest} : s \in DOMAIN idx.scopeGen}
            newScopeGen == [s \in DOMAIN idx.scopeGen |->
                IF s \in touchedScopes THEN newGen ELSE idx.scopeGen[s]
            ]
            nextIdx == [
                gen |-> newGen,
                scopeGen |-> newScopeGen,
                nextTicket |-> newTicket,
                files |-> [idx.files EXCEPT ![uri] = newEntry]
            ]
        IN [ok |-> TRUE, err |-> "", ticket |-> newTicket, index |-> nextIdx]

(* Commit atomically publishes complete facts for the matching active ticket. *)
IndexCommit(idx, uri, ticket, facts, maxSymbols) ==
    LET e == idx.files[uri] IN
    IF ticket = 0 \/ ~e.present \/ e.ticket # ticket THEN
        [ok |-> FALSE, err |-> "ErrStaleTicket", change |-> [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}], index |-> idx]
    ELSE
        LET prevSymCount == IF e.hasRetained THEN Cardinality(e.retainedFacts.symbols) ELSE 0
            nextSymCount == IndexSymbolCount(idx) - prevSymCount + Cardinality(facts.symbols)
        IN IF nextSymCount > maxSymbols THEN
            (* Failed Commit leaves the file pending and the ticket retryable. *)
            [ok |-> FALSE, err |-> "ErrLimit", change |-> [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}], index |-> idx]
        ELSE
            LET newGen == idx.gen + 1
                scopeChanged == e.hasRetained /\ (e.oldScope # e.scope)
                semChanged == (~e.hasRetained) \/ scopeChanged \/ (facts # e.retainedFacts)
                oldDeps == IF semChanged /\ e.hasRetained
                           THEN UNION {IndexDependents(idx, e.oldScope, k).uris : k \in e.retainedFacts.symbols}
                           ELSE {}
                newDeps == IF semChanged
                           THEN UNION {IndexDependents(idx, e.scope, k).uris : k \in facts.symbols}
                           ELSE {}
                affected == {uri} \cup oldDeps \cup newDeps
                newEntry == [
                    present |-> TRUE,
                    scope |-> e.scope,
                    oldScope |-> NoScope,
                    rev |-> e.rev,
                    fresh |-> TRUE,
                    ticket |-> 0,
                    facts |-> facts,
                    hasRetained |-> TRUE,
                    retainedFacts |-> facts
                ]
                touchedScopes == {s \in {e.scope, e.oldScope} : s \in DOMAIN idx.scopeGen}
                newScopeGen == [s \in DOMAIN idx.scopeGen |->
                    IF s \in touchedScopes THEN newGen ELSE idx.scopeGen[s]
                ]
                nextIdx == [
                    gen |-> newGen,
                    scopeGen |-> newScopeGen,
                    nextTicket |-> idx.nextTicket,
                    files |-> [idx.files EXCEPT ![uri] = newEntry]
                ]
            IN [ok |-> TRUE, err |-> "", change |-> [gen |-> newGen, semanticChanged |-> semChanged, affected |-> affected], index |-> nextIdx]

(* Reuse consumes a current ticket and restores its same-scope retained commit. *)
IndexReuse(idx, uri, ticket) ==
    LET e == idx.files[uri] IN
    IF ticket = 0 \/ ~e.present \/ e.ticket # ticket THEN
        [ok |-> FALSE, err |-> "ErrStaleTicket", change |-> [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}], index |-> idx]
    ELSE IF ~e.hasRetained \/ e.oldScope # e.scope THEN
        (* Missing retained facts or scope migration leaves ticket usable for Commit. *)
        [ok |-> FALSE, err |-> "ErrNoPrevious", change |-> [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}], index |-> idx]
    ELSE
        LET newGen == idx.gen + 1
            newEntry == [
                present |-> TRUE,
                scope |-> e.scope,
                oldScope |-> NoScope,
                rev |-> e.rev,
                fresh |-> TRUE,
                ticket |-> 0,
                facts |-> e.retainedFacts,
                hasRetained |-> TRUE,
                retainedFacts |-> e.retainedFacts
            ]
            newScopeGen == [s \in DOMAIN idx.scopeGen |->
                IF s = e.scope THEN newGen ELSE idx.scopeGen[s]
            ]
            nextIdx == [
                gen |-> newGen,
                scopeGen |-> newScopeGen,
                nextTicket |-> idx.nextTicket,
                files |-> [idx.files EXCEPT ![uri] = newEntry]
            ]
        IN [ok |-> TRUE, err |-> "", change |-> [gen |-> newGen, semanticChanged |-> FALSE, affected |-> {uri}], index |-> nextIdx]

(* Remove withdraws all facts and dependencies, releases capacity, and revokes tickets. *)
IndexRemove(idx, uri) ==
    LET e == idx.files[uri] IN
    IF ~e.present THEN
        [ok |-> TRUE, change |-> [gen |-> idx.gen, semanticChanged |-> FALSE, affected |-> {}], index |-> idx]
    ELSE
        LET newGen == idx.gen + 1
            effScope == IF e.fresh THEN e.scope ELSE e.oldScope
            effSyms == IF e.fresh THEN e.facts.symbols
                       ELSE IF e.hasRetained THEN e.retainedFacts.symbols
                       ELSE {}
            oldDeps == IF effScope # NoScope
                       THEN UNION {IndexDependents(idx, effScope, k).uris : k \in effSyms}
                       ELSE {}
            affected == ({uri} \cup oldDeps) \ {uri}
            touchedScopes == {s \in {e.scope, e.oldScope} : s \in DOMAIN idx.scopeGen}
            newScopeGen == [s \in DOMAIN idx.scopeGen |->
                IF s \in touchedScopes THEN newGen ELSE idx.scopeGen[s]
            ]
            nextIdx == [
                gen |-> newGen,
                scopeGen |-> newScopeGen,
                nextTicket |-> idx.nextTicket,
                files |-> [idx.files EXCEPT ![uri] = NoEntry]
            ]
        IN [ok |-> TRUE, change |-> [gen |-> newGen, semanticChanged |-> (effSyms # {}), affected |-> affected], index |-> nextIdx]

=============================================================================
