------------------------ MODULE MC_Phase1_CatalogSym -------------------------
(***************************************************************************)
(* Multi-URI, multi-worker check of LSPCatalog focusing on cross-file      *)
(* workspaceSymbols paging across 2 indexed files (wq.nextExec <= 2,       *)
(* idx.nextTicket <= 4 allowing 2 open-invalidate + 2 worker-commit        *)
(* tickets, MaxSerial = 3), addFile/removeQueryFile queryEpoch fencing,    *)
(* and non-matching -> matching file transitions.                          *)
(* (Multi-pass discovery is verified separately in MC_Phase1_Catalog.)     *)
(***************************************************************************)
EXTENDS LSPCatalog, TLC

MC_Contents == {1, 2}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 2
MC_MaxSerial == 3

Sym == { f @@ g : f \in Permutations(Workers), g \in Permutations(URIs) }

\* Focused transition relation exercising 2-worker / 2-URI concurrency,
\* indexing both files (u1 and u2) into queryFiles, non-matching (1) ->
\* matching (2) transitions, open/change/close/watcherDelete queryEpoch
\* fencing, and cross-file workspaceSymbols paging.
SymNext ==
    \/ \E u \in URIs : diskPresent[u] /\ DiskToggleDelete(u)
    \/ \E u \in URIs, c \in Contents : CoordOpenBuffer(u, c)
    \/ \E u \in URIs, c \in Contents : CoordChangeBuffer(u, c)
    \/ \E u \in URIs : ~files[u].invalidated /\ CoordCloseBuffer(u)
    \/ \E u \in URIs : files[u].present /\ CoordWatcherDelete(u)
    \/ \E w \in Workers, u \in URIs : WorkerPop(w, u)
    \/ \E w \in Workers : WorkerSetTarget(w)
    \/ \E w \in Workers : WorkerReadStart(w)
    \/ \E w \in Workers : WorkerReadWaitWake(w)
    \/ \E w \in Workers : WorkerDiskIO(w)
    \/ \E w \in Workers : WorkerReadPublish(w)
    \/ \E w \in Workers : WorkerIndexBegin(w)
    \/ \E w \in Workers : WorkerCommit(w)
    \/ \E w \in Workers : WorkerFail(w)
    \/ \E w \in Workers : WorkerComplete(w)
    \/ (Len(queryFiles) >= 1 /\ SymQueryStart)
    \/ SymQueryPage
    \/ SymQueryFinish

SymSpec == Init /\ [][SymNext]_vars

StateConstraint ==
    /\ docs.serial <= MC_MaxSerial
    /\ idx.nextTicket <= 4
    /\ wq.nextExec <= 2
    /\ nextAlloc <= 4
    /\ queryEpoch <= 9
=============================================================================
