-- Removes what guard.sql and roles.sql created, at the end of a migration.
-- Run as a superuser on BOTH clusters, in every database where guard.sql was
-- run, AFTER the proxies and runners have stopped (docs/runbook-migration.md,
-- "Ending the migration"). It can be run again: what is gone is skipped.
--
-- It does not touch replication, your tables, or the pin store.
--
-- It is one statement, so it does everything or nothing:
--   1. stops if walpin_proxy or walpin_runner owns anything outside the walpin
--      schema. These roles must own nothing; taking their privileges away
--      (step 3) would otherwise drop what they own.
--   2. drops the walpin schema;
--   3. takes away the privileges the roles hold in this database, yours to
--      walpin_proxy on your own tables included: a role with privileges cannot
--      be dropped;
--   4. drops the roles. Roles belong to the whole cluster: if one still has
--      privileges in another database, this fails, names that database, and
--      nothing is changed. Run this file there first.
DO $$
DECLARE r text; n bigint;
BEGIN
  FOREACH r IN ARRAY ARRAY['walpin_proxy', 'walpin_runner'] LOOP
    CONTINUE WHEN NOT EXISTS (SELECT FROM pg_roles WHERE rolname = r);
    SELECT (SELECT count(*) FROM pg_class c JOIN pg_roles o ON o.oid = c.relowner
              JOIN pg_namespace s ON s.oid = c.relnamespace
             WHERE o.rolname = r AND s.nspname <> 'walpin' AND c.relkind NOT IN ('i', 'I', 't'))
         + (SELECT count(*) FROM pg_proc p JOIN pg_roles o ON o.oid = p.proowner
              JOIN pg_namespace s ON s.oid = p.pronamespace WHERE o.rolname = r AND s.nspname <> 'walpin')
         + (SELECT count(*) FROM pg_namespace s JOIN pg_roles o ON o.oid = s.nspowner
             WHERE o.rolname = r AND s.nspname <> 'walpin')
      INTO n;
    IF n > 0 THEN
      RAISE EXCEPTION 'role % owns % objects in database %: nothing was changed. Give them to another role first (REASSIGN OWNED BY % TO ...)',
        r, n, current_database(), r;
    END IF;
  END LOOP;
  DROP SCHEMA IF EXISTS walpin CASCADE;
  FOREACH r IN ARRAY ARRAY['walpin_proxy', 'walpin_runner'] LOOP
    CONTINUE WHEN NOT EXISTS (SELECT FROM pg_roles WHERE rolname = r);
    EXECUTE format('DROP OWNED BY %I', r);
    EXECUTE format('DROP ROLE %I', r);
  END LOOP;
END $$;
