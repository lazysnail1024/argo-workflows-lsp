-------------------------- MODULE MC_Phase1_Catalog --------------------------
(***************************************************************************)
(* Multi-URI, multi-worker concurrency check of LSPCatalog:                *)
(* 2 URIs + 2 Workers (symmetry-reduced over Workers), >= 2 discovery scan *)
(* passes (root.mem.pass <= 2), open/change/close, watcher modify/delete,  *)
(* retired-worker recreate, and deadlock checking enabled.                 *)
(***************************************************************************)
EXTENDS LSPCatalog, TLC

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 1
MC_MaxSerial == 2

Sym == Permutations(Workers)

StateConstraint ==
    /\ docs.serial <= MC_MaxSerial
    /\ idx.nextTicket <= 2
    /\ wq.nextExec <= 2
    /\ nextAlloc <= 4
    /\ root.mem.pass <= 2
    /\ queryEpoch <= 3
    /\ symQ.pc = "Idle"
=============================================================================
