---- MODULE Compaction ----
(***************************************************************************)
(* Spec #2 (docs/FORMAL_SPECS.md): version set + compaction atomik.       *)
(*                                                                        *)
(* Invarian yang diperiksa TLC:                                           *)
(*  InvKomplit — setiap pasangan (kunci, nilai) yang sudah ter-commit     *)
(*  dan belum di-delete terlihat pada versi aktif; crash di titik mana    *)
(*  pun tidak mengubah isi versi (file output yang belum di-Append        *)
(*  menjadi yatim dan dibersihkan sweep pemulihan, tidak pernah          *)
(*  dirujuk versi).                                                       *)
(*                                                                        *)
(* Model operasi:                                                         *)
(*  Flush    — memtable penuh jadi satu file L0 (edit atomik).           *)
(*  Compact  — sekelompok file input diganti file output berisi versi    *)
(*             terbaru per kunci, dalam SATU edit (ganti-versi atomik).   *)
(*  Crash    — pending dibuang, disk & version tak berubah.              *)
(*  Recover  — sweep yatim; versi tetap konsisten.                       *)
(*                                                                        *)
(*  Model anggaran (RFC 0002): biaya job diabstraksikan sebagai          *)
(*  JobCost(I); hanya Compact dengan JobCost(I) <= Budget yang boleh     *)
(*  mengubah state. Kandidat oversize menghasilkan CompactRejected       *)
(*  (error terukur, state tetap). Angka byte konkret dan akuntansi       *)
(*  deterministik ada di kode/RFC; spec ini memeriksa invariannya.       *)
(***************************************************************************)
EXTENDS Naturals, Sequences, TLC, FiniteSets

CONSTANT Keys, Values, Deleted, Budget
ASSUME Keys # {}
ASSUME Deleted \notin Values

VARIABLES
  data,       \* nilai ter-commit per kunci: [Keys -> Values]
  deleted,    \* kunci yang di-delete
  disk,       \* file_id -> isi [Keys -> Values]
  version,    \* himpunan (level, file_id) dirujuk versi aktif
  nextId,
  pending,    \* file output yang sedang ditulis (belum di-Append)
  up,
  lastCost    \* biaya logis job terakhir yang mengubah state (0 = belum ada)
vars == <<data, deleted, disk, version, nextId, pending, up, lastCost>>

FMap == [Keys -> Values]
FSet == SUBSET ( {0,1,2} \X DOMAIN disk )

Init ==
  /\ data = [k \in Keys |-> Deleted]
  /\ deleted = {}
  /\ disk = {}
  /\ version = {}
  /\ nextId = 0
  /\ pending = {}
  /\ up = TRUE
  /\ lastCost = 0

\* pasangan (level, id) -> hanya level 0..2 dalam model
OKf(f) == f[1] \in 0..2 /\ f[2] \in DOMAIN disk

\* nilai terlihat kunci k: dari file level terkecil yang memuatnya
Visible(k) ==
    LET hit == {f \in version : k \in DOMAIN disk[f[2]]}
    IN IF hit = {} THEN Deleted
       ELSE disk[(CHOOSE f \in hit : \A g \in hit : g[1] >= f[1])[2]][k]

Commit(b) ==
    /\ up /\ b \in [Keys -> Values]
    /\ data' = [k \in Keys |-> b[k]]
    /\ deleted' = {k \in Keys : b[k] = Deleted}
    /\ UNCHANGED <<disk, version, nextId, pending, up, lastCost>>

Flush ==
    /\ up /\ data # [k \in Keys |-> Deleted]
    /\ disk' = disk \cup {nextId |-> data}
    /\ version' = version \cup {[0, nextId]}
    /\ nextId' = nextId + 1
    /\ UNCHANGED <<data, deleted, pending, up, lastCost>>

\* abstraksi biaya job; cukup untuk memeriksa pengikatan anggaran transisi state
JobCost(I) == Cardinality(I) * 2

\* compaction satu kelompok input I (subset version): output = satu file
\* berisi versi terbaru per kunci; penggantian versi = satu langkah
\* atomik (Append). Crash hanya boleh memotong sebelum/sesudah langkah.
Compact(I) ==
    /\ up /\ I \in SUBSET version /\ I # {}
    /\ JobCost(I) <= Budget
    /\ LET merged ==
           [k \in Keys |->
             LET s == {f \in I : k \in DOMAIN disk[f[2]]}
             IN IF s = {} THEN Deleted
                ELSE disk[(CHOOSE f \in s : \A g \in s : g[1] >= f[1])[2]][k]]
           outLvl == (\* level output = level input tertinggi
                CHOOSE f \in I : \A g \in I : f[1] >= g[1])[1]
       IN /\ disk' = disk \cup {nextId |-> merged}
          /\ version' = (version \ I) \cup {[outLvl, nextId]}
          /\ nextId' = nextId + 1
          /\ lastCost' = JobCost(I)
    /\ UNCHANGED <<data, deleted, pending, up>>

\* job jatuh tempo yang melebihi Budget: error terukur, tanpa mutasi state
CompactRejected(I) ==
    /\ up /\ I \in SUBSET version /\ I # {}
    /\ JobCost(I) > Budget
    /\ UNCHANGED <<data, deleted, disk, version, nextId, pending, up, lastCost>>

Crash == /\ up' = FALSE
         /\ pending' = {}
         /\ UNCHANGED <<data, deleted, disk, version, nextId, lastCost>>

Recover == /\ ~up /\ up' = TRUE
           /\ \* pemulihan: versi dari manifest (tidak berubah), sweep
              \* membuang file di disk yang tidak dirujuk — version' sama.
              UNCHANGED <<data, deleted, disk, version, nextId, pending, lastCost>>

Next == Commit(~) | Flush | \E I \in SUBSET version : Compact(I)
        | \E I \in SUBSET version : CompactRejected(I)
        | Crash | Recover

Spec == Init /\ [][Next]_vars /\ <>[](up' # FALSE)

TypeOK ==
  /\ data \in FMap
  /\ disk \in [Nat -> FMap]
  /\ version \subseteq {f \in {0,1,2} \X Nat : f[2] \in DOMAIN disk}
  /\ nextId \in Nat
  /\ lastCost \in Nat

\* 1) yang dirujuk versi selalu ada isinya
InvKonsisten == \A f \in version : f[2] \in DOMAIN disk

\* 2) tidak ada data hilang: nilai ter-commit (non-delete) tetap terlihat
InvTidakHilang ==
  \A k \in Keys :
    (k \notin deleted /\ data[k] # Deleted) => Visible(k) = data[k]

\* 3) yang di-delete tidak bangkit kembali
InvTidakBangkit ==
  \A k \in deleted : Visible(k) = Deleted

\* 4) transisi state compaction terakhir selalu dalam anggaran logis
InvBudget == lastCost <= Budget

Inv == InvKonsisten /\ InvTidakHilang /\ InvTidakBangkit /\ InvBudget /\ TypeOK

====
