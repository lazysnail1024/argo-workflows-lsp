----------------------- MODULE MC_Phase1_CatalogLiveness -----------------------
(***************************************************************************)
(* Non-symmetry, constraint-free liveness & progress check for LSPCatalog: *)
(* verifies that under weak fairness of worker, discovery, and paged       *)
(* query steps, every active worker drains back to Idle, every discovery   *)
(* scan completes, and every paged workspaceSymbols query terminates.      *)
(***************************************************************************)
EXTENDS LSPCatalog

MC_URIs == {"u1", "u2"}
MC_Workers == {"w1"}
MC_Contents == {1}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 1
MC_MaxSerial == 4

(* Finite bounded external arrivals without CONSTRAINT so TLC verifies     *)
(* temporal properties cleanly with zero warnings; workers retain ample    *)
(* docs.serial headroom (MaxSerial = 4) to finish up to 2 pops + deletes.  *)
BoundedNext ==
    \/ (docs.serial < 1 /\ nextAlloc < 4 /\ \E u \in URIs, c \in Contents : CoordOpenBuffer(u, c))
    \/ (docs.serial < 1 /\ \E u \in URIs : CoordCloseBuffer(u))
    \/ (\E u \in URIs : diskPresent[u] /\ DiskToggleDelete(u))
    \/ (\E u \in URIs : CoordWatcherDelete(u))
    \/ (root.mem.pass < 1 /\ DiscoverStartPass)
    \/ (\E u \in URIs : DiscoverObserveFile(u))
    \/ DiscoverEndScan
    \/ DiscoverFinishPass
    \/ (wq.nextExec < 2 /\ \E w \in Workers, u \in URIs : WorkerPop(w, u))
    \/ (\E w \in Workers : WorkerStep(w))
    \/ (queryEpoch <= 6 /\ SymQueryStart)
    \/ SymQueryStep
    \/ (discState.pc = "Idle" /\ symQ.pc = "Idle" /\ (\A w \in Workers : wState[w].pc = "Idle") /\ UNCHANGED vars)

LivenessSpec ==
    /\ Init
    /\ [][BoundedNext]_vars
    /\ \A w \in Workers : WF_vars(WorkerStep(w))
    /\ WF_vars(DiscoverStep)
    /\ WF_vars(SymQueryStep)
=============================================================================
