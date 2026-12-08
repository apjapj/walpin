-- The two roles walpin uses on the clusters. Run on BOTH clusters, after
-- guard.sql, as a superuser. Clients' SQL runs as walpin_proxy, so give it only
-- what your application needs, and never superuser or ownership of walpin.
--
-- Then set the passwords (psql: \password walpin_proxy), and grant walpin_proxy
-- the access your application needs to its own tables and sequences.
DO $$ BEGIN CREATE ROLE walpin_proxy LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE ROLE walpin_runner LOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$;

GRANT USAGE ON SCHEMA walpin TO walpin_proxy, walpin_runner;
GRANT SELECT, INSERT ON walpin.holders, walpin.backends TO walpin_proxy;
GRANT SELECT ON walpin.store TO walpin_proxy;
GRANT SELECT, INSERT, UPDATE ON walpin.holders TO walpin_runner;
-- DELETE: the runner removes the records of backends that have exited.
GRANT SELECT, DELETE ON walpin.backends TO walpin_runner;
-- The newest pin store seen; only the runner records it.
GRANT SELECT, INSERT, UPDATE ON walpin.store TO walpin_runner;
