----------------------------- MODULE LSPCatalog -----------------------------
(***************************************************************************)
(* Layer 1 faithful specification of internal/lsp/catalog.go               *)
(* Models lock-step concurrent execution of:                               *)
(*   - Coordinator syncInputs / diskEvent (under c.mu)                     *)
(*   - Discover goroutine (refreshHeader, scan passes, finishPass sweep)   *)
(*   - Index worker pool (4 lock phases, coalesced disk reads, reuse/commit) *)
(*   - Paged workspaceSymbols reader (queryFiles, queryEpoch, validLocked) *)
(***************************************************************************)
EXTENDS Integers, FiniteSets, Sequences, ToolkitIndex, ToolkitWorkspace

CONSTANTS
    URIs,           \* Finite set of document URIs, e.g. {"u1", "u2"}
    Workers,        \* Finite set of background index workers, e.g. {"w1", "w2"}
    Contents,       \* Finite set of abstract content/hash IDs, e.g. {1, 2}
    TargetID,       \* Single scope target ID for bounded check, e.g. "t1"
    MaxEpoch,       \* Bound on root epoch increments
    MaxStamp,       \* Bound on per-file stamp increments
    MaxRev          \* Bound on Documents revision counter

VARIABLES
    \* External environment (disk + editor open buffers)
    diskPresent,    \* [URIs -> BOOLEAN]
    diskContent,    \* [URIs -> Contents]
    openBuf,        \* [URIs -> [opened: BOOLEAN, rev: Nat, content: Contents, blocked: BOOLEAN]]

    \* Layer 0 toolkit primitives owned by catalog
    docs,           \* ToolkitWorkspace!Documents
    idx,            \* ToolkitIndex!Index
    wq,             \* ToolkitWorkspace!WorkQueue

    \* Catalog internal state (protected by c.mu in Go)
    nextAlloc,      \* Monotonic pointer/channel allocation identity
    root,           \* catalogRoot state
    files,          \* [URIs -> catalogFile]
    reading,        \* [URIs -> Nat] (0 = nil, >0 = active read channel allocID)
    queryFiles,     \* Seq(URIs) (c.queryFiles swap-delete slice)
    queryEpoch,     \* Nat (c.queryEpoch)
    publications,   \* SUBSET URIs (c.publications)

    \* Concurrent goroutine local states (explicit lock-boundary PCs)
    wState,         \* [Workers -> worker local state]
    discState,      \* discover goroutine local state
    symQ            \* workspaceSymbols paged query local state

vars == <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
          root, files, reading, queryFiles, queryEpoch, publications,
          wState, discState, symQ>>

Targets == {TargetID}
Scopes == {TargetID, "r1#root"}
DocLimits == [entries |-> 8, fileBytes |-> 2, openBytes |-> 8]
MaxFiles == 8
MaxSymbols == 16
MaxOutstanding == 8

NoTarget == ""
NoURI == "NONE_URI"

NoReadiness == [active |-> FALSE, target |-> NoTarget, unready |-> FALSE, pending |-> FALSE]

EmptyFile == [
    present |-> FALSE,
    id |-> 0,
    target |-> NoTarget,
    seen |-> 0,
    stamp |-> 0,
    rev |-> 0,
    hash |-> 0,
    observedHash |-> 0,
    observed |-> FALSE,
    opened |-> FALSE,
    blocked |-> FALSE,
    invalidated |-> FALSE,
    problem |-> "",
    config |-> 0,
    symbols |-> 0,
    readiness |-> NoReadiness
]

IdleWorker == [
    pc |-> "Idle",
    uri |-> NoURI,
    job |-> [uri |-> NoURI, pri |-> NoPri, exec |-> 0],
    fID |-> 0,
    rID |-> 0,
    stamp |-> 0,
    epoch |-> 0,
    cfgID |-> 0,
    opened |-> FALSE,
    readChan |-> 0,
    readTicket |-> 0,
    diskOK |-> FALSE,
    diskVal |-> 0,
    snap |-> NoSnap,
    snapHash |-> 0,
    idxTicket |-> 0,
    reused |-> FALSE,
    summaryHash |-> 0,
    errKind |-> ""
]

IdleDisc == [
    pc |-> "Idle",
    rID |-> 0,
    epoch |-> 0,
    cfgID |-> 0,
    scanned |-> {}
]

IdleSymQ == [
    pc |-> "Idle",
    next |-> 1,
    end |-> 0,
    epoch |-> 0,
    matches |-> {},     \* Set of [uri, rootEpoch, stamp, hash, symbols]
    staleDelivery |-> FALSE
]

(***************************************************************************)
(* Exact Go helper mirrors from internal/lsp/catalog.go                    *)
(***************************************************************************)

(* catalog.go:105-107 scopeReadyLocked *)
ScopeReadyLocked(r, t) ==
    r.present /\ r.problem = "" /\ r.scanProblem = "" /\
    r.done /\ r.unknown = 0 /\ r.unready[t] = 0

(* catalog.go:109-111 stale *)
IsStale(r, fs, u, fID, rID, st, ep) ==
    (~fs[u].present) \/ (fs[u].id # fID) \/ (fs[u].stamp # st) \/
    (~r.present) \/ (r.id # rID) \/ (r.epoch # ep)

(* catalog.go:119-143 catalogReadiness.add(delta) *)
ApplyReadinessDelta(r, rd, delta) ==
    IF ~rd.active \/ ~r.present THEN r
    ELSE
        LET k == r.known + delta
            unk == IF rd.target = NoTarget THEN r.unknown + delta ELSE r.unknown
            pend == IF rd.pending THEN r.pending + delta ELSE r.pending
            mem == IF rd.target # NoTarget
                   THEN [r.members EXCEPT ![rd.target] = @ + delta]
                   ELSE r.members
            unr == IF rd.unready /\ rd.target # NoTarget
                   THEN [r.unready EXCEPT ![rd.target] = @ + delta]
                   ELSE r.unready
        IN [r EXCEPT !.known = k, !.unknown = unk, !.pending = pend, !.members = mem, !.unready = unr]

(* catalog.go:145-155 refreshReadiness *)
RefreshReadiness(r, fs, wqS, u) ==
    IF ~fs[u].present THEN [r |-> r, fs |-> fs]
    ELSE
        LET f == fs[u]
            pend == WQPending(wqS, u)
            unr == pend \/ f.blocked \/ f.problem # "" \/ f.invalidated
            nextRD == [active |-> r.present, target |-> f.target, unready |-> unr, pending |-> pend]
        IN IF nextRD = f.readiness THEN [r |-> r, fs |-> fs]
           ELSE
               LET r1 == ApplyReadinessDelta(r, f.readiness, -1)
                   r2 == ApplyReadinessDelta(r1, nextRD, 1)
                   fs1 == [fs EXCEPT ![u].readiness = nextRD]
               IN [r |-> r2, fs |-> fs1]

(* catalog.go:1472-1481 removeQueryFile (swap-delete bumps queryEpoch) *)
RemoveQueryFile(qf, qe, u) ==
    IF \E i \in 1..Len(qf) : qf[i] = u THEN
        LET idxPos == CHOOSE i \in 1..Len(qf) : qf[i] = u
            last == Len(qf)
            moved == qf[last]
            replaced == [i \in 1..(last - 1) |-> IF i = idxPos THEN moved ELSE qf[i]]
        IN [qf |-> replaced, qe |-> qe + 1]
    ELSE [qf |-> qf, qe |-> qe]

(* catalog.go:346-354 invalidate *)
CatalogInvalidate(r, fs, idxS, u) ==
    LET f == fs[u]
        sc == IF f.target # NoTarget THEN f.target ELSE "r1#root"
        res == IndexBegin(idxS, u, sc, f.rev, MaxFiles)
    IN IF res.ok THEN
        [idx |-> res.index, fs |-> [fs EXCEPT ![u].invalidated = TRUE]]
       ELSE
        LET rem == IndexRemove(idxS, u)
        IN [idx |-> rem.index, fs |-> [fs EXCEPT ![u].invalidated = TRUE, ![u].problem = res.err]]

(* catalog.go:322-344 mark *)
CatalogMark(r, fs, idxS, wqS, u, pri, inv) ==
    IF ~fs[u].present THEN [r |-> r, fs |-> fs, idx |-> idxS, wq |-> wqS]
    ELSE IF fs[u].blocked THEN
        LET rr == RefreshReadiness(r, fs, wqS, u)
        IN [r |-> rr.r, fs |-> rr.fs, idx |-> idxS, wq |-> wqS]
    ELSE
        LET f0 == fs[u]
            step1 == IF inv THEN
                        LET f1 == [f0 EXCEPT !.stamp = f0.stamp + 1, !.observed = FALSE]
                            invRes == CatalogInvalidate(r, [fs EXCEPT ![u] = f1], idxS, u)
                            r1 == [r EXCEPT !.complete = FALSE, !.reported = FALSE]
                        IN [r |-> r1, fs |-> invRes.fs, idx |-> invRes.idx]
                     ELSE [r |-> r, fs |-> fs, idx |-> idxS]
            jobPri == IF step1.fs[u].opened THEN PriCurrent ELSE pri
            putRes == IF step1.r.present /\ step1.r.problem = ""
                      THEN WQPut(wqS, u, jobPri, MaxOutstanding)
                      ELSE [ok |-> TRUE, err |-> "", wq |-> wqS]
            fs2 == IF ~putRes.ok
                   THEN [step1.fs EXCEPT ![u].problem = putRes.err]
                   ELSE step1.fs
            rr == RefreshReadiness(step1.r, fs2, putRes.wq, u)
        IN [r |-> rr.r, fs |-> rr.fs, idx |-> step1.idx, wq |-> putRes.wq]

(* catalog.go:366-381 remove *)
CatalogRemove(r, fs, docsS, idxS, wqS, readS, qf, qe, pubs, u) ==
    LET docs1 == DocsInvalidate(docsS, u)
        read1 == [readS EXCEPT ![u] = 0]
        wq1 == WQRemove(wqS, u)
        remIdx == IndexRemove(idxS, u)
        pubs1 == pubs \cup {x \in remIdx.change.affected : fs[x].present /\ fs[x].opened}
    IN IF ~fs[u].present THEN
        [r |-> r, fs |-> fs, docs |-> docs1, idx |-> remIdx.index, wq |-> wq1,
         reading |-> read1, qf |-> qf, qe |-> qe, pubs |-> pubs1]
       ELSE
        LET r1 == ApplyReadinessDelta(r, fs[u].readiness, -1)
            rq == RemoveQueryFile(qf, qe, u)
            fs1 == [fs EXCEPT ![u] = EmptyFile]
        IN [r |-> r1, fs |-> fs1, docs |-> docs1, idx |-> remIdx.index, wq |-> wq1,
            reading |-> read1, qf |-> rq.qf, qe |-> rq.qe, pubs |-> pubs1]

(* catalog.go:710-729 observeSnapshotHash *)
ObserveSnapshotHash(r, fs, idxS, wqS, u, hash) ==
    IF ~fs[u].present THEN
        [r |-> r, fs |-> fs, idx |-> idxS, stamp |-> 0, hash |-> hash, changed |-> FALSE, repaired |-> FALSE]
    ELSE
        LET f == fs[u]
            prevHash == IF f.observed THEN f.observedHash ELSE f.hash
            changed == (prevHash # hash) /\ (f.observed \/ ~f.invalidated)
            step1 == IF changed THEN
                        LET f1 == [f EXCEPT !.stamp = f.stamp + 1]
                            invRes == CatalogInvalidate(r, [fs EXCEPT ![u] = f1], idxS, u)
                            r1 == [r EXCEPT !.complete = FALSE, !.reported = FALSE]
                        IN [r |-> r1, fs |-> invRes.fs, idx |-> invRes.idx]
                     ELSE [r |-> r, fs |-> fs, idx |-> idxS]
            f2 == [step1.fs[u] EXCEPT !.observedHash = hash, !.observed = TRUE]
            fs2 == [step1.fs EXCEPT ![u] = f2]
            rr == RefreshReadiness(step1.r, fs2, wqS, u)
        IN [
            r |-> rr.r, fs |-> rr.fs, idx |-> step1.idx,
            stamp |-> f2.stamp, hash |-> hash,
            changed |-> changed, repaired |-> (changed \/ f.hash # hash)
        ]

(* catalog.go:1082-1100 validLocked for symbol proofs *)
ValidSymbolProof(r, fs, matches) ==
    \A m \in matches :
        /\ r.present
        /\ r.epoch = m.rootEpoch
        /\ fs[m.uri].present
        /\ (~fs[m.uri].invalidated => fs[m.uri].hash = m.hash)
        /\ fs[m.uri].stamp = m.stamp

(* Helper: build facts record from abstract content hash *)
MakeFacts(c) == [digest |-> c, symbols |-> {c}, refs |-> {}, deps |-> {}]

(***************************************************************************)
(* Initial State                                                           *)
(***************************************************************************)
Init ==
    /\ diskPresent = [u \in URIs |-> TRUE]
    /\ diskContent = [u \in URIs |-> 1]
    /\ openBuf = [u \in URIs |-> [opened |-> FALSE, rev |-> 0, content |-> 1, blocked |-> FALSE]]
    /\ docs = DocsInit(URIs)
    /\ idx = IndexInit(URIs, Scopes)
    /\ wq = WQInit(URIs)
    /\ nextAlloc = 2
    /\ root = [
        present |-> TRUE,
        id |-> 1,
        epoch |-> 1,
        inputEpoch |-> 1,
        scanEpoch |-> 0,
        identity |-> 1,
        problem |-> "",
        scanProblem |-> "",
        done |-> FALSE,
        complete |-> FALSE,
        reported |-> FALSE,
        mem |-> MemInit,
        scanPass |-> 0,
        known |-> 0,
        unknown |-> 0,
        pending |-> 0,
        members |-> [t \in Targets |-> 0],
        unready |-> [t \in Targets |-> 0]
       ]
    /\ files = [u \in URIs |-> EmptyFile]
    /\ reading = [u \in URIs |-> 0]
    /\ queryFiles = <<>>
    /\ queryEpoch = 0
    /\ publications = {}
    /\ wState = [w \in Workers |-> IdleWorker]
    /\ discState = IdleDisc
    /\ symQ = IdleSymQ

(***************************************************************************)
(* 1. External Environment & Coordinator Actions (syncInputs / diskEvent)  *)
(***************************************************************************)

DiskMutate(u, c) ==
    /\ diskPresent[u]
    /\ diskContent[u] # c
    /\ diskContent' = [diskContent EXCEPT ![u] = c]
    /\ UNCHANGED <<diskPresent, openBuf, docs, idx, wq, nextAlloc, root, files,
                   reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>

DiskToggleDelete(u) ==
    /\ diskPresent' = [diskPresent EXCEPT ![u] = ~diskPresent[u]]
    /\ UNCHANGED <<diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                   reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>

(* Coordinator textDocument/didOpen + syncInputs (catalog.go:265-287) *)
CoordOpenBuffer(u, c) ==
    /\ ~openBuf[u].opened
    /\ docs.nextRev < MaxRev
    /\ files[u].stamp < MaxStamp
    /\ LET oRes == DocsOpen(docs, u, c, 1, DocLimits) IN
       /\ oRes.ok
       /\ LET existed == files[u].present
              alloc1 == IF existed THEN nextAlloc ELSE nextAlloc + 1
              fBase == IF existed THEN files[u] ELSE [EmptyFile EXCEPT !.present = TRUE, !.id = nextAlloc]
              qf1 == IF existed THEN queryFiles ELSE Append(queryFiles, u)
              f1 == [fBase EXCEPT !.opened = TRUE, !.rev = oRes.snap.rev, !.blocked = FALSE, !.seen = MemObserve(root.mem)]
              fs1 == [files EXCEPT ![u] = f1]
              mRes == CatalogMark(root, fs1, idx, wq, u, PriCurrent, TRUE)
          IN /\ docs' = oRes.docs
             /\ openBuf' = [openBuf EXCEPT ![u] = [opened |-> TRUE, rev |-> oRes.snap.rev, content |-> c, blocked |-> FALSE]]
             /\ nextAlloc' = alloc1
             /\ queryFiles' = qf1
             /\ root' = mRes.r
             /\ files' = mRes.fs
             /\ idx' = mRes.idx
             /\ wq' = mRes.wq
             /\ UNCHANGED <<diskPresent, diskContent, reading, queryEpoch, publications, wState, discState, symQ>>

(* Coordinator textDocument/didChange + syncInputs (catalog.go:265-287) *)
CoordChangeBuffer(u, c) ==
    /\ openBuf[u].opened
    /\ openBuf[u].content # c
    /\ docs.nextRev < MaxRev
    /\ files[u].stamp < MaxStamp
    /\ LET chRes == DocsChange(docs, u, openBuf[u].rev, c, 1, DocLimits) IN
       /\ chRes.ok
       /\ LET f1 == [files[u] EXCEPT !.rev = chRes.snap.rev, !.seen = MemObserve(root.mem)]
              fs1 == [files EXCEPT ![u] = f1]
              mRes == CatalogMark(root, fs1, idx, wq, u, PriCurrent, TRUE)
          IN /\ docs' = chRes.docs
             /\ openBuf' = [openBuf EXCEPT ![u].rev = chRes.snap.rev, ![u].content = c]
             /\ root' = mRes.r
             /\ files' = mRes.fs
             /\ idx' = mRes.idx
             /\ wq' = mRes.wq
             /\ UNCHANGED <<diskPresent, diskContent, nextAlloc, reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>

(* Coordinator textDocument/didClose + syncInputs (catalog.go:259-262) *)
CoordCloseBuffer(u) ==
    /\ openBuf[u].opened
    /\ files[u].stamp < MaxStamp
    /\ LET clRes == DocsClose(docs, u)
           f1 == [files[u] EXCEPT !.opened = FALSE, !.blocked = FALSE, !.seen = MemObserve(root.mem)]
           fs1 == [files EXCEPT ![u] = f1]
           mRes == CatalogMark(root, fs1, idx, wq, u, PriRelated, TRUE)
       IN /\ docs' = clRes.docs
          /\ openBuf' = [openBuf EXCEPT ![u].opened = FALSE, ![u].rev = 0]
          /\ root' = mRes.r
          /\ files' = mRes.fs
          /\ idx' = mRes.idx
          /\ wq' = mRes.wq
          /\ UNCHANGED <<diskPresent, diskContent, nextAlloc, reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>

(* Coordinator workspace/didChangeWatchedFiles -> diskEvent (catalog.go:297-320) *)
CoordWatcherDelete(u) ==
    /\ ~DocsSnapshot(docs, u).present
    /\ ~diskPresent[u]
    /\ LET rem == CatalogRemove(root, files, docs, idx, wq, reading, queryFiles, queryEpoch, publications, u)
       IN /\ root' = rem.r
          /\ files' = rem.fs
          /\ docs' = rem.docs
          /\ idx' = rem.idx
          /\ wq' = rem.wq
          /\ reading' = rem.reading
          /\ queryFiles' = rem.qf
          /\ queryEpoch' = rem.qe
          /\ publications' = rem.pubs
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, nextAlloc, wState, discState, symQ>>

CoordWatcherModify(u) ==
    /\ ~DocsSnapshot(docs, u).present
    /\ diskPresent[u]
    /\ files[u].stamp < MaxStamp
    /\ LET existed == files[u].present
           alloc1 == IF existed THEN nextAlloc ELSE nextAlloc + 1
           fBase == IF existed THEN files[u] ELSE [EmptyFile EXCEPT !.present = TRUE, !.id = nextAlloc]
           qf1 == IF existed THEN queryFiles ELSE Append(queryFiles, u)
           f1 == [fBase EXCEPT !.seen = MemObserve(root.mem)]
           fs1 == [files EXCEPT ![u] = f1]
           docs1 == DocsInvalidate(docs, u)
           mRes == CatalogMark(root, fs1, idx, wq, u, PriRelated, TRUE)
       IN /\ docs' = docs1
          /\ nextAlloc' = alloc1
          /\ queryFiles' = qf1
          /\ root' = mRes.r
          /\ files' = mRes.fs
          /\ idx' = mRes.idx
          /\ wq' = mRes.wq
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, reading, queryEpoch, publications, wState, discState, symQ>>

(***************************************************************************)
(* 2. Discover Goroutine (catalog.go:1296-1470)                            *)
(***************************************************************************)

(* catalog.go:1316-1327 start new scan pass *)
DiscoverStartPass ==
    /\ discState.pc = "Idle"
    /\ root.present /\ root.problem = ""
    /\ root.scanEpoch # root.epoch
    /\ LET nextMem == MemStart(root.mem)
       IN /\ root' = [root EXCEPT
                !.scanEpoch = root.epoch,
                !.done = FALSE,
                !.complete = FALSE,
                !.reported = FALSE,
                !.scanProblem = "",
                !.mem = nextMem,
                !.scanPass = nextMem.pass
             ]
          /\ discState' = [pc |-> "Scanning", rID |-> root.id, epoch |-> root.epoch, cfgID |-> root.identity, scanned |-> {}]
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                         files, reading, queryFiles, queryEpoch, publications, wState, symQ>>

(* catalog.go:1388-1398 EXACT mirror of discoverRoot per-file admission! *)
(* Notice line 1394: if !f.opened && !obs && !c.queue.Pending(uri) { c.mark(...) } *)
DiscoverObserveFile(u) ==
    /\ discState.pc = "Scanning"
    /\ u \notin discState.scanned
    /\ diskPresent[u]
    /\ root.present /\ root.id = discState.rID /\ root.epoch = discState.epoch
    /\ LET existed == files[u].present
           alloc1 == IF existed THEN nextAlloc ELSE nextAlloc + 1
           fBase == IF existed THEN files[u] ELSE [EmptyFile EXCEPT !.present = TRUE, !.id = nextAlloc]
           qf1 == IF existed THEN queryFiles ELSE Append(queryFiles, u)
           r0 == IF ~existed THEN [root EXCEPT !.complete = FALSE] ELSE root
           obs == MemSeen(r0.mem, fBase.seen)
           f1 == [fBase EXCEPT !.seen = MemObserve(r0.mem)]
           fs1 == [files EXCEPT ![u] = f1]
           shouldMark == (~existed) \/ ((~f1.opened) /\ (~obs) /\ (~WQPending(wq, u)))
           mRes == IF shouldMark
                   THEN CatalogMark(r0, fs1, idx, wq, u, PriBackground, FALSE)
                   ELSE LET rr == RefreshReadiness(r0, fs1, wq, u)
                        IN [r |-> rr.r, fs |-> rr.fs, idx |-> idx, wq |-> wq]
       IN /\ nextAlloc' = alloc1
          /\ queryFiles' = qf1
          /\ root' = mRes.r
          /\ files' = mRes.fs
          /\ idx' = mRes.idx
          /\ wq' = mRes.wq
          /\ discState' = [discState EXCEPT !.scanned = @ \cup {u}]
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, reading, queryEpoch, publications, wState, symQ>>

(* catalog.go:1405-1411 finish scanning batch -> mark done *)
DiscoverEndScan ==
    /\ discState.pc = "Scanning"
    /\ \A u \in URIs : diskPresent[u] => u \in discState.scanned
    /\ root.present /\ root.id = discState.rID /\ root.epoch = discState.epoch
    /\ root' = [root EXCEPT !.done = TRUE]
    /\ discState' = IdleDisc
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                   files, reading, queryFiles, queryEpoch, publications, wState, symQ>>

(* catalog.go:1415-1470 finishPass (sweeps missing non-open files) *)
DiscoverFinishPass ==
    /\ root.present
    /\ root.scanEpoch = root.epoch
    /\ root.done
    /\ ~root.reported
    /\ root.pending = 0
    /\ LET mem1 == MemFinish(root.mem, root.scanPass, root.problem = "" /\ root.scanProblem = "")
           missing == {u \in URIs : files[u].present /\ ~files[u].opened /\ MemMissing(mem1, root.scanPass, files[u].seen)}
           remaining == {u \in URIs : files[u].present /\ u \notin missing}
           anyPending == \E u \in remaining : WQPending(wq, u)
       IN IF anyPending THEN
              /\ root' = [root EXCEPT !.mem = mem1]
              /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                             files, reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>
          ELSE
              (* Remove missing files one by one or compute aggregate removal *)
              IF missing # {} THEN
                  LET u == CHOOSE x \in missing : TRUE
                      rem == CatalogRemove([root EXCEPT !.mem = mem1], files, docs, idx, wq, reading, queryFiles, queryEpoch, publications, u)
                  IN /\ root' = rem.r
                     /\ files' = rem.fs
                     /\ docs' = rem.docs
                     /\ idx' = rem.idx
                     /\ wq' = rem.wq
                     /\ reading' = rem.reading
                     /\ queryFiles' = rem.qf
                     /\ queryEpoch' = rem.qe
                     /\ publications' = rem.pubs
                     /\ UNCHANGED <<diskPresent, diskContent, openBuf, nextAlloc, wState, discState, symQ>>
              ELSE
                  LET anyBad == \E u \in remaining :
                                    files[u].problem # "" \/ files[u].blocked \/ files[u].invalidated \/ files[u].target = NoTarget
                      failed == (root.problem # "" \/ root.scanProblem # "" \/ anyBad)
                  IN /\ root' = [root EXCEPT !.mem = mem1, !.complete = ~failed, !.reported = TRUE]
                     /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                    files, reading, queryFiles, queryEpoch, publications, wState, discState, symQ>>

(***************************************************************************)
(* 3. Background Index Workers (catalog.go:420-704)                        *)
(***************************************************************************)

(* Lock 1: queue.Pop() + capture f, r, stamp, epoch (catalog.go:422-457) *)
WorkerPop(w, u) ==
    /\ wState[w].pc = "Idle"
    /\ u \in WQReadyURIs(wq)
    /\ LET popRes == WQPop(wq, u)
           f == files[u]
           skip == (~f.present) \/ f.blocked \/ (~root.present) \/ (root.problem # "")
       IN /\ wq' = popRes.wq
          /\ wState' = [wState EXCEPT ![w] =
                IF skip THEN [IdleWorker EXCEPT !.pc = "Done", !.uri = u, !.job = popRes.ticket]
                ELSE [IdleWorker EXCEPT
                    !.pc = "SetTarget",
                    !.uri = u,
                    !.job = popRes.ticket,
                    !.fID = f.id,
                    !.rID = root.id,
                    !.stamp = f.stamp,
                    !.epoch = root.epoch,
                    !.cfgID = root.identity,
                    !.opened = f.opened
                ]]
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, nextAlloc, root, files,
                         reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* Lock 2: set f.target and refreshReadiness (catalog.go:501-506) *)
WorkerSetTarget(w) ==
    /\ wState[w].pc = "SetTarget"
    /\ LET st == wState[w]
           u == st.uri
       IN IF IsStale(root, files, u, st.fID, st.rID, st.stamp, st.epoch) THEN
              /\ wState' = [wState EXCEPT ![w].pc = "ReadStart"]
              /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                             reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              LET fs1 == [files EXCEPT ![u].target = TargetID]
                  rr == RefreshReadiness(root, fs1, wq, u)
              IN /\ root' = rr.r
                 /\ files' = rr.fs
                 /\ wState' = [wState EXCEPT ![w].pc = "ReadStart"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* readSnapshot lock phase (catalog.go:618-664) *)
WorkerReadStart(w) ==
    /\ wState[w].pc = "ReadStart"
    /\ LET st == wState[w]
           u == st.uri
           snap == DocsSnapshot(docs, u)
       IN IF files[u].present /\ files[u].blocked THEN
              /\ wState' = [wState EXCEPT ![w].pc = "Fail", !.errKind = "blocked"]
              /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                             reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE IF snap.present THEN
              (* Open buffer fast path *)
              LET obs == ObserveSnapshotHash(root, files, idx, wq, u, snap.content)
              IN /\ root' = obs.r
                 /\ files' = obs.fs
                 /\ idx' = obs.idx
                 /\ wState' = [wState EXCEPT ![w].pc = "IndexBegin", ![w].stamp = obs.stamp, ![w].snap = snap, ![w].snapHash = obs.hash]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, wq, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE IF reading[u] # 0 THEN
              (* Another worker is already reading disk; wait for reading[u] to clear *)
              /\ wState' = [wState EXCEPT ![w].pc = "ReadWait", !.readChan = reading[u]]
              /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                             reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              (* Claim coalesced read slot and BeginRead *)
              LET chID == nextAlloc
                  br == DocsBeginRead(docs, u, DocLimits)
              IN IF br.ok THEN
                     /\ nextAlloc' = nextAlloc + 1
                     /\ reading' = [reading EXCEPT ![u] = chID]
                     /\ docs' = br.docs
                     /\ wState' = [wState EXCEPT ![w].pc = "DiskIO", ![w].readChan = chID, ![w].readTicket = br.ticket]
                     /\ UNCHANGED <<diskPresent, diskContent, openBuf, idx, wq, root, files,
                                    queryFiles, queryEpoch, publications, discState, symQ>>
                 ELSE
                     /\ wState' = [wState EXCEPT ![w].pc = "Fail", !.errKind = br.err]
                     /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                                    reading, queryFiles, queryEpoch, publications, discState, symQ>>

WorkerReadWaitWake(w) ==
    /\ wState[w].pc = "ReadWait"
    /\ reading[wState[w].uri] # wState[w].readChan
    /\ wState' = [wState EXCEPT ![w].pc = "ReadStart", ![w].readChan = 0]
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                   reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* Unlocked disk read (catalog.go:675) *)
WorkerDiskIO(w) ==
    /\ wState[w].pc = "DiskIO"
    /\ LET u == wState[w].uri IN
       /\ wState' = [wState EXCEPT ![w].pc = "ReadPublish", ![w].diskOK = diskPresent[u], ![w].diskVal = diskContent[u]]
       /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                      reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* readDiskSnapshot publish + defer cleanup (catalog.go:668-704) *)
WorkerReadPublish(w) ==
    /\ wState[w].pc = "ReadPublish"
    /\ LET st == wState[w]
           u == st.uri
           read1 == IF reading[u] = st.readChan THEN [reading EXCEPT ![u] = 0] ELSE reading
       IN IF ~st.diskOK THEN
              LET disc == DocsDiscardRead(docs, u, st.readTicket)
              IN /\ docs' = disc.docs
                 /\ reading' = read1
                 /\ wState' = [wState EXCEPT ![w].pc = "Fail", ![w].errKind = "notExist", ![w].readTicket = 0, ![w].readChan = 0]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, idx, wq, nextAlloc, root, files,
                                queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              /\ docs.nextRev < MaxRev
              /\ LET pub == DocsPublishRead(docs, u, st.readTicket, st.diskVal, 1, DocLimits)
                 IN IF ~pub.ok THEN
                        /\ docs' = pub.docs
                        /\ reading' = read1
                        /\ wState' = [wState EXCEPT ![w].pc = "Fail", ![w].errKind = pub.err, ![w].readTicket = 0, ![w].readChan = 0]
                        /\ UNCHANGED <<diskPresent, diskContent, openBuf, idx, wq, nextAlloc, root, files,
                                       queryFiles, queryEpoch, publications, discState, symQ>>
                    ELSE
                        LET obs == ObserveSnapshotHash(root, files, idx, wq, u, st.diskVal)
                            f == obs.fs[u]
                            finalSnap == IF f.present /\ f.hash = obs.hash /\ f.rev # 0
                                         THEN [pub.snap EXCEPT !.rev = f.rev]
                                         ELSE pub.snap
                        IN /\ docs' = pub.docs
                           /\ reading' = read1
                           /\ root' = obs.r
                           /\ files' = obs.fs
                           /\ idx' = obs.idx
                           /\ wState' = [wState EXCEPT ![w].pc = "IndexBegin", ![w].stamp = obs.stamp,
                                                       ![w].snap = finalSnap, ![w].snapHash = obs.hash,
                                                       ![w].readTicket = 0, ![w].readChan = 0]
                           /\ UNCHANGED <<diskPresent, diskContent, openBuf, wq, nextAlloc,
                                          queryFiles, queryEpoch, publications, discState, symQ>>

(* Lock 3: unchanged check + IndexBegin / IndexReuse (catalog.go:523-547) *)
WorkerIndexBegin(w) ==
    /\ wState[w].pc = "IndexBegin"
    /\ LET st == wState[w]
           u == st.uri
           f == files[u]
           unchanged == f.present /\ f.hash = st.snapHash /\ f.config = root.identity /\ f.target = TargetID /\ f.problem = ""
       IN IF IsStale(root, files, u, st.fID, st.rID, st.stamp, st.epoch) \/ (unchanged /\ ~f.invalidated) THEN
              /\ wState' = [wState EXCEPT ![w].pc = "Done"]
              /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                             reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              LET bRes == IndexBegin(idx, u, TargetID, st.snap.rev, MaxFiles)
              IN IF ~bRes.ok THEN
                     LET rr == RefreshReadiness(root, files, wq, u)
                     IN /\ root' = rr.r
                        /\ files' = rr.fs
                        /\ wState' = [wState EXCEPT ![w].pc = "Fail", !.errKind = bRes.err]
                        /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                       reading, queryFiles, queryEpoch, publications, discState, symQ>>
                 ELSE
                     LET fs1 == [files EXCEPT ![u].invalidated = TRUE]
                         rRes == IF unchanged THEN IndexReuse(bRes.index, u, bRes.ticket)
                                 ELSE [ok |-> FALSE, err |-> "Skip", index |-> bRes.index]
                         idxNext == IF rRes.ok THEN rRes.index ELSE bRes.index
                         reused == rRes.ok
                         reuseErr == (~rRes.ok) /\ unchanged /\ (rRes.err # "ErrNoPrevious")
                         rr == RefreshReadiness(root, fs1, wq, u)
                     IN IF reuseErr THEN
                            /\ root' = rr.r
                            /\ files' = rr.fs
                            /\ idx' = idxNext
                            /\ wState' = [wState EXCEPT ![w].pc = "Fail", !.errKind = rRes.err]
                            /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, wq, nextAlloc,
                                           reading, queryFiles, queryEpoch, publications, discState, symQ>>
                        ELSE
                            /\ root' = rr.r
                            /\ files' = rr.fs
                            /\ idx' = idxNext
                            /\ wState' = [wState EXCEPT
                                    ![w].pc = IF reused THEN "Commit" ELSE "Summarize",
                                    ![w].idxTicket = bRes.ticket,
                                    ![w].reused = reused,
                                    ![w].summaryHash = st.snapHash
                               ]
                            /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, wq, nextAlloc,
                                           reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* Unlocked Summarize (catalog.go:550-555) *)
WorkerSummarize(w) ==
    /\ wState[w].pc = "Summarize"
    /\ wState' = [wState EXCEPT ![w].pc = "Commit"]
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc, root, files,
                   reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* Lock 4: stale check + IndexCommit + update catalogFile (catalog.go:556-591) *)
WorkerCommit(w) ==
    /\ wState[w].pc = "Commit"
    /\ LET st == wState[w]
           u == st.uri
       IN IF IsStale(root, files, u, st.fID, st.rID, st.stamp, st.epoch) THEN
              LET rr == RefreshReadiness(root, files, wq, u)
              IN /\ root' = rr.r
                 /\ files' = rr.fs
                 /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              LET cRes == IF st.reused
                          THEN [ok |-> TRUE, err |-> "", change |-> [affected |-> {u}], index |-> idx]
                          ELSE IndexCommit(idx, u, st.idxTicket, MakeFacts(st.summaryHash), MaxSymbols)
              IN IF ~cRes.ok THEN
                     LET fs1 == [files EXCEPT ![u].problem = cRes.err]
                         r1 == [root EXCEPT !.complete = FALSE]
                         rr == RefreshReadiness(r1, fs1, wq, u)
                     IN /\ root' = rr.r
                        /\ files' = rr.fs
                        /\ idx' = cRes.index
                        /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                        /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, wq, nextAlloc,
                                       reading, queryFiles, queryEpoch, publications, discState, symQ>>
                 ELSE
                     LET fs1 == [files EXCEPT
                                    ![u].hash = st.snapHash,
                                    ![u].target = TargetID,
                                    ![u].config = root.identity,
                                    ![u].rev = st.snap.rev,
                                    ![u].problem = "",
                                    ![u].invalidated = FALSE,
                                    ![u].symbols = IF st.reused THEN files[u].symbols ELSE st.summaryHash
                                ]
                         rr == RefreshReadiness(root, fs1, wq, u)
                         pubs1 == publications \cup {x \in cRes.change.affected : rr.fs[x].present /\ rr.fs[x].opened}
                     IN /\ root' = rr.r
                        /\ files' = rr.fs
                        /\ idx' = cRes.index
                        /\ publications' = pubs1
                        /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                        /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, wq, nextAlloc,
                                       reading, queryFiles, queryEpoch, discState, symQ>>

(* finishFile error handler (catalog.go:594-608) *)
WorkerFail(w) ==
    /\ wState[w].pc = "Fail"
    /\ LET st == wState[w]
           u == st.uri
       IN IF IsStale(root, files, u, st.fID, st.rID, st.stamp, st.epoch) THEN
              LET rr == RefreshReadiness(root, files, wq, u)
              IN /\ root' = rr.r
                 /\ files' = rr.fs
                 /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE IF st.errKind = "notExist" /\ ~files[u].opened THEN
              LET rem == CatalogRemove(root, files, docs, idx, wq, reading, queryFiles, queryEpoch, publications, u)
              IN /\ root' = rem.r
                 /\ files' = rem.fs
                 /\ docs' = rem.docs
                 /\ idx' = rem.idx
                 /\ wq' = rem.wq
                 /\ reading' = rem.reading
                 /\ queryFiles' = rem.qf
                 /\ queryEpoch' = rem.qe
                 /\ publications' = rem.pubs
                 /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, nextAlloc, discState, symQ>>
          ELSE IF st.errKind = "ErrStale" THEN
              LET mRes == CatalogMark(root, files, idx, wq, u, PriRelated, FALSE)
              IN /\ root' = mRes.r
                 /\ files' = mRes.fs
                 /\ idx' = mRes.idx
                 /\ wq' = mRes.wq
                 /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>
          ELSE
              LET fs1 == [files EXCEPT ![u].problem = st.errKind]
                  r1 == [root EXCEPT !.complete = FALSE]
                  rr == RefreshReadiness(r1, fs1, wq, u)
              IN /\ root' = rr.r
                 /\ files' = rr.fs
                 /\ wState' = [wState EXCEPT ![w].pc = "Done"]
                 /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                                reading, queryFiles, queryEpoch, publications, discState, symQ>>

(* defer c.complete(job) (catalog.go:87-89, 435) *)
WorkerComplete(w) ==
    /\ wState[w].pc = "Done"
    /\ LET u == wState[w].uri
           cRes == WQComplete(wq, wState[w].job)
           rr == RefreshReadiness(root, files, cRes.wq, u)
       IN /\ wq' = cRes.wq
          /\ root' = rr.r
          /\ files' = rr.fs
          /\ wState' = [wState EXCEPT ![w] = IdleWorker]
          /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, nextAlloc,
                         reading, queryFiles, queryEpoch, publications, discState, symQ>>

(***************************************************************************)
(* 4. Paged workspaceSymbols Reader (catalog.go:1501-1618)                 *)
(***************************************************************************)

SymQueryStart ==
    /\ symQ.pc = "Idle"
    /\ Len(queryFiles) > 0
    /\ symQ' = [
        pc |-> "Paging",
        next |-> 1,
        end |-> Len(queryFiles),
        epoch |-> queryEpoch,
        matches |-> {},
        staleDelivery |-> symQ.staleDelivery
       ]
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                   root, files, reading, queryFiles, queryEpoch, publications, wState, discState>>

SymQueryPage ==
    /\ symQ.pc = "Paging"
    /\ symQ.next <= symQ.end
    /\ IF symQ.epoch # queryEpoch THEN
           symQ' = [IdleSymQ EXCEPT !.staleDelivery = symQ.staleDelivery]
       ELSE
           LET u == queryFiles[symQ.next]
               f == files[u]
               freshMatch == f.present /\ ~f.invalidated /\ ~f.blocked /\ f.problem = "" /\ f.symbols # 0 /\ root.present
               item == [uri |-> u, rootEpoch |-> root.epoch, stamp |-> f.stamp, hash |-> f.hash, symbols |-> f.symbols]
               nextMatches == IF freshMatch THEN symQ.matches \cup {item} ELSE symQ.matches
           IN symQ' = [symQ EXCEPT !.next = @ + 1, !.matches = nextMatches]
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                   root, files, reading, queryFiles, queryEpoch, publications, wState, discState>>

SymQueryFinish ==
    /\ symQ.pc = "Paging"
    /\ symQ.next > symQ.end
    /\ LET epochOK == (symQ.epoch = queryEpoch)
           sameRootEpoch == \A m1, m2 \in symQ.matches : m1.rootEpoch = m2.rootEpoch
           proofValid == epochOK /\ sameRootEpoch /\ ValidSymbolProof(root, files, symQ.matches)
           liveMismatch == \E m \in symQ.matches : ~files[m.uri].present \/ files[m.uri].symbols # m.symbols
       IN symQ' = [IdleSymQ EXCEPT !.staleDelivery = symQ.staleDelivery \/ (proofValid /\ liveMismatch)]
    /\ UNCHANGED <<diskPresent, diskContent, openBuf, docs, idx, wq, nextAlloc,
                   root, files, reading, queryFiles, queryEpoch, publications, wState, discState>>

(***************************************************************************)
(* Next-State Relation                                                     *)
(***************************************************************************)
Next ==
    \/ \E u \in URIs, c \in Contents : DiskMutate(u, c)
    \/ \E u \in URIs : DiskToggleDelete(u)
    \/ \E u \in URIs, c \in Contents : CoordOpenBuffer(u, c)
    \/ \E u \in URIs, c \in Contents : CoordChangeBuffer(u, c)
    \/ \E u \in URIs : CoordCloseBuffer(u)
    \/ \E u \in URIs : CoordWatcherDelete(u)
    \/ \E u \in URIs : CoordWatcherModify(u)
    \/ DiscoverStartPass
    \/ \E u \in URIs : DiscoverObserveFile(u)
    \/ DiscoverEndScan
    \/ DiscoverFinishPass
    \/ \E w \in Workers, u \in URIs : WorkerPop(w, u)
    \/ \E w \in Workers : WorkerSetTarget(w)
    \/ \E w \in Workers : WorkerReadStart(w)
    \/ \E w \in Workers : WorkerReadWaitWake(w)
    \/ \E w \in Workers : WorkerDiskIO(w)
    \/ \E w \in Workers : WorkerReadPublish(w)
    \/ \E w \in Workers : WorkerIndexBegin(w)
    \/ \E w \in Workers : WorkerSummarize(w)
    \/ \E w \in Workers : WorkerCommit(w)
    \/ \E w \in Workers : WorkerFail(w)
    \/ \E w \in Workers : WorkerComplete(w)
    \/ SymQueryStart
    \/ SymQueryPage
    \/ SymQueryFinish

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Safety Invariants                                                       *)
(***************************************************************************)

(* 1. Exact readiness reference-count accounting (catalog.go:119-155) *)
Inv_ReadinessAccounting ==
    LET presentURIs == {u \in URIs : files[u].present}
        unknownURIs == {u \in presentURIs : files[u].target = NoTarget}
        pendingURIs == {u \in presentURIs : WQPending(wq, u)}
        targetURIs == {u \in presentURIs : files[u].target = TargetID}
        unreadyTarget == {u \in targetURIs :
            WQPending(wq, u) \/ files[u].blocked \/ files[u].problem # "" \/ files[u].invalidated}
    IN /\ root.known = Cardinality(presentURIs)
       /\ root.unknown = Cardinality(unknownURIs)
       /\ root.pending = Cardinality(pendingURIs)
       /\ root.members[TargetID] = Cardinality(targetURIs)
       /\ root.unready[TargetID] = Cardinality(unreadyTarget)

(* 2. Authoritative open buffer is never dropped or unmarked by disk/scan *)
Inv_AuthoritativeOpenBuffer ==
    \A u \in URIs :
        openBuf[u].opened =>
            /\ DocsSnapshot(docs, u).present
            /\ files[u].present
            /\ files[u].opened

(* 3. A discovered non-blocked file with no target and no problem must never *)
(*    become permanently unqueued (orphaned) while root has no problem.     *)
Inv_NoOrphanedDiscoveredFile ==
    \A u \in URIs :
        (root.present /\ root.problem = "" /\ files[u].present /\ ~files[u].blocked /\
         files[u].problem = "" /\ files[u].target = NoTarget)
        => WQPending(wq, u)

(* 4. ScopeReadyLocked implies every file in the root is truly ready *)
Inv_NoFalseReady ==
    ScopeReadyLocked(root, TargetID) =>
        \A u \in URIs :
            files[u].present =>
                /\ files[u].target # NoTarget
                /\ ~files[u].blocked
                /\ files[u].problem = ""
                /\ ~files[u].invalidated
                /\ ~WQPending(wq, u)

(* 5. Delivered workspaceSymbols snapshot must match live committed symbols at delivery *)
Inv_WorkspaceSymbolConsistency ==
    ~symQ.staleDelivery

(* 6. At most one active worker executes the same URI concurrently *)
Inv_SingleActiveWorkerPerURI ==
    \A w1, w2 \in Workers :
        (w1 # w2 /\ wState[w1].pc # "Idle" /\ wState[w2].pc # "Idle")
        => (wState[w1].uri # wState[w2].uri)

=============================================================================
