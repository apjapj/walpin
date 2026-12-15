# asyncpg through the walpin proxy, while the tenant moves between clusters
# (test plan T1.2). Each check opens its own connections, so one failure does
# not hide the next. asyncpg prepares statements on the server by default.
import asyncio
import sys

import asyncpg

DSN = "postgresql://postgres@127.0.0.1:6432/acme?sslmode=disable"
UPSERT = ("INSERT INTO items (tenant, k, v) VALUES ('acme', $1, $2)"
          " ON CONFLICT (tenant, k) DO UPDATE SET v = excluded.v")
failed = 0


async def check(name, f):
    global failed
    try:
        await f()
        print("ok    " + name)
    except Exception as e:  # noqa: BLE001 - every failure is reported
        failed += 1
        print("FAIL  " + name + ": " + str(e).replace("\n", " "))


def expect(got, want):
    if got != want:
        raise AssertionError(f"got {got!r}, want {want!r}")


async def value(c, k):
    return await c.fetchval("SELECT v FROM items WHERE tenant = 'acme' AND k = $1", k)


async def moving(cache):
    # Repeats prepared statements with pauses that let the pin go and the ramp
    # move, so both clusters are used.
    c = await asyncpg.connect(DSN, statement_cache_size=cache)
    try:
        servers = set()
        key = f"ap-repeat-{cache}"
        w = await c.prepare(UPSERT)
        r = await c.prepare("SELECT v, host(inet_server_addr()) FROM items WHERE tenant = 'acme' AND k = $1")
        for i in range(80):
            await w.fetch(key, i)
            v, host = await r.fetchrow(key)
            expect(v, i)
            servers.add(host)
            if i % 10 == 9:
                await asyncio.sleep(1.5)
        expect(len(servers), 2)
    finally:
        await c.close()


async def transactions():
    c = await asyncpg.connect(DSN)
    try:
        async with c.transaction():
            await c.execute(UPSERT, "ap-tx", 1)
        try:
            async with c.transaction():
                await c.execute(UPSERT, "ap-tx", 2)
                raise RuntimeError("roll back")
        except RuntimeError:
            pass
        async with c.transaction():
            await c.execute(UPSERT, "ap-tx", 3)
            try:
                async with c.transaction():  # a savepoint
                    await c.execute(UPSERT, "ap-tx", 4)
                    raise RuntimeError("roll back to the savepoint")
            except RuntimeError:
                pass
        expect(await value(c, "ap-tx"), 3)
    finally:
        await c.close()


async def error_then_reuse():
    c = await asyncpg.connect(DSN)
    try:
        try:
            async with c.transaction():
                await c.execute("SELECT 1/0")
            raise AssertionError("no error")
        except asyncpg.exceptions.DivisionByZeroError:
            pass
        expect(await c.fetchval("SELECT 1"), 1)
    finally:
        await c.close()


async def copy_in_and_out():
    c = await asyncpg.connect(DSN)
    try:
        async with c.transaction():
            await c.execute("DELETE FROM items WHERE tenant = 'acme' AND k LIKE 'ap-copy-%'")
            await c.copy_records_to_table("items", records=[("acme", f"ap-copy-{i}", i) for i in range(50)],
                                          columns=["tenant", "k", "v"])
        rows = await c.fetch("SELECT v FROM items WHERE tenant = 'acme' AND k LIKE 'ap-copy-%' ORDER BY v")
        expect([r[0] for r in rows], list(range(50)))
    finally:
        await c.close()


async def cancel():
    c = await asyncpg.connect(DSN)
    try:
        try:
            await asyncio.wait_for(c.execute("SELECT pg_sleep(10)"), 0.5)
            raise AssertionError("not cancelled")
        except (asyncio.TimeoutError, asyncpg.exceptions.QueryCanceledError):
            pass
        expect(await asyncio.wait_for(c.fetchval("SELECT 1"), 10), 1)
    finally:
        c.terminate()


async def eight_connections():
    async def work(n):
        c = await asyncpg.connect(DSN)
        try:
            for i in range(25):
                async with c.transaction():
                    await c.execute(UPSERT, f"ap-par-{n}", i)
                expect(await value(c, f"ap-par-{n}"), i)
        finally:
            await c.close()

    await asyncio.wait_for(asyncio.gather(*(work(n) for n in range(8))), 120)


async def main():
    await check("server-side prepared statements across a moving tenant", lambda: moving(100))
    await check("the same, without the statement cache", lambda: moving(0))
    await check("transaction commit, rollback and savepoint", transactions)
    await check("error in a transaction, then the connection is reused", error_then_reuse)
    await check("COPY in and a read back", copy_in_and_out)
    await check("cancel, then the connection works", cancel)
    await check("eight connections, each reading its own writes", eight_connections)
    print("all checks passed" if failed == 0 else f"{failed} checks failed")
    sys.exit(1 if failed else 0)


asyncio.run(main())
