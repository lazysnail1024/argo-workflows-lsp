----------------------- MODULE ToolkitTypesAndSource -----------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit/source and edit      *)
(* Derived directly from contracts/toolkit-design-8.md (source & edit).    *)
(* Models immutable Snapshots, sequential source.Apply, and atomic         *)
(* original-coordinate edit.Apply with overlap & ExpectedText rejection.   *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

(* Abstract text is a finite sequence of characters/tokens indexed 1..Len(t) *)
(* Spans use Go 0-based half-open intervals [start, end) with 0 <= start <= end <= Len(t). *)

SliceText(txt, start, end) ==
    IF start < 0 \/ end < start \/ end > Len(txt) THEN <<>>
    ELSE SubSeq(txt, start + 1, end)

SpliceText(txt, start, end, repl) ==
    LET prefix == IF start = 0 THEN <<>> ELSE SubSeq(txt, 1, start)
        suffix == IF end = Len(txt) THEN <<>> ELSE SubSeq(txt, end + 1, Len(txt))
    IN prefix \o repl \o suffix

(* Check single replacement precondition against base snapshot text *)
ValidReplacement(txt, r) ==
    /\ r.start >= 0
    /\ r.end >= r.start
    /\ r.end <= Len(txt)
    /\ SliceText(txt, r.start, r.end) = r.expected

(* Pairwise non-overlap rule from contracts/toolkit-design-8.md lines 233-235: *)
(*   - Overlapping replacements rejected                                       *)
(*   - Insertion strictly inside a replacement rejected                        *)
(*   - Multiple insertions at one offset rejected                              *)
(*   - Adjacent replacements and single insertion at a boundary ARE allowed    *)
ReplacementsConflict(a, b) ==
    LET aIns == (a.start = a.end)
        bIns == (b.start = b.end)
    IN \/ (aIns /\ bIns /\ a.start = b.start)
       \/ (aIns /\ ~bIns /\ a.start > b.start /\ a.start < b.end)
       \/ (bIns /\ ~aIns /\ b.start > a.start /\ b.start < a.end)
       \/ (~aIns /\ ~bIns /\ a.start < b.end /\ b.start < a.end)

(* Reverse-order application over a sequence of up to 2 valid non-overlapping replacements *)
ApplyTwoReverse(txt, r1, r2) ==
    IF r1.start > r2.start \/ (r1.start = r2.start /\ r1.end > r2.end) THEN
        SpliceText(SpliceText(txt, r1.start, r1.end, r1.newText), r2.start, r2.end, r2.newText)
    ELSE
        SpliceText(SpliceText(txt, r2.start, r2.end, r2.newText), r1.start, r1.end, r1.newText)

(* edit.Apply(base, nextRev, plan) for plans with 0, 1, or 2 replacements *)
EditApply(base, nextRev, plan) ==
    IF plan.baseRev # base.rev \/ nextRev <= base.rev THEN
        [ok |-> FALSE, snap |-> base]
    ELSE IF \E i \in 1..Len(plan.repls) : ~ValidReplacement(base.text, plan.repls[i]) THEN
        [ok |-> FALSE, snap |-> base]
    ELSE IF \E i, j \in 1..Len(plan.repls) : i < j /\ ReplacementsConflict(plan.repls[i], plan.repls[j]) THEN
        [ok |-> FALSE, snap |-> base]
    ELSE IF Len(plan.repls) = 0 THEN
        [ok |-> TRUE, snap |-> [rev |-> nextRev, text |-> base.text]]
    ELSE IF Len(plan.repls) = 1 THEN
        LET r == plan.repls[1]
        IN [ok |-> TRUE, snap |-> [rev |-> nextRev, text |-> SpliceText(base.text, r.start, r.end, r.newText)]]
    ELSE
        [ok |-> TRUE, snap |-> [rev |-> nextRev, text |-> ApplyTwoReverse(base.text, plan.repls[1], plan.repls[2])]]

=============================================================================
