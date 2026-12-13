------------------------- MODULE MC_Phase1_Scheduler -------------------------
EXTENDS LSPScheduler

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_MaxEpoch == 3
MC_MaxReqID == 2
MC_MaxLaneQueue == 1
MC_MaxActions == 1

InitLastDiag == [u \in MC_URIs |-> InitDiag]

\* Start with u1 open and u2 closed; MaxEpoch = 3 gives 2 full mutation epochs
\* (open u2 + edit/over-budget/close, or edit/emptyChange/unavailable/recover u1,
\* plus config flip + CatalogBecomeReady).
MC_Init ==
    /\ Init
    /\ sBuffers["u2"] = EmptyBuf

\* Keep full LSPScheduler transition semantics while pruning redundant
\* shutdown-after-enqueue and empty-sActions resolve duplicates.
MC_Next ==
    \/ \E u \in URIs, c \in Contents, ob \in BOOLEAN : (~ob \/ c = 1) /\ AcceptOpen(u, c, ob)
    \/ \E u \in URIs : AcceptEmptyChange(u)
    \/ \E u \in URIs, c \in Contents, wh \in BOOLEAN, ob \in BOOLEAN :
           ((ob \/ (~wh /\ sBuffers[u].unavailable)) => c = 1) /\ AcceptChange(u, c, wh, ob)
    \/ \E u \in URIs : AcceptClose(u)
    \/ \E u \in URIs, c \in Contents : DiskModify(u, c)
    \/ AcceptConfigChange
    \/ CatalogBecomeReady
    \/ AcceptShutdown
    \/ \E m \in Methods, u \in URIs :
           /\ (m = "codeActionResolve" => sActions # {})
           /\ (sShutdown => (u = "u1" /\ m = "hover"))
           /\ EnqueueRequest(m, u)
    \/ \E l \in {0, 1} : CancelActiveRequest(l)
    \/ \E l \in {0, 1} : DispatchLane(l)
    \/ \E l \in {0, 1} : WorkerExecute(l)
    \/ \E l \in {0, 1} : FinishLane(l)
    \/ LaunchBG
    \/ \E u \in URIs : BGEmitURI(u)
    \/ BGFinish
    \/ Done

MC_Spec == MC_Init /\ [][MC_Next]_vars

\* Separate BG diagnostic publication exploration (nextReqID = 1) from
\* dual-lane request exploration (~bgRun /\ lastDiag = InitLastDiag) since
\* BG publication and request lanes share only coordinator epoch/buffers/rootReady,
\* all of which mutate freely up to MC_MaxEpoch = 3 in both slices.
StateConstraint ==
    /\ nextRev <= 4
    /\ nextActID <= 2
    /\ rootEpoch <= 2
    /\ (nextReqID = 1 \/ (~bgRun /\ lastDiag = InitLastDiag))
=============================================================================
