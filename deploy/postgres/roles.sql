-- Roles and privileges of the Aura database.
--
-- Run as the postgres superuser, connected to the aura database (not goose:
-- creating roles needs a superuser). Safe to run again.
--
--   psql -v ON_ERROR_STOP=1 -d aura -f roles.sql
--
-- Passwords are set by the caller (install-postgres.sh), never here:
--   aura_app      peer authentication through the unix socket, no password at all
--   aura_migrator scram-sha-256, password in /etc/aura/migrate.env
--   aura_readonly scram-sha-256, for debugging through an SSH tunnel
--
-- The roles:
--   aura_owner    NOLOGIN, owns the database and the schema "aura". Nobody logs in as it.
--   aura_migrator login role of cmd/migrate; every session runs as aura_owner, so
--                 the tables it creates belong to aura_owner and get the default
--                 privileges below.
--   aura_app      the API. Reads and writes the tables, cannot change the schema,
--                 and can only INSERT and SELECT in audit_log (the migration revokes the rest).
--   aura_readonly SELECT only, without password hashes and sessions.

DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_owner') THEN
    CREATE ROLE aura_owner NOLOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_migrator') THEN
    CREATE ROLE aura_migrator LOGIN IN ROLE aura_owner;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_app') THEN
    CREATE ROLE aura_app LOGIN;
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'aura_readonly') THEN
    CREATE ROLE aura_readonly LOGIN;
  END IF;
END
$$;

ALTER ROLE aura_migrator SET role = 'aura_owner';
ALTER ROLE aura_app SET search_path = aura;
ALTER ROLE aura_app SET statement_timeout = '15s';
ALTER ROLE aura_app SET lock_timeout = '5s';
ALTER ROLE aura_app SET idle_in_transaction_session_timeout = '30s';
ALTER ROLE aura_readonly SET search_path = aura;
ALTER ROLE aura_readonly SET statement_timeout = '30s';
ALTER ROLE aura_readonly SET default_transaction_read_only = on;

-- The database and its schemas. current_database() keeps this file usable for
-- any database name (tests create many).
DO $$
BEGIN
  EXECUTE format('ALTER DATABASE %I OWNER TO aura_owner', current_database());
  EXECUTE format('REVOKE ALL ON DATABASE %I FROM PUBLIC', current_database());
  EXECUTE format('GRANT CONNECT ON DATABASE %I TO aura_app, aura_migrator, aura_readonly', current_database());
END
$$;

REVOKE ALL ON SCHEMA public FROM PUBLIC;
CREATE SCHEMA IF NOT EXISTS aura AUTHORIZATION aura_owner;
GRANT USAGE ON SCHEMA aura TO aura_app, aura_readonly;

-- Everything aura_owner creates in "aura" from now on.
ALTER DEFAULT PRIVILEGES FOR ROLE aura_owner IN SCHEMA aura
  GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO aura_app;
ALTER DEFAULT PRIVILEGES FOR ROLE aura_owner IN SCHEMA aura
  GRANT USAGE, SELECT ON SEQUENCES TO aura_app;
ALTER DEFAULT PRIVILEGES FOR ROLE aura_owner IN SCHEMA aura
  GRANT SELECT ON TABLES TO aura_readonly;
