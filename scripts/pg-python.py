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
