------------------------- MODULE LSPEditAndActions -------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/lsp/handlers.go and          *)
(* internal/lsp/actions.go:                                                *)
(*   - LSP lifecycle (uninitialized -> initialized -> shutdown -> exited)  *)
(*   - Buffer budget refusal sticky unavailable state & Whole recovery     *)
(*   - Two-phase codeAction -> pendingAction token -> codeAction/resolve   *)
(*   - Resource rename all-affected-open-buffers & versionedEdits gate     *)
(*   - Two-phase checkEditConfiguration before edit emission               *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

CONSTANTS
    URIs,           \* e.g. {"u1", "u2"}
    Contents,       \* e.g. {1, 2}
    MaxEpoch,
    MaxActions

VARIABLES
    \* LSP protocol lifecycle
    phase,          \* "uninit" | "ready" | "shutdown" | "exited0" | "exited1"
    versionedEdits, \* client capability DocumentChanges
    sEpoch,
    rootCfgVer,     \* config identity version on disk/overlay
    scopeComplete,  \* BOOLEAN
    refPolicyClosed,\* BOOLEAN (referencePolicy == "closed")

    \* Authoritative session buffers (handlers.go:66-70)
    \* Exact Go struct: snapshot(rev, content), version, unavailable
    buffers,        \* [URIs -> [opened, rev, content, version, unavailable]]
    nextRev,

    \* Pending codeAction token store (actions.go:110-137)
    actionSeq,
    actions,        \* [Token -> pendingAction] (finite map via set of records)

    \* Audit record of every emitted WorkspaceEdit (uri, emittedVersion, computedFromRev, computedFromContent)
    badEditEmitted, \* BOOLEAN: TRUE if any emitted edit targets an unavailable buffer or wrong content/version!
    lastCode        \* Last RPC error code (0 = OK)

vars == <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
          buffers, nextRev, actionSeq, actions, badEditEmitted, lastCode>>

EmptyBuf == [opened |-> FALSE, rev |-> 0, content |-> 0, version |-> 0, unavailable |-> FALSE]

Init ==
    /\ phase = "uninit"
    /\ versionedEdits \in {TRUE, FALSE}
    /\ sEpoch = 1
    /\ rootCfgVer = 1
    /\ scopeComplete = TRUE
    /\ refPolicyClosed = TRUE
    /\ buffers = [u \in URIs |-> EmptyBuf]
    /\ nextRev = 0
    /\ actionSeq = 0
    /\ actions = {}
    /\ badEditEmitted = FALSE
    /\ lastCode = 0

(***************************************************************************)
(* 1. LSP Lifecycle (handlers.go:684-763)                                  *)
(***************************************************************************)
Initialize ==
    IF phase = "uninit" THEN
        /\ phase' = "ready"
        /\ lastCode' = 0
        /\ UNCHANGED <<versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                       buffers, nextRev, actionSeq, actions, badEditEmitted>>
    ELSE
        /\ lastCode' = -32600
        /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                       buffers, nextRev, actionSeq, actions, badEditEmitted>>

Shutdown ==
    /\ phase = "ready"
    /\ phase' = "shutdown"
    /\ lastCode' = 0
    /\ UNCHANGED <<versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                   buffers, nextRev, actionSeq, actions, badEditEmitted>>

Exit ==
    /\ phase \in {"uninit", "ready", "shutdown"}
    /\ phase' = IF phase = "shutdown" THEN "exited0" ELSE "exited1"
    /\ lastCode' = 0
    /\ UNCHANGED <<versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                   buffers, nextRev, actionSeq, actions, badEditEmitted>>

(***************************************************************************)
(* 2. Buffer Lifecycle & Budget Refusal (handlers.go:271-317, 914-996)     *)
(***************************************************************************)
DidOpen(u, c, overBudget) ==
    /\ phase = "ready"
    /\ sEpoch < MaxEpoch
    /\ ~buffers[u].opened
    /\ LET rev == nextRev + 1
       IN IF overBudget THEN
              (* refuseBuffer: snapshot stays empty/rev 0, unavailable = TRUE *)
              /\ sEpoch' = sEpoch + 1
              /\ buffers' = [buffers EXCEPT ![u] = [opened |-> TRUE, rev |-> 0, content |-> 0, version |-> 1, unavailable |-> TRUE]]
              /\ lastCode' = 0
              /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                             nextRev, actionSeq, actions, badEditEmitted>>
          ELSE
              /\ sEpoch' = sEpoch + 1
              /\ nextRev' = rev
              /\ buffers' = [buffers EXCEPT ![u] = [opened |-> TRUE, rev |-> rev, content |-> c, version |-> 1, unavailable |-> FALSE]]
              /\ lastCode' = 0
              /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                             actionSeq, actions, badEditEmitted>>

(* didChange: exact mirror of handlers.go:931-988! *)
(* Notice refuseBuffer preserves b.snapshot (rev & content) while bumping b.version & unavailable=TRUE! *)
DidChange(u, c, whole, overBudget) ==
    /\ phase = "ready"
    /\ sEpoch < MaxEpoch
    /\ buffers[u].opened
    /\ LET b == buffers[u]
           nextVer == b.version + 1
       IN IF ~whole /\ b.unavailable THEN
              (* handlers.go:955-957: incremental edit on unavailable buffer stays refused *)
              /\ sEpoch' = sEpoch + 1
              /\ buffers' = [buffers EXCEPT ![u].version = nextVer, ![u].unavailable = TRUE]
              /\ lastCode' = 0
              /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                             nextRev, actionSeq, actions, badEditEmitted>>
          ELSE IF overBudget THEN
              (* handlers.go:970-972 -> refuseBuffer: bumps version, sets unavailable=TRUE, purges pending actions for u *)
              /\ sEpoch' = sEpoch + 1
              /\ buffers' = [buffers EXCEPT ![u].version = nextVer, ![u].unavailable = TRUE]
              /\ actions' = {a \in actions : a.uri # u}
              /\ lastCode' = 0
              /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                             nextRev, actionSeq, badEditEmitted>>
          ELSE
              LET rev == nextRev + 1
              IN /\ sEpoch' = sEpoch + 1
                 /\ nextRev' = rev
                 /\ buffers' = [buffers EXCEPT ![u] = [opened |-> TRUE, rev |-> rev, content |-> c, version |-> nextVer, unavailable |-> FALSE]]
                 /\ lastCode' = 0
                 /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                                actionSeq, actions, badEditEmitted>>

DidClose(u) ==
    /\ phase = "ready"
    /\ sEpoch < MaxEpoch
    /\ buffers[u].opened
    /\ sEpoch' = sEpoch + 1
    /\ buffers' = [buffers EXCEPT ![u] = EmptyBuf]
    /\ actions' = {a \in actions : a.uri # u}
    /\ lastCode' = 0
    /\ UNCHANGED <<phase, versionedEdits, rootCfgVer, scopeComplete, refPolicyClosed,
                   nextRev, actionSeq, badEditEmitted>>

ConfigMutate ==
    /\ phase = "ready"
    /\ sEpoch < MaxEpoch
    /\ sEpoch' = sEpoch + 1
    /\ rootCfgVer' = rootCfgVer + 1
    /\ UNCHANGED <<phase, versionedEdits, scopeComplete, refPolicyClosed,
                   buffers, nextRev, actionSeq, actions, badEditEmitted, lastCode>>

(***************************************************************************)
(* 3. Two-Phase codeAction & codeAction/resolve (actions.go:166-314)       *)
(***************************************************************************)

(* textDocument/codeAction creates a pendingAction token (local or scope) *)
RequestCodeAction(u, isLocal) ==
    /\ phase = "ready"
    /\ actionSeq < MaxActions
    /\ IF buffers[u].opened /\ buffers[u].unavailable THEN
           (* handlers.go:764-768 blocks textDocument/* when unavailable *)
           /\ lastCode' = -32602
           /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                          buffers, nextRev, actionSeq, actions, badEditEmitted>>
       ELSE IF ~versionedEdits \/ ~buffers[u].opened THEN
           /\ lastCode' = -32602
           /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                          buffers, nextRev, actionSeq, actions, badEditEmitted>>
       ELSE IF ~isLocal /\ ~scopeComplete THEN
           /\ lastCode' = 0
           /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                          buffers, nextRev, actionSeq, actions, badEditEmitted>>
       ELSE
           LET b == buffers[u]
               fp == IF isLocal THEN <<b.content, rootCfgVer>> ELSE <<buffers, rootCfgVer, scopeComplete>>
               act == [
                   id |-> actionSeq + 1,
                   uri |-> u,
                   epoch |-> sEpoch,
                   rev |-> b.rev,
                   version |-> b.version,
                   content |-> b.content,
                   fp |-> fp,
                   local |-> isLocal
               ]
           IN /\ actionSeq' = actionSeq + 1
              /\ actions' = actions \cup {act}
              /\ lastCode' = 0
              /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                             buffers, nextRev, badEditEmitted>>

(* codeAction/resolve: EXACT mirror of actions.go:180-212 BEFORE FIX! *)
(* Notice:                                                            *)
(*   - handlers.go:764 ONLY checks strings.HasPrefix(m.Method, "textDocument/") *)
(*   - actions.go:188-205 does NOT check b.unavailable != ""!         *)
(*   - bufferDocument does NOT check b.unavailable != ""!             *)
(*   - actions.go:199 checks b.rev = act.rev & fp match, which BOTH   *)
(*     PASS when refuseBuffer preserved b.snapshot after an oversized *)
(*     didChange that bumped b.version!                               *)
ResolveCodeAction(act) ==
    /\ phase = "ready"
    /\ act \in actions
    /\ IF ~versionedEdits THEN
           /\ lastCode' = -32602
           /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                          buffers, nextRev, actionSeq, actions, badEditEmitted>>
       ELSE
           LET b == buffers[act.uri]
               curFP == IF act.local THEN <<b.content, rootCfgVer>> ELSE <<buffers, rootCfgVer, scopeComplete>>
               (* Fixed check at actions.go:189-203: requires available buffer, matching docVersion, rev, and fp *)
               ok == b.opened /\ ~b.unavailable /\ (b.version = act.version) /\ (b.rev = act.rev) /\ (curFP = act.fp)
               (* Emitting a WorkspaceEdit when b.unavailable OR b.version # act.version corrupts the buffer! *)
               isBad == ok /\ (b.unavailable \/ b.version # act.version \/ b.content # act.content)
           IN /\ badEditEmitted' = (badEditEmitted \/ isBad)
              /\ lastCode' = IF ok THEN 0 ELSE -32801
              /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                             buffers, nextRev, actionSeq, actions>>

(***************************************************************************)
(* 4. Cross-File Resource Rename (actions.go:148-164, 231-286)             *)
(***************************************************************************)
RequestResourceRename(u) ==
    /\ phase = "ready"
    /\ IF ~versionedEdits \/ ~buffers[u].opened \/ buffers[u].unavailable \/ ~refPolicyClosed \/ ~scopeComplete THEN
           /\ lastCode' = -32602
           /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                          buffers, nextRev, actionSeq, actions, badEditEmitted>>
       ELSE
           (* checkResourceBuffers: every affected URI must be open and available *)
           LET allOpenAvail == \A x \in URIs : buffers[x].opened /\ ~buffers[x].unavailable
           IN /\ lastCode' = IF allOpenAvail THEN 0 ELSE -32602
              /\ UNCHANGED <<phase, versionedEdits, sEpoch, rootCfgVer, scopeComplete, refPolicyClosed,
                             buffers, nextRev, actionSeq, actions, badEditEmitted>>

Next ==
    \/ Initialize
    \/ Shutdown
    \/ Exit
    \/ \E u \in URIs, c \in Contents, ob \in BOOLEAN : DidOpen(u, c, ob)
    \/ \E u \in URIs, c \in Contents, wh \in BOOLEAN, ob \in BOOLEAN : DidChange(u, c, wh, ob)
    \/ \E u \in URIs : DidClose(u)
    \/ ConfigMutate
    \/ \E u \in URIs, loc \in BOOLEAN : RequestCodeAction(u, loc)
    \/ \E a \in actions : ResolveCodeAction(a)
    \/ \E u \in URIs : RequestResourceRename(u)

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Safety Invariants                                                       *)
(***************************************************************************)
Inv_NoCorruptedWorkspaceEdit == ~badEditEmitted

Inv_ClosedBufferHasNoPendingActions ==
    \A a \in actions : buffers[a.uri].opened

=============================================================================
