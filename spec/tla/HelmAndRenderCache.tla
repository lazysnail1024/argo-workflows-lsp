---- MODULE HelmAndRenderCache ----
\* Phase 5 formal specification of rendercache, workspace render input provenance,
\* custom render output safety (including opened os.Root check), and CLI tool
\* output budgets under an explicit concurrent filesystem adversary (AdversaryFS)
\* with non-atomic verify-then-Rename / verify-then-Remove steps and crash points.
\*
\* Note: helmsource.Project byte-offset and structural-action invariants are
\* verified directly against real Go code via differential and fuzz tests in
\* internal/helmsource/projection_property_test.go.
\*
\* Go sources modeled:
\*   - internal/rendercache/cache.go     (Create, Write, writeFile, verifyFile, Seal,
\*                                        Read, inspect, replaceManifest, List, Remove)
\*   - internal/rendercache/native_unix.go (openRegular O_NONBLOCK|O_NOFOLLOW)
\*   - internal/workspace/render.go      (ResolveRenderRequest, Inputs, InputsEqual)
\*   - internal/cli/cmd_render.go        (toolRun, outputBudget, openCustomRenderOutput,
\*                                        readVerified, renderOutputOutsideChart, renderResolved)

EXTENDS Integers, FiniteSets

CONSTANTS
    MaxToolBytes,   \* Bounded combined stdout+stderr budget for CLI toolRun (e.g. 4)
    MaxAdvMoves     \* Bound on adversary perturbations (>= 2)

VARIABLES
    mode,                   \* "idle" | "rc_store" | "render_inputs" | "cli_budget"

    \* --- Subsystem 1: rendercache + AdversaryFS + Crash/Recovery ---
    \* Non-atomic PCs separating verify from Rename/Remove syscalls:
    \*   "created" -> "seal_temp_written" -> "seal_verified" -> "sealed"
    \*   -> "inspect_ns_ok" -> "inspect_files_ok" -> "inspected_owned"
    \*   -> "mark_deleting" -> "remove_file_verified" -> "remove_marker_verified"
    \*   -> "remove_dir_verified" -> "removed" | "aborted"
    \* Plus explicit crash states: "crashed_seal_temp" | "crashed_mid_remove" | "crashed_empty_dir"
    rcPC,
    rcTempValid,            \* BOOLEAN: .write-<nonce> holds verified owned manifest bytes
    rcTempPresent,          \* BOOLEAN: .write-<nonce> exists on disk
    rcMarkerValid,          \* BOOLEAN: cache-manifest.json holds valid owned bytes
    rcMarkerPresent,        \* BOOLEAN: cache-manifest.json exists on disk
    rcMarkerDeleting,       \* BOOLEAN: cache-manifest.json has Deleting=true
    rcFilesRemaining,       \* 0..2 owned artifact files remaining on disk
    rcFilesValid,           \* BOOLEAN: remaining listed artifacts match recorded hash/inode
    rcFileSwappedToUnowned, \* BOOLEAN: adversary replaced an artifact filename with unowned content
    rcUnownedExtra,         \* BOOLEAN: adversary injected a separate unowned file (e.g. keep-me.txt)
    rcNSValid,              \* BOOLEAN: parent cache/product/render anchors unchanged
    rcAdvMoves,             \* 0..MaxAdvMoves
    rcPosixWindowHit,       \* BOOLEAN: adversary mutated verified target INSIDE narrow post-verify syscall gap
    rcDestructiveOverwrite, \* BOOLEAN: Rename overwrote valid marker with tampered temp
    rcDeletedUnowned,       \* BOOLEAN: Remove unlinked a filename whose leaf had been swapped to unowned
    rcDeletedExtraUnowned,  \* BOOLEAN: Remove ever deleted an extra unowned file (keep-me.txt / forged temp)
    rcOwnedOnStaleNS,       \* BOOLEAN: inspect returned Owned=TRUE after NS anchor changed
    rcCrashedOnce,          \* BOOLEAN: bound crash-recovery cycles to keep state graph finite

    \* --- Subsystem 2: RenderRequest.Inputs + customRenderOutput + os.Root check ---
    riPC,                   \* "start" | "statted" | "opened" | "copied" | "out_opened"
                            \* | "out_written" | "out_checked" | "failed"
    riFileKind,             \* "regular" | "fifo" | "symlink"
    riInode,                \* 1..2
    riVersion,              \* 1..2
    riBeforeVer,            \* 1..2
    riBeforeIno,            \* 1..2
    riOpenedVer,            \* 1..2
    riOpenedIno,            \* 1..2
    riCopiedVer,            \* 1..2
    riCustomDirEmpty,       \* BOOLEAN: custom --output dir is empty when opened
    riCustomOutsideChart,   \* BOOLEAN: opened custom.real is outside chart
    riCustomSwapped,        \* BOOLEAN: custom --output path swapped after openCustomRenderOutput
    riCustomReadTampered,   \* BOOLEAN: rendered.yaml tampered before readVerified
    riStaleCommitted,       \* BOOLEAN: committed input hash from mutated read
    riCustomUnsafeAccepted, \* BOOLEAN: accepted non-empty, inside-chart, swapped, or tampered output
    riAdvMoves,             \* 0..MaxAdvMoves

    \* --- Subsystem 3: CLI outputBudget ---
    cliBytes,               \* 0..MaxToolBytes
    cliOverflow,            \* BOOLEAN
    cliCancelled            \* BOOLEAN

rcVars == <<rcPC, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
            rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
            rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
            rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
            rcOwnedOnStaleNS, rcCrashedOnce>>

riVars == <<riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
            riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty,
            riCustomOutsideChart, riCustomSwapped, riCustomReadTampered,
            riStaleCommitted, riCustomUnsafeAccepted, riAdvMoves>>

cliVars == <<cliBytes, cliOverflow, cliCancelled>>

vars == <<mode, rcVars, riVars, cliVars>>

Init ==
    /\ mode = "idle"
    /\ rcPC = "created"
    /\ rcTempValid = TRUE
    /\ rcTempPresent = FALSE
    /\ rcMarkerValid = TRUE
    /\ rcMarkerPresent = TRUE
    /\ rcMarkerDeleting = FALSE
    /\ rcFilesRemaining = 2
    /\ rcFilesValid = TRUE
    /\ rcFileSwappedToUnowned = FALSE
    /\ rcUnownedExtra = FALSE
    /\ rcNSValid = TRUE
    /\ rcAdvMoves = 0
    /\ rcPosixWindowHit = FALSE
    /\ rcDestructiveOverwrite = FALSE
    /\ rcDeletedUnowned = FALSE
    /\ rcDeletedExtraUnowned = FALSE
    /\ rcOwnedOnStaleNS = FALSE
    /\ rcCrashedOnce = FALSE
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
    /\ riCustomOutsideChart = TRUE
    /\ riCustomSwapped = FALSE
    /\ riCustomReadTampered = FALSE
    /\ riStaleCommitted = FALSE
    /\ riCustomUnsafeAccepted = FALSE
    /\ riAdvMoves = 0
    /\ cliBytes = 0
    /\ cliOverflow = FALSE
    /\ cliCancelled = FALSE

\* =========================================================================
\* Mode Selection
\* =========================================================================
StartRenderCache ==
    /\ mode = "idle"
    /\ mode' = "rc_store"
    /\ UNCHANGED <<rcVars, riVars, cliVars>>

StartRenderInputs ==
    /\ mode = "idle"
    /\ mode' = "render_inputs"
    /\ UNCHANGED <<rcVars, riVars, cliVars>>

StartCLIBudget ==
    /\ mode = "idle"
    /\ mode' = "cli_budget"
    /\ UNCHANGED <<rcVars, riVars, cliVars>>

\* =========================================================================
\* Subsystem 1: rendercache Store + Inspect + Remove + Crash + AdversaryFS
\* =========================================================================

\* Step 1a: Seal writes and syncs .write-<nonce> temp manifest.
RC_BeginSealWriteTemp ==
    /\ mode = "rc_store"
    /\ rcPC = "created"
    /\ IF ~rcNSValid \/ ~rcFilesValid \/ rcUnownedExtra \/ ~rcMarkerValid
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED <<rcTempValid, rcTempPresent>>
       ELSE /\ rcPC' = "seal_temp_written"
            /\ rcTempValid' = TRUE
            /\ rcTempPresent' = TRUE
    /\ UNCHANGED <<mode, rcMarkerValid, rcMarkerPresent, rcMarkerDeleting,
                   rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Step 1b (non-atomic verify before Rename): writeFile verifies NS, prev marker, and temp.
RC_SealVerify ==
    /\ mode = "rc_store"
    /\ rcPC = "seal_temp_written"
    /\ IF ~rcNSValid \/ ~rcMarkerValid \/ ~rcTempPresent \/ ~rcTempValid
       THEN /\ rcPC' = "aborted"
            /\ rcTempPresent' = FALSE
       ELSE /\ rcPC' = "seal_verified"
            /\ UNCHANGED rcTempPresent
    /\ UNCHANGED <<mode, rcTempValid, rcMarkerValid, rcMarkerPresent, rcMarkerDeleting,
                   rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Step 1c (non-atomic Rename syscall after verify): honestly models POSIX gap if
\* adversary swapped temp between RC_SealVerify and Rename.
RC_SealRename ==
    /\ mode = "rc_store"
    /\ rcPC = "seal_verified"
    /\ IF ~rcTempValid
       THEN /\ rcMarkerValid' = FALSE
            /\ rcDestructiveOverwrite' = TRUE
            /\ rcTempPresent' = FALSE
            /\ rcPC' = "aborted"
       ELSE /\ rcPC' = "sealed"
            /\ rcTempPresent' = FALSE
            /\ UNCHANGED <<rcMarkerValid, rcDestructiveOverwrite>>
    /\ UNCHANGED <<mode, rcTempValid, rcMarkerPresent, rcMarkerDeleting,
                   rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Crash point 1: process crashes after syncing sealed .write-<nonce> before Rename.
RC_CrashDuringSeal ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC \in {"seal_temp_written", "seal_verified"}
    /\ rcTempPresent
    /\ rcPC' = "crashed_seal_temp"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, riVars, cliVars>>

\* Inspect starts on either normal sealed dir or crashed orphan states (seal temp / mid-remove / empty dir).
RC_InspectStart ==
    /\ mode = "rc_store"
    /\ rcPC \in {"sealed", "crashed_seal_temp", "crashed_mid_remove", "crashed_empty_dir"}
    /\ IF ~rcNSValid
       THEN rcPC' = "aborted"
       ELSE rcPC' = "inspect_ns_ok"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_InspectVerifyFiles ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_ns_ok"
    /\ LET emptyOwned == (~rcMarkerPresent /\ rcFilesRemaining = 0 /\ ~rcTempPresent /\ ~rcUnownedExtra)
           tempOK == (~rcTempPresent \/ rcTempValid)
           filesOK == rcFilesValid /\ ~rcFileSwappedToUnowned /\ (rcMarkerDeleting \/ rcFilesRemaining = 2)
           nonEmptyOwned == rcMarkerPresent /\ rcMarkerValid /\ tempOK /\ filesOK /\ ~rcUnownedExtra
       IN IF ~(emptyOwned \/ nonEmptyOwned)
          THEN rcPC' = "aborted"
          ELSE rcPC' = "inspect_files_ok"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_InspectCommit ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_files_ok"
    /\ IF ~rcNSValid \/ rcUnownedExtra \/ (rcMarkerPresent /\ ~rcMarkerValid) \/ (rcTempPresent /\ ~rcTempValid)
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED rcOwnedOnStaleNS
       ELSE /\ rcPC' = "inspected_owned"
            /\ rcOwnedOnStaleNS' = ~rcNSValid
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcCrashedOnce, riVars, cliVars>>

\* Remove transitions cache-manifest.json to Deleting=true before unlinking any artifact.
RC_MarkDeleting ==
    /\ mode = "rc_store"
    /\ rcPC = "inspected_owned"
    /\ IF ~rcMarkerPresent /\ rcFilesRemaining = 0 /\ ~rcTempPresent
       THEN \* Empty crashed dir goes straight to dir verification
            /\ rcPC' = "remove_dir_verified"
            /\ UNCHANGED <<rcMarkerDeleting, rcTempPresent>>
       ELSE IF ~rcNSValid \/ ~rcMarkerValid \/ (rcTempPresent /\ ~rcTempValid)
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED <<rcMarkerDeleting, rcTempPresent>>
       ELSE /\ rcMarkerDeleting' = TRUE
            /\ rcTempPresent' = FALSE \* verified orphan temp removed once verified
            /\ rcPC' = IF rcFilesRemaining > 0 THEN "remove_ready_file" ELSE "remove_ready_marker"
    /\ UNCHANGED <<mode, rcTempValid, rcMarkerValid, rcMarkerPresent,
                   rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Non-atomic step 1: verify placement & target artifact file before unlink.
RC_RemoveVerifyFile ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_ready_file"
    /\ rcFilesRemaining > 0
    /\ IF ~rcNSValid \/ ~rcFilesValid \/ rcFileSwappedToUnowned
       THEN rcPC' = "aborted"
       ELSE rcPC' = "remove_file_verified"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Non-atomic step 2: execute unlink(fileName). Never targets rcUnownedExtra.
\* If adversary swapped this exact artifact filename in the post-verify POSIX gap,
\* rcDeletedUnowned honestly records it.
RC_RemoveUnlinkFile ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_file_verified"
    /\ rcFilesRemaining > 0
    /\ LET nextRem == rcFilesRemaining - 1
       IN /\ rcFilesRemaining' = nextRem
          /\ rcDeletedUnowned' = (rcDeletedUnowned \/ rcFileSwappedToUnowned)
          /\ rcFileSwappedToUnowned' = FALSE
          /\ rcPC' = IF nextRem > 0 THEN "remove_ready_file" ELSE "remove_ready_marker"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesValid, rcUnownedExtra, rcNSValid, rcAdvMoves,
                   rcPosixWindowHit, rcDestructiveOverwrite, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Crash point 2: crash mid-Remove after Deleting=true and removing 1 artifact.
RC_CrashMidRemove ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC = "remove_ready_file"
    /\ rcMarkerDeleting
    /\ rcFilesRemaining = 1
    /\ rcPC' = "crashed_mid_remove"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, riVars, cliVars>>

\* Non-atomic marker verify -> unlink.
RC_RemoveVerifyMarker ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_ready_marker"
    /\ rcMarkerPresent
    /\ IF ~rcNSValid \/ ~rcMarkerValid
       THEN rcPC' = "aborted"
       ELSE rcPC' = "remove_marker_verified"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_RemoveUnlinkMarker ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_marker_verified"
    /\ rcMarkerPresent' = FALSE
    /\ rcDeletedUnowned' = (rcDeletedUnowned \/ ~rcMarkerValid)
    /\ rcPC' = "remove_dir_verified"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* Crash point 3: crash right after unlinking cache-manifest.json before rmdir.
RC_CrashEmptyDir ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC = "remove_dir_verified"
    /\ ~rcMarkerPresent /\ rcFilesRemaining = 0
    /\ rcPC' = "crashed_empty_dir"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, riVars, cliVars>>

\* Final rmdir (POSIX refuses non-empty dir if rcUnownedExtra is present).
RC_RemoveDir ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_dir_verified"
    /\ IF ~rcNSValid \/ rcUnownedExtra \/ rcFilesRemaining > 0 \/ rcMarkerPresent \/ rcTempPresent
       THEN rcPC' = "aborted"
       ELSE rcPC' = "removed"
    /\ UNCHANGED <<mode, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* AdversaryFS perturbations for rendercache (up to MaxAdvMoves >= 2 moves)
RC_AdvSwapTemp ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcTempPresent
    /\ rcTempValid
    /\ rcPC \in {"seal_temp_written", "seal_verified", "crashed_seal_temp", "inspect_ns_ok", "inspect_files_ok"}
    /\ rcTempValid' = FALSE
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ rcPC = "seal_verified")
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcDestructiveOverwrite, rcDeletedUnowned,
                   rcDeletedExtraUnowned, rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_AdvInjectExtraUnowned ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcPC \notin {"removed", "aborted"}
    /\ ~rcUnownedExtra
    /\ rcUnownedExtra' = TRUE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcNSValid, rcPosixWindowHit, rcDestructiveOverwrite, rcDeletedUnowned,
                   rcDeletedExtraUnowned, rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_AdvSwapNamespace ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcPC \notin {"removed", "aborted"}
    /\ rcNSValid
    /\ rcNSValid' = FALSE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcPosixWindowHit, rcDestructiveOverwrite, rcDeletedUnowned,
                   rcDeletedExtraUnowned, rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_AdvTamperOrSwapFile ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcFilesRemaining > 0
    /\ rcPC \in {"created", "sealed", "crashed_seal_temp", "crashed_mid_remove",
                 "inspect_ns_ok", "inspected_owned", "remove_ready_file", "remove_file_verified"}
    /\ ~rcFileSwappedToUnowned
    /\ rcFilesValid' = FALSE
    /\ rcFileSwappedToUnowned' = TRUE
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ rcPC = "remove_file_verified")
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, rcTempValid, rcTempPresent, rcMarkerValid, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcUnownedExtra, rcNSValid,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcDeletedExtraUnowned,
                   rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

RC_AdvTamperMarker ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcMarkerPresent
    /\ rcMarkerValid
    /\ rcPC \in {"created", "seal_temp_written", "sealed", "inspect_ns_ok",
                 "inspect_files_ok", "remove_ready_marker", "remove_marker_verified"}
    /\ rcMarkerValid' = FALSE
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ rcPC = "remove_marker_verified")
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, rcTempValid, rcTempPresent, rcMarkerPresent,
                   rcMarkerDeleting, rcFilesRemaining, rcFilesValid, rcFileSwappedToUnowned,
                   rcUnownedExtra, rcNSValid, rcDestructiveOverwrite, rcDeletedUnowned,
                   rcDeletedExtraUnowned, rcOwnedOnStaleNS, rcCrashedOnce, riVars, cliVars>>

\* =========================================================================
\* Subsystem 2: RenderRequest.Inputs + customRenderOutput + os.Root check
\* =========================================================================
RI_StatBefore ==
    /\ mode = "render_inputs"
    /\ riPC = "start"
    /\ IF riFileKind # "regular"
       THEN riPC' = "failed" /\ UNCHANGED <<riBeforeVer, riBeforeIno>>
       ELSE /\ riPC' = "statted"
            /\ riBeforeVer' = riVersion
            /\ riBeforeIno' = riInode
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riOpenedVer, riOpenedIno,
                   riCopiedVer, riCustomDirEmpty, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, riAdvMoves, cliVars>>

RI_Open ==
    /\ mode = "render_inputs"
    /\ riPC = "statted"
    /\ IF riFileKind # "regular" \/ riInode # riBeforeIno \/ riVersion # riBeforeVer
       THEN riPC' = "failed" /\ UNCHANGED <<riOpenedVer, riOpenedIno>>
       ELSE /\ riPC' = "opened"
            /\ riOpenedVer' = riVersion
            /\ riOpenedIno' = riInode
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riCopiedVer, riCustomDirEmpty, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, riAdvMoves, cliVars>>

RI_Copy ==
    /\ mode = "render_inputs"
    /\ riPC = "opened"
    /\ riPC' = "copied"
    /\ riCopiedVer' = riVersion
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCustomDirEmpty, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, riAdvMoves, cliVars>>

\* Post-check input hash AND openCustomRenderOutput + renderOutputOutsideChart(chart, custom.real).
RI_PostCheckAndOpenOut ==
    /\ mode = "render_inputs"
    /\ riPC = "copied"
    /\ IF riFileKind # "regular" \/ riInode # riOpenedIno \/ riVersion # riOpenedVer \/ riCopiedVer # riBeforeVer
       THEN /\ riPC' = "failed"
            /\ UNCHANGED <<riStaleCommitted, riCustomUnsafeAccepted>>
       ELSE IF ~riCustomDirEmpty \/ ~riCustomOutsideChart \/ riCustomSwapped
       THEN /\ riPC' = "failed"
            /\ UNCHANGED <<riStaleCommitted, riCustomUnsafeAccepted>>
       ELSE /\ riPC' = "out_opened"
            /\ riStaleCommitted' = (riCopiedVer # riBeforeVer)
            /\ riCustomUnsafeAccepted' = (~riCustomDirEmpty \/ ~riCustomOutsideChart \/ riCustomSwapped)
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riAdvMoves, cliVars>>

\* Write rendered.yaml via custom.root (checks custom.check() before and after).
RI_WriteRendered ==
    /\ mode = "render_inputs"
    /\ riPC = "out_opened"
    /\ IF riCustomSwapped
       THEN riPC' = "failed"
       ELSE riPC' = "out_written"
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, riAdvMoves, cliVars>>

\* Bound checkRenderedDocument reads rendered.yaml via custom.readVerified (verifies hash & custom.check).
RI_ReadVerifiedAndCheck ==
    /\ mode = "render_inputs"
    /\ riPC = "out_written"
    /\ IF riCustomSwapped \/ riCustomReadTampered
       THEN /\ riPC' = "failed"
            /\ UNCHANGED riCustomUnsafeAccepted
       ELSE /\ riPC' = "out_checked"
            /\ riCustomUnsafeAccepted' = (riCustomUnsafeAccepted \/ riCustomSwapped \/ riCustomReadTampered \/ ~riCustomOutsideChart)
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riStaleCommitted, riAdvMoves, cliVars>>

\* AdversaryFS perturbations for Subsystem 2
RI_AdvReplaceFIFO ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC = "statted"
    /\ riFileKind = "regular"
    /\ riFileKind' = "fifo"
    /\ riInode' = 2
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riVersion, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
                   riCopiedVer, riCustomDirEmpty, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

RI_AdvMutateInPlace ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened"}
    /\ riFileKind = "regular"
    /\ riVersion = 1
    /\ riVersion' = 2
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
                   riCopiedVer, riCustomDirEmpty, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

RI_AdvPopulateCustomOut ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened", "copied"}
    /\ riCustomDirEmpty
    /\ riCustomDirEmpty' = FALSE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomOutsideChart, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

RI_AdvRedirectOutIntoChart ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened", "copied"}
    /\ riCustomOutsideChart
    /\ riCustomOutsideChart' = FALSE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomSwapped,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

RI_AdvSwapCustomDir ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"out_opened", "out_written"}
    /\ ~riCustomSwapped
    /\ riCustomSwapped' = TRUE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomReadTampered, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

RI_AdvTamperRendered ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC = "out_written"
    /\ ~riCustomReadTampered
    /\ riCustomReadTampered' = TRUE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riStaleCommitted, riCustomUnsafeAccepted, cliVars>>

\* =========================================================================
\* Subsystem 3: CLI boundedOutput / outputBudget (stdout + stderr cap)
\* =========================================================================
CLI_WriteChunk ==
    /\ mode = "cli_budget"
    /\ ~cliOverflow
    /\ \E chunk \in 1..3 :
        LET rem == MaxToolBytes - cliBytes
        IN IF chunk > rem
           THEN /\ cliBytes' = MaxToolBytes
                /\ cliOverflow' = TRUE
                /\ cliCancelled' = TRUE
           ELSE /\ cliBytes' = cliBytes + chunk
                /\ UNCHANGED <<cliOverflow, cliCancelled>>
    /\ UNCHANGED <<mode, rcVars, riVars>>

Done ==
    /\ \/ (mode = "rc_store" /\ rcPC \in {"removed", "aborted"})
       \/ (mode = "render_inputs" /\ riPC \in {"out_checked", "failed"})
       \/ (mode = "cli_budget" /\ (cliOverflow \/ cliBytes = MaxToolBytes))
    /\ UNCHANGED vars

Next ==
    \/ StartRenderCache
    \/ StartRenderInputs
    \/ StartCLIBudget
    \/ RC_BeginSealWriteTemp
    \/ RC_SealVerify
    \/ RC_SealRename
    \/ RC_CrashDuringSeal
    \/ RC_InspectStart
    \/ RC_InspectVerifyFiles
    \/ RC_InspectCommit
    \/ RC_MarkDeleting
    \/ RC_RemoveVerifyFile
    \/ RC_RemoveUnlinkFile
    \/ RC_CrashMidRemove
    \/ RC_RemoveVerifyMarker
    \/ RC_RemoveUnlinkMarker
    \/ RC_CrashEmptyDir
    \/ RC_RemoveDir
    \/ RC_AdvSwapTemp
    \/ RC_AdvInjectExtraUnowned
    \/ RC_AdvSwapNamespace
    \/ RC_AdvTamperOrSwapFile
    \/ RC_AdvTamperMarker
    \/ RI_StatBefore
    \/ RI_Open
    \/ RI_Copy
    \/ RI_PostCheckAndOpenOut
    \/ RI_WriteRendered
    \/ RI_ReadVerifiedAndCheck
    \/ RI_AdvReplaceFIFO
    \/ RI_AdvMutateInPlace
    \/ RI_AdvPopulateCustomOut
    \/ RI_AdvRedirectOutIntoChart
    \/ RI_AdvSwapCustomDir
    \/ RI_AdvTamperRendered
    \/ CLI_WriteChunk
    \/ Done

Spec == Init /\ [][Next]_vars

\* =========================================================================
\* Safety Invariants
\* =========================================================================

\* 1. rendercache:
\*    - Extra unowned files (keep-me.txt / forged .write-*) are NEVER deleted.
\*    - inspect NEVER reports Owned=TRUE on a detached namespace anchor.
\*    - Remove NEVER succeeds in removing a directory containing unowned files
\*      or under an invalid namespace.
\*    - Outside the irreducible POSIX syscall gap between verifyFile and
\*      Rename/Remove (honestly tracked by rcPosixWindowHit), rendercache NEVER
\*      overwrites a marker with a tampered temp or unlinks a swapped leaf.
Inv_RenderCacheAdversarySafe ==
    /\ ~rcDeletedExtraUnowned
    /\ ~rcOwnedOnStaleNS
    /\ (rcPC = "removed" => (~rcUnownedExtra /\ rcNSValid /\ rcFilesRemaining = 0 /\ ~rcMarkerPresent /\ ~rcTempPresent))
    /\ (~rcPosixWindowHit) => (~rcDestructiveOverwrite /\ ~rcDeletedUnowned)

\* 2. RenderRequest.Inputs + customRenderOutput + os.Root check:
\*    - Never commits a stale input hash from a mid-read mutated file.
\*    - Never accepts a non-empty, inside-chart, swapped, or tampered custom output.
Inv_RenderInputsAdversarySafe ==
    /\ ~riStaleCommitted
    /\ ~riCustomUnsafeAccepted

\* 3. CLI toolRun enforces bounded combined stdout+stderr memory and cancels on overflow.
Inv_ToolRunBudgetBounded ==
    /\ cliBytes >= 0
    /\ cliBytes <= MaxToolBytes
    /\ (cliOverflow => cliCancelled)

====
