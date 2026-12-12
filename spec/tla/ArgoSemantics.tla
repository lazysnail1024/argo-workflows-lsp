---------------------------- MODULE ArgoSemantics ----------------------------
(***************************************************************************)
(* Layer 1 formal specification of DAG bitset reachability equivalence     *)
(* in internal/analysis/semantics.go (analyzeLocalMulti):                  *)
(*   - Acyclic post-order bitset DP (semantics.go:471-556) vs              *)
(*     exact DFS fallback (semantics.go:558-604)                           *)
(*   - Verified exhaustively over all directed graphs and all              *)
(*     duplicate-declaration ambiguity assignments on Nodes.               *)
(*                                                                         *)
(* Static version-gated rules (modeled-rules.json) and semantics-vs-rename *)
(* visibility parity are verified directly against Go code via             *)
(* differential/property tests in internal/analysis/semantics_property_test.go.*)
(***************************************************************************)
EXTENDS Integers, FiniteSets

CONSTANTS
    Nodes           \* Finite set of DAG task name IDs, e.g. {1, 2, 3}

(* Relational graph closure (fixed-point over finite Nodes) *)
RECURSIVE ReachStep(_, _, _)
ReachStep(edges, S, k) ==
    IF k = 0 THEN S
    ELSE ReachStep(edges, S \cup UNION {edges[u] : u \in S}, k - 1)

Reachable(edges, start) ==
    ReachStep(edges, edges[start], Cardinality(Nodes))

HasCycle(edges) ==
    \E u \in Nodes : u \in Reachable(edges, u)

(* Acyclic bitset DP from semantics.go:473-540:                            *)
(* A target t is "certainly reachable" from start iff there exists a path  *)
(* start -> v1 -> ... -> vk = t where EVERY intermediate node vi           *)
(* (including t itself) is unambiguous (~ambig[vi]).                       *)
RECURSIVE CertainStep(_, _, _, _)
CertainStep(edges, ambig, S, k) ==
    IF k = 0 THEN S
    ELSE LET next == UNION {{v \in edges[u] : ~ambig[v]} : u \in S}
         IN CertainStep(edges, ambig, S \cup next, k - 1)

BitsetCertain(edges, ambig, start) ==
    LET direct == {v \in edges[start] : ~ambig[v]}
    IN CertainStep(edges, ambig, direct, Cardinality(Nodes))

(* Exact DFS fallback semantics from semantics.go:560-583:                 *)
(* Explores (v, unc \/ ambig[v]) and upgrades from unc=TRUE to unc=FALSE   *)
(* whenever an unambiguous path exists.                                    *)
RECURSIVE DFSStep(_, _, _, _)
DFSStep(edges, ambig, pairs, k) ==
    IF k = 0 THEN pairs
    ELSE LET next == UNION {
                {<<v, p[2] \/ ambig[v]>> : v \in edges[p[1]]} : p \in pairs
             }
         IN DFSStep(edges, ambig, pairs \cup next, k - 1)

DFSResult(edges, ambig, start) ==
    LET initPairs == {<<v, ambig[v]>> : v \in edges[start]}
        allPairs == DFSStep(edges, ambig, initPairs, Cardinality(Nodes))
    IN [
        reach |-> {p[1] : p \in allPairs},
        certain |-> {n \in Nodes : <<n, FALSE>> \in allPairs}
    ]

(* Per-occurrence direct taskRefs bitset query (semantics.go:522-540 vs    *)
(* 580-582), modeling duplicate DAG task occurrences with distinct refs.   *)
BitsetForRefs(edges, ambig, refs) ==
    [
        reach |-> refs \cup UNION {Reachable(edges, d) : d \in refs},
        certain |-> {d \in refs : ~ambig[d]}
                    \cup UNION {BitsetCertain(edges, ambig, d) : d \in {x \in refs : ~ambig[x]}}
    ]

DFSForRefs(edges, ambig, refs) ==
    LET initPairs == {<<v, ambig[v]>> : v \in refs}
        allPairs == DFSStep(edges, ambig, initPairs, Cardinality(Nodes))
    IN [
        reach |-> {p[1] : p \in allPairs},
        certain |-> {n \in Nodes : <<n, FALSE>> \in allPairs}
    ]

VARIABLES
    edges,          \* [Nodes -> SUBSET Nodes]
    ambig,          \* [Nodes -> BOOLEAN]
    occRefs         \* SUBSET Nodes (direct taskRefs[i] of a task occurrence)

vars == <<edges, ambig, occRefs>>

Init ==
    /\ edges \in [Nodes -> SUBSET Nodes]
    /\ ambig \in [Nodes -> BOOLEAN]
    /\ occRefs \in SUBSET Nodes

Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

(* Acyclic bitset DP is 100% equivalent to exact DFS fallback for ALL      *)
(* acyclic graphs, ALL ambiguity assignments, and ALL per-occurrence       *)
(* taskRefs[i] subsets.                                                    *)
Inv_DAGBitsetMatchesDFS ==
    (~HasCycle(edges)) =>
        /\ \A u \in Nodes :
            LET dfs == DFSResult(edges, ambig, u) IN
            /\ Reachable(edges, u) = dfs.reach
            /\ BitsetCertain(edges, ambig, u) = dfs.certain
        /\ BitsetForRefs(edges, ambig, occRefs) = DFSForRefs(edges, ambig, occRefs)

=============================================================================
