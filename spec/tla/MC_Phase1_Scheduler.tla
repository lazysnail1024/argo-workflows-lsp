------------------------- MODULE MC_Phase1_Scheduler -------------------------
EXTENDS LSPScheduler

MC_URIs == {"u1", "u2"}
MC_Contents == {1, 2}
MC_MaxEpoch == 2
MC_MaxReqID == 2
MC_MaxLaneQueue == 1
MC_MaxActions == 1

StateConstraint ==
    /\ nextRev <= 4
    /\ nextActID <= 2
=============================================================================
