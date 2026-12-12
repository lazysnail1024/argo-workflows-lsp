------------------------ MODULE MC_Phase2_FactStore ------------------------
EXTENDS AnalysisFactStore

MC_URIs == {"u1", "u2"}
MC_Versions == {"v1", "v2"}
MC_Texts == {1, 2}
MC_MaxFactText == 3
MC_MaxFactNodes == 3
MC_MaxInvBytes == 2
MC_MaxExpNodes == 2

StateConstraint ==
    /\ Cardinality(invViews) <= 2
    /\ Cardinality(wViews) <= 1
    /\ Cardinality(invProjs) <= 2
    /\ Cardinality(wProjs) <= 1
    /\ Cardinality(expAdmitted) <= 2
    /\ Cardinality(pendingStore) <= 1
=============================================================================
