------------------------ MODULE MC_Phase1_CatalogSym -------------------------
(***************************************************************************)
(* Multi-URI, multi-worker check of LSPCatalog focusing on cross-file      *)
(* workspaceSymbols paging, addFile/removeQueryFile queryEpoch fencing,    *)
(* non-matching -> matching file transitions, and >= 2 scan passes.        *)
(***************************************************************************)
EXTENDS LSPCatalog, TLC

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_TargetID == "t1"
MC_MaxEpoch == 1
MC_MaxStamp == 1
MC_MaxSerial == 1

Sym == Permutations(Workers)

StateConstraint ==
    /\ docs.serial <= MC_MaxSerial
    /\ idx.nextTicket <= 1
    /\ wq.nextExec <= 1
    /\ nextAlloc <= 4
    /\ root.mem.pass <= 2
    /\ queryEpoch <= 4
=============================================================================
