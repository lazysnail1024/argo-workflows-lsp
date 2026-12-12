-------------------------- MODULE MC_Phase1_Catalog --------------------------
(***************************************************************************)
(* Exhaustive concurrency check of LSPCatalog: 2 workers, discovery pass,  *)
(* open/change/close, watcher modify/delete, and retired-worker recreate.  *)
(***************************************************************************)
EXTENDS LSPCatalog, TLC

MC_URIs == {"u1"}
MC_Contents == {1, 2}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 2
MC_MaxRev == 2

Sym == Permutations(Workers)

StateConstraint ==
    /\ docs.nextRev <= MC_MaxRev
    /\ docs.nextTicket <= 2
    /\ idx.nextTicket <= 3
    /\ wq.nextExec <= 2
    /\ nextAlloc <= 5
    /\ root.mem.pass <= 1
    /\ queryEpoch <= 2
=============================================================================
