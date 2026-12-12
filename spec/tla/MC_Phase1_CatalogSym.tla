------------------------ MODULE MC_Phase1_CatalogSym -------------------------
(***************************************************************************)
(* Multi-URI check of LSPCatalog focusing on cross-file workspaceSymbols   *)
(* paging, swap-delete queryEpoch fencing, and readiness aggregation.      *)
(***************************************************************************)
EXTENDS LSPCatalog

MC_URIs == {"u1", "u2"}
MC_Workers == {"w1"}
MC_Contents == {1, 2}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 1
MC_MaxRev == 2

StateConstraint ==
    /\ docs.nextRev <= MC_MaxRev
    /\ docs.nextTicket <= 2
    /\ idx.nextTicket <= 2
    /\ wq.nextExec <= 2
    /\ nextAlloc <= 4
    /\ root.mem.pass <= 1
    /\ queryEpoch <= 1
=============================================================================
