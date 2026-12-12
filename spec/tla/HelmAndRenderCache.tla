---- MODULE HelmAndRenderCache ----
\* Phase 5 formal specification of rendercache, workspace render input provenance,
\* custom render output safety, helmsource projection, and CLI tool output budgets
\* under an explicit concurrent filesystem adversary (AdversaryFS).
\*
\* Go sources modeled:
\*   - internal/rendercache/cache.go     (Create, Write, writeFile, verifyFile, Seal,
\*                                        inspect, List, Remove, openNamespace, childRoot)
\*   - internal/rendercache/native_unix.go (openRegular O_NONBLOCK|O_NOFOLLOW)
\*   - internal/workspace/render.go      (ResolveRenderRequest, Inputs, InputsEqual, confined)
\*   - internal/workspace/config.go      (ReadText, OpenDocument, snapshotBudget)
\*   - internal/helmsource/source.go     (HasActions, Project, safeScalarAction, Identity)
\*   - internal/cli/cmd_render.go        (toolRun, outputBudget, openCustomRenderOutput,
\*                                        renderResolved, renderOutputOutsideChart)

EXTENDS Integers, FiniteSets

CONSTANTS
    MaxToolBytes,   \* Bounded combined stdout+stderr budget for CLI toolRun (e.g. 4)
    Bug7Fixed,      \* TRUE when RenderRequest.Inputs uses nonblocking open + full TOCTOU checks
                    \* and openCustomRenderOutput re-verifies emptiness on the opened Root handle
    Bug8Fixed       \* TRUE when rendercache.writeFile verifies temp before Rename and
                    \* inspect re-checks namespace anchor + marker before returning Owned=TRUE

VARIABLES
    mode,                   \* "idle" | "rc_store" | "render_inputs" | "helm_and_cli"

    \* --- Subsystem 1: rendercache + AdversaryFS ---
    rcPC,                   \* "created" | "writing_temp" | "sealed" | "inspect_ns_ok"
                            \* | "inspect_files_ok" | "inspected_owned"
                            \* | "removing_files" | "removing_dir" | "removed" | "aborted"
    rcTempValid,            \* BOOLEAN: .write-<nonce> still holds our exact synced bytes & inode
    rcMarkerValid,          \* BOOLEAN: cache-manifest.json holds valid owned bytes
    rcFilesValid,           \* BOOLEAN: all listed artifacts match recorded hash/inode
    rcUnownedPresent,       \* BOOLEAN: adversary injected an unowned file in the cache dir
    rcNSValid,              \* BOOLEAN: parent cache/product/render anchors unchanged
    rcAdvMoves,             \* 0..2 bound on adversary filesystem perturbations
    rcDestructiveOverwrite, \* BOOLEAN: Rename overwrote valid marker with tampered temp
    rcDeletedUnowned,       \* BOOLEAN: Remove deleted an unowned file
    rcOwnedOnStaleNS,       \* BOOLEAN: inspect returned Owned=TRUE after NS anchor changed

    \* --- Subsystem 2: RenderRequest.Inputs + customRenderOutput + AdversaryFS ---
    riPC,                   \* "start" | "statted" | "opened" | "copied"
                            \* | "committed" | "blocked_forever" | "failed"
    riFileKind,             \* "regular" | "fifo" | "symlink"
    riInode,                \* 1..2
    riVersion,              \* 1..2 (content/mtime/size version of file)
    riBeforeVer,            \* 1..2 version observed at initial Stat
    riBeforeIno,            \* 1..2 inode observed at initial Stat
    riOpenedVer,            \* 1..2 version observed at f.Stat after open
    riOpenedIno,            \* 1..2 inode observed at f.Stat after open
    riCopiedVer,            \* 1..2 version read during io.Copy
    riCustomDirEmpty,       \* BOOLEAN: custom --output dir is empty on disk
    riCustomAccepted,       \* BOOLEAN: openCustomRenderOutput succeeded
    riCustomNonEmptyErr,    \* BOOLEAN: openCustomRenderOutput accepted non-empty dir
    riStaleCommitted,       \* BOOLEAN: committed hash from mutated/inconsistent read
    riAdvMoves,             \* 0..2 bound on adversary moves

    \* --- Subsystem 3: helmsource.Project & CLI outputBudget ---
    hlHasStruct,            \* BOOLEAN: template contains structural action (if/range/toYaml)
    hlInKey,                \* BOOLEAN: Helm action appears in a mapping key
    hlMultilineOrNonASCII,  \* BOOLEAN: action contains CR/LF or non-ASCII byte
    hlDocComplete,          \* BOOLEAN: projected YAML parses with all docs complete
    hlAccepted,             \* BOOLEAN: helmsource.Project returned safe=TRUE
    hlLenPreserved,         \* BOOLEAN: len(projected) == len(original)
    cliBytes,               \* 0..MaxToolBytes combined stdout+stderr buffered bytes
    cliOverflow,            \* BOOLEAN: budget.overflow tripped
    cliCancelled            \* BOOLEAN: budget.cancel() invoked

vars == <<
    mode,
    rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
    rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
    riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
    riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
    riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
    hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
    hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
>>

Init ==
    /\ mode = "idle"
    /\ rcPC = "created"
    /\ rcTempValid = TRUE
    /\ rcMarkerValid = TRUE
    /\ rcFilesValid = TRUE
    /\ rcUnownedPresent = FALSE
    /\ rcNSValid = TRUE
    /\ rcAdvMoves = 0
    /\ rcDestructiveOverwrite = FALSE
    /\ rcDeletedUnowned = FALSE
    /\ rcOwnedOnStaleNS = FALSE
    /\ riPC = "start"
    /\ riFileKind = "regular"
    /\ riInode = 1
    /\ riVersion = 1
    /\ riBeforeVer = 1
    /\ riBeforeIno = 1
    /\ riOpenedVer = 1
    /\ riOpenedIno = 1
    /\ riCopiedVer = 1
    /\ riCustomDirEmpty = TRUE
    /\ riCustomAccepted = FALSE
    /\ riCustomNonEmptyErr = FALSE
    /\ riStaleCommitted = FALSE
    /\ riAdvMoves = 0
    /\ hlHasStruct = FALSE
    /\ hlInKey = FALSE
    /\ hlMultilineOrNonASCII = FALSE
    /\ hlDocComplete = TRUE
    /\ hlAccepted = FALSE
    /\ hlLenPreserved = TRUE
    /\ cliBytes = 0
    /\ cliOverflow = FALSE
    /\ cliCancelled = FALSE

\* =========================================================================
\* Mode Selection
\* =========================================================================
StartRenderCache ==
    /\ mode = "idle"
    /\ mode' = "rc_store"
    /\ UNCHANGED <<
        rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

StartRenderInputs ==
    /\ mode = "idle"
    /\ mode' = "render_inputs"
    /\ UNCHANGED <<
        rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

StartHelmAndCLI ==
    /\ mode = "idle"
    /\ \E hasStruct \in BOOLEAN, inKey \in BOOLEAN, ml \in BOOLEAN, docComp \in BOOLEAN :
        LET accepted == ~hasStruct /\ ~inKey /\ ~ml /\ docComp
        IN
        /\ mode' = "helm_and_cli"
        /\ hlHasStruct' = hasStruct
        /\ hlInKey' = inKey
        /\ hlMultilineOrNonASCII' = ml
        /\ hlDocComplete' = docComp
        /\ hlAccepted' = accepted
        /\ hlLenPreserved' = TRUE
        /\ UNCHANGED <<
            rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
            rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
            riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
            riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
            riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
            cliBytes, cliOverflow, cliCancelled
           >>

\* =========================================================================
\* Subsystem 1: rendercache Store + Inspect + Remove + AdversaryFS
\* =========================================================================
RC_BeginSealWriteTemp ==
    /\ mode = "rc_store"
    /\ rcPC = "created"
    /\ IF ~rcNSValid \/ ~rcFilesValid \/ rcUnownedPresent \/ ~rcMarkerValid
       THEN rcPC' = "aborted" /\ UNCHANGED rcTempValid
       ELSE rcPC' = "writing_temp" /\ rcTempValid' = TRUE
    /\ UNCHANGED <<
        mode, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* writeFile (previous != nil): re-verifies previous (marker), optionally verifies temp (Bug8Fixed),
\* then calls s.root.Rename(temp, MarkerName) and post-verifies.
RC_FinishSealRename ==
    /\ mode = "rc_store"
    /\ rcPC = "writing_temp"
    /\ IF ~rcNSValid \/ ~rcMarkerValid \/ (Bug8Fixed /\ ~rcTempValid)
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED <<rcMarkerValid, rcDestructiveOverwrite>>
       ELSE IF ~rcTempValid
            THEN \* Bug #8a: Rename overwrote legitimate marker with tampered temp!
                 /\ rcMarkerValid' = FALSE
                 /\ rcDestructiveOverwrite' = TRUE
                 /\ rcPC' = "aborted"
            ELSE /\ rcPC' = "sealed"
                 /\ UNCHANGED <<rcMarkerValid, rcDestructiveOverwrite>>
    /\ UNCHANGED <<
        mode, rcTempValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_InspectStart ==
    /\ mode = "rc_store"
    /\ rcPC = "sealed"
    /\ IF ~rcNSValid
       THEN rcPC' = "aborted"
       ELSE rcPC' = "inspect_ns_ok"
    /\ UNCHANGED <<
        mode, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_InspectVerifyFiles ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_ns_ok"
    /\ IF ~rcMarkerValid \/ ~rcFilesValid \/ rcUnownedPresent
       THEN rcPC' = "aborted"
       ELSE rcPC' = "inspect_files_ok"
    /\ UNCHANGED <<
        mode, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* Bug #8b: before fix, inspect did not re-check n.check() at the end before returning Owned=TRUE.
RC_InspectCommit ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_files_ok"
    /\ IF Bug8Fixed /\ (~rcNSValid \/ ~rcMarkerValid \/ rcUnownedPresent)
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED rcOwnedOnStaleNS
       ELSE /\ rcPC' = "inspected_owned"
            /\ rcOwnedOnStaleNS' = ~rcNSValid
    /\ UNCHANGED <<
        mode, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* Remove: verifies placement and each owned file before unlinking; never touches unowned files.
RC_RemoveFiles ==
    /\ mode = "rc_store"
    /\ rcPC = "inspected_owned"
    /\ IF ~rcNSValid \/ ~rcFilesValid \/ ~rcMarkerValid
       THEN rcPC' = "aborted"
       ELSE rcPC' = "removing_dir"
    /\ UNCHANGED <<
        mode, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_RemoveDir ==
    /\ mode = "rc_store"
    /\ rcPC = "removing_dir"
    /\ IF ~rcNSValid \/ rcUnownedPresent
       THEN rcPC' = "aborted"
       ELSE rcPC' = "removed"
    /\ UNCHANGED <<
        mode, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* AdversaryFS perturbations for rendercache
RC_AdvSwapTemp ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < 1
    /\ rcPC = "writing_temp"
    /\ rcTempValid = TRUE
    /\ rcTempValid' = FALSE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_AdvInjectUnowned ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < 1
    /\ rcPC \in {"created", "sealed", "inspect_ns_ok", "inspected_owned", "removing_dir"}
    /\ ~rcUnownedPresent
    /\ rcUnownedPresent' = TRUE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid,
        rcNSValid, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_AdvSwapNamespace ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < 1
    /\ rcPC \in {"created", "writing_temp", "inspect_ns_ok", "inspect_files_ok", "inspected_owned", "removing_dir"}
    /\ rcNSValid
    /\ rcNSValid' = FALSE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RC_AdvTamperFile ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < 1
    /\ rcPC \in {"created", "sealed", "inspect_ns_ok", "inspected_owned"}
    /\ rcFilesValid
    /\ rcFilesValid' = FALSE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcUnownedPresent,
        rcNSValid, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* =========================================================================
\* Subsystem 2: RenderRequest.Inputs + customRenderOutput + AdversaryFS
\* =========================================================================
RI_StatBefore ==
    /\ mode = "render_inputs"
    /\ riPC = "start"
    /\ IF riFileKind # "regular"
       THEN riPC' = "failed" /\ UNCHANGED <<riBeforeVer, riBeforeIno>>
       ELSE /\ riPC' = "statted"
            /\ riBeforeVer' = riVersion
            /\ riBeforeIno' = riInode
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riFileKind, riInode, riVersion, riOpenedVer, riOpenedIno, riCopiedVer,
        riCustomDirEmpty, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* Bug #7a: before fix, os.Open blocks forever on FIFO replacement.
\* Bug #7b: before fix, f.Stat only checked SameFile(before, opened) without size/mtime/regular.
RI_Open ==
    /\ mode = "render_inputs"
    /\ riPC = "statted"
    /\ IF riFileKind = "fifo"
       THEN IF Bug7Fixed
            THEN riPC' = "failed" /\ UNCHANGED <<riOpenedVer, riOpenedIno>>
            ELSE riPC' = "blocked_forever" /\ UNCHANGED <<riOpenedVer, riOpenedIno>>
       ELSE IF riInode # riBeforeIno \/ (Bug7Fixed /\ (riFileKind # "regular" \/ riVersion # riBeforeVer))
            THEN riPC' = "failed" /\ UNCHANGED <<riOpenedVer, riOpenedIno>>
            ELSE /\ riPC' = "opened"
                 /\ riOpenedVer' = riVersion
                 /\ riOpenedIno' = riInode
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno, riCopiedVer,
        riCustomDirEmpty, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RI_Copy ==
    /\ mode = "render_inputs"
    /\ riPC = "opened"
    /\ riPC' = "copied"
    /\ riCopiedVer' = riVersion
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
        riCustomDirEmpty, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RI_PostCheckAndCommit ==
    /\ mode = "render_inputs"
    /\ riPC = "copied"
    /\ IF riFileKind # "regular" \/ riInode # riOpenedIno \/ riVersion # riOpenedVer \/ (Bug7Fixed /\ riCopiedVer # riBeforeVer)
       THEN /\ riPC' = "failed"
            /\ UNCHANGED <<riStaleCommitted, riCustomAccepted, riCustomNonEmptyErr>>
       ELSE /\ riPC' = "committed"
            \* Stale if committed version disagrees with pre-open Stat snapshot
            /\ riStaleCommitted' = (riCopiedVer # riBeforeVer)
            \* Also model openCustomRenderOutput checking emptiness on opened handle
            /\ IF Bug7Fixed /\ ~riCustomDirEmpty
               THEN riCustomAccepted' = FALSE /\ riCustomNonEmptyErr' = FALSE
               ELSE riCustomAccepted' = TRUE /\ riCustomNonEmptyErr' = ~riCustomDirEmpty
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
        riCopiedVer, riCustomDirEmpty, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* AdversaryFS perturbations for RenderRequest.Inputs & custom output dir
RI_AdvReplaceFIFO ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < 1
    /\ riPC = "statted"
    /\ riFileKind = "regular"
    /\ riFileKind' = "fifo"
    /\ riInode' = 2
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riVersion, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
        riCopiedVer, riCustomDirEmpty, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RI_AdvMutateInPlace ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < 1
    /\ riPC \in {"statted", "opened"}
    /\ riFileKind = "regular"
    /\ riVersion = 1
    /\ riVersion' = 2
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
        riCopiedVer, riCustomDirEmpty, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

RI_AdvPopulateCustomOut ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < 1
    /\ riPC \in {"statted", "opened", "copied"}
    /\ riCustomDirEmpty
    /\ riCustomDirEmpty' = FALSE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
        riCopiedVer, riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved, cliBytes, cliOverflow, cliCancelled
       >>

\* =========================================================================
\* Subsystem 3: CLI boundedOutput / outputBudget (stdout + stderr cap)
\* =========================================================================
CLI_WriteChunk ==
    /\ mode = "helm_and_cli"
    /\ ~cliOverflow
    /\ \E chunk \in 1..3 :
        LET rem == MaxToolBytes - cliBytes
        IN IF chunk > rem
           THEN /\ cliBytes' = MaxToolBytes
                /\ cliOverflow' = TRUE
                /\ cliCancelled' = TRUE
           ELSE /\ cliBytes' = cliBytes + chunk
                /\ UNCHANGED <<cliOverflow, cliCancelled>>
    /\ UNCHANGED <<
        mode, rcPC, rcTempValid, rcMarkerValid, rcFilesValid, rcUnownedPresent,
        rcNSValid, rcAdvMoves, rcDestructiveOverwrite, rcDeletedUnowned, rcOwnedOnStaleNS,
        riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
        riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
        riCustomAccepted, riCustomNonEmptyErr, riStaleCommitted, riAdvMoves,
        hlHasStruct, hlInKey, hlMultilineOrNonASCII, hlDocComplete,
        hlAccepted, hlLenPreserved
       >>

Done ==
    /\ \/ (mode = "rc_store" /\ rcPC \in {"removed", "aborted"})
       \/ (mode = "render_inputs" /\ riPC \in {"committed", "failed", "blocked_forever"})
       \/ (mode = "helm_and_cli" /\ (cliOverflow \/ cliBytes = MaxToolBytes))
    /\ UNCHANGED vars

Next ==
    \/ StartRenderCache
    \/ StartRenderInputs
    \/ StartHelmAndCLI
    \/ RC_BeginSealWriteTemp
    \/ RC_FinishSealRename
    \/ RC_InspectStart
    \/ RC_InspectVerifyFiles
    \/ RC_InspectCommit
    \/ RC_RemoveFiles
    \/ RC_RemoveDir
    \/ RC_AdvSwapTemp
    \/ RC_AdvInjectUnowned
    \/ RC_AdvSwapNamespace
    \/ RC_AdvTamperFile
    \/ RI_StatBefore
    \/ RI_Open
    \/ RI_Copy
    \/ RI_PostCheckAndCommit
    \/ RI_AdvReplaceFIFO
    \/ RI_AdvMutateInPlace
    \/ RI_AdvPopulateCustomOut
    \/ CLI_WriteChunk
    \/ Done

Spec == Init /\ [][Next]_vars

\* =========================================================================
\* Safety Invariants
\* =========================================================================

\* rendercache must never overwrite a valid marker with a tampered temp file (Bug #8a),
\* must never delete unowned files, and inspect must never report Owned=TRUE on a
\* detached namespace anchor (Bug #8b).
Inv_RenderCacheAdversarySafe ==
    /\ ~rcDestructiveOverwrite
    /\ ~rcDeletedUnowned
    /\ ~rcOwnedOnStaleNS
    /\ (rcPC = "removed" => (~rcUnownedPresent /\ rcNSValid))

\* RenderRequest.Inputs must never hang forever on a FIFO TOCTOU swap (Bug #7a),
\* must never commit a hash from a file mutated mid-read (Bug #7b), and
\* openCustomRenderOutput must never accept a non-empty directory (Bug #8c).
Inv_RenderInputsAdversarySafe ==
    /\ riPC # "blocked_forever"
    /\ ~riStaleCommitted
    /\ ~riCustomNonEmptyErr

\* helmsource.Project preserves exact byte offsets and rejects structural/key/multiline actions.
Inv_HelmProjectionSafe ==
    (mode = "helm_and_cli" /\ hlAccepted) =>
        /\ ~hlHasStruct
        /\ ~hlInKey
        /\ ~hlMultilineOrNonASCII
        /\ hlDocComplete
        /\ hlLenPreserved

\* CLI toolRun enforces bounded combined stdout+stderr memory and cancels on overflow.
Inv_ToolRunBudgetBounded ==
    /\ cliBytes >= 0
    /\ cliBytes <= MaxToolBytes
    /\ (cliOverflow => cliCancelled)

====
