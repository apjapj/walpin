-- walpin's fence against dead proxies. Install on BOTH clusters.
--
-- Never add these objects to a publication, including through FOR ALL TABLES:
-- each cluster keeps its own fence state.
CREATE SCHEMA IF NOT EXISTS walpin;

CREATE TABLE IF NOT EXISTS walpin.holders (
    id     text PRIMARY KEY,
    fenced boolean NOT NULL DEFAULT false
);

-- Every server connection a proxy has used. The reaper waits until the backends
-- of a dead proxy have exited. Never published, like holders.
CREATE TABLE IF NOT EXISTS walpin.backends (
    holder  text NOT NULL,
    pid     integer NOT NULL,
    started timestamptz NOT NULL,
    PRIMARY KEY (holder, pid, started)
);

-- Roles. Clients' SQL runs as the proxy's role, so it must be a role of its own,
-- not a superuser and not an owner of these objects, with only:
--   GRANT USAGE ON SCHEMA walpin TO <proxy>;
--   GRANT SELECT, INSERT ON walpin.holders, walpin.backends TO <proxy>;
-- Without UPDATE and DELETE a client cannot fence a proxy or hide its backend.
-- The runner uses another role:
--   GRANT USAGE ON SCHEMA walpin TO <runner>;
--   GRANT SELECT, INSERT, UPDATE ON walpin.holders TO <runner>;
--   GRANT SELECT, DELETE ON walpin.backends TO <runner>;

-- Call once when a proxy starts. It never lifts an existing fence.
CREATE OR REPLACE FUNCTION walpin.register(holder text) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO walpin.holders (id) VALUES (holder) ON CONFLICT (id) DO NOTHING
$$;

-- Call inside every transaction, before anything else. The share lock lasts
-- until the transaction ends, so fencing waits for it.
CREATE OR REPLACE FUNCTION walpin.guard(holder text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM walpin.holders h WHERE h.id = holder AND NOT h.fenced FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'walpin: holder % is fenced or not registered', holder
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;

-- Returns once no guarded transaction of this holder is running; none can start
-- afterwards. Run it in its own transaction, then read pg_current_wal_lsn().
-- Also fences a holder that never registered.
CREATE OR REPLACE FUNCTION walpin.fence(holder text) RETURNS void
LANGUAGE sql AS $$
    INSERT INTO walpin.holders (id, fenced) VALUES (holder, true)
    ON CONFLICT (id) DO UPDATE SET fenced = true
$$;

-- The proxy's guard. It holds a shared advisory lock on the holder for as long
-- as it has a connection checked out, so it covers autocommit statements and
-- does not depend on the client's transaction. Advisory locks are per session
-- and survive a failed transaction, so every path must call leave, or end the
-- connection. The first key is a fixed namespace for walpin ('walp').
--
-- enter also records this backend, once, before any client SQL can run on it. A
-- client can release the lock; it cannot remove that record.
--
-- enter fails, holding nothing, if the holder is fenced or not registered.
CREATE OR REPLACE FUNCTION walpin.enter(holder text) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    born timestamptz;
BEGIN
    PERFORM pg_advisory_lock_shared(2002873456, hashtext(holder));
    PERFORM 1 FROM walpin.holders h WHERE h.id = holder AND NOT h.fenced;
    IF NOT FOUND THEN
        PERFORM pg_advisory_unlock_shared(2002873456, hashtext(holder));
        RAISE EXCEPTION 'walpin: holder % is fenced or not registered', holder
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    SELECT s.backend_start INTO born FROM pg_stat_get_activity(pg_backend_pid()) s;
    IF NOT EXISTS (SELECT 1 FROM walpin.backends b
                   WHERE b.holder = enter.holder AND b.pid = pg_backend_pid() AND b.started = born) THEN
        INSERT INTO walpin.backends VALUES (enter.holder, pg_backend_pid(), born)
        ON CONFLICT DO NOTHING;
    END IF;
END
$$;

CREATE OR REPLACE FUNCTION walpin.leave(holder text) RETURNS void
LANGUAGE sql AS $$
    SELECT pg_advisory_unlock_shared(2002873456, hashtext(holder))
$$;

-- Returns once no connection holds the holder through enter. Call it after
-- walpin.fence has committed, so that no later enter can succeed; set
-- lock_timeout first, or it waits as long as the connections last.
CREATE OR REPLACE FUNCTION walpin.await_idle(holder text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_advisory_lock(2002873456, hashtext(holder));
    PERFORM pg_advisory_unlock(2002873456, hashtext(holder));
END
$$;
