"""Uji manual dua klien PostgreSQL pada server lokal khusus pengujian."""

import asyncio
import os
from datetime import datetime
from decimal import Decimal
from uuid import UUID

import asyncpg
import psycopg


async def scenario(query):
    # Seluruh DDL ikut di-rollback. Jika nama sudah ada, CREATE harus gagal.
    await query("BEGIN")
    try:
        await query(
            "CREATE TABLE icoria_probe (id INT PRIMARY KEY, v TEXT NOT NULL, "
            "u UUID, n NUMERIC(10,2), ts TIMESTAMP, b BYTEA)"
        )
        await query("CREATE INDEX icoria_probe_v ON icoria_probe(v)")
        columns = await query(
            "SELECT column_name, is_nullable, data_type FROM information_schema.columns "
            "WHERE table_schema='public' AND table_name=%s ORDER BY ordinal_position",
            "icoria_probe",
        )
        if columns != [
            ("id", "NO", "integer"),
            ("v", "NO", "text"),
            ("u", "YES", "uuid"),
            ("n", "YES", "numeric"),
            ("ts", "YES", "timestamp without time zone"),
            ("b", "YES", "bytea"),
        ]:
            raise AssertionError("metadata kolom tidak cocok")
        indexes = await query(
            "SELECT indexname FROM pg_catalog.pg_indexes WHERE tablename=%s "
            "ORDER BY indexname",
            "icoria_probe",
        )
        if indexes != [("icoria_probe_pkey",), ("icoria_probe_v",)]:
            raise AssertionError("metadata indeks tidak cocok")
        values = (
            UUID("12345678-1234-4321-8765-123456789abc"),
            Decimal("-120.75"),
            datetime(2026, 4, 5, 6, 7, 8, 123456),
            b"\x00\xffy",
        )
        await query("INSERT INTO icoria_probe VALUES (1,'a',%s,%s,%s,%s)", *values)
        for statement, state in [
            ("INSERT INTO icoria_probe (id,v) VALUES (1,'b')", "23505"),
            ("INSERT INTO icoria_probe (id,v) VALUES (2,NULL)", "23502"),
            ("SELECT * FROM icoria_probe_missing", "42P01"),
        ]:
            await query("SAVEPOINT sp")
            for sql, expected in [(statement, state), ("SELECT 1", "25P02")]:
                try:
                    await query(sql)
                except (psycopg.Error, asyncpg.PostgresError) as exc:
                    if exc.sqlstate != expected:
                        raise
                else:
                    raise AssertionError(f"SQLSTATE {expected} tidak diterima")
            await query("ROLLBACK TO sp")
            rows = await query("SELECT u,n,ts,b FROM icoria_probe WHERE id=%s", 1)
            if rows != [values]:
                raise AssertionError("nilai setelah ROLLBACK TO tidak cocok")
            await query("RELEASE sp")
    finally:
        await query("ROLLBACK")


async def bulk_copy(conn):
    # Data lebih besar dari buffer keluaran 64 KiB dan memuat UTF-8 multibita.
    data = "".join(f"{i}\tbaris-{i}-é\n" for i in range(1, 5001)).encode()
    await conn.execute("BEGIN")
    try:
        await conn.execute("CREATE TABLE icoria_bulk (id INT PRIMARY KEY, v TEXT)")
        async with conn.cursor() as cur:
            async with cur.copy("COPY icoria_bulk FROM STDIN") as copy:
                await copy.write(data)
            await cur.execute("SAVEPOINT sebelum_indeks")
            await cur.execute("CREATE UNIQUE INDEX icoria_bulk_v ON icoria_bulk(v)")
            await cur.execute("ROLLBACK TO sebelum_indeks")
            await cur.execute("CREATE UNIQUE INDEX icoria_bulk_v ON icoria_bulk(v)")
            await cur.execute("SELECT id FROM icoria_bulk WHERE v=%s", ("baris-5000-é",))
            if await cur.fetchall() != [(5000,)]:
                raise AssertionError("hasil indeks setelah COPY tidak cocok")
            result = bytearray()
            async with cur.copy("COPY (SELECT id,v FROM icoria_bulk ORDER BY id) TO STDOUT") as copy:
                async for chunk in copy:
                    result.extend(chunk)
            if result != data:
                raise AssertionError("hasil COPY TO tidak cocok")
    finally:
        await conn.execute("ROLLBACK")


async def main():
    options = dict(
        host="127.0.0.1",
        port=int(os.environ["PGPORT"]),
        user=os.environ["PGUSER"],
        password=os.environ["PGPASSWORD"],
    )
    database = os.environ["PGDATABASE"]
    async with await psycopg.AsyncConnection.connect(
        **options, dbname=database, sslmode="require", autocommit=True
    ) as conn:
        async def psy_query(sql, *args):
            cur = await conn.execute(sql, args, prepare=True, binary=True)
            return await cur.fetchall() if cur.description else []

        await scenario(psy_query)
        await bulk_copy(conn)
        print("psycopg", psycopg.__version__, "OK")

    client = await asyncpg.connect(**options, database=database, ssl="require")
    try:
        async def async_query(sql, *args):
            for i in range(len(args)):
                sql = sql.replace("%s", f"${i + 1}", 1)
            return [tuple(row) for row in await client.fetch(sql, *args)]

        await scenario(async_query)
        print("asyncpg", asyncpg.__version__, "OK")
    finally:
        await client.close()


if __name__ == "__main__":
    asyncio.run(asyncio.wait_for(main(), timeout=30))
