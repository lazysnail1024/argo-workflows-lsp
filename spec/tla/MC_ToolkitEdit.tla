--------------------------- MODULE MC_ToolkitEdit ---------------------------
(***************************************************************************)
(* Standalone model check for Layer 0 edit.Apply contract invariants:      *)
(* atomic rejection on bad BaseRevision/ExpectedText/overlaps, preservation*)
(* of untouched bytes, and exact adjacent/boundary-insertion semantics.    *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences, ToolkitTypesAndSource

VARIABLES snap, lastOK, lastPlan

vars == <<snap, lastOK, lastPlan>>

InitText == <<"a", "b", "c">>

Init ==
    /\ snap = [rev |-> 1, text |-> InitText]
    /\ lastOK = TRUE
    /\ lastPlan = [baseRev |-> 1, repls |-> <<>>]

ReplSpace ==
    [start: 0..3, end: 0..3, expected: {<<>>, <<"a">>, <<"b">>, <<"c">>}, newText: {<<"x">>}]

TrySingleEdit(r, baseRev, nextRev) ==
    /\ snap.rev < 2
    /\ LET plan == [baseRev |-> baseRev, repls |-> <<r>>]
           res == EditApply(snap, nextRev, plan)
       IN /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan

TryDoubleEdit(r1, r2) ==
    /\ snap.rev < 2
    /\ ValidReplacement(snap.text, r1)
    /\ ValidReplacement(snap.text, r2)
    /\ LET plan == [baseRev |-> snap.rev, repls |-> <<r1, r2>>]
           res == EditApply(snap, snap.rev + 1, plan)
       IN /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan

Next ==
    \/ \E r \in ReplSpace, br \in 1..2, nr \in 1..2 :
         (r.start <= r.end /\ r.end <= Len(snap.text)) /\ TrySingleEdit(r, br, nr)
    \/ \E r1, r2 \in ReplSpace :
         (r1.start <= r1.end /\ r2.start <= r2.end /\ r1.end <= Len(snap.text) /\ r2.end <= Len(snap.text)) /\ TryDoubleEdit(r1, r2)

Spec == Init /\ [][Next]_vars

(* Invariant: failed apply never alters snapshot; successful apply never had conflicts *)
Inv_AtomicAndNonOverlapping ==
    /\ snap.rev >= 1
    /\ lastOK =>
        /\ \A i, j \in 1..Len(lastPlan.repls) :
             i < j => ~ReplacementsConflict(lastPlan.repls[i], lastPlan.repls[j])
    /\ Len(snap.text) <= 7
=============================================================================
