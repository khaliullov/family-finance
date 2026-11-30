BEGIN;

REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM family_worker;
REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM family_admin;
REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM family_app;
REVOKE ALL ON FUNCTION queue_sec.get_schema_migration_status() FROM PUBLIC;

DROP FUNCTION IF EXISTS queue_sec.get_schema_migration_status();

COMMIT;
