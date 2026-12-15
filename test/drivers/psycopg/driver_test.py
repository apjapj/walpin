# psycopg 3 through the walpin proxy, while the tenant moves between clusters.
# Each check opens its own connections, so one failure does not hide the next.
import sys
import threading
import time

import psycopg

DSN = "host=127.0.0.1 port=6432 dbname=acme user=postgres sslmode=disable"
UPSERT = ("INSERT INTO items (tenant, k, v) VALUES ('acme', %s, %s)"
          " ON CONFLICT (tenant, k) DO UPDATE SET v = excluded.v")
failed = 0


def check(name, f):
    global failed
    try:
        f()
        print("ok    " + name)
    except Exception as e:  # noqa: BLE001 - every failure is reported
        failed += 1
        print("FAIL  " + name + ": " + str(e).replace("\n", " "))


def expect(got, want):
    if got != want:
        raise AssertionError(f"got {got!r}, want {want!r}")


def value(c, k):
    return c.execute("SELECT v FROM items WHERE tenant = 'acme' AND k = %s", (k,)).fetchone()[0]


def moving(threshold):
    # Repeats one statement with pauses that let the pin go and the ramp move,
    # so both clusters are used.
    with psycopg.connect(DSN, autocommit=True, prepare_threshold=threshold) as c:
        servers = set()
        key = f"py-repeat-{threshold}"
        for i in range(80):
            c.execute(UPSERT, (key, i))
            v, host = c.execute("SELECT v, host(inet_server_addr()) FROM items"
                                " WHERE tenant = 'acme' AND k = %s", (key,)).fetchone()
            expect(v, i)
            servers.add(host)
            if i % 10 == 9:
                time.sleep(1.5)
        expect(len(servers), 2)


def transactions():
    with psycopg.connect(DSN, autocommit=True) as c:
        with c.transaction():
            c.execute(UPSERT, ("py-tx", 1))
        try:
            with c.transaction():
                c.execute(UPSERT, ("py-tx", 2))
                raise RuntimeError("roll back")
        except RuntimeError:
            pass
        with c.transaction():
            c.execute(UPSERT, ("py-tx", 3))
            try:
                with c.transaction():  # a savepoint
                    c.execute(UPSERT, ("py-tx", 4))
                    raise RuntimeError("roll back to the savepoint")
            except RuntimeError:
                pass
        expect(value(c, "py-tx"), 3)


def error_then_reuse():
    with psycopg.connect(DSN, autocommit=True) as c:
        try:
            with c.transaction():
                c.execute("SELECT 1/0")
            raise AssertionError("no error")
        except psycopg.errors.DivisionByZero:
            pass
        expect(c.execute("SELECT 1").fetchone()[0], 1)


def copy_in_and_out():
    with psycopg.connect(DSN, autocommit=True) as c:
        with c.transaction():
            c.execute("DELETE FROM items WHERE tenant = 'acme' AND k LIKE 'py-copy-%'")
            with c.cursor().copy("COPY items (tenant, k, v) FROM STDIN") as cp:
                for i in range(50):
                    cp.write_row(("acme", f"py-copy-{i}", i))
        got = []
        with c.cursor().copy("COPY (SELECT v FROM items WHERE tenant = 'acme'"
                             " AND k LIKE 'py-copy-%' ORDER BY v) TO STDOUT") as cp:
            for row in cp.rows():
                got.append(int(row[0]))
        expect(got, list(range(50)))


def cancel():
    with psycopg.connect(DSN, autocommit=True) as c:
        threading.Timer(0.5, c.cancel).start()
        try:
            c.execute("SELECT pg_sleep(10)")
            raise AssertionError("not cancelled")
        except psycopg.errors.QueryCanceled:
            pass
        expect(c.execute("SELECT 1").fetchone()[0], 1)


def pipeline():
    with psycopg.connect(DSN, autocommit=True) as c:
        with c.pipeline():
            cursors = [c.execute("SELECT %s::int", (i,)) for i in range(20)]
        expect([x.fetchone()[0] for x in cursors], list(range(20)))


def applied_settings():
    # Login settings reach every transaction; so does a later change.
    with psycopg.connect(DSN + " options='-c search_path=pg_catalog -c statement_timeout=1234'", autocommit=True) as c:
        for _ in range(3):
            with c.transaction():
                expect(c.execute("SHOW search_path").fetchone()[0], "pg_catalog")
                expect(c.execute("SHOW statement_timeout").fetchone()[0], "1234ms")
    with psycopg.connect(DSN, autocommit=True) as c:
        c.execute("SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE")
        for _ in range(3):
            with c.transaction():
                expect(c.execute("SHOW transaction_isolation").fetchone()[0], "serializable")
    with psycopg.connect(DSN + " options='-c search_path=pg_catalog -c default_transaction_isolation=serializable'") as c:
        expect(c.execute("SHOW search_path").fetchone()[0], "pg_catalog")
        expect(c.execute("SHOW transaction_isolation").fetchone()[0], "serializable")
        c.commit()
    with psycopg.connect(DSN, autocommit=True) as c:
        c.isolation_level = psycopg.IsolationLevel.SERIALIZABLE
        with c.transaction():
            expect(c.execute("SHOW transaction_isolation").fetchone()[0], "serializable")


def eight_connections():
    errors = []

    def work(n):
        try:
            with psycopg.connect(DSN, autocommit=True) as c:
                for i in range(25):
                    with c.transaction():
                        c.execute(UPSERT, (f"py-par-{n}", i))
                    expect(value(c, f"py-par-{n}"), i)
        except Exception as e:  # noqa: BLE001
            errors.append(e)

    threads = [threading.Thread(target=work, args=(n,)) for n in range(8)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(120)
    if errors:
        raise errors[0]


check("server-side prepared statements across a moving tenant", lambda: moving(0))
check("the same, without prepared statements", lambda: moving(None))
check("transaction commit, rollback and savepoint", transactions)
check("error in a transaction, then the connection is reused", error_then_reuse)
check("COPY in and out", copy_in_and_out)
check("cancel, then the connection works", cancel)
check("pipeline mode", pipeline)
check("settings apply inside transactions", applied_settings)
check("eight connections, each reading its own writes", eight_connections)
print("all checks passed" if failed == 0 else f"{failed} checks failed")
sys.exit(1 if failed else 0)
