---- MODULE SafeRefactoringAndQueries ----
\* Phase 4 formal specification of safe refactoring, quick fixes, compatibility
\* explanation, and fault-tolerant CST recovery.
\*
\* Go sources modeled:
\*   - internal/analysis/rename.go   (collectLocalBindings, closed, renameControlPath,
\*                                    RenameLocal, resourceRenameInputs, selectResourceRename,
\*                                    resourceBindings, RenameResource)
\*   - internal/analysis/fixes.go    (noNewErrors, safePlan, SafeLocalPlan, SafeScopePlan,
\*                                    localEditBoundary, FieldFixes, ValueFixes, ConfigPin)
\*   - internal/analysis/schema.go   (ExplainCompatibility, versionSet intersection)
\*   - internal/analysis/recovery.go (cstField, cstValidateReadOnly, eofUnclosedFlowSuffix,
\*                                    recoverDocForReadOnly, parseCSTResource,
\*                                    RecoverDefinition, ResolveRecoveredExternalDefinitions)
\*   - internal/analysis/editor.go   (queryFieldOpts, domainDefinitions, References)

EXTENDS Integers, FiniteSets

CONSTANTS
    Versions,        \* Finite set of Argo release versions for compatibility bitset model
    Bug5Fixed,       \* TRUE when renameControlPath guards spec.templateDefaults bindings
    Bug6Fixed        \* TRUE when selectResourceRename/RenameResource guard unknown-NS WT decls

VARIABLES
    mode,            \* "idle" | "local_rename" | "resource_rename" | "fixes_and_compat" | "recovery"

    \* --- Mode 1: RenameLocal state ---
    lrTdBinding,     \* BOOLEAN: spec.templateDefaults contains binding-bearing field (dag/steps/inputs/outputs/hooks/onExit)
    lrStaticExt,     \* BOOLEAN: document has static templateRef call
    lrAliasOrMerge,  \* BOOLEAN: document has alias, merge key, or damaged node
    lrBlocked,       \* BOOLEAN: target symbol blocked by dynamic/$env/workflow.parameters.json
    lrSymKind,       \* "template" | "task" | "param"
    lrInDotExpr,     \* BOOLEAN: symbol referenced via dotted expression member (.x)
    lrNewIdent,      \* BOOLEAN: newName matches expressionName
    lrDotAdjacent,   \* BOOLEAN: dot+1 == span.Start (FALSE for "?." or whitespace)
    lrConflict,      \* BOOLEAN: newName collides with existing symbol
    lrAccepted,      \* BOOLEAN: RenameLocal returned a plan
    lrDanglingRef,   \* BOOLEAN: semantic reference left un-updated after RenameLocal
    lrExprBroken,    \* BOOLEAN: dot-to-bracket conversion corrupted syntax

    \* --- Mode 2: RenameResource state ---
    rrPolicy,        \* "open" | "closed"
    rrComplete,      \* BOOLEAN: scope complete
    rrKind,          \* "WT" | "CWT"
    rrTargetNS,      \* "nsA" | "unknown"
    rrOtherNS,       \* "none" | "nsA" | "nsB" | "unknown"
    rrOtherName,     \* "old" | "new" | "other"
    rrCallerNS,      \* "nsA" | "unknown"
    rrCallerTarget,  \* "old" | "new"
    rrCallerExact,   \* BOOLEAN: caller ref is exact and non-shared
    rrSchemaOnly,    \* BOOLEAN: scope contains schema-only resource
    rrInline,        \* BOOLEAN: resource contains inline template
    rrAccepted,      \* BOOLEAN: RenameResource returned plans
    rrCaptured,      \* BOOLEAN: unresolved ref to newName was captured
    rrUnknownNSRisk, \* BOOLEAN: unknown-NS WorkflowTemplate threatens old uniqueness or new conflict

    \* --- Mode 3: Fixes, SafePlan & ExplainCompatibility state ---
    fxIncomplete,    \* BOOLEAN: NotEvaluated # {} or IncompleteScopes
    fxBoundaryMut,   \* BOOLEAN: edit changes localEditBoundary
    fxBeforeErr,     \* 0..2 error count for diagnostic key K1
    fxAfterErr,      \* 0..2 error count for diagnostic key K1
    fxBeforeErr2,    \* 0..2 error count for diagnostic key K2
    fxAfterErr2,     \* 0..2 error count for diagnostic key K2
    fxTargetCleared, \* BOOLEAN: target diagnostic eliminated
    fxExtDefCount,   \* 0..2: len(ExternalDefinitions) after edit for WF_TEMPLATE_REF_UNRESOLVED
    fxLocalOK,       \* BOOLEAN: SafeLocalPlan accepted
    fxScopeOK,       \* BOOLEAN: SafeScopePlan accepted
    fxValueFixOK,    \* BOOLEAN: ValueFixes emitted fix
    cmSchemaSet,     \* SUBSET Versions
    cmSemanticSet,   \* SUBSET Versions
    cmCandidates,    \* SUBSET Versions
    cmHasUnknown,    \* BOOLEAN
    cmModeledComp,   \* BOOLEAN
    cmSelVer,        \* element of Versions
    cmSelSchemaAcc,  \* BOOLEAN
    cmSelModeledAcc, \* BOOLEAN

    \* --- Mode 4: CST Recovery state ---
    rcComplete,      \* BOOLEAN: prior.Complete()
    rcIsLast,        \* BOOLEAN: priorIdx == len(docs)-1
    rcUnsafeCST,     \* BOOLEAN: alias, anchor, explicit tag, or merge key present
    rcEOFKind,       \* "mapping" | "flow1" | "flow2" | "flow3" | "bareKey" | "unclosedQuote"
    rcKeyCount,      \* 0..2 (0=cstAbsent, 1=cstUnique, 2=cstDuplicate)
    rcMetaPresent,   \* BOOLEAN: metadata mapping present in root
    rcClusterRef,    \* BOOLEAN: clusterScope: true
    rcSpanInOrig,    \* BOOLEAN: span within [docStart, origEnd)
    rcTargetShared,  \* BOOLEAN: target declaration is shared via anchor
    rcReturned       \* BOOLEAN: RecoverDefinition / ResolveRecoveredExternalDefinitions returned a location

vars == <<
    mode,
    lrTdBinding, lrStaticExt, lrAliasOrMerge, lrBlocked, lrSymKind,
    lrInDotExpr, lrNewIdent, lrDotAdjacent, lrConflict,
    lrAccepted, lrDanglingRef, lrExprBroken,
    rrPolicy, rrComplete, rrKind, rrTargetNS, rrOtherNS, rrOtherName,
    rrCallerNS, rrCallerTarget, rrCallerExact, rrSchemaOnly, rrInline,
    rrAccepted, rrCaptured, rrUnknownNSRisk,
    fxIncomplete, fxBoundaryMut, fxBeforeErr, fxAfterErr, fxBeforeErr2, fxAfterErr2,
    fxTargetCleared, fxExtDefCount, fxLocalOK, fxScopeOK, fxValueFixOK,
    cmSchemaSet, cmSemanticSet, cmCandidates, cmHasUnknown, cmModeledComp,
    cmSelVer, cmSelSchemaAcc, cmSelModeledAcc,
    rcComplete, rcIsLast, rcUnsafeCST, rcEOFKind, rcKeyCount,
    rcMetaPresent, rcClusterRef, rcSpanInOrig, rcTargetShared, rcReturned
>>

Init ==
    /\ mode = "idle"
    /\ lrTdBinding = FALSE
    /\ lrStaticExt = FALSE
    /\ lrAliasOrMerge = FALSE
    /\ lrBlocked = FALSE
    /\ lrSymKind = "template"
    /\ lrInDotExpr = FALSE
    /\ lrNewIdent = TRUE
    /\ lrDotAdjacent = TRUE
    /\ lrConflict = FALSE
    /\ lrAccepted = FALSE
    /\ lrDanglingRef = FALSE
    /\ lrExprBroken = FALSE
    /\ rrPolicy = "closed"
    /\ rrComplete = TRUE
    /\ rrKind = "WT"
    /\ rrTargetNS = "nsA"
    /\ rrOtherNS = "none"
    /\ rrOtherName = "other"
    /\ rrCallerNS = "nsA"
    /\ rrCallerTarget = "old"
    /\ rrCallerExact = TRUE
    /\ rrSchemaOnly = FALSE
    /\ rrInline = FALSE
    /\ rrAccepted = FALSE
    /\ rrCaptured = FALSE
    /\ rrUnknownNSRisk = FALSE
    /\ fxIncomplete = FALSE
    /\ fxBoundaryMut = FALSE
    /\ fxBeforeErr = 0
    /\ fxAfterErr = 0
    /\ fxBeforeErr2 = 0
    /\ fxAfterErr2 = 0
    /\ fxTargetCleared = FALSE
    /\ fxExtDefCount = 0
    /\ fxLocalOK = FALSE
    /\ fxScopeOK = FALSE
    /\ fxValueFixOK = FALSE
    /\ cmSchemaSet = {}
    /\ cmSemanticSet = {}
    /\ cmCandidates = {}
    /\ cmHasUnknown = FALSE
    /\ cmModeledComp = TRUE
    /\ cmSelVer \in Versions
    /\ cmSelSchemaAcc = FALSE
    /\ cmSelModeledAcc = FALSE
    /\ rcComplete = FALSE
    /\ rcIsLast = TRUE
    /\ rcUnsafeCST = FALSE
    /\ rcEOFKind = "mapping"
    /\ rcKeyCount = 1
    /\ rcMetaPresent = TRUE
    /\ rcClusterRef = FALSE
    /\ rcSpanInOrig = TRUE
    /\ rcTargetShared = FALSE
    /\ rcReturned = FALSE

\* =========================================================================
\* 1. RenameLocal (internal/analysis/rename.go:415-459, 679-748, 826-864)
\* =========================================================================
EvalLocalRename ==
    /\ mode = "idle"
    /\ \E tdBind \in BOOLEAN,
          statExt \in BOOLEAN,
          aliasM \in BOOLEAN,
          blocked \in BOOLEAN,
          kind \in {"template", "task", "param"},
          dotExpr \in BOOLEAN,
          newIdent \in BOOLEAN,
          dotAdj \in BOOLEAN,
          conflict \in BOOLEAN :
        LET
            \* closed(root) checks aliases/merges/damaged + renameControlPath.
            \* Bug #5: before fix, renameControlPath ignores spec.templateDefaults bindings.
            closedOK ==
                /\ ~aliasM
                /\ ~(Bug5Fixed /\ tdBind)
            \* renameSelection checks staticExternalCalls (non-template refused) & blocked
            selOK ==
                /\ closedOK
                /\ ~(statExt /\ kind # "template")
                /\ ~blocked
            \* RenameLocal checks conflict and dot-to-bracket adjacency
            convertNeedsBracket == dotExpr /\ ~newIdent
            convertOK == ~convertNeedsBracket \/ dotAdj
            accepted == selOK /\ ~conflict /\ convertOK
            \* Semantic ground truth: if spec.templateDefaults holds a binding (e.g.
            \* templateDefaults.dag.tasks[*].template or outputs.*.globalName),
            \* collectLocalBindings did not bind it, leaving a dangling/unmodeled ref!
            dangling == accepted /\ tdBind
            exprBroken == accepted /\ convertNeedsBracket /\ ~dotAdj
        IN
        /\ mode' = "local_rename"
        /\ lrTdBinding' = tdBind
        /\ lrStaticExt' = statExt
        /\ lrAliasOrMerge' = aliasM
        /\ lrBlocked' = blocked
        /\ lrSymKind' = kind
        /\ lrInDotExpr' = dotExpr
        /\ lrNewIdent' = newIdent
        /\ lrDotAdjacent' = dotAdj
        /\ lrConflict' = conflict
        /\ lrAccepted' = accepted
        /\ lrDanglingRef' = dangling
        /\ lrExprBroken' = exprBroken
        /\ UNCHANGED <<
            rrPolicy, rrComplete, rrKind, rrTargetNS, rrOtherNS, rrOtherName,
            rrCallerNS, rrCallerTarget, rrCallerExact, rrSchemaOnly, rrInline,
            rrAccepted, rrCaptured, rrUnknownNSRisk,
            fxIncomplete, fxBoundaryMut, fxBeforeErr, fxAfterErr, fxBeforeErr2, fxAfterErr2,
            fxTargetCleared, fxExtDefCount, fxLocalOK, fxScopeOK, fxValueFixOK,
            cmSchemaSet, cmSemanticSet, cmCandidates, cmHasUnknown, cmModeledComp,
            cmSelVer, cmSelSchemaAcc, cmSelModeledAcc,
            rcComplete, rcIsLast, rcUnsafeCST, rcEOFKind, rcKeyCount,
            rcMetaPresent, rcClusterRef, rcSpanInOrig, rcTargetShared, rcReturned
           >>

\* =========================================================================
\* 2. RenameResource (internal/analysis/rename.go:903-1111)
\* =========================================================================
EvalResourceRename ==
    /\ mode = "idle"
    /\ \E pol \in {"open", "closed"},
          comp \in BOOLEAN,
          kind \in {"WT", "CWT"},
          tNS \in {"nsA", "unknown"},
          oNS \in {"none", "nsA", "nsB", "unknown"},
          oName \in {"old", "new", "other"},
          cNS \in {"nsA", "unknown"},
          cTgt \in {"old", "new"},
          cExact \in BOOLEAN,
          schOnly \in BOOLEAN,
          inl \in BOOLEAN :
        LET
            \* Canonical effective namespace: CWT has cluster scope (""), WT uses namespace.
            effTNS == IF kind = "CWT" THEN "cluster" ELSE tNS
            effONS == IF oNS = "none" THEN "none"
                      ELSE IF kind = "CWT" THEN "cluster" ELSE oNS
            effCNS == IF kind = "CWT" THEN "cluster" ELSE cNS
            \* resourceRenameInputs checks: complete, !schemaOnly, !inline,
            \* and every WT caller has known static namespace.
            inputsOK ==
                /\ pol = "closed"
                /\ comp
                /\ ~schOnly
                /\ ~inl
                /\ ~(kind = "WT" /\ cNS = "unknown")
            \* selectResourceRename checks: target WT has staticNS, unique decl for target ID,
            \* and every matching occurrence is exactResName.
            targetNSOK == ~(kind = "WT" /\ tNS = "unknown")
            dupOldDecl == (oNS # "none") /\ (effONS = effTNS) /\ (oName = "old")
            unknownOldDecl == (kind = "WT") /\ (oNS = "unknown") /\ (oName = "old")
            unknownNewDecl == (kind = "WT") /\ (oNS = "unknown") /\ (oName = "new")
            callerMatchesOld == (cTgt = "old") /\ (effCNS = effTNS)
            exactOK == ~callerMatchesOld \/ cExact
            \* RenameResource checks: no existing decl at newName
            conflictNewDecl == (oNS # "none") /\ (effONS = effTNS) /\ (oName = "new")
            \* resourceBindings post-check:
            \* Before: caller targeting "new" in same NS resolves to other decl if (effONS = effTNS /\ oName = "new"),
            \* else "unresolved". After rename of target old->new, if caller targets "new" in same NS and there was
            \* no prior decl at "new", caller NOW binds to target! resourceBindings detects this and refuses.
            callerCapturesNew == (cTgt = "new") /\ (effCNS = effTNS) /\ ~conflictNewDecl
            \* Bug #6: before fix, unknown-namespace WT declarations with name old or new were ignored.
            unknownDeclGuard == ~(Bug6Fixed /\ (unknownOldDecl \/ unknownNewDecl))
            accepted ==
                /\ inputsOK
                /\ targetNSOK
                /\ ~dupOldDecl
                /\ exactOK
                /\ ~conflictNewDecl
                /\ ~callerCapturesNew
                /\ unknownDeclGuard
            unknownRisk == accepted /\ (unknownOldDecl \/ unknownNewDecl)
        IN
        /\ mode' = "resource_rename"
        /\ rrPolicy' = pol
        /\ rrComplete' = comp
        /\ rrKind' = kind
        /\ rrTargetNS' = tNS
        /\ rrOtherNS' = oNS
        /\ rrOtherName' = oName
        /\ rrCallerNS' = cNS
        /\ rrCallerTarget' = cTgt
        /\ rrCallerExact' = cExact
        /\ rrSchemaOnly' = schOnly
        /\ rrInline' = inl
        /\ rrAccepted' = accepted
        /\ rrCaptured' = (accepted /\ callerCapturesNew)
        /\ rrUnknownNSRisk' = unknownRisk
        /\ UNCHANGED <<
            lrTdBinding, lrStaticExt, lrAliasOrMerge, lrBlocked, lrSymKind,
            lrInDotExpr, lrNewIdent, lrDotAdjacent, lrConflict,
            lrAccepted, lrDanglingRef, lrExprBroken,
            fxIncomplete, fxBoundaryMut, fxBeforeErr, fxAfterErr, fxBeforeErr2, fxAfterErr2,
            fxTargetCleared, fxExtDefCount, fxLocalOK, fxScopeOK, fxValueFixOK,
            cmSchemaSet, cmSemanticSet, cmCandidates, cmHasUnknown, cmModeledComp,
            cmSelVer, cmSelSchemaAcc, cmSelModeledAcc,
            rcComplete, rcIsLast, rcUnsafeCST, rcEOFKind, rcKeyCount,
            rcMetaPresent, rcClusterRef, rcSpanInOrig, rcTargetShared, rcReturned
           >>

\* =========================================================================
\* 3. Fixes (noNewErrors, SafeLocalPlan, SafeScopePlan, ValueFixes)
\*    + ExplainCompatibility (internal/analysis/fixes.go, schema.go)
\* =========================================================================
EvalFixesAndCompat ==
    /\ mode = "idle"
    /\ \E inc \in BOOLEAN,
          bMut \in BOOLEAN,
          b1 \in 0..2, a1 \in 0..2,
          b2 \in 0..1, a2 \in 0..1,
          cleared \in BOOLEAN,
          extDefs \in 0..2,
          sSet \in SUBSET Versions,
          mSet \in SUBSET Versions,
          hasUnk \in BOOLEAN,
          selV \in Versions :
        LET
            noNew == (a1 <= b1) /\ (a2 <= b2)
            safePlanOK == ~inc /\ noNew
            localOK == safePlanOK /\ ~bMut
            scopeOK == ~inc /\ noNew
            valFixOK == (localOK \/ scopeOK) /\ cleared /\ (extDefs = 1)
            both == sSet \cap mSet
        IN
        /\ mode' = "fixes_and_compat"
        /\ fxIncomplete' = inc
        /\ fxBoundaryMut' = bMut
        /\ fxBeforeErr' = b1
        /\ fxAfterErr' = a1
        /\ fxBeforeErr2' = b2
        /\ fxAfterErr2' = a2
        /\ fxTargetCleared' = cleared
        /\ fxExtDefCount' = extDefs
        /\ fxLocalOK' = localOK
        /\ fxScopeOK' = scopeOK
        /\ fxValueFixOK' = valFixOK
        /\ cmSchemaSet' = sSet
        /\ cmSemanticSet' = mSet
        /\ cmCandidates' = both
        /\ cmHasUnknown' = hasUnk
        /\ cmModeledComp' = ~hasUnk
        /\ cmSelVer' = selV
        /\ cmSelSchemaAcc' = (selV \in sSet)
        /\ cmSelModeledAcc' = (selV \in mSet)
        /\ UNCHANGED <<
            lrTdBinding, lrStaticExt, lrAliasOrMerge, lrBlocked, lrSymKind,
            lrInDotExpr, lrNewIdent, lrDotAdjacent, lrConflict,
            lrAccepted, lrDanglingRef, lrExprBroken,
            rrPolicy, rrComplete, rrKind, rrTargetNS, rrOtherNS, rrOtherName,
            rrCallerNS, rrCallerTarget, rrCallerExact, rrSchemaOnly, rrInline,
            rrAccepted, rrCaptured, rrUnknownNSRisk,
            rcComplete, rcIsLast, rcUnsafeCST, rcEOFKind, rcKeyCount,
            rcMetaPresent, rcClusterRef, rcSpanInOrig, rcTargetShared, rcReturned
           >>

\* =========================================================================
\* 4. Fault-tolerant CST Recovery (internal/analysis/recovery.go)
\* =========================================================================
EvalRecovery ==
    /\ mode = "idle"
    /\ \E comp \in BOOLEAN,
          isLast \in BOOLEAN,
          unsafe \in BOOLEAN,
          eofK \in {"mapping", "flow1", "flow2", "flow3", "bareKey", "unclosedQuote"},
          kCnt \in 0..2,
          metaP \in BOOLEAN,
          clRef \in BOOLEAN,
          inOrig \in BOOLEAN,
          shared \in BOOLEAN :
        LET
            \* recoverDocForReadOnly:
            \* - Mapping root: only requires !unsafe
            \* - Error root: requires !comp /\ isLast /\ eofK \in {"flow1", "flow2", "bareKey"} /\ !unsafe
            docRecOK ==
                IF eofK = "mapping" THEN ~unsafe
                ELSE ~comp /\ isLast /\ eofK \in {"flow1", "flow2", "bareKey"} /\ ~unsafe
            \* cstField lattice: unique iff kCnt == 1
            fieldUnique == (kCnt = 1)
            \* parseCSTResource: absent metadata is only trusted when doc is complete
            nsKnown == metaP \/ comp
            nsOK == clRef \/ nsKnown
            \* safeSpan + sharedAt guard
            returned == docRecOK /\ fieldUnique /\ nsOK /\ inOrig /\ ~shared
        IN
        /\ mode' = "recovery"
        /\ rcComplete' = comp
        /\ rcIsLast' = isLast
        /\ rcUnsafeCST' = unsafe
        /\ rcEOFKind' = eofK
        /\ rcKeyCount' = kCnt
        /\ rcMetaPresent' = metaP
        /\ rcClusterRef' = clRef
        /\ rcSpanInOrig' = inOrig
        /\ rcTargetShared' = shared
        /\ rcReturned' = returned
        /\ UNCHANGED <<
            lrTdBinding, lrStaticExt, lrAliasOrMerge, lrBlocked, lrSymKind,
            lrInDotExpr, lrNewIdent, lrDotAdjacent, lrConflict,
            lrAccepted, lrDanglingRef, lrExprBroken,
            rrPolicy, rrComplete, rrKind, rrTargetNS, rrOtherNS, rrOtherName,
            rrCallerNS, rrCallerTarget, rrCallerExact, rrSchemaOnly, rrInline,
            rrAccepted, rrCaptured, rrUnknownNSRisk,
            fxIncomplete, fxBoundaryMut, fxBeforeErr, fxAfterErr, fxBeforeErr2, fxAfterErr2,
            fxTargetCleared, fxExtDefCount, fxLocalOK, fxScopeOK, fxValueFixOK,
            cmSchemaSet, cmSemanticSet, cmCandidates, cmHasUnknown, cmModeledComp,
            cmSelVer, cmSelSchemaAcc, cmSelModeledAcc
           >>

Done ==
    /\ mode # "idle"
    /\ UNCHANGED vars

Next ==
    \/ EvalLocalRename
    \/ EvalResourceRename
    \/ EvalFixesAndCompat
    \/ EvalRecovery
    \/ Done

Spec == Init /\ [][Next]_vars

\* =========================================================================
\* Safety Invariants
\* =========================================================================

\* Local rename must never leave dangling semantic references (catches Bug #5)
\* or bypass external-call or alias/merge boundaries.
Inv_LocalRenameSound ==
    (mode = "local_rename" /\ lrAccepted) =>
        /\ ~lrDanglingRef
        /\ ~lrExprBroken
        /\ ~lrAliasOrMerge
        /\ ~lrBlocked
        /\ ~lrConflict
        /\ ~(lrStaticExt /\ lrSymKind # "template")

\* Resource rename must require closed policy, complete scope, exact non-shared
\* references, no capture of unresolved uses, and no unknown-namespace WT
\* declarations threatening uniqueness or target name conflicts (catches Bug #6).
Inv_ResourceRenameSound ==
    (mode = "resource_rename" /\ rrAccepted) =>
        /\ rrPolicy = "closed"
        /\ rrComplete
        /\ ~rrSchemaOnly
        /\ ~rrInline
        /\ ~rrCaptured
        /\ ~rrUnknownNSRisk

\* SafeLocalPlan, SafeScopePlan, ValueFixes, and ExplainCompatibility soundness.
Inv_FixesAndCompatSound ==
    (mode = "fixes_and_compat") =>
        /\ (fxLocalOK => (~fxIncomplete /\ ~fxBoundaryMut /\ fxAfterErr <= fxBeforeErr /\ fxAfterErr2 <= fxBeforeErr2))
        /\ (fxScopeOK => (~fxIncomplete /\ fxAfterErr <= fxBeforeErr /\ fxAfterErr2 <= fxBeforeErr2))
        /\ (fxValueFixOK => (~fxIncomplete /\ fxTargetCleared /\ fxExtDefCount = 1))
        /\ cmCandidates = (cmSchemaSet \cap cmSemanticSet)
        /\ cmModeledComp = ~cmHasUnknown
        /\ cmSelSchemaAcc = (cmSelVer \in cmSchemaSet)
        /\ cmSelModeledAcc = (cmSelVer \in cmSemanticSet)
        /\ ((cmSelVer \in cmCandidates) <=> (cmSelSchemaAcc /\ cmSelModeledAcc))

\* Fault-tolerant CST recovery never returns targets from unsafe CSTs,
\* duplicate keys, unclosed depth > 2 / quotes, synthetic EOF bytes,
\* shared anchor origins, or absent metadata on an incomplete doc.
Inv_RecoverySound ==
    (mode = "recovery" /\ rcReturned) =>
        /\ ~rcUnsafeCST
        /\ rcKeyCount = 1
        /\ rcEOFKind \in {"mapping", "flow1", "flow2", "bareKey"}
        /\ rcSpanInOrig
        /\ ~rcTargetShared
        /\ (rcClusterRef \/ rcMetaPresent \/ rcComplete)

====
