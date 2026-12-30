---- MODULE TxnCommit ----
(***************************************************************************)
(* Validasi, append, pencatatan tabel commit terbaru, dan ack pada jalur  *)
(* commit SQL (RFC 0005 bagian 4.5 dan 4.6). Yang diperiksa: validasi     *)
(* terakhir menolak commit yang menulis kunci yang sudah di-commit        *)
(* setelah snapshot-nya, append atomik untuk seluruh write set, kunci     *)
(* dicatat sebelum ack sukses, dan kegagalan append ambigu tidak pernah  *)
(* menghasilkan ack sukses atau mengizinkan commit berikutnya.            *)
(*                                                                        *)
(* Pemetaan ke kode:                                                      *)
(*   StartCommit/ValidateOK/ValidateConflict  committer.commitWithLocks   *)
(*   AppendWrites/AppendEmpty                 CTVStore.ApplySeq,           *)
(*                                            Engine.applyBatch           *)
(*   AmbiguousStored/AmbiguousNotStored        SQLSTATE 08007             *)
(*   Record                                   committer.applyLockedKeys   *)
(*   Ack                                      Session menulis ack klien    *)
(*                                                                        *)
(* Kunci baris dan penjaga (writeLocks) membuat validasi ini biasanya    *)
(* hanya lapisan pengaman; spesifikasi sengaja tidak memodelkan kunci    *)
(* agar jalur validasi diuji terhadap commit yang tetap lolos.            *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS Txns, Keys, MaxSeq

VARIABLES
  hist,       \* ghost: entri [k, s, t] yang sudah masuk store
  seq,        \* seq commit terakhir yang terlihat
  recent,     \* kunci -> seq commit terakhir (0 bila belum ada)
  phase,      \* txn -> "idle" | "active" | "done"
  snap,       \* txn -> seq snapshot saat Begin
  wset,       \* txn -> himpunan kunci yang ditulis
  outcome,    \* txn -> "none" | "ack" | "conflict" | "ambiguous"
  decision,   \* txn -> "none" | "ok" | "appended" | "recorded"
  owner,      \* pemegang commitMu (0 bila bebas)
  failed,     \* TRUE setelah append ambigu; commit baru ditolak
  failedAcks  \* himpunan txn yang sudah ack saat failed menjadi TRUE
vars == <<hist, seq, recent, phase, snap, wset, outcome, decision, owner,
          failed, failedAcks>>

Conflict(t) == \E k \in wset[t] : recent[k] > snap[t]

TxEntries(t) == {e \in hist : e.t = t}
TxSeq(t) == IF TxEntries(t) = {}
           THEN 0
           ELSE CHOOSE s \in 1..seq : \E e \in TxEntries(t) : e.s = s

Init ==
  /\ hist = {}
  /\ seq = 0
  /\ recent = [k \in Keys |-> 0]
  /\ phase = [t \in Txns |-> "idle"]
  /\ snap = [t \in Txns |-> 0]
  /\ wset = [t \in Txns |-> {}]
  /\ outcome = [t \in Txns |-> "none"]
  /\ decision = [t \in Txns |-> "none"]
  /\ owner = 0
  /\ failed = FALSE
  /\ failedAcks = {}

Begin(t) ==
  /\ phase[t] = "idle"
  /\ phase' = [phase EXCEPT ![t] = "active"]
  /\ snap' = [snap EXCEPT ![t] = seq]
  /\ wset' = [wset EXCEPT ![t] = {}]
  /\ outcome' = [outcome EXCEPT ![t] = "none"]
  /\ decision' = [decision EXCEPT ![t] = "none"]
  /\ UNCHANGED <<hist, seq, recent, owner, failed, failedAcks>>

Write(t, k) ==
  /\ phase[t] = "active"
  /\ decision[t] = "none"
  /\ owner # t
  /\ wset' = [wset EXCEPT ![t] = @ \cup {k}]
  /\ UNCHANGED <<hist, seq, recent, phase, snap, outcome, decision, owner,
                 failed, failedAcks>>

StartCommit(t) ==
  /\ owner = 0
  /\ phase[t] = "active"
  /\ decision[t] = "none"
  /\ ~failed
  /\ owner' = t
  /\ UNCHANGED <<hist, seq, recent, phase, snap, wset, outcome, decision,
                 failed, failedAcks>>

\* Validasi lolos: tetap memegang commitMu sampai append dan ack selesai.
ValidateOK(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "none"
  /\ ~failed
  /\ ~Conflict(t)
  /\ decision' = [decision EXCEPT ![t] = "ok"]
  /\ UNCHANGED <<hist, seq, recent, phase, snap, wset, outcome, owner,
                 failed, failedAcks>>

\* Validasi gagal: tidak ada tulisan, commitMu dilepas, klien dapat 40001.
ValidateConflict(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "none"
  /\ ~failed
  /\ Conflict(t)
  /\ outcome' = [outcome EXCEPT ![t] = "conflict"]
  /\ phase' = [phase EXCEPT ![t] = "done"]
  /\ owner' = 0
  /\ UNCHANGED <<hist, seq, recent, snap, wset, decision, failed, failedAcks>>

\* Append normal: seluruh write set masuk store pada satu seq.
AppendWrites(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "ok"
  /\ wset[t] # {}
  /\ seq < MaxSeq
  /\ ~failed
  /\ hist' = hist \cup {[k |-> k, s |-> seq + 1, t |-> t] : k \in wset[t]}
  /\ seq' = seq + 1
  /\ decision' = [decision EXCEPT ![t] = "appended"]
  /\ UNCHANGED <<recent, phase, snap, wset, outcome, owner, failed, failedAcks>>

\* Transaksi baca-saja tidak menulis WAL dan tidak menaikkan seq.
AppendEmpty(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "ok"
  /\ wset[t] = {}
  /\ ~failed
  /\ decision' = [decision EXCEPT ![t] = "appended"]
  /\ UNCHANGED <<hist, seq, recent, phase, snap, wset, outcome, owner, failed,
                 failedAcks>>

\* Tabel commit terbaru dicatat sebelum ack dikirim.
Record(t) ==
  /\ owner = t
  /\ decision[t] = "appended"
  /\ ~failed
  /\ recent' = IF wset[t] = {}
               THEN recent
               ELSE [k \in Keys |-> IF k \in wset[t] THEN seq ELSE recent[k]]
  /\ decision' = [decision EXCEPT ![t] = "recorded"]
  /\ UNCHANGED <<hist, seq, phase, snap, wset, outcome, owner, failed, failedAcks>>

Ack(t) ==
  /\ owner = t
  /\ decision[t] = "recorded"
  /\ ~failed
  /\ phase' = [phase EXCEPT ![t] = "done"]
  /\ outcome' = [outcome EXCEPT ![t] = "ack"]
  /\ owner' = 0
  /\ UNCHANGED <<hist, seq, recent, snap, wset, decision, failed, failedAcks>>

\* Append/fsync gagal setelah record mungkin tersimpan: klien menerima
\* 08007, bukan 40001, dan engine menolak commit berikutnya.
AmbiguousStored(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "ok"
  /\ wset[t] # {}
  /\ seq < MaxSeq
  /\ ~failed
  /\ hist' = hist \cup {[k |-> k, s |-> seq + 1, t |-> t] : k \in wset[t]}
  /\ seq' = seq + 1
  /\ failed' = TRUE
  /\ failedAcks' = {u \in Txns : outcome[u] = "ack"}
  /\ owner' = 0
  /\ phase' = [phase EXCEPT ![t] = "done"]
  /\ outcome' = [outcome EXCEPT ![t] = "ambiguous"]
  /\ UNCHANGED <<recent, snap, wset, decision>>

AmbiguousNotStored(t) ==
  /\ owner = t
  /\ phase[t] = "active"
  /\ decision[t] = "ok"
  /\ wset[t] # {}
  /\ ~failed
  /\ failed' = TRUE
  /\ failedAcks' = {u \in Txns : outcome[u] = "ack"}
  /\ owner' = 0
  /\ phase' = [phase EXCEPT ![t] = "done"]
  /\ outcome' = [outcome EXCEPT ![t] = "ambiguous"]
  /\ UNCHANGED <<hist, seq, recent, snap, wset, decision>>

Rollback(t) ==
  /\ phase[t] = "active"
  /\ decision[t] = "none"
  /\ owner # t
  /\ phase' = [phase EXCEPT ![t] = "done"]
  /\ wset' = [wset EXCEPT ![t] = {}]
  /\ owner' = owner
  /\ UNCHANGED <<hist, seq, recent, snap, outcome, decision, failed, failedAcks>>

Next ==
  \E t \in Txns :
    \/ Begin(t)
    \/ (\E k \in Keys : Write(t, k))
    \/ StartCommit(t)
    \/ ValidateOK(t)
    \/ ValidateConflict(t)
    \/ AppendWrites(t)
    \/ AppendEmpty(t)
    \/ Record(t)
    \/ Ack(t)
    \/ AmbiguousStored(t)
    \/ AmbiguousNotStored(t)
    \/ Rollback(t)

Spec == Init /\ [][Next]_vars

AtomicHist ==
  \A t \in Txns :
    \A e1, e2 \in TxEntries(t) : e1.s = e2.s

SeqBound == \A e \in hist : e.s >= 1 /\ e.s <= seq

ConflictNoWrite ==
  \A t \in Txns : outcome[t] = "conflict" => TxEntries(t) = {}

RecordBeforeAck ==
  \A t \in Txns :
    outcome[t] = "ack" =>
      \A k \in wset[t] : recent[k] >= TxSeq(t)

NoWriteConflict ==
  \A t1, t2 \in Txns :
    t1 # t2 /\ outcome[t1] = "ack" /\ outcome[t2] = "ack" =>
      \A k \in wset[t1] \cap wset[t2] :
        TxSeq(t1) <= snap[t2] \/ TxSeq(t2) <= snap[t1]

NoAckAfterFailure ==
  failed => {t \in Txns : outcome[t] = "ack"} = failedAcks

CommittedConsistent ==
  \A t \in Txns :
    TxEntries(t) # {} =>
      outcome[t] = "ack" \/ outcome[t] = "ambiguous" \/
      (owner = t /\ (decision[t] = "appended" \/ decision[t] = "recorded"))

FailedReleasesCommit == failed => owner = 0

====
