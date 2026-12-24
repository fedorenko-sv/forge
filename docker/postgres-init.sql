-- Init-mounted into postgres:/docker-entrypoint-initdb.d/ (fresh volume only).
-- Creates the application registry database `forge` next to the Temporal
-- databases. Safe to re-run. The registry schema itself is applied by
-- internal/registry migrations, not here.
SELECT 'CREATE DATABASE forge'
WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'forge')\gexec
