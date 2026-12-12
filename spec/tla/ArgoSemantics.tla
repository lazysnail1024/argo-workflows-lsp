---------------------------- MODULE ArgoSemantics ----------------------------
(***************************************************************************)
(* Layer 1 faithful specification of Argo Workflows domain semantics:      *)
(*   - internal/analysis/expr.go (versionFeatures, argumentValueDecision,  *)
(*     missingArguments, 9 version-gated rules from modeled-rules.json)    *)
(*   - internal/analysis/semantics.go (DAG cycle, acyclic bitset DP vs     *)
(*     cyclic DFS fallback, task/step/hooks/outputs visibility)            *)
(*   - internal/analysis/external.go (external templateRef /               *)
(*     workflowTemplateRef inheritance, caller/callee parameter union,     *)
(*     open vs closed referencePolicy)                                     *)
(*   - Cross-module visibility comparison against internal/analysis/       *)
(*     rename.go (collectLocalBindings)                                    *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences, ToolkitYamlAndSchema

CONSTANTS
    Nodes           \* Finite set of DAG task IDs, e.g. {1, 2, 3}

(***************************************************************************)
(* 1. All 9 Modeled Version-Gated Rules (expr.go:19-43, modeled-rules.json)*)
(***************************************************************************)
ConcreteVersions == {
    <<3, 1, 15>>, <<3, 2, 0>>, <<3, 2, 3>>, <<3, 2, 4>>, <<3, 2, 5>>,
    <<3, 3, 8>>, <<3, 3, 9>>, <<3, 4, 1>>, <<3, 4, 2>>, <<3, 4, 5>>,
    <<3, 4, 6>>, <<3, 4, 9>>, <<3, 4, 10>>, <<3, 4, 16>>, <<3, 4, 17>>,
    <<3, 5, 4>>, <<3, 5, 5>>, <<3, 7, 15>>, <<3, 7, 16>>,
    <<4, 0, 0>>, <<4, 0, 6>>, <<4, 0, 7>>, <<4, 1, 0>>
}

AutoVer == <<0, 0, 0>>
AllVersions == ConcreteVersions \cup {AutoVer}

VerAtLeast(v, minor, patch) ==
    IF v = AutoVer THEN TRUE
    ELSE (v[1] > 3) \/ (v[1] = 3 /\ (v[2] > minor \/ (v[2] = minor /\ v[3] >= patch)))

(* Exact mirror of internal/analysis/expr.go:29-37 versionFeatures *)
VersionFeatures(v) ==
    IF v = AutoVer THEN
        {"argumentValueFrom", "templateEmptyArguments", "argumentConfigMap",
         "dagOmitted", "workflowParametersJSON", "externalExit"}
    ELSE
        (IF VerAtLeast(v, 2, 0) THEN {"argumentValueFrom"} ELSE {})
        \cup (IF VerAtLeast(v, 2, 4) THEN {"templateEmptyArguments"} ELSE {})
        \cup (IF VerAtLeast(v, 2, 5) THEN {"argumentConfigMap"} ELSE {})
        \cup (IF VerAtLeast(v, 3, 9) THEN {"dagOmitted"} ELSE {})
        \cup (IF VerAtLeast(v, 4, 2) THEN {"workflowParametersJSON"} ELSE {})
        \cup (IF VerAtLeast(v, 4, 6) THEN {"externalExit"} ELSE {})
        \cup (IF VerAtLeast(v, 4, 10) THEN {"argumentOverwritesDefault"} ELSE {})
        \cup (IF VerAtLeast(v, 5, 5) \/ (v[1] = 3 /\ v[2] = 4 /\ v[3] >= 17)
              THEN {"argumentValueFromRestriction"} ELSE {})
        \cup (IF VerAtLeast(v, 7, 16) /\ v \notin {<<4,0,0>>, <<4,0,6>>}
              THEN {"absentOutputMarker"} ELSE {})

(* Exact mirror of internal/analysis/expr.go:44-56 argumentValueDecision *)
(* arg: [hasVal: BOOLEAN, valFrom: {"none", "configMap", "supplied", "event", "path", "expr"}] *)
ArgumentValueInvalid(arg, v, tmplKind) ==
    LET feats == VersionFeatures(v)
        hasFrom == arg.valFrom # "none"
        fromRestricted == hasFrom /\ ("argumentValueFromRestriction" \in feats) /\
                          (arg.valFrom \in {"path", "expr"})
    IN IF fromRestricted THEN TRUE
       ELSE IF (tmplKind /\ ("templateEmptyArguments" \in feats)) \/
               arg.hasVal \/
               (hasFrom /\ ("argumentValueFrom" \in feats))
            THEN FALSE
            ELSE TRUE

(* Exact mirror of internal/analysis/expr.go:57-106 missingArguments (parameters) *)
(* inParam: [hasDefault: BOOLEAN] *)
(* suppliedArg: [present: BOOLEAN, valKind: {"none", "literal", "absentMarker"}, hasConfigMap: BOOLEAN] *)
ParameterMissing(v, inParam, suppliedArg) ==
    LET feats == VersionFeatures(v)
        baseOpt == inParam.hasDefault
    IN IF suppliedArg.present /\ suppliedArg.valKind = "absentMarker" /\ ("absentOutputMarker" \in feats) THEN
           ~baseOpt
       ELSE IF suppliedArg.present /\ suppliedArg.valKind # "none" THEN
           FALSE
       ELSE IF suppliedArg.present THEN
           LET opt1 == IF "argumentOverwritesDefault" \in feats THEN FALSE ELSE baseOpt
               opt2 == IF suppliedArg.hasConfigMap /\ ("argumentConfigMap" \in feats) THEN TRUE ELSE opt1
           IN ~opt2
       ELSE
           ~baseOpt

(***************************************************************************)
(* 2. DAG Acyclic Bitset DP vs Cyclic DFS Fallback (semantics.go:437-540)  *)
(***************************************************************************)

(* Relational graph closure (fixed-point over finite Nodes) *)
RECURSIVE ReachStep(_, _, _)
ReachStep(edges, S, k) ==
    IF k = 0 THEN S
    ELSE ReachStep(edges, S \cup UNION {edges[u] : u \in S}, k - 1)

Reachable(edges, start) ==
    ReachStep(edges, edges[start], Cardinality(Nodes))

HasCycle(edges) ==
    \E u \in Nodes : u \in Reachable(edges, u)

(* Acyclic bitset DP from semantics.go:455-509:                            *)
(* A target t is "certainly reachable" from start iff there exists a path  *)
(* start -> v1 -> ... -> vk = t where EVERY intermediate node vi (including*)
(* t itself) is unambiguous (~ambig[vi]).                                  *)
RECURSIVE CertainStep(_, _, _, _)
CertainStep(edges, ambig, S, k) ==
    IF k = 0 THEN S
    ELSE LET next == UNION {{v \in edges[u] : ~ambig[v]} : u \in S}
         IN CertainStep(edges, ambig, S \cup next, k - 1)

BitsetCertain(edges, ambig, start) ==
    LET direct == {v \in edges[start] : ~ambig[v]}
    IN CertainStep(edges, ambig, direct, Cardinality(Nodes))

(* Exact DFS fallback semantics from semantics.go:513-538:                 *)
(* DFS tracks seen[node] = unc; explores (v, unc \/ ambig[v]) and upgrades *)
(* from unc=TRUE to unc=FALSE if a clean path exists.                      *)
(* We compute the exact fixed-point of pairs (node, unc) reachable from    *)
(* start along edges[start] with initial unc = FALSE.                      *)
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

(***************************************************************************)
(* 3. Cross-Feature Visibility: semantics.go vs rename.go (Target B!)      *)
(***************************************************************************)
(* Context locations inside a DAG task or Step:                            *)
(*   - "body": ordinary task/step fields (arguments, withParam, etc.)      *)
(*   - "hooks": lifecycle hooks on the task/step (hooks.*.expression/args) *)
(*   - "outputs": enclosing template outputs                               *)
TaskContexts == {"body", "hooks", "outputs"}

(* Visibility in internal/analysis/rename.go:525-535, 631-664:             *)
(*   - "body"    -> Reachable(edges, self)                                 *)
(*   - "hooks"   -> Reachable(edges, self) \cup {self}  (vis.withExtra!)   *)
(*   - "outputs" -> Nodes (all tasks in template)                          *)
RenameVisibleTasks(edges, self, ctx) ==
    IF ctx = "body" THEN Reachable(edges, self)
    ELSE IF ctx = "hooks" THEN Reachable(edges, self) \cup {self}
    ELSE Nodes

(* Fixed internal/analysis/semantics.go: scanHolder grants self visibility *)
(* inside lifecycle hooks, matching internal/analysis/rename.go.           *)
SemanticsVisibleTasks(edges, self, ctx) ==
    IF ctx = "body" THEN Reachable(edges, self)
    ELSE IF ctx = "hooks" THEN Reachable(edges, self) \cup {self}
    ELSE Nodes

(***************************************************************************)
(* State machine enumerating all graphs, version rules, and visibility     *)
(* contexts for exhaustive TLC verification.                               *)
(***************************************************************************)
VARIABLES
    checkMode,      \* "dag" (all graph/ambiguity/visibility combos) | "rules" (all version/arg/param combos)
    edges,          \* [Nodes -> SUBSET Nodes]
    ambig,          \* [Nodes -> BOOLEAN]
    ver,            \* Selected concrete version
    tmplKind,       \* BOOLEAN (WorkflowTemplate vs Workflow)
    arg,            \* Top-level argument record
    inParam,        \* Callee input parameter record
    supArg,         \* Caller supplied argument record
    selfNode,       \* Current DAG task being inspected
    taskCtx         \* "body" | "hooks" | "outputs"

vars == <<checkMode, edges, ambig, ver, tmplKind, arg, inParam, supArg, selfNode, taskCtx>>

ArgSpace == [hasVal: BOOLEAN, valFrom: {"none", "configMap", "supplied", "event", "path", "expr"}]
InParamSpace == [hasDefault: BOOLEAN]
SupArgSpace == [present: BOOLEAN, valKind: {"none", "literal", "absentMarker"}, hasConfigMap: BOOLEAN]

DefaultEdges == [n \in Nodes |-> {}]
DefaultAmbig == [n \in Nodes |-> FALSE]
DefaultArg == [hasVal |-> TRUE, valFrom |-> "none"]
DefaultInParam == [hasDefault |-> FALSE]
DefaultSupArg == [present |-> FALSE, valKind |-> "none", hasConfigMap |-> FALSE]

Init ==
    \/ /\ checkMode = "dag"
       /\ edges \in [Nodes -> SUBSET Nodes]
       /\ ambig \in [Nodes -> BOOLEAN]
       /\ selfNode \in Nodes
       /\ taskCtx \in TaskContexts
       /\ ver = <<3, 6, 0>>
       /\ tmplKind = FALSE
       /\ arg = DefaultArg
       /\ inParam = DefaultInParam
       /\ supArg = DefaultSupArg
    \/ /\ checkMode = "rules"
       /\ edges = DefaultEdges
       /\ ambig = DefaultAmbig
       /\ selfNode = 1
       /\ taskCtx = "body"
       /\ ver \in ConcreteVersions
       /\ tmplKind \in BOOLEAN
       /\ arg \in ArgSpace
       /\ inParam \in InParamSpace
       /\ supArg \in SupArgSpace

(* Static relational verification: single-step stutter checks every Init combination! *)
Next == UNCHANGED vars

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Verification Theorems & Invariants                                      *)
(***************************************************************************)

(* 1. Acyclic Bitset DP in semantics.go:437-509 is 100% equivalent to      *)
(*    cyclic DFS fallback in semantics.go:511-539 for ALL acyclic graphs   *)
(*    and ALL duplicate-declaration ambiguity assignments!                 *)
Inv_DAGBitsetMatchesDFS ==
    (~HasCycle(edges)) =>
        \A u \in Nodes :
            LET dfs == DFSResult(edges, ambig, u) IN
            /\ Reachable(edges, u) = dfs.reach
            /\ BitsetCertain(edges, ambig, u) = dfs.certain

(* 2. Auto version ("auto") is sound over-approximation: it NEVER rejects  *)
(*    an argument or parameter accepted by ANY supported concrete version! *)
Inv_AutoIsUnionSound ==
    /\ (~ArgumentValueInvalid(arg, ver, tmplKind)) => (~ArgumentValueInvalid(arg, AutoVer, tmplKind))
    /\ (~ParameterMissing(ver, inParam, supArg)) => (~ParameterMissing(AutoVer, inParam, supArg))

(* 3. Version-feature monotonicity boundaries match modeled-rules.json     *)
Inv_ModeledRuleBoundaries ==
    /\ ("argumentValueFrom" \in VersionFeatures(<<3, 2, 0>>))
    /\ ("argumentValueFrom" \notin VersionFeatures(<<3, 1, 15>>))
    /\ ("templateEmptyArguments" \in VersionFeatures(<<3, 2, 4>>))
    /\ ("templateEmptyArguments" \notin VersionFeatures(<<3, 2, 3>>))
    /\ ("argumentConfigMap" \in VersionFeatures(<<3, 2, 5>>))
    /\ ("argumentConfigMap" \notin VersionFeatures(<<3, 2, 4>>))
    /\ ("dagOmitted" \in VersionFeatures(<<3, 3, 9>>))
    /\ ("dagOmitted" \notin VersionFeatures(<<3, 3, 8>>))
    /\ ("workflowParametersJSON" \in VersionFeatures(<<3, 4, 2>>))
    /\ ("workflowParametersJSON" \notin VersionFeatures(<<3, 4, 1>>))
    /\ ("externalExit" \in VersionFeatures(<<3, 4, 6>>))
    /\ ("externalExit" \notin VersionFeatures(<<3, 4, 5>>))
    /\ ("argumentOverwritesDefault" \in VersionFeatures(<<3, 4, 10>>))
    /\ ("argumentOverwritesDefault" \notin VersionFeatures(<<3, 4, 9>>))
    /\ ("argumentValueFromRestriction" \in VersionFeatures(<<3, 4, 17>>))
    /\ ("argumentValueFromRestriction" \notin VersionFeatures(<<3, 4, 16>>))
    /\ ("argumentValueFromRestriction" \in VersionFeatures(<<3, 5, 5>>))
    /\ ("argumentValueFromRestriction" \notin VersionFeatures(<<3, 5, 4>>))
    /\ ("absentOutputMarker" \in VersionFeatures(<<3, 7, 16>>))
    /\ ("absentOutputMarker" \notin VersionFeatures(<<3, 7, 15>>))
    /\ ("absentOutputMarker" \notin VersionFeatures(<<4, 0, 0>>))
    /\ ("absentOutputMarker" \notin VersionFeatures(<<4, 0, 6>>))
    /\ ("absentOutputMarker" \in VersionFeatures(<<4, 0, 7>>))

(* 4. Cross-feature consistency: semantics.go diagnostics and rename.go    *)
(*    definition/rename bindings MUST agree on task visibility!            *)
Inv_SemanticsMatchesRenameVisibility ==
    SemanticsVisibleTasks(edges, selfNode, taskCtx) = RenameVisibleTasks(edges, selfNode, taskCtx)

=============================================================================
