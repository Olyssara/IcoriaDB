---- MODULE Compaction ----
(***************************************************************************)
(* Version set, flush, dan compaction dengan snapshot aktif (RFC 0005      *)
(* bagian 4.11, ADR-0049). Yang diperiksa: compaction boleh berjalan saat  *)
(* snapshot ditahan asalkan sweep menghormati versi yang dipin dan file    *)
(* output yang belum tercatat di manifest.                                 *)
(*                                                                         *)
(* Pemetaan ke kode:                                                       *)
(*   Rotate/FlushInstall/FlushPublish  Engine.rotate, FlushSSTable,        *)
(*                                     Engine.finishFlush                  *)
(*   CompactStart/Write/Install        Engine.runCompaction                *)
(*   CompactAmbiguous                  manifest.ErrAppendAmbiguous         *)
(*   Sweep                             VersionSet.collectObsolete          *)
(*   TakeSnap/ReleaseSnap              Engine.Snapshot, Snapshot.Release   *)
(*                                                                         *)
(* Level 1 mewakili level terbawah, tempat tombstone dibuang. Durabilitas  *)
(* WAL diasumsikan (WalDurability.tla): commit yang di-ack selalu pulih.   *)
(* Anggaran memori hanya membatasi pilihan input, jadi tidak dimodelkan:   *)
(* CompactStart memilih sembarang prefix L0.                               *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS Keys, Slots, MaxSeq, MaxFiles, MaxCrash

VARIABLES
  hist,     \* ghost: semua entri yang pernah di-commit
  seq,      \* seq commit terakhir
  mem,      \* memtable aktif: himpunan entri
  imm,      \* memtable beku yang belum dipublikasikan (paling banyak satu)
  flushed,  \* TRUE bila file untuk imm sudah terpasang di versi
  disk,     \* id -> himpunan entri, hanya file yang ada di disk
  ver,      \* versi current di memori: [l0, l1, last]
  man,      \* versi menurut manifest di disk
  nextId,
  comp,     \* job compaction: [on, l0, l1, out, written]
  pending,  \* id output yang dilindungi dari sweep
  snaps,    \* slot -> snapshot atau NoSnap
  failed,   \* TRUE setelah append manifest ambigu; tulisan ditolak
  up, crashes
vars == <<hist, seq, mem, imm, flushed, disk, ver, man, nextId, comp,
          pending, snaps, failed, up, crashes>>

NoSnap == [on |-> FALSE]
NoComp == [on |-> FALSE, l0 |-> <<>>, l1 |-> {}, out |-> 0, written |-> FALSE]
Range(s) == {s[i] : i \in 1..Len(s)}
Refs(v) == Range(v.l0) \cup v.l1
Pinned == UNION {IF snaps[s].on THEN Refs(snaps[s].ver) ELSE {} : s \in Slots}

Newest(E, k) == CHOOSE e \in E : e.k = k /\ \A f \in E : f.k = k => f.s <= e.s

\* Nilai menurut riwayat: 0 = tidak ada atau terhapus, selain itu seq penulis.
Expected(ts, k) ==
  LET E == {e \in hist : e.k = k /\ e.s <= ts}
  IN IF E = {} \/ Newest(E, k).del THEN 0 ELSE Newest(E, k).s

\* Engine.lookup: sumber pertama yang memuat versi terlihat menentukan hasil.
RECURSIVE Find(_, _, _)
Find(srcs, ts, k) ==
  IF srcs = <<>> THEN 0
  ELSE LET E == {e \in Head(srcs) : e.k = k /\ e.s <= ts}
       IN IF E = {} THEN Find(Tail(srcs), ts, k)
          ELSE IF Newest(E, k).del THEN 0 ELSE Newest(E, k).s

FileSrcs(v) ==
  [i \in 1..Len(v.l0) |-> disk[v.l0[Len(v.l0) + 1 - i]]]
    \o <<UNION {disk[f] : f \in v.l1}>>
Readable(v) == Refs(v) \subseteq DOMAIN disk

Init ==
  /\ hist = {} /\ seq = 0 /\ mem = {} /\ imm = {} /\ flushed = FALSE
  /\ disk = <<>>
  /\ ver = [l0 |-> <<>>, l1 |-> {}, last |-> 0] /\ man = ver
  /\ nextId = 1 /\ comp = NoComp /\ pending = {}
  /\ snaps = [s \in Slots |-> NoSnap]
  /\ failed = FALSE /\ up = TRUE /\ crashes = 0

Commit(k, d) ==
  /\ up /\ ~failed /\ seq < MaxSeq
  /\ LET e == [k |-> k, s |-> seq + 1, del |-> d]
     IN /\ hist' = hist \cup {e}
        /\ mem' = mem \cup {e}
  /\ seq' = seq + 1
  /\ UNCHANGED <<imm, flushed, disk, ver, man, nextId, comp, pending, snaps,
                 failed, up, crashes>>

Rotate ==
  /\ up /\ ~failed /\ mem # {} /\ imm = {}
  /\ imm' = mem /\ mem' = {} /\ flushed' = FALSE
  /\ UNCHANGED <<hist, seq, disk, ver, man, nextId, comp, pending, snaps,
                 failed, up, crashes>>

FlushInstall ==
  /\ up /\ ~failed /\ imm # {} /\ ~flushed /\ nextId <= MaxFiles
  /\ disk' = disk @@ (nextId :> imm)
  /\ ver' = [ver EXCEPT !.l0 = Append(@, nextId),
                        !.last = CHOOSE n \in {e.s : e \in imm} :
                                   \A e \in imm : e.s <= n]
  /\ man' = ver' /\ nextId' = nextId + 1 /\ flushed' = TRUE
  /\ UNCHANGED <<hist, seq, mem, imm, comp, pending, snaps, failed, up, crashes>>

FlushPublish ==
  /\ up /\ flushed
  /\ imm' = {} /\ flushed' = FALSE
  /\ UNCHANGED <<hist, seq, mem, disk, ver, man, nextId, comp, pending, snaps,
                 failed, up, crashes>>

\* Tidak ada syarat "tanpa snapshot": inilah yang dilonggarkan ADR-0049.
CompactStart(n) ==
  /\ up /\ ~failed /\ ~comp.on /\ n \in 1..Len(ver.l0) /\ nextId <= MaxFiles
  /\ comp' = [on |-> TRUE, l0 |-> SubSeq(ver.l0, 1, n), l1 |-> ver.l1,
              out |-> nextId, written |-> FALSE]
  /\ pending' = pending \cup {nextId}
  /\ nextId' = nextId + 1
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, disk, ver, man, snaps, failed,
                 up, crashes>>

\* Versi terbaru per kunci; tombstone dibuang karena output level terbawah.
Merged ==
  LET E == UNION {disk[f] : f \in Range(comp.l0) \cup comp.l1}
      N == {Newest(E, k) : k \in {e.k : e \in E}}
  IN {e \in N : ~e.del}

CompactWrite ==
  /\ up /\ comp.on /\ ~comp.written
  /\ disk' = disk @@ (comp.out :> Merged)
  /\ comp' = [comp EXCEPT !.written = TRUE]
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, ver, man, nextId, pending, snaps,
                 failed, up, crashes>>

AfterCompact ==
  [ver EXCEPT !.l0 = SubSeq(@, Len(comp.l0) + 1, Len(@)), !.l1 = {comp.out}]

CompactInstall ==
  /\ up /\ ~failed /\ comp.on /\ comp.written
  /\ ver' = AfterCompact /\ man' = ver'
  /\ pending' = pending \ {comp.out} /\ comp' = NoComp
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, disk, nextId, snaps, failed, up,
                 crashes>>

\* fsync manifest gagal: edit mungkin tersimpan, versi di memori tetap lama,
\* dan output tetap dilindungi dari sweep.
CompactAmbiguous ==
  /\ up /\ ~failed /\ comp.on /\ comp.written
  /\ man' \in {man, AfterCompact}
  /\ failed' = TRUE /\ comp' = NoComp
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, disk, ver, nextId, pending, snaps,
                 up, crashes>>

Sweep ==
  /\ up
  /\ LET keep == DOMAIN disk \cap (Refs(ver) \cup Pinned \cup pending)
     IN /\ keep # DOMAIN disk
        /\ disk' = [f \in keep |-> disk[f]]
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, ver, man, nextId, comp, pending,
                 snaps, failed, up, crashes>>

\* Memtable aktif ikut dipegang; di kode, tulisan sesudahnya disaring seq.
TakeSnap(s) ==
  /\ up /\ ~snaps[s].on
  /\ snaps' = [snaps EXCEPT ![s] =
       [on |-> TRUE, ts |-> seq, ver |-> ver, mems |-> <<mem, imm>>]]
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, disk, ver, man, nextId, comp,
                 pending, failed, up, crashes>>

ReleaseSnap(s) ==
  /\ snaps[s].on
  /\ snaps' = [snaps EXCEPT ![s] = NoSnap]
  /\ UNCHANGED <<hist, seq, mem, imm, flushed, disk, ver, man, nextId, comp,
                 pending, failed, up, crashes>>

Crash ==
  /\ up /\ crashes < MaxCrash
  /\ up' = FALSE /\ crashes' = crashes + 1
  /\ mem' = {} /\ imm' = {} /\ flushed' = FALSE
  /\ comp' = NoComp /\ pending' = {}
  /\ snaps' = [s \in Slots |-> NoSnap]
  /\ UNCHANGED <<hist, seq, disk, ver, man, nextId, failed>>

Recover ==
  /\ ~up /\ up' = TRUE /\ failed' = FALSE
  /\ ver' = man
  /\ mem' = {e \in hist : e.s > man.last}
  /\ UNCHANGED <<hist, seq, imm, flushed, disk, man, nextId, comp, pending,
                 snaps, crashes>>

Next ==
  \/ \E k \in Keys, d \in BOOLEAN : Commit(k, d)
  \/ Rotate \/ FlushInstall \/ FlushPublish
  \/ \E n \in 1..MaxFiles : CompactStart(n)
  \/ CompactWrite \/ CompactInstall \/ CompactAmbiguous
  \/ Sweep
  \/ \E s \in Slots : TakeSnap(s) \/ ReleaseSnap(s)
  \/ Crash \/ Recover

Spec == Init /\ [][Next]_vars

\* Versi current selalu terbaca lengkap dan sama dengan riwayat commit.
InvCurrent ==
  up => /\ Readable(ver)
        /\ \A k \in Keys :
             Find(<<mem, imm>> \o FileSrcs(ver), seq, k) = Expected(seq, k)

\* Snapshot tetap membaca keadaan pada seq-nya walaupun compaction berjalan.
InvSnapshot ==
  \A s \in Slots : snaps[s].on =>
    /\ Readable(snaps[s].ver)
    /\ \A k \in Keys :
         Find(snaps[s].mems \o FileSrcs(snaps[s].ver), snaps[s].ts, k)
           = Expected(snaps[s].ts, k)

\* Crash kapan pun pulih: file yang dirujuk manifest selalu ada di disk.
InvManifest == Readable(man)

\* Input job yang sedang berjalan tidak boleh hilang di tengah pembacaan.
InvInput == comp.on => Range(comp.l0) \cup comp.l1 \subseteq DOMAIN disk

Inv == InvCurrent /\ InvSnapshot /\ InvManifest /\ InvInput

====
