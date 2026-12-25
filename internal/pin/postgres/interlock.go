package postgres

// The interlock between a Begin and whatever takes a pin or a holder away
// (Release, a drain, Condemn) is a pair of advisory locks, since schema
// version 2. Up to version 1 a Begin took FOR KEY SHARE on its pin's row and on
// its holder's row, and the in-flight table had a foreign key to the pins,
// which takes the same lock. With many transactions of one tenant at once
// PostgreSQL then keeps the lockers of that one row in a multixact, and the
// store spent its time there (PostgreSQL 16 most of all). An advisory lock
// lives in the server's lock table: nothing is written to the row.
//
// The order matters. A Begin's locks are a statement of their own, sent in the
// same message as the Begin: the Begin's snapshot is then taken after the
// locks are held, so it sees every drain, release and condemnation it waited
// for. With the locks inside the Begin statement the snapshot is older than
// the lock, and the Begin can record a transaction under a pin that was
// released while it waited (loadlab, walpin-release-safety, mode adv1).
//
// Two tenants, or two holders, whose names hash alike share a lock. That only
// makes a Release skip one of them for a pass, or a drain wait a little longer.
//
// Proxies of walpin 0.43 may share the store while they are being replaced:
// their Begin still takes the row locks, and everything here that takes a pin
// away still takes FOR UPDATE on the row as well. A runner of 0.43 must not
// take pins away, because it does not wait for the advisory locks; the
// triggers of interlockGuard refuse it.
const (
	pinLockClass    = "2002873456" // 'walp'
	holderLockClass = "2002873457"

	// lockBegin: $1 the tenants, $2 the holder. Shared, for the transaction.
	lockBegin = `SELECT pg_advisory_xact_lock_shared(k.class, hashtext(k.name)) FROM (
  SELECT ` + holderLockClass + ` AS class, $2::text AS name
  UNION ALL SELECT DISTINCT ` + pinLockClass + `, t FROM unnest($1::text[]) t) k`

	// tryBegin: $1 the tenants, $2 the holder. It waits for the holder's
	// lock only, takes the shared lock of every tenant whose lock is free and
	// leaves their names in walpin.begin for the statement that follows. A
	// lock that an exclusive request holds or waits for is not free.
	tryBegin = `WITH h AS MATERIALIZED (
  SELECT pg_advisory_xact_lock_shared(` + holderLockClass + `, hashtext($2::text))
), d AS MATERIALIZED (
  SELECT DISTINCT t FROM unnest($1::text[]) t, h
), g AS MATERIALIZED (
  SELECT t, pg_try_advisory_xact_lock_shared(` + pinLockClass + `, hashtext(t)) AS got FROM d
)
SELECT set_config('walpin.begin', coalesce(array_agg(t) FILTER (WHERE got), '{}')::text, true) FROM g`

	// tryPins returns those of the tenants $1 that no Begin is under way for,
	// and keeps Begins for them waiting until this transaction ends.
	tryPins = `SELECT t FROM unnest($1::text[]) t WHERE pg_try_advisory_xact_lock(` + pinLockClass + `, hashtext(t)) ORDER BY t`

	// lockPinExclusive waits for the Begins under way for tenant $1.
	lockPinExclusive = `SELECT pg_advisory_xact_lock(` + pinLockClass + `, hashtext($1::text))`

	// lockHoldersExclusive waits for the Begins under way of the holders $1.
	lockHoldersExclusive = `SELECT pg_advisory_xact_lock(` + holderLockClass + `, hashtext(h)) FROM (SELECT h FROM unnest($1::text[]) h ORDER BY h) o`

	// mayDrop tells the guard triggers that this transaction took the
	// advisory locks. It lasts until the transaction ends.
	mayDrop = `SELECT set_config('walpin.interlock', 'advisory', true)`
)

// interlockGuard refuses to delete a pin or condemn a holder in a transaction
// that did not say it took the advisory locks: a runner older than 0.44.
const interlockGuard = `
CREATE FUNCTION walpin_store.interlock_guard() RETURNS trigger LANGUAGE plpgsql AS $guard$
BEGIN
	IF current_setting('walpin.interlock', true) IS DISTINCT FROM 'advisory' THEN
		RAISE EXCEPTION 'walpin: this pin store has schema version 2 or later, where a transaction is protected by an advisory lock: a runner older than walpin 0.44 must not release pins or condemn proxies on it. Upgrade the runner'
			USING ERRCODE = 'object_not_in_prerequisite_state';
	END IF;
	RETURN NULL;
END
$guard$;
CREATE TRIGGER interlock_guard BEFORE DELETE ON walpin_store.pins
	FOR EACH STATEMENT EXECUTE FUNCTION walpin_store.interlock_guard();
CREATE TRIGGER interlock_guard BEFORE UPDATE OF condemned ON walpin_store.holders
	FOR EACH STATEMENT EXECUTE FUNCTION walpin_store.interlock_guard();
`
