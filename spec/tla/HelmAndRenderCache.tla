---- MODULE HelmAndRenderCache ----
\* Phase 5 formal specification of rendercache, workspace render input provenance,
\* custom render output safety (including opened os.Root check and O_NONBLOCK|O_NOFOLLOW
\* readVerified), and CLI tool output budgets under an explicit concurrent filesystem
\* adversary (AdversaryFS) with non-atomic verify-then-Rename / verify-then-Remove steps
\* and explicit crash/recovery boundaries.
\*
\* Crash-recovery boundary (aligned 1:1 with internal/rendercache/cache.go):
\*   - Recoverable by Remove():
\*     (1) RC_CrashDuringSeal: crash after syncing verified sealed .write-<nonce> temp
\*         manifest before atomic Rename to cache-manifest.json.
\*     (2) RC_CrashMidRemove: crash during Remove after Deleting=true was committed
\*         and 0..N artifacts were unlinked while cache-manifest.json remains intact.
\*   - Fail-closed (List reports Owned=FALSE; Remove refuses and preserves directory):
\*     (1) Crash during Create() staging (.stage-<nonce> never exposes empty chart-<nonce>).
\*     (2) Crash during Store.Write() before Seal() or truncated manifest.
\*     (3) RC_CrashEmptyDir: crash after unlinking cache-manifest.json before rmdir
\*         (manifest-less empty chart-<nonce> directory fails closed in inspect()).
\*
\* Go sources modeled:
\*   - internal/rendercache/cache.go       (Create, Write, writeFile, verifyFile, Seal,
\*                                          Read, inspect, replaceManifest, List, Remove)
\*   - internal/rendercache/native_unix.go (openRegular O_NONBLOCK|O_NOFOLLOW)
\*   - internal/workspace/render.go        (ResolveRenderRequest, Inputs, InputsEqual)
\*   - internal/cli/cmd_render.go          (toolRun, outputBudget, openCustomRenderOutput,
\*                                          readVerified, renderOutputOutsideChart, renderResolved)
\*   - internal/cli/open_unix.go           (openRootRegular O_NONBLOCK|O_NOFOLLOW)

EXTENDS Integers, FiniteSets

CONSTANTS
    MaxToolBytes,   \* Bounded combined stdout+stderr budget for CLI toolRun (e.g. 4)
    MaxAdvMoves     \* Bound on adversary perturbations (>= 2)

DirNames == {"marker", "temp", "art1", "art2", "extra"}
ArtifactNames == {"art1", "art2"}
NoFile == "none"

VARIABLES
    mode,                   \* "idle" | "rc_store" | "render_inputs" | "cli_budget"

    \* --- Subsystem 1: rendercache + explicit dirFiles map + AdversaryFS + Crash/Recovery ---
    \* Non-atomic PCs separating verify from Rename/Remove syscalls (and splitting
    \* RC_MarkDeleting from non-atomic orphan temp removal, matching cache.go:862-887):
    \*   "created" -> "seal_temp_written" -> "seal_verified" -> "sealed"
    \*   -> "inspect_ns_ok" -> "inspect_files_ok" -> "inspected_owned"
    \*   -> "remove_ready_temp" -> "remove_temp_verified"
    \*   -> "remove_ready_file" -> "remove_file_verified"
    \*   -> "remove_ready_marker" -> "remove_marker_verified"
    \*   -> "remove_dir_verified" -> "removed" | "aborted"
    \* Explicit crash states: "crashed_seal_temp" | "crashed_mid_remove" | "crashed_empty_dir"
    rcPC,
    dirExists,              \* BOOLEAN: whether chart-<nonce> directory exists on disk
    dirFiles,               \* [DirNames -> "absent" | "owned" | "tampered"]
    rcTargetFile,           \* "none" | "art1" | "art2" (file verified for next unlink)
    rcMarkerSealed,         \* BOOLEAN: cache-manifest.json has Sealed=true
    rcMarkerDeleting,       \* BOOLEAN: cache-manifest.json has Deleting=true
    rcTempSealed,           \* BOOLEAN: .write-<nonce> temp holds a sealed manifest
    rcExtraInjected,        \* BOOLEAN: adversary injected unowned extra file ("extra")
    rcNSValid,              \* BOOLEAN: parent cache/product/render anchors unchanged
    rcAdvMoves,             \* 0..MaxAdvMoves
    rcPosixWindowHit,       \* BOOLEAN: adversary mutated verified target INSIDE narrow post-verify POSIX gap
    rcDestructiveOverwrite, \* BOOLEAN: Rename overwrote valid marker with tampered temp
    rcDeletedUnowned,       \* BOOLEAN: Unlink removed a leaf whose content had been swapped to "tampered"
    rcCrashedOnce,          \* BOOLEAN: bound crash-recovery cycles to keep state graph finite

    \* --- Subsystem 2: RenderRequest.Inputs + customRenderOutput + os.Root check ---
    riPC,                   \* "start" | "statted" | "opened" | "copied" | "out_opened"
                            \* | "out_written" | "out_checked" | "failed"
    riFileKind,             \* "regular" | "fifo" | "symlink" (chart input file)
    riInode,                \* 1..2
    riVersion,              \* 1..2
    riBeforeVer,            \* 1..2
    riBeforeIno,            \* 1..2
    riOpenedVer,            \* 1..2
    riOpenedIno,            \* 1..2
    riCopiedVer,            \* 1..2
    riCommittedVer,         \* 1..2 (input version committed when proceeding to render output)
    riCustomDirEmpty,       \* BOOLEAN: custom --output dir is empty when opened
    riCustomOutsideChart,   \* BOOLEAN: opened custom.real is outside chart
    riCustomSwapped,        \* BOOLEAN: custom --output path swapped after openCustomRenderOutput
    riCustomReadTampered,   \* BOOLEAN: rendered.yaml content tampered before readVerified
    riOutFileKind,          \* "regular" | "fifo" | "symlink" (rendered.yaml kind before readVerified)
    riAdvMoves,             \* 0..MaxAdvMoves

    \* --- Subsystem 3: CLI outputBudget ---
    cliBytes,               \* 0..MaxToolBytes
    cliOverflow,            \* BOOLEAN
    cliCancelled            \* BOOLEAN

rcVars == <<rcPC, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
            rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
            rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce>>

riVars == <<riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
            riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
            riCustomOutsideChart, riCustomSwapped, riCustomReadTampered, riOutFileKind,
            riAdvMoves>>

cliVars == <<cliBytes, cliOverflow, cliCancelled>>

vars == <<mode, rcVars, riVars, cliVars>>

InitDirFiles == [n \in DirNames |-> IF n \in {"marker", "art1", "art2"} THEN "owned" ELSE "absent"]

HasPresentArtifact(df) == \E a \in ArtifactNames : df[a] # "absent"
AllDirFilesAbsent(df) == \A n \in DirNames : df[n] = "absent"

Init ==
    /\ mode = "idle"
    /\ rcPC = "created"
    /\ dirExists = TRUE
    /\ dirFiles = InitDirFiles
    /\ rcTargetFile = NoFile
    /\ rcMarkerSealed = FALSE
    /\ rcMarkerDeleting = FALSE
    /\ rcTempSealed = FALSE
    /\ rcExtraInjected = FALSE
    /\ rcNSValid = TRUE
    /\ rcAdvMoves = 0
    /\ rcPosixWindowHit = FALSE
    /\ rcDestructiveOverwrite = FALSE
    /\ rcDeletedUnowned = FALSE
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
    /\ riCommittedVer = 1
    /\ riCustomDirEmpty = TRUE
    /\ riCustomOutsideChart = TRUE
    /\ riCustomSwapped = FALSE
    /\ riCustomReadTampered = FALSE
    /\ riOutFileKind = "regular"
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

\* Step 1a: Seal verifies all artifacts + exactNames + marker, then writes .write-<nonce> temp.
RC_BeginSealWriteTemp ==
    /\ mode = "rc_store"
    /\ rcPC = "created"
    /\ IF ~rcNSValid \/ dirFiles["marker"] # "owned" \/ dirFiles["art1"] # "owned"
          \/ dirFiles["art2"] # "owned" \/ dirFiles["extra"] # "absent" \/ dirFiles["temp"] # "absent"
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED <<dirFiles, rcTempSealed>>
       ELSE /\ rcPC' = "seal_temp_written"
            /\ dirFiles' = [dirFiles EXCEPT !["temp"] = "owned"]
            /\ rcTempSealed' = TRUE
    /\ UNCHANGED <<mode, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Step 1b (non-atomic verify before Rename): writeFile verifies NS, prev marker, and temp.
RC_SealVerify ==
    /\ mode = "rc_store"
    /\ rcPC = "seal_temp_written"
    /\ IF ~rcNSValid \/ dirFiles["marker"] # "owned" \/ dirFiles["temp"] # "owned"
       THEN /\ rcPC' = "aborted"
            \* writeFile defer removes temp ONLY if it still verifies as owned (SameFile + regular).
            /\ dirFiles' = IF dirFiles["temp"] = "owned"
                           THEN [dirFiles EXCEPT !["temp"] = "absent"]
                           ELSE dirFiles
            /\ rcTempSealed' = IF dirFiles["temp"] = "owned" THEN FALSE ELSE rcTempSealed
       ELSE /\ rcPC' = "seal_verified"
            /\ UNCHANGED <<dirFiles, rcTempSealed>>
    /\ UNCHANGED <<mode, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Step 1c (non-atomic Rename syscall after verify): honestly models POSIX gap if
\* adversary swapped temp between RC_SealVerify and Rename.
RC_SealRename ==
    /\ mode = "rc_store"
    /\ rcPC = "seal_verified"
    /\ IF dirFiles["temp"] # "owned"
       THEN /\ dirFiles' = [dirFiles EXCEPT !["marker"] = dirFiles["temp"], !["temp"] = "absent"]
            /\ rcDestructiveOverwrite' = TRUE
            /\ rcTempSealed' = FALSE
            /\ rcPC' = "aborted"
            /\ UNCHANGED rcMarkerSealed
       ELSE /\ dirFiles' = [dirFiles EXCEPT !["marker"] = "owned", !["temp"] = "absent"]
            /\ rcMarkerSealed' = TRUE
            /\ rcTempSealed' = FALSE
            /\ rcPC' = "sealed"
            /\ UNCHANGED rcDestructiveOverwrite
    /\ UNCHANGED <<mode, dirExists, rcTargetFile, rcMarkerDeleting,
                   rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Supported crash point 1: process crashes after syncing sealed .write-<nonce> before Rename.
RC_CrashDuringSeal ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC \in {"seal_temp_written", "seal_verified"}
    /\ dirFiles["temp"] # "absent"
    /\ rcPC' = "crashed_seal_temp"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, riVars, cliVars>>

\* Inspect starts on either normal sealed dir or crashed states.
RC_InspectStart ==
    /\ mode = "rc_store"
    /\ rcPC \in {"sealed", "crashed_seal_temp", "crashed_mid_remove", "crashed_empty_dir"}
    /\ IF ~rcNSValid \/ ~dirExists
       THEN rcPC' = "aborted"
       ELSE rcPC' = "inspect_ns_ok"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Inspect verifies manifest ownership, optional verified temp manifest, listed artifacts,
\* and rejects any extra/unowned file OR manifest-less empty directory (fail-closed!).
RC_InspectVerifyFiles ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_ns_ok"
    /\ LET markerOK == (dirFiles["marker"] = "owned")
           tempOK == (dirFiles["temp"] \in {"absent", "owned"})
           effectiveSealed == rcMarkerSealed \/ (dirFiles["temp"] = "owned" /\ rcTempSealed)
           artsOK == \A a \in ArtifactNames :
                         dirFiles[a] = "owned" \/ (rcMarkerDeleting /\ dirFiles[a] = "absent")
           noExtra == (dirFiles["extra"] = "absent")
       IN IF ~(markerOK /\ tempOK /\ effectiveSealed /\ artsOK /\ noExtra)
          THEN rcPC' = "aborted"
          ELSE rcPC' = "inspect_files_ok"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_InspectCommit ==
    /\ mode = "rc_store"
    /\ rcPC = "inspect_files_ok"
    /\ IF ~rcNSValid \/ dirFiles["marker"] # "owned" \/ dirFiles["temp"] = "tampered"
          \/ dirFiles["extra"] # "absent"
          \/ (\E a \in ArtifactNames : dirFiles[a] = "tampered")
       THEN rcPC' = "aborted"
       ELSE rcPC' = "inspected_owned"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Step 2a (cache.go:862-872): Remove transitions cache-manifest.json to Deleting=true.
\* Orphan temp manifest removal is NOT atomic with MarkDeleting — it proceeds via
\* non-atomic RC_RemoveVerifyTemp -> RC_RemoveUnlinkTemp (matching cache.go:873-887).
RC_MarkDeleting ==
    /\ mode = "rc_store"
    /\ rcPC = "inspected_owned"
    /\ IF ~rcNSValid \/ dirFiles["marker"] # "owned"
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED <<rcMarkerSealed, rcMarkerDeleting>>
       ELSE /\ rcMarkerSealed' = TRUE
            /\ rcMarkerDeleting' = TRUE
            /\ rcPC' = IF dirFiles["temp"] # "absent" THEN "remove_ready_temp"
                       ELSE IF HasPresentArtifact(dirFiles) THEN "remove_ready_file"
                       ELSE "remove_ready_marker"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcTempSealed,
                   rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* Step 2b (non-atomic orphan temp verify -> unlink by exact name "temp").
RC_RemoveVerifyTemp ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_ready_temp"
    /\ dirFiles["temp"] # "absent"
    /\ IF ~rcNSValid \/ dirFiles["temp"] # "owned"
       THEN rcPC' = "aborted"
       ELSE rcPC' = "remove_temp_verified"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_RemoveUnlinkTemp ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_temp_verified"
    /\ dirFiles' = [dirFiles EXCEPT !["temp"] = "absent"]
    /\ rcTempSealed' = FALSE
    /\ rcDeletedUnowned' = (rcDeletedUnowned \/ dirFiles["temp"] = "tampered")
    /\ rcPC' = IF HasPresentArtifact(dirFiles) THEN "remove_ready_file" ELSE "remove_ready_marker"
    /\ UNCHANGED <<mode, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcCrashedOnce, riVars, cliVars>>

\* Step 2c (non-atomic artifact verify -> unlink by exact artifact name in {"art1", "art2"}).
RC_RemoveVerifyFile(f) ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_ready_file"
    /\ f \in ArtifactNames
    /\ dirFiles[f] # "absent"
    /\ IF ~rcNSValid \/ dirFiles[f] # "owned"
       THEN /\ rcPC' = "aborted"
            /\ rcTargetFile' = NoFile
       ELSE /\ rcPC' = "remove_file_verified"
            /\ rcTargetFile' = f
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_RemoveUnlinkFile ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_file_verified"
    /\ rcTargetFile \in ArtifactNames
    /\ LET nextDF == [dirFiles EXCEPT ![rcTargetFile] = "absent"] IN
       /\ dirFiles' = nextDF
       /\ rcDeletedUnowned' = (rcDeletedUnowned \/ dirFiles[rcTargetFile] = "tampered")
       /\ rcTargetFile' = NoFile
       /\ rcPC' = IF HasPresentArtifact(nextDF) THEN "remove_ready_file" ELSE "remove_ready_marker"
    /\ UNCHANGED <<mode, dirExists, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcCrashedOnce, riVars, cliVars>>

\* Supported crash point 2: crash mid-Remove after Deleting=true and unlinking 1 artifact.
RC_CrashMidRemove ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC = "remove_ready_file"
    /\ rcMarkerDeleting
    /\ dirFiles["marker"] # "absent"
    /\ (\E a \in ArtifactNames : dirFiles[a] = "absent")
    /\ HasPresentArtifact(dirFiles)
    /\ rcPC' = "crashed_mid_remove"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, riVars, cliVars>>

\* Step 2d (non-atomic marker verify -> unlink by exact name "marker").
RC_RemoveVerifyMarker ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_ready_marker"
    /\ dirFiles["marker"] # "absent"
    /\ IF ~rcNSValid \/ dirFiles["marker"] # "owned"
       THEN rcPC' = "aborted"
       ELSE rcPC' = "remove_marker_verified"
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_RemoveUnlinkMarker ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_marker_verified"
    /\ dirFiles' = [dirFiles EXCEPT !["marker"] = "absent"]
    /\ rcDeletedUnowned' = (rcDeletedUnowned \/ dirFiles["marker"] = "tampered")
    /\ rcPC' = "remove_dir_verified"
    /\ UNCHANGED <<mode, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcCrashedOnce, riVars, cliVars>>

\* Unsupported (fail-closed) crash point 3: crash right after unlinking cache-manifest.json
\* before rmdir. Re-inspecting this manifest-less empty dir MUST abort (Owned=FALSE).
RC_CrashEmptyDir ==
    /\ mode = "rc_store"
    /\ ~rcCrashedOnce
    /\ rcPC = "remove_dir_verified"
    /\ dirFiles["marker"] = "absent" /\ ~HasPresentArtifact(dirFiles)
    /\ rcPC' = "crashed_empty_dir"
    /\ rcCrashedOnce' = TRUE
    /\ UNCHANGED <<mode, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, riVars, cliVars>>

\* Step 2e: Final rmdir (POSIX refuses non-empty dir if "extra" or any file remains).
RC_RemoveDir ==
    /\ mode = "rc_store"
    /\ rcPC = "remove_dir_verified"
    /\ IF ~rcNSValid \/ ~AllDirFilesAbsent(dirFiles)
       THEN /\ rcPC' = "aborted"
            /\ UNCHANGED dirExists
       ELSE /\ dirExists' = FALSE
            /\ rcPC' = "removed"
    /\ UNCHANGED <<mode, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcAdvMoves, rcPosixWindowHit,
                   rcDestructiveOverwrite, rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

\* AdversaryFS perturbations for rendercache (up to MaxAdvMoves >= 2 moves)
RC_AdvSwapTemp ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ dirFiles["temp"] = "owned"
    /\ rcPC \in {"seal_temp_written", "seal_verified", "crashed_seal_temp",
                 "inspect_ns_ok", "inspect_files_ok", "remove_ready_temp", "remove_temp_verified"}
    /\ dirFiles' = [dirFiles EXCEPT !["temp"] = "tampered"]
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ rcPC \in {"seal_verified", "remove_temp_verified"})
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcDestructiveOverwrite,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_AdvInjectExtraUnowned ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcPC \notin {"removed", "aborted"}
    /\ dirExists
    /\ dirFiles["extra"] = "absent"
    /\ dirFiles' = [dirFiles EXCEPT !["extra"] = "tampered"]
    /\ rcExtraInjected' = TRUE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcNSValid, rcPosixWindowHit, rcDestructiveOverwrite,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_AdvSwapNamespace ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ rcPC \notin {"removed", "aborted"}
    /\ rcNSValid
    /\ rcNSValid' = FALSE
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, dirExists, dirFiles, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcPosixWindowHit, rcDestructiveOverwrite,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_AdvTamperOrSwapFile(f) ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ f \in ArtifactNames
    /\ dirFiles[f] = "owned"
    /\ rcPC \in {"created", "sealed", "crashed_seal_temp", "crashed_mid_remove",
                 "inspect_ns_ok", "inspected_owned", "remove_ready_file", "remove_file_verified"}
    /\ dirFiles' = [dirFiles EXCEPT ![f] = "tampered"]
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ (rcPC = "remove_file_verified" /\ rcTargetFile = f))
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcDestructiveOverwrite,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

RC_AdvTamperMarker ==
    /\ mode = "rc_store"
    /\ rcAdvMoves < MaxAdvMoves
    /\ dirFiles["marker"] = "owned"
    /\ rcPC \in {"created", "seal_temp_written", "sealed", "inspect_ns_ok",
                 "inspect_files_ok", "remove_ready_marker", "remove_marker_verified"}
    /\ dirFiles' = [dirFiles EXCEPT !["marker"] = "tampered"]
    /\ rcPosixWindowHit' = (rcPosixWindowHit \/ rcPC = "remove_marker_verified")
    /\ rcAdvMoves' = rcAdvMoves + 1
    /\ UNCHANGED <<mode, rcPC, dirExists, rcTargetFile, rcMarkerSealed, rcMarkerDeleting,
                   rcTempSealed, rcExtraInjected, rcNSValid, rcDestructiveOverwrite,
                   rcDeletedUnowned, rcCrashedOnce, riVars, cliVars>>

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
                   riCopiedVer, riCommittedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, riAdvMoves, cliVars>>

RI_Open ==
    /\ mode = "render_inputs"
    /\ riPC = "statted"
    /\ IF riFileKind # "regular" \/ riInode # riBeforeIno \/ riVersion # riBeforeVer
       THEN riPC' = "failed" /\ UNCHANGED <<riOpenedVer, riOpenedIno>>
       ELSE /\ riPC' = "opened"
            /\ riOpenedVer' = riVersion
            /\ riOpenedIno' = riInode
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riCopiedVer, riCommittedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, riAdvMoves, cliVars>>

RI_Copy ==
    /\ mode = "render_inputs"
    /\ riPC = "opened"
    /\ riPC' = "copied"
    /\ riCopiedVer' = riVersion
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCommittedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, riAdvMoves, cliVars>>

\* Post-check input hash AND openCustomRenderOutput + renderOutputOutsideChart(chart, custom.real).
RI_PostCheckAndOpenOut ==
    /\ mode = "render_inputs"
    /\ riPC = "copied"
    /\ IF riFileKind # "regular" \/ riInode # riOpenedIno \/ riVersion # riOpenedVer \/ riCopiedVer # riBeforeVer
       THEN /\ riPC' = "failed"
            /\ UNCHANGED riCommittedVer
       ELSE IF ~riCustomDirEmpty \/ ~riCustomOutsideChart \/ riCustomSwapped
       THEN /\ riPC' = "failed"
            /\ UNCHANGED riCommittedVer
       ELSE /\ riPC' = "out_opened"
            /\ riCommittedVer' = riCopiedVer
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, riAdvMoves, cliVars>>

\* Write rendered.yaml via custom.root (checks custom.check() before and after).
RI_WriteRendered ==
    /\ mode = "render_inputs"
    /\ riPC = "out_opened"
    /\ IF riCustomSwapped
       THEN riPC' = "failed"
       ELSE riPC' = "out_written"
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomOutsideChart, riCustomSwapped, riCustomReadTampered, riOutFileKind,
                   riAdvMoves, cliVars>>

\* Bound checkRenderedDocument reads rendered.yaml via custom.readVerified
\* (O_NONBLOCK|O_NOFOLLOW regular-file open + SHA-256 + custom.check).
RI_ReadVerifiedAndCheck ==
    /\ mode = "render_inputs"
    /\ riPC = "out_written"
    /\ IF riCustomSwapped \/ riCustomReadTampered \/ riOutFileKind # "regular"
       THEN riPC' = "failed"
       ELSE riPC' = "out_checked"
    /\ UNCHANGED <<mode, rcVars, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomOutsideChart, riCustomSwapped, riCustomReadTampered, riOutFileKind,
                   riAdvMoves, cliVars>>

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
                   riCopiedVer, riCommittedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, cliVars>>

RI_AdvMutateInPlace ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened"}
    /\ riFileKind = "regular"
    /\ riVersion = 1
    /\ riVersion' = 2
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riBeforeVer, riBeforeIno, riOpenedVer, riOpenedIno,
                   riCopiedVer, riCommittedVer, riCustomDirEmpty, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, cliVars>>

RI_AdvPopulateCustomOut ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened", "copied"}
    /\ riCustomDirEmpty
    /\ riCustomDirEmpty' = FALSE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomOutsideChart,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, cliVars>>

RI_AdvRedirectOutIntoChart ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"statted", "opened", "copied"}
    /\ riCustomOutsideChart
    /\ riCustomOutsideChart' = FALSE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomSwapped, riCustomReadTampered, riOutFileKind, cliVars>>

RI_AdvSwapCustomDir ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC \in {"out_opened", "out_written"}
    /\ ~riCustomSwapped
    /\ riCustomSwapped' = TRUE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomOutsideChart, riCustomReadTampered, riOutFileKind, cliVars>>

RI_AdvTamperRendered ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC = "out_written"
    /\ ~riCustomReadTampered
    /\ riCustomReadTampered' = TRUE
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomOutsideChart, riCustomSwapped, riOutFileKind, cliVars>>

RI_AdvReplaceRenderedNonRegular(kind) ==
    /\ mode = "render_inputs"
    /\ riAdvMoves < MaxAdvMoves
    /\ riPC = "out_written"
    /\ kind \in {"fifo", "symlink"}
    /\ riOutFileKind = "regular"
    /\ riOutFileKind' = kind
    /\ riAdvMoves' = riAdvMoves + 1
    /\ UNCHANGED <<mode, rcVars, riPC, riFileKind, riInode, riVersion, riBeforeVer, riBeforeIno,
                   riOpenedVer, riOpenedIno, riCopiedVer, riCommittedVer, riCustomDirEmpty,
                   riCustomOutsideChart, riCustomSwapped, riCustomReadTampered, cliVars>>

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
    \/ RC_RemoveVerifyTemp
    \/ RC_RemoveUnlinkTemp
    \/ \E f \in ArtifactNames : RC_RemoveVerifyFile(f)
    \/ RC_RemoveUnlinkFile
    \/ RC_CrashMidRemove
    \/ RC_RemoveVerifyMarker
    \/ RC_RemoveUnlinkMarker
    \/ RC_CrashEmptyDir
    \/ RC_RemoveDir
    \/ RC_AdvSwapTemp
    \/ RC_AdvInjectExtraUnowned
    \/ RC_AdvSwapNamespace
    \/ \E f \in ArtifactNames : RC_AdvTamperOrSwapFile(f)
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
    \/ \E k \in {"fifo", "symlink"} : RI_AdvReplaceRenderedNonRegular(k)
    \/ CLI_WriteChunk
    \/ Done

Spec == Init /\ [][Next]_vars

\* =========================================================================
\* State-Based Safety Invariants (zero tautological witness flags)
\* =========================================================================

\* 1. rendercache:
\*    - Any injected extra unowned file ("extra") remains intact in dirFiles and
\*      keeps chart-<nonce> alive (dirExists = TRUE).
\*    - inspect NEVER reaches inspected_owned on a manifest-less empty directory.
\*    - Remove NEVER succeeds unless dirExists = FALSE, namespace is valid, no
\*      extra unowned file was injected, and every file in dirFiles is "absent".
\*    - Outside the irreducible POSIX syscall gap between verifyFile and
\*      Rename/Remove (honestly tracked by rcPosixWindowHit), rendercache NEVER
\*      overwrites a marker with a tampered temp or unlinks a tampered leaf.
Inv_RenderCacheAdversarySafe ==
    /\ rcExtraInjected => (dirExists /\ dirFiles["extra"] = "tampered")
    /\ (rcPC = "inspected_owned") => (dirExists /\ dirFiles["marker"] # "absent")
    /\ (rcPC = "removed") => (~dirExists /\ ~rcExtraInjected /\ rcNSValid /\ AllDirFilesAbsent(dirFiles))
    /\ (~dirExists) => (rcPC = "removed")
    /\ (~rcPosixWindowHit) => (~rcDestructiveOverwrite /\ ~rcDeletedUnowned)

\* 2. RenderRequest.Inputs + customRenderOutput + os.Root check:
\*    - Proceeding to out_opened/out_written/out_checked requires exact committed
\*      input version & inode identity, empty custom dir, and outside-chart real path.
\*    - Reaching out_checked requires unswapped output dir, untampered regular output file.
Inv_RenderInputsAdversarySafe ==
    /\ (riPC \in {"out_opened", "out_written", "out_checked"}) =>
           /\ riCommittedVer = riBeforeVer
           /\ riOpenedIno = riBeforeIno
           /\ riCustomDirEmpty
           /\ riCustomOutsideChart
    /\ (riPC = "out_checked") =>
           /\ ~riCustomSwapped
           /\ ~riCustomReadTampered
           /\ riOutFileKind = "regular"

\* 3. CLI toolRun enforces bounded combined stdout+stderr memory and cancels on overflow.
Inv_ToolRunBudgetBounded ==
    /\ cliBytes >= 0
    /\ cliBytes <= MaxToolBytes
    /\ (cliOverflow => cliCancelled)

====
