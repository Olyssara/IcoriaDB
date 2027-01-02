# Katalog Sistem dan View Introspeksi

View khas `icoria_*` serta subset katalog PostgreSQL/MySQL untuk ORM dan GUI. Akses butuh role `icoria_monitor` atau lebih tinggi (kecuali dinyatakan lain).

## View khas IcoriaDB

### `icoria_stat_activity`

`pid, usename, datname, application_name, client_addr, protocol (pg|mysql), state (active|idle|idle in transaction), query, query_start, xact_start, state_change, wait_event, backend_mem_bytes, tls_version, tls_group, pq_negotiated`

### `icoria_stat_statements`

`queryid, query (dinormalisasi), calls, total_time_ms, mean_time_ms, p95_ms, p99_ms, rows, blocks_hit, blocks_read, spill_bytes, errors`

### `icoria_stat_storage`

Per level: `level, files, bytes, entries, tombstones, avg_file_age`. Ringkasan: `write_amp, read_amp, space_amp, wal_bytes, memtable_bytes, stall_seconds`.

### `icoria_stat_memory`

`component (memtable|cache|filters|index|connections|work_mem|runtime|other), used_bytes, budget_bytes, pct`

### `icoria_stat_cache`

`hits, misses, hit_ratio, evictions, bytes`

### `icoria_stat_wal`

`segments, bytes, last_sync_ms, p99_sync_ms, group_commit_avg_batch`

### `icoria_stat_compaction`

`running, pending_bytes, level_from, level_to, bytes_in, bytes_out, duration`

### `icoria_stat_txn`

`active, committed, rolled_back, conflicts, deadlocks, oldest_xact_age, gc_watermark_lag`

### `icoria_stat_replication`

`node_id, role, state, lag_bytes, lag_seconds, sync_state, last_applied_hlc, term, leader`

### `icoria_locks`

`pid, locktype, relation, mode, granted, wait_start, blocking_pid`

### `icoria_tables` / `icoria_indexes`

`schema, name, engine, rows_estimate, bytes, bytes_index, last_analyze, compression, ttl`

### `icoria_stats`

Statistik planner: `table, column, null_frac, n_distinct, mcv, histogram, correlation, sampled_at`

### `icoria_settings`

`name, value, default, source (default|file|env|flag|session), pending_restart`

### `icoria_encryption_status`

`mode, suite, kek_version, files_total, files_encrypted, files_plaintext (harus 0), last_rotation, next_rotation, key_source`

### `icoria_privileges`

`grantee, object_type, object, privilege, grantor, with_grant`

### `icoria_extensions`

`name, version, abi, sha384, signature_verified, capabilities`

### `icoria_audit_summary`

Hitungan event per kategori dan status verifikasi rantai terakhir.

## Fungsi

| Fungsi | Hasil |
|---|---|
| `icoria_version()` | Versi dan commit |
| `icoria_pqc_status()` | Baris: `profile, tls_group_policy, sessions_pq, sessions_non_pq, sig_suite, kem` |
| `icoria_cancel(pid)` / `icoria_terminate(pid)` | Batalkan query / putus sesi |
| `icoria_terminate_all()` | Putus semua sesi kecuali sendiri |
| `icoria_create_restore_point(name)` | Titik PITR |
| `icoria_set_sequence(name, value)` | Atur sequence |
| `icoria_random_bytes(n)` | Byte acak kriptografis |
| `icoria_table_size(t)` / `icoria_database_size(d)` | Ukuran |

## Subset katalog PostgreSQL (kompatibilitas)

Implementasi PostgreSQL saat ini menyediakan `pg_catalog.pg_tables`, `pg_catalog.pg_indexes` (skema, tabel, indeks, `indexdef` sintetis dari katalog), serta `information_schema.schemata`, `tables`, dan `columns` baca-saja. `columns` melaporkan tipe inti, panjang/presisi, default, nullability, urutan, dan UDT; tipe yang tidak dipahami dilewati. Wire PostgreSQL mengenali pola katalog `psql` terukur untuk `\dt`, `\d`/`\d+ <tabel>`, `\di`, `\l`, `\du`, `\dn`, `\db`, serta hasil kosong `\ds`/`\dv`/`\dm`/`\df`/`\dT`/`\dL`/`\do`; rewrite ini bukan katalog PostgreSQL umum. Ringkasan `\d`/`\d+` menampilkan primary key, constraint `UNIQUE`, indeks sekunder, constraint `CHECK`, foreign key lokal, dan referensi balik melalui katalog virtual `pg_catalog.icoria_index_detail` dan `pg_catalog.icoria_constraint_detail`; nama constraint default disintesiskan mengikuti pola PostgreSQL. Trigger belum ada sehingga query trigger `psql` ditulis ulang menjadi hasil kosong. Views, routines, serta katalog PostgreSQL lainnya di daftar target berikut belum tersedia.
`pg_catalog.icoria_relations(oid, nspname, relname)` memetakan ID tabel
IcoriaDB ke nama skema dan tabel. ID bertipe BIGINT ini dipakai untuk
deskripsi psql dan tidak menjanjikan kompatibilitas OID PostgreSQL umum.
`information_schema.views`, `information_schema.routines` dan
`information_schema.triggers` menyediakan subset metadata kolom baca-saja
tanpa baris karena objek tersebut belum bisa dibuat. `\dx` dan `\dF`
menampilkan daftar kosong untuk ekstensi dan konfigurasi pencarian teks.

Target tambahan `pg_catalog.`: `pg_namespace, pg_class, pg_attribute, pg_type, pg_index, pg_constraint, pg_attrdef, pg_proc, pg_database, pg_roles, pg_user, pg_settings, pg_tables, pg_views, pg_indexes, pg_sequences, pg_description, pg_stat_activity, pg_stat_database` serta fungsi `pg_get_expr, pg_get_indexdef, pg_get_constraintdef, format_type, current_setting, set_config, pg_table_size, pg_backend_pid, pg_is_in_recovery, obj_description, has_table_privilege`.
`information_schema.`: `schemata, tables, columns, table_constraints, key_column_usage, referential_constraints, constraint_column_usage, views, routines, sequences, character_sets, collations`.
Subset SQL ini belum cukup untuk DBeaver, pgAdmin, atau ORM umum; metadata langsung dapat dibaca lewat SELECT pada view yang tersedia. Rewrite `psql` mencakup perintah meta umum yang terdaftar di atas dan `\d`/`\d+` menampilkan indeks, primary key, unique, `CHECK`, serta foreign key; trigger belum didukung. Yang **tidak** ada: katalog PostgreSQL luas, `pg_dump/pg_restore` penuh, `pg_basebackup`, replikasi logis/fisik PG, katalog internal heap (`pg_stat_bgwriter`, `pg_buffercache`, dst.).

## Subset MySQL

`SHOW DATABASES|TABLES|COLUMNS|INDEX|CREATE TABLE|VARIABLES|STATUS|PROCESSLIST|WARNINGS|ENGINES|COLLATION|CHARACTER SET`, `DESCRIBE`, `information_schema.{TABLES, COLUMNS, STATISTICS, KEY_COLUMN_USAGE, TABLE_CONSTRAINTS, SCHEMATA, ROUTINES, PROCESSLIST}`, variabel sesi umum (`@@version, @@sql_mode, @@autocommit, @@transaction_isolation, @@max_allowed_packet, @@character_set_client`).

## Aturan

- Skema view stabil dan berversi. Kolom baru boleh ditambahkan, tidak dihapus tanpa siklus deprecation ([VERSIONING](VERSIONING.md)).
- View diuji lewat `tests/catalog` terhadap ORM/GUI di [CLIENT_COMPATIBILITY](CLIENT_COMPATIBILITY.md).
- Tidak ada rahasia (password hash, kunci) di view mana pun.
