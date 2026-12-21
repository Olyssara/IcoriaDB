---- MODULE WalDurability ----
(***************************************************************************)
(* Append/SyncOK/SyncFail memodelkan WAL; latch poisoned memetakan         *)
(* Engine.walErr. Ack hanya setelah SyncOK. Crash/Recover memodelkan       *)
(* pembukaan ulang; batch gagal boleh bertahan atau hilang sebelum ack.    *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANT Txns
ASSUME Txns # {}

VARIABLES pending, disk, acked, poisoned, up
vars == <<pending, disk, acked, poisoned, up>>

Init ==
  /\ pending = {}
  /\ disk = {}
  /\ acked = {}
  /\ poisoned = FALSE
  /\ up = TRUE

Append(t) ==
  /\ up /\ ~poisoned
  /\ t \in Txns \ (pending \cup disk)
  /\ pending' = pending \cup {t}
  /\ UNCHANGED <<disk, acked, poisoned, up>>

SyncOK ==
  /\ up /\ ~poisoned /\ pending # {}
  /\ disk' = disk \cup pending
  /\ pending' = {}
  /\ UNCHANGED <<acked, poisoned, up>>

Ack(t) ==
  /\ up /\ t \in disk /\ t \notin acked
  /\ acked' = acked \cup {t}
  /\ UNCHANGED <<pending, disk, poisoned, up>>

SyncFail ==
  /\ up /\ ~poisoned /\ pending # {}
  /\ \/ disk' = disk
     \/ disk' = disk \cup pending
  /\ poisoned' = TRUE
  /\ UNCHANGED <<pending, acked, up>>

Crash ==
  /\ up
  /\ up' = FALSE
  /\ pending' = {}
  /\ UNCHANGED <<disk, acked, poisoned>>

Recover ==
  /\ ~up
  /\ up' = TRUE
  /\ poisoned' = FALSE
  /\ UNCHANGED <<pending, disk, acked>>

Next ==
  \/ \E t \in Txns : Append(t) \/ Ack(t)
  \/ SyncOK \/ SyncFail \/ Crash \/ Recover

Spec == Init /\ [][Next]_vars
TypeOK ==
  /\ pending \subseteq Txns
  /\ disk \subseteq Txns
  /\ acked \subseteq Txns
  /\ poisoned \in BOOLEAN
  /\ up \in BOOLEAN
Durability == acked \subseteq disk
Inv == TypeOK /\ Durability
====
