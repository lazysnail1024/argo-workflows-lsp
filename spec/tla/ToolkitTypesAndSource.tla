----------------------- MODULE ToolkitTypesAndSource -----------------------
(***************************************************************************)
(* Layer 0 contract specification for k8s-crd-toolkit/source and edit      *)
(* Derived directly from contracts/toolkit-design-8.md (source & edit).    *)
(* Models immutable Snapshots and atomic original-coordinate edit.Apply    *)
(* over arbitrary-length replacement sequences with overlap & ExpectedText *)
(* rejection.                                                              *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences

(* Abstract text is a finite sequence of characters/tokens indexed 1..Len(t). *)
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

(* Pairwise non-overlap rule from contracts/toolkit-design-8.md:           *)
(*   - Overlapping replacements rejected                                   *)
(*   - Insertion strictly inside a replacement rejected                    *)
(*   - Multiple insertions at one offset rejected                          *)
(*   - Adjacent replacements and single insertion at a boundary allowed    *)
ReplacementsConflict(a, b) ==
    LET aIns == (a.start = a.end)
        bIns == (b.start = b.end)
    IN \/ (aIns /\ bIns /\ a.start = b.start)
       \/ (aIns /\ ~bIns /\ a.start > b.start /\ a.start < b.end)
       \/ (bIns /\ ~aIns /\ b.start > a.start /\ b.start < a.end)
       \/ (~aIns /\ ~bIns /\ a.start < b.end /\ b.start < a.end)

ReplBefore(a, b) ==
    a.start < b.start \/ (a.start = b.start /\ a.end < b.end)

(* Remove element at 1-based index idx from sequence s *)
RemoveAt(s, idx) ==
    LET left == IF idx <= 1 THEN <<>> ELSE SubSeq(s, 1, idx - 1)
        right == IF idx >= Len(s) THEN <<>> ELSE SubSeq(s, idx + 1, Len(s))
    IN left \o right

(* Index of replacement with greatest (start, end) in non-empty sequence s *)
RECURSIVE MaxReplIndex(_, _, _)
MaxReplIndex(s, i, best) ==
    IF i > Len(s) THEN best
    ELSE LET nextBest == IF ReplBefore(s[best], s[i]) THEN i ELSE best
         IN MaxReplIndex(s, i + 1, nextBest)

(* Reverse-order application over an arbitrary-length sequence of valid    *)
(* non-overlapping replacements (never drops >= 3 replacements).           *)
RECURSIVE ApplyAllReverse(_, _)
ApplyAllReverse(txt, repls) ==
    IF Len(repls) = 0 THEN txt
    ELSE LET idx == MaxReplIndex(repls, 2, 1)
             r == repls[idx]
             nextTxt == SpliceText(txt, r.start, r.end, r.newText)
         IN ApplyAllReverse(nextTxt, RemoveAt(repls, idx))

(* edit.Apply(base, nextRev, plan) for arbitrary-length plans *)
EditApply(base, nextRev, plan) ==
    IF plan.baseRev # base.rev \/ nextRev <= base.rev THEN
        [ok |-> FALSE, snap |-> base]
    ELSE IF \E i \in 1..Len(plan.repls) : ~ValidReplacement(base.text, plan.repls[i]) THEN
        [ok |-> FALSE, snap |-> base]
    ELSE IF \E i, j \in 1..Len(plan.repls) : i < j /\ ReplacementsConflict(plan.repls[i], plan.repls[j]) THEN
        [ok |-> FALSE, snap |-> base]
    ELSE
        [ok |-> TRUE, snap |-> [rev |-> nextRev, text |-> ApplyAllReverse(base.text, plan.repls)]]

=============================================================================
