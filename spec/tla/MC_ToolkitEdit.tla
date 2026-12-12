--------------------------- MODULE MC_ToolkitEdit ---------------------------
(***************************************************************************)
(* Standalone model check for Layer 0 edit.Apply contract invariants:      *)
(* atomic rejection on bad BaseRevision/ExpectedText/overlaps, exact       *)
(* preservation of untouched bytes, exact placement of replacement bytes,  *)
(* and support for 0, 1, 2, and 3 non-overlapping replacements.            *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences, ToolkitTypesAndSource

VARIABLES prevSnap, snap, lastOK, lastPlan, applied

vars == <<prevSnap, snap, lastOK, lastPlan, applied>>

InitText == <<"a", "b", "c">>

Init ==
    /\ prevSnap = [rev |-> 1, text |-> InitText]
    /\ snap = [rev |-> 1, text |-> InitText]
    /\ lastOK = TRUE
    /\ lastPlan = [baseRev |-> 1, repls |-> <<>>]
    /\ applied = FALSE

ReplSpace ==
    [start: 0..3, end: 0..3, expected: {<<>>, <<"a">>, <<"b">>, <<"c">>}, newText: {<<"x">>, <<"y", "z">>}]

SingleReplSpace ==
    [start: 0..3, end: 0..3, expected: {<<>>, <<"a">>, <<"b">>, <<"c">>}, newText: {<<"x">>}]

TryEmptyEdit(baseRev, nextRev) ==
    /\ snap.rev < 2
    /\ LET plan == [baseRev |-> baseRev, repls |-> <<>>]
           res == EditApply(snap, nextRev, plan)
       IN /\ prevSnap' = snap
          /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan
          /\ applied' = TRUE

TrySingleEdit(r, baseRev, nextRev) ==
    /\ snap.rev < 2
    /\ LET plan == [baseRev |-> baseRev, repls |-> <<r>>]
           res == EditApply(snap, nextRev, plan)
       IN /\ prevSnap' = snap
          /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan
          /\ applied' = TRUE

TryDoubleEdit(r1, r2) ==
    /\ snap.rev < 2
    /\ ValidReplacement(snap.text, r1)
    /\ ValidReplacement(snap.text, r2)
    /\ LET plan == [baseRev |-> snap.rev, repls |-> <<r1, r2>>]
           res == EditApply(snap, snap.rev + 1, plan)
       IN /\ prevSnap' = snap
          /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan
          /\ applied' = TRUE

TryTripleEdit(r1, r2, r3) ==
    /\ snap.rev < 2
    /\ ValidReplacement(snap.text, r1)
    /\ ValidReplacement(snap.text, r2)
    /\ ValidReplacement(snap.text, r3)
    /\ LET plan == [baseRev |-> snap.rev, repls |-> <<r1, r2, r3>>]
           res == EditApply(snap, snap.rev + 1, plan)
       IN /\ prevSnap' = snap
          /\ snap' = res.snap
          /\ lastOK' = res.ok
          /\ lastPlan' = plan
          /\ applied' = TRUE

(* Bounded 3-replacement subset covering adjacent replacements + boundary insertions *)
TripleRepls == {
    [start |-> 0, end |-> 0, expected |-> <<>>, newText |-> <<"x">>],
    [start |-> 0, end |-> 1, expected |-> <<"a">>, newText |-> <<"y", "z">>],
    [start |-> 1, end |-> 2, expected |-> <<"b">>, newText |-> <<"x">>],
    [start |-> 2, end |-> 3, expected |-> <<"c">>, newText |-> <<"y", "z">>],
    [start |-> 3, end |-> 3, expected |-> <<>>, newText |-> <<"x">>]
}

Next ==
    \/ \E br \in 1..2, nr \in 1..2 : TryEmptyEdit(br, nr)
    \/ \E r \in ReplSpace, br \in 1..2, nr \in 1..2 :
         (r.start <= r.end /\ r.end <= Len(snap.text)) /\ TrySingleEdit(r, br, nr)
    \/ \E r1, r2 \in SingleReplSpace :
         (r1.start <= r1.end /\ r2.start <= r2.end /\ r1.end <= Len(snap.text) /\ r2.end <= Len(snap.text)) /\ TryDoubleEdit(r1, r2)
    \/ \E r1, r2, r3 \in TripleRepls : TryTripleEdit(r1, r2, r3)
    \/ (snap.rev >= 2 /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars

(* Sum of net length deltas for a finite set of indices into repls *)
RECURSIVE SumDelta(_, _)
SumDelta(repls, idxs) ==
    IF idxs = {} THEN 0
    ELSE LET i == CHOOSE x \in idxs : TRUE
             r == repls[i]
         IN (Len(r.newText) - (r.end - r.start)) + SumDelta(repls, idxs \ {i})

(* True iff 0-based byte offset off in origTxt is untouched by repls *)
Untouched(repls, off) ==
    \A k \in 1..Len(repls) : ~(repls[k].start <= off /\ off < repls[k].end)

(* Invariant:                                                               *)
(*   1. Failed apply leaves snapshot byte-for-byte and revision identical.  *)
(*   2. Successful apply bumps revision, had zero conflicting pairs,        *)
(*      produces exact expected length, preserves every untouched original  *)
(*      byte at its exact shifted offset, and places every replacement      *)
(*      newText at its exact shifted offset.                                *)
Inv_AtomicAndNonOverlapping ==
    /\ snap.rev >= 1
    /\ (~lastOK) => (snap = prevSnap)
    /\ (applied /\ lastOK) =>
        LET repls == lastPlan.repls
            orig == prevSnap.text
            allIdxs == 1..Len(repls)
        IN /\ snap.rev > prevSnap.rev
           /\ \A i, j \in allIdxs : i < j => ~ReplacementsConflict(repls[i], repls[j])
           /\ Len(snap.text) = Len(orig) + SumDelta(repls, allIdxs)
           /\ \A off \in 0..(Len(orig) - 1) :
                Untouched(repls, off) =>
                    LET before == {k \in allIdxs : repls[k].end <= off}
                        shifted == off + SumDelta(repls, before)
                    IN snap.text[shifted + 1] = orig[off + 1]
           /\ \A k \in allIdxs :
                LET r == repls[k]
                    beforeK == {j \in allIdxs : j # k /\ repls[j].end <= r.start}
                    shiftedStart == r.start + SumDelta(repls, beforeK)
                IN SliceText(snap.text, shiftedStart, shiftedStart + Len(r.newText)) = r.newText
=============================================================================
