--------------------------- MODULE Trace_LSPCatalog ---------------------------
(***************************************************************************)
(* Real Go-to-TLA+ NDJSON trace validation for LSPCatalog.                 *)
(* Reads live execution traces exported from real internal/lsp catalog     *)
(* concurrency flows (discovery passes, retired-worker delete/recreate,    *)
(* open/change/close buffer authority, and paged workspaceSymbols with     *)
(* concurrent addFile / non-matching->matching mutations) via              *)
(* IOEnv.TRACE_PATH and replays every step against LSPCatalog via INSTANCE.*)
(*                                                                         *)
(* Enforces strict parity on every step:                                   *)
(*   - Every transition must be an admitted LSPCatalog action              *)
(*   - Exact readiness counters (known, unknown, pending, members,         *)
(*     unready[TargetID], unready[NoTarget], scopeReady) and               *)
(*     Len(queryFiles) match live Go catalog state                         *)
(*   - Exact workspaceSymbols page/finish outcomes (ok / ErrQueryChanged)  *)
(*     and returned matching URI sets match LSPCatalog proof validation    *)
(*   - All 6 LSPCatalog safety invariants hold at every trace state        *)
(*   - Deadlock checking verifies the trace reaches Len(Trace) + 1         *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets, Json, IOUtils

Trace == ndJsonDeserialize(IOEnv.TRACE_PATH)
InitEv == Trace[1]

Range(seq) == {seq[i] : i \in 1..Len(seq)}

InitURIs == Range(InitEv.uris)
InitWorkers == Range(InitEv.workers)
InitContents == 1..6

VARIABLES
    pc,
    mismatch,
    diskPresent,
    diskContent,
    openBuf,
    docs,
    idx,
    wq,
    nextAlloc,
    root,
    files,
    reading,
    queryFiles,
    queryEpoch,
    wState,
    discState,
    symQ

modelVars == <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
               root, files, reading, queryFiles, queryEpoch,
               wState, discState, symQ>>

vars == <<pc, mismatch, modelVars>>

C == INSTANCE LSPCatalog WITH
    URIs        <- InitURIs,
    Workers     <- InitWorkers,
    Contents    <- InitContents,
    TargetID    <- InitEv.targetID,
    MaxEpoch    <- InitEv.maxEpoch,
    MaxStamp    <- InitEv.maxStamp,
    MaxSerial   <- InitEv.maxSerial,
    diskPresent <- diskPresent,
    diskContent <- diskContent,
    openBuf     <- openBuf,
    docs        <- docs,
    idx         <- idx,
    wq          <- wq,
    nextAlloc   <- nextAlloc,
    root        <- root,
    files       <- files,
    reading     <- reading,
    queryFiles  <- queryFiles,
    queryEpoch  <- queryEpoch,
    wState      <- wState,
    discState   <- discState,
    symQ        <- symQ

Init ==
    /\ pc = 1
    /\ mismatch = FALSE
    /\ diskPresent = [u \in InitURIs |-> u \in Range(InitEv.diskPresent)]
    /\ diskContent = [u \in InitURIs |-> IF u \in Range(InitEv.matchInit) THEN 2 ELSE 1]
    /\ openBuf = [u \in InitURIs |-> [opened |-> FALSE, rev |-> 0, content |-> 1, blocked |-> FALSE]]
    /\ docs = C!DocsInit(InitURIs)
    /\ idx = C!IndexInit(InitURIs, C!Scopes)
    /\ wq = C!WQInit(InitURIs, C!WQReadyCap)
    /\ nextAlloc = 2
    /\ root = [
        present |-> TRUE,
        id |-> 1,
        epoch |-> 1,
        inputEpoch |-> 1,
        scanEpoch |-> 0,
        identity |-> 1,
        problem |-> "",
        scanProblem |-> "",
        done |-> FALSE,
        complete |-> FALSE,
        reported |-> FALSE,
        mem |-> C!MemInit,
        scanPass |-> 0,
        known |-> 0,
        unknown |-> 0,
        pending |-> 0,
        members |-> [t \in C!Targets |-> 0],
        unready |-> [t \in C!UnreadyTargets |-> 0]
       ]
    /\ files = [u \in InitURIs |-> C!EmptyFile]
    /\ reading = [u \in InitURIs |-> 0]
    /\ queryFiles = <<>>
    /\ queryEpoch = 0
    /\ wState = [w \in InitWorkers |-> C!IdleWorker]
    /\ discState = C!IdleDisc
    /\ symQ = C!IdleSymQ

CheckReadiness(ev, r, qf) ==
    /\ r.known = ev.known
    /\ r.unknown = ev.unknown
    /\ r.pending = ev.pending
    /\ r.members[InitEv.targetID] = ev.members
    /\ r.unready[InitEv.targetID] = ev.unreadyTarget
    /\ r.unready[""] = ev.unreadyNoTarget
    /\ C!ScopeReadyLocked(r, InitEv.targetID) = ev.scopeReady
    /\ Len(qf) = ev.queryFilesLen

StepInit(ev) ==
    /\ pc = 1
    /\ ev.op = "init"
    /\ pc' = pc + 1
    /\ UNCHANGED <<mismatch, modelVars>>

StepDiskMutate(ev) ==
    /\ C!DiskMutate(ev.uri, ev.content)
    /\ mismatch' = mismatch
    /\ pc' = pc + 1

StepDiskToggleDelete(ev) ==
    /\ C!DiskToggleDelete(ev.uri)
    /\ mismatch' = (mismatch \/ (diskPresent'[ev.uri] # ev.present))
    /\ pc' = pc + 1

StepOpenBuffer(ev) ==
    /\ C!CoordOpenBuffer(ev.uri, ev.content)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepChangeBuffer(ev) ==
    /\ C!CoordChangeBuffer(ev.uri, ev.content)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepCloseBuffer(ev) ==
    /\ C!CoordCloseBuffer(ev.uri)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWatcherDelete(ev) ==
    /\ C!CoordWatcherDelete(ev.uri)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWatcherModify(ev) ==
    /\ C!CoordWatcherModify(ev.uri)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepDiscoverStart(ev) ==
    /\ C!DiscoverStartPass
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepDiscoverObserve(ev) ==
    /\ C!DiscoverObserveFile(ev.uri)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepDiscoverEnd(ev) ==
    /\ C!DiscoverEndScan
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepDiscoverFinish(ev) ==
    /\ C!DiscoverFinishPass
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerPop(ev) ==
    /\ C!WorkerPop(ev.worker, ev.uri)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerSetTarget(ev) ==
    /\ C!WorkerSetTarget(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerReadStart(ev) ==
    /\ C!WorkerReadStart(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerDiskIO(ev) ==
    /\ C!WorkerDiskIO(ev.worker)
    /\ mismatch' = mismatch
    /\ pc' = pc + 1

StepWorkerReadPublish(ev) ==
    /\ C!WorkerReadPublish(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerIndexBegin(ev) ==
    /\ C!WorkerIndexBegin(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerCommit(ev) ==
    /\ C!WorkerCommit(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerFail(ev) ==
    /\ C!WorkerFail(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepWorkerComplete(ev) ==
    /\ C!WorkerComplete(ev.worker)
    /\ mismatch' = (mismatch \/ ~CheckReadiness(ev, root', queryFiles'))
    /\ pc' = pc + 1

StepSymStart(ev) ==
    /\ C!SymQueryStart
    /\ mismatch' = (mismatch \/ (symQ'.end # ev.end))
    /\ pc' = pc + 1

StepSymPage(ev) ==
    /\ LET pageOK == (symQ.epoch = queryEpoch) IN
       /\ C!SymQueryPage
       /\ mismatch' = (mismatch \/ (ev.ok # pageOK))
       /\ pc' = pc + 1

StepSymFinish(ev) ==
    /\ LET sameRootEpoch == \A m1, m2 \in symQ.scanned : m1.rootEpoch = m2.rootEpoch
           proofValid == sameRootEpoch /\ C!ValidSymbolProof(root, files, queryEpoch, symQ.epoch, symQ.scanned)
           returnedURIs == {m.uri : m \in symQ.matches}
           okMatch ==
               /\ ev.ok = proofValid
               /\ (proofValid => (Range(ev.matchURIs) = returnedURIs))
       IN /\ C!SymQueryFinish
          /\ mismatch' = (mismatch \/ ~okMatch)
          /\ pc' = pc + 1

Step ==
    /\ pc <= Len(Trace)
    /\ LET ev == Trace[pc] IN
       CASE ev.op = "init"              -> StepInit(ev)
         [] ev.op = "diskMutate"        -> StepDiskMutate(ev)
         [] ev.op = "diskToggleDelete"  -> StepDiskToggleDelete(ev)
         [] ev.op = "openBuffer"        -> StepOpenBuffer(ev)
         [] ev.op = "changeBuffer"      -> StepChangeBuffer(ev)
         [] ev.op = "closeBuffer"       -> StepCloseBuffer(ev)
         [] ev.op = "watcherDelete"     -> StepWatcherDelete(ev)
         [] ev.op = "watcherModify"     -> StepWatcherModify(ev)
         [] ev.op = "discoverStart"     -> StepDiscoverStart(ev)
         [] ev.op = "discoverObserve"   -> StepDiscoverObserve(ev)
         [] ev.op = "discoverEnd"       -> StepDiscoverEnd(ev)
         [] ev.op = "discoverFinish"    -> StepDiscoverFinish(ev)
         [] ev.op = "workerPop"         -> StepWorkerPop(ev)
         [] ev.op = "workerSetTarget"   -> StepWorkerSetTarget(ev)
         [] ev.op = "workerReadStart"   -> StepWorkerReadStart(ev)
         [] ev.op = "workerDiskIO"      -> StepWorkerDiskIO(ev)
         [] ev.op = "workerReadPublish" -> StepWorkerReadPublish(ev)
         [] ev.op = "workerIndexBegin"  -> StepWorkerIndexBegin(ev)
         [] ev.op = "workerCommit"      -> StepWorkerCommit(ev)
         [] ev.op = "workerFail"        -> StepWorkerFail(ev)
         [] ev.op = "workerComplete"    -> StepWorkerComplete(ev)
         [] ev.op = "symStart"          -> StepSymStart(ev)
         [] ev.op = "symPage"           -> StepSymPage(ev)
         [] ev.op = "symFinish"         -> StepSymFinish(ev)
         [] OTHER                       -> /\ mismatch' = TRUE
                                           /\ pc' = pc + 1
                                           /\ UNCHANGED modelVars

Done == pc > Len(Trace) /\ UNCHANGED vars

Next == Step \/ Done

Spec == Init /\ [][Next]_vars

Inv_TraceConforms == ~mismatch

Inv_ModelSafety ==
    /\ C!Inv_ReadinessAccounting
    /\ C!Inv_AuthoritativeOpenBuffer
    /\ C!Inv_NoOrphanedDiscoveredFile
    /\ C!Inv_NoFalseReady
    /\ C!Inv_WorkspaceSymbolConsistency
    /\ C!Inv_SingleActiveWorkerPerURI

=============================================================================
