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

-- The newest pin store seen, for a PostgreSQL pin store. Only the runner writes
-- it. Never published, like holders. To use a new store on purpose, stop all
-- writers, let replication catch up both ways and delete the row on both.
CREATE TABLE IF NOT EXISTS walpin.store (
    one     boolean PRIMARY KEY DEFAULT true CHECK (one),
    system  text NOT NULL,
    claimed integer NOT NULL,
    settled integer NOT NULL DEFAULT 0
);

-- Roles. Clients' SQL runs as the proxy's role, so it must be a role of its own,
-- not a superuser and not an owner of these objects, with only:
--   GRANT USAGE ON SCHEMA walpin TO <proxy>;
--   GRANT SELECT, INSERT ON walpin.holders, walpin.backends TO <proxy>;
--   GRANT SELECT ON walpin.store TO <proxy>;
-- Without UPDATE and DELETE a client cannot fence a proxy or hide its backend.
-- The runner uses another role:
--   GRANT USAGE ON SCHEMA walpin TO <runner>;
--   GRANT SELECT, INSERT, UPDATE ON walpin.holders TO <runner>;
--   GRANT SELECT, DELETE ON walpin.backends TO <runner>;
--   GRANT SELECT, INSERT, UPDATE ON walpin.store TO <runner>;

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
-- reenter is enter for a backend that enter has already recorded for this
-- holder: the same lock and the same refusal, without looking the record up.
-- Reading a backend's start time costs more than the rest of the guard when
-- there are many connections, so the proxy calls enter for the first checkout
-- of a server connection and reenter for the later ones. Only a caller that
-- knows enter succeeded on this very connection may call it. (Since 0.47.0.)
--
-- Both fail, holding nothing, if the holder is fenced or not registered.
CREATE OR REPLACE FUNCTION walpin.reenter(holder text) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_column
BEGIN
    PERFORM pg_advisory_lock_shared(2002873456, hashtext(holder));
    PERFORM 1 FROM walpin.holders h WHERE h.id = holder AND NOT h.fenced;
    IF NOT FOUND THEN
        PERFORM pg_advisory_unlock_shared(2002873456, hashtext(holder));
        RAISE EXCEPTION 'walpin: holder % is fenced or not registered', holder
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;

CREATE OR REPLACE FUNCTION walpin.enter(holder text) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
    born timestamptz;
BEGIN
    PERFORM walpin.reenter(holder);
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

-- enter, also checking the pin store that recorded the transaction. A shared
-- lock on its timeline lasts until leave, so settle_store can wait for those
-- still running under an older one. Without a recorded store anything passes.
CREATE OR REPLACE FUNCTION walpin.enter(holder text, system text, timeline integer) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
    seen walpin.store%ROWTYPE;
    why  text;
BEGIN
    PERFORM walpin.enter(holder);
    PERFORM pg_advisory_lock_shared(2002873457, timeline);
    SELECT * INTO seen FROM walpin.store;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    IF seen.system <> system OR timeline < seen.claimed THEN
        why := 'walpin: pin store is older than one already seen';
    ELSIF timeline > seen.settled THEN
        why := 'walpin: pin store failover is not recorded yet; is the runner running?';
    ELSE
        RETURN;
    END IF;
    PERFORM walpin.leave(holder, timeline);
    RAISE EXCEPTION '%', why USING ERRCODE = 'object_not_in_prerequisite_state';
END
$$;

-- The same for a backend already recorded; see walpin.reenter(holder).
CREATE OR REPLACE FUNCTION walpin.reenter(holder text, system text, timeline integer) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
    seen walpin.store%ROWTYPE;
    why  text;
BEGIN
    PERFORM walpin.reenter(holder);
    PERFORM pg_advisory_lock_shared(2002873457, timeline);
    SELECT * INTO seen FROM walpin.store;
    IF NOT FOUND THEN
        RETURN;
    END IF;
    IF seen.system <> system OR timeline < seen.claimed THEN
        why := 'walpin: pin store is older than one already seen';
    ELSIF timeline > seen.settled THEN
        why := 'walpin: pin store failover is not recorded yet; is the runner running?';
    ELSE
        RETURN;
    END IF;
    PERFORM walpin.leave(holder, timeline);
    RAISE EXCEPTION '%', why USING ERRCODE = 'object_not_in_prerequisite_state';
END
$$;

CREATE OR REPLACE FUNCTION walpin.leave(holder text, timeline integer) RETURNS void
LANGUAGE sql AS $$
    SELECT pg_advisory_unlock_shared(2002873457, timeline);
    SELECT walpin.leave(holder)
$$;

-- Records a newer timeline, from which moment older ones are refused. Run it on
-- both clusters and commit, then await_store on both, then settle_store on both.
CREATE OR REPLACE FUNCTION walpin.claim_store(system text, timeline integer) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
DECLARE
    seen walpin.store%ROWTYPE;
BEGIN
    SELECT * INTO seen FROM walpin.store;
    IF NOT FOUND THEN
        -- Nothing was refused until now, so the first one runs at once.
        INSERT INTO walpin.store (system, claimed, settled) VALUES (system, timeline, timeline)
        ON CONFLICT (one) DO NOTHING;
    ELSIF seen.system = system AND seen.claimed < timeline THEN
        UPDATE walpin.store s SET claimed = timeline WHERE s.claimed < timeline;
    END IF;
    SELECT * INTO seen FROM walpin.store;
    IF seen.system <> system OR seen.claimed > timeline THEN
        RAISE EXCEPTION 'walpin: pin store is older than one already seen'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
END
$$;

-- Returns once no connection is entered under an older timeline. Set
-- lock_timeout first. Await on both clusters before settling either.
CREATE OR REPLACE FUNCTION walpin.await_store(timeline integer) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    FOR older IN 1 .. timeline - 1 LOOP
        PERFORM pg_advisory_lock(2002873457, older);
        PERFORM pg_advisory_unlock(2002873457, older);
    END LOOP;
END
$$;

-- Lets the claimed timeline run.
CREATE OR REPLACE FUNCTION walpin.settle_store(system text, timeline integer) RETURNS void
LANGUAGE plpgsql AS $$
#variable_conflict use_variable
BEGIN
    UPDATE walpin.store s SET settled = timeline
    WHERE s.system = system AND s.claimed = timeline AND s.settled < timeline;
END
$$;
