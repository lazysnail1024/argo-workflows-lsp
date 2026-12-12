----------------------- MODULE MC_Phase3_ArgoSemantics -----------------------
EXTENDS ArgoSemantics

MC_Nodes == {1, 2, 3}

(* Split independent dimensions via mode to avoid meaningless Cartesian *)
(* product between 2^9 DAG graphs and 23 versions * 12 args * 12 sups.  *)
=============================================================================
