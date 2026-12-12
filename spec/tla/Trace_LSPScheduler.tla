------------------------- MODULE Trace_LSPScheduler -------------------------
(***************************************************************************)
(* Real Go-to-TLA+ NDJSON trace validation for LSPScheduler.               *)
(* Reads live execution traces exported from real ServeWithOptions runs    *)
(* via IOEnv.TRACE_PATH (CommunityModules Json + IOUtils) and replays      *)
(* every step directly against LSPScheduler via INSTANCE.                  *)
(*                                                                         *)
(* Enforces strict parity on every step:                                   *)
(*   - Every transition must be an admitted LSPScheduler action            *)
(*   - Post-state epoch, buffer opened/version/unavailable, lane abort     *)
(*     status, and exact wire response (kind, code, count = 1) must match  *)
(*   - All LSPScheduler safety invariants hold at every trace state        *)
(*   - Deadlock checking verifies the trace reaches Len(Trace) + 1         *)
(***************************************************************************)
EXTENDS Integers, Sequences, FiniteSets, Json, IOUtils

Trace == ndJsonDeserialize(IOEnv.TRACE_PATH)
InitEv == Trace[1]

Range(seq) == {seq[i] : i \in 1..Len(seq)}

InitURIs == Range(InitEv.uris)
InitContents == 1..6

VARIABLES
    pc,
    mismatch,
    sEpoch,
    sShutdown,
    sBuffers,
    nextRev,
    diskContent,
    sActions,
    nextActID,
    sPending,
    cleared,
    due,
    rootEpoch,
    rootInputEpoch,
    rootReady,
    catStamp,
    catHash,
    catAwaiting,
    catPubs,
    lanes,
    laneW,
    bgRun,
    bgW,
    nextReqID,
    responses,
    lastDiag

modelVars == <<sEpoch, sShutdown, sBuffers, nextRev, diskContent, sActions, nextActID,
               sPending, cleared, due, rootEpoch, rootInputEpoch, rootReady,
               catStamp, catHash, catAwaiting, catPubs, lanes, laneW, bgRun, bgW,
               nextReqID, responses, lastDiag>>

vars == <<pc, mismatch, modelVars>>

S == INSTANCE LSPScheduler WITH
    URIs           <- InitURIs,
    Contents       <- InitContents,
    MaxEpoch       <- InitEv.maxEpoch,
    MaxReqID       <- InitEv.maxReqID,
    MaxLaneQueue   <- InitEv.maxLaneQueue,
    MaxActions     <- InitEv.maxActions,
    sEpoch         <- sEpoch,
    sShutdown      <- sShutdown,
    sBuffers       <- sBuffers,
    nextRev        <- nextRev,
    diskContent    <- diskContent,
    sActions       <- sActions,
    nextActID      <- nextActID,
    sPending       <- sPending,
    cleared        <- cleared,
    due            <- due,
    rootEpoch      <- rootEpoch,
    rootInputEpoch <- rootInputEpoch,
    rootReady      <- rootReady,
    catStamp       <- catStamp,
    catHash        <- catHash,
    catAwaiting    <- catAwaiting,
    catPubs        <- catPubs,
    lanes          <- lanes,
    laneW          <- laneW,
    bgRun          <- bgRun,
    bgW            <- bgW,
    nextReqID      <- nextReqID,
    responses      <- responses,
    lastDiag       <- lastDiag

Init ==
    /\ pc = 1
    /\ mismatch = FALSE
    /\ sEpoch = InitEv.epoch
    /\ sShutdown = FALSE
    /\ sBuffers = [u \in InitURIs |-> S!EmptyBuf]
    /\ nextRev = 2
    /\ diskContent = [u \in InitURIs |-> 1]
    /\ sActions = {}
    /\ nextActID = 1
    /\ sPending = {}
    /\ cleared = {}
    /\ due = FALSE
    /\ rootEpoch = 1
    /\ rootInputEpoch = 1
    /\ rootReady = InitEv.rootReady
    /\ catStamp = [u \in InitURIs |-> 1]
    /\ catHash = [u \in InitURIs |-> 1]
    /\ catAwaiting = [u \in InitURIs |-> FALSE]
    /\ catPubs = {}
    /\ lanes = [i \in {0, 1} |-> [running |-> FALSE, canceled |-> FALSE, active |-> S!NoReq, queue |-> <<>>]]
    /\ laneW = [i \in {0, 1} |-> S!IdleLaneWorker]
    /\ bgRun = FALSE
    /\ bgW = S!IdleBGWorker
    /\ nextReqID = 1
    /\ responses = [id \in 1..InitEv.maxReqID |-> [count |-> 0, lastKind |-> "", lastCode |-> 0]]
    /\ lastDiag = [u \in InitURIs |-> [version |-> 0, content |-> 0, local |-> FALSE]]

StepInit(ev) ==
    /\ pc = 1
    /\ ev.op = "init"
    /\ pc' = pc + 1
    /\ UNCHANGED <<mismatch, modelVars>>

StepOpen(ev) ==
    /\ S!AcceptOpen(ev.uri, ev.content, ev.overBudget)
    /\ LET ok ==
           /\ sEpoch' = ev.epoch
           /\ sBuffers'[ev.uri].opened = TRUE
           /\ sBuffers'[ev.uri].version = ev.version
           /\ sBuffers'[ev.uri].unavailable = ev.unavailable
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepEmptyChange(ev) ==
    /\ S!AcceptEmptyChange(ev.uri)
    /\ LET ok ==
           /\ sEpoch' = ev.epoch
           /\ sBuffers'[ev.uri].version = ev.version
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepChange(ev) ==
    /\ S!AcceptChange(ev.uri, ev.content, ev.whole, ev.overBudget)
    /\ LET ok ==
           /\ sEpoch' = ev.epoch
           /\ sBuffers'[ev.uri].version = ev.version
           /\ sBuffers'[ev.uri].unavailable = ev.unavailable
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepClose(ev) ==
    /\ S!AcceptClose(ev.uri)
    /\ LET ok ==
           /\ sEpoch' = ev.epoch
           /\ sBuffers'[ev.uri].opened = FALSE
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepDiskModify(ev) ==
    /\ S!DiskModify(ev.uri, ev.content)
    /\ mismatch' = mismatch
    /\ pc' = pc + 1

StepEnqueue(ev) ==
    /\ S!EnqueueRequest(ev.method, ev.uri)
    /\ LET ok ==
           /\ nextReqID' = ev.id + 1
           /\ IF ev.accepted THEN responses'[ev.id].count = 0
              ELSE responses'[ev.id].count = 1 /\ responses'[ev.id].lastKind = "error" /\ responses'[ev.id].lastCode = ev.code
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepDispatch(ev) ==
    /\ S!DispatchLane(ev.lane)
    /\ LET ok ==
           /\ lanes'[ev.lane].running = ev.launched
           /\ IF ev.launched THEN lanes'[ev.lane].active.id = ev.id
              ELSE responses'[ev.id].count = 1 /\ responses'[ev.id].lastKind = "error" /\ responses'[ev.id].lastCode = ev.code
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepExecute(ev) ==
    /\ S!WorkerExecute(ev.lane)
    /\ LET ok ==
           /\ laneW'[ev.lane].failed = ev.failed
           /\ laneW'[ev.lane].failCode = ev.failCode
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepFinish(ev) ==
    /\ LET wasCanceled == lanes[ev.lane].canceled IN
       /\ S!FinishLane(ev.lane)
       /\ LET ok ==
              /\ sEpoch' = ev.epoch
              /\ wasCanceled = ev.abortedBeforeFinish
              /\ responses'[ev.id].count = 1
              /\ responses'[ev.id].lastKind = ev.kind
              /\ responses'[ev.id].lastCode = ev.code
          IN mismatch' = (mismatch \/ ~ok)
       /\ pc' = pc + 1

StepCancel(ev) ==
    /\ S!CancelActiveRequest(ev.lane)
    /\ LET ok ==
           /\ responses'[ev.id].count = 1
           /\ responses'[ev.id].lastKind = "error"
           /\ responses'[ev.id].lastCode = ev.code
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

StepShutdown(ev) ==
    /\ S!AcceptShutdown
    /\ LET ok == sShutdown' = TRUE /\ sEpoch' = ev.epoch
       IN mismatch' = (mismatch \/ ~ok)
    /\ pc' = pc + 1

Step ==
    /\ pc <= Len(Trace)
    /\ LET ev == Trace[pc] IN
       CASE ev.op = "init"        -> StepInit(ev)
         [] ev.op = "open"        -> StepOpen(ev)
         [] ev.op = "emptyChange" -> StepEmptyChange(ev)
         [] ev.op = "change"      -> StepChange(ev)
         [] ev.op = "close"       -> StepClose(ev)
         [] ev.op = "diskModify"  -> StepDiskModify(ev)
         [] ev.op = "enqueue"     -> StepEnqueue(ev)
         [] ev.op = "dispatch"    -> StepDispatch(ev)
         [] ev.op = "execute"     -> StepExecute(ev)
         [] ev.op = "finish"      -> StepFinish(ev)
         [] ev.op = "cancel"      -> StepCancel(ev)
         [] ev.op = "shutdown"    -> StepShutdown(ev)
         [] OTHER                 -> /\ mismatch' = TRUE
                                     /\ pc' = pc + 1
                                     /\ UNCHANGED modelVars

Done == pc > Len(Trace) /\ UNCHANGED vars

Next == Step \/ Done

Spec == Init /\ [][Next]_vars

Inv_TraceConforms == ~mismatch

Inv_ModelSafety ==
    /\ S!Inv_SingleResponsePerRequest
    /\ S!Inv_DiagnosticVersionMonotonic
    /\ S!Inv_ClosedBufferHasNoPendingActions
    /\ S!Inv_NoStaleDeliveredResult

=============================================================================
