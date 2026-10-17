-- Creates (or updates) the Postgres role locked_mover_ro, which locked-mover
-- uses to find locked assets, which no API key can see: CONNECT to immich,
-- SELECT on asset, nothing else. Run once, as the superuser, through
-- db-role.sh, after Immich has started at least once (its migrations create
-- asset).
--
-- Safe to repeat: an existing role only gets its password reset and the
-- grants reapplied. The grant is lost if the table is dropped and recreated,
-- as in a restore into a database without this role. locked-mover then
-- reports "permission denied": run it again.

-- The password comes from the environment, so it is in no command line.
\set pw `printf %s "$LOCKED_MOVER_DB_PASSWORD"`

SELECT 'CREATE ROLE locked_mover_ro LOGIN'
 WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'locked_mover_ro') \gexec
ALTER ROLE locked_mover_ro LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD :'pw';
-- Belt and braces: the role's sessions start read-only too.
ALTER ROLE locked_mover_ro SET default_transaction_read_only = on;
GRANT CONNECT ON DATABASE immich TO locked_mover_ro;
GRANT USAGE ON SCHEMA public TO locked_mover_ro;
GRANT SELECT ON public.asset TO locked_mover_ro;
\echo locked_mover_ro can read asset
