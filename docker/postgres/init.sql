-- Runs once, when the db container creates its data directory (local development).
-- Production does the same with deploy/postgres/install-postgres.sh; the difference
-- is that here aura_app logs in with a password ("dev") instead of peer authentication.
CREATE DATABASE aura;
\connect aura
\i /opt/aura/roles.sql

ALTER ROLE aura_app PASSWORD 'dev';
ALTER ROLE aura_migrator PASSWORD 'dev';
ALTER ROLE aura_readonly PASSWORD 'dev';
-- The extension the production cluster loads as well; \connect above is already in aura.
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
