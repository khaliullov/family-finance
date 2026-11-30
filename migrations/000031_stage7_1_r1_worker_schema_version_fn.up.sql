BEGIN;

-- Narrow read-only SECURITY DEFINER accessor so the least-privilege family_worker
-- role can verify current schema migration status at startup without broad SELECT
-- privileges on public.schema_migrations.
CREATE FUNCTION queue_sec.get_schema_migration_status()
RETURNS TABLE (version BIGINT, dirty BOOLEAN)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
    SELECT sm.version, sm.dirty
    FROM public.schema_migrations sm
    ORDER BY sm.version DESC
    LIMIT 1;
$$;

ALTER FUNCTION queue_sec.get_schema_migration_status() OWNER TO family_admin;

REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM PUBLIC;
REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM family_app;
GRANT EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() TO family_admin;
GRANT EXECUTE ON FUNCTION queue_sec.get_schema_migration_status() TO family_worker;

COMMIT;
