------------------------ MODULE ToolkitYamlAndSchema ------------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit YAML/Schema stack:   *)
(*   - yamlview: fault-tolerant CST (Complete, Damaged, duplicate keys)    *)
(*   - yamlvalue: bounded alias/merge projection + provenance              *)
(*     (exact / derived / ambiguous + Shared anchor spans)                 *)
(*   - schemavalidate & schemaquery: multi-branch version schema checks    *)
(* Derived directly from contracts/toolkit-design-8.md (lines 39-210).     *)
(***************************************************************************)
EXTENDS Integers, FiniteSets

OriginKinds == {"exact", "derived", "ambiguous"}

(* Location provenance propagation rule matching internal/analysis/facts.go *)
(* and contracts/toolkit-design-8.md lines 116-117:                         *)
(*   - If parent origin is not "exact", child inherits parent origin        *)
(*   - If child span is inside any reused anchor span (Shared), it becomes  *)
(*     "derived" and is NOT an independent edit target.                     *)
EffectiveOrigin(parentOrigin, childOrigin, isShared) ==
    LET base == IF parentOrigin # "exact" THEN parentOrigin ELSE childOrigin
    IN IF isShared THEN "derived" ELSE base

(* Whether a source location may be independently edited (fixes / rename) *)
IsIndependentEditTarget(origin, isShared, isDamaged) ==
    (origin = "exact") /\ (~isShared) /\ (~isDamaged)

(* Bounded projection admission check (contracts/toolkit-design-8.md:114) *)
ProjectionAdmitted(docComplete, expandedNodes, maxNodes, hasExplicitTag, rejectExplicitTags) ==
    /\ docComplete
    /\ expandedNodes <= maxNodes
    /\ ~(hasExplicitTag /\ rejectExplicitTags)

(* Multi-branch schema query soundness:                                   *)
(* ErrBudget / ErrUnsupported never masquerade as a complete answer.      *)
SchemaQueryComplete(hitBudget, hitUnsupported) ==
    (~hitBudget) /\ (~hitUnsupported)

=============================================================================
