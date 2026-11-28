-- name: InsertResourceAudit :exec
INSERT INTO sys_audit (at, table_name, record_key, field, old_value, new_value, record_version, actor, source, request_id, org_id)
SELECT sqlc.arg(at)::timestamptz, 'resources', sqlc.arg(record_key)::text, d.field, d.old_value, d.new_value,
       sqlc.arg(version)::bigint, sqlc.arg(actor)::text, sqlc.arg(source)::text, sqlc.arg(request_id)::text,
       sqlc.arg(org_id)::text
FROM audit_json_diff(
	(SELECT convert_from(h.value, 'UTF8')::jsonb FROM resource_history h
	 WHERE h.org_id = sqlc.arg(org_id)::text AND h.kind = sqlc.arg(kind)::text AND h.version = sqlc.arg(previous_version)::bigint),
	convert_from(sqlc.arg(value)::bytea, 'UTF8')::jsonb
) d
ORDER BY d.field;

-- name: LockAuditRecord :exec
-- Serialises a read-modify-write on one audited record so the old side the
-- audit row reports cannot change between the read and the write. Row locks
-- cannot hold a key that does not exist yet; this can.
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(table_name)::text || ':' || sqlc.arg(record_key)::text, 0));

-- name: InsertAudit :exec
-- The generic write for tables that are not control-plane resources. Callers
-- pass the table's own name as table_name; old_value is nil for a create and
-- new_value nil for a delete.
INSERT INTO sys_audit (at, table_name, record_key, field, old_value, new_value, record_version, actor, source, request_id, org_id)
VALUES (now(), sqlc.arg(table_name)::text, sqlc.arg(record_key)::text, sqlc.arg(field)::text,
        sqlc.arg(old_value)::jsonb, sqlc.arg(new_value)::jsonb, sqlc.arg(record_version)::bigint,
        sqlc.arg(actor)::text, sqlc.arg(source)::text, sqlc.arg(request_id)::text, sqlc.arg(org_id)::text);
-- name: TryAuditPruneLock :one
-- The retention sweep's transaction-scoped lock. A second sweep skips its
-- tick rather than queuing deletes behind this one.
SELECT pg_try_advisory_xact_lock(hashtextextended('archie.audit.prune', 0));

-- name: PruneAuditEventBatch :execrows
-- One bounded delete of the observability kinds the sweep allows, oldest
-- first. The kind list is code, so no stored setting can widen it.
DELETE FROM events
WHERE id IN (
	SELECT id FROM events
	WHERE kind = ANY(sqlc.arg(kinds)::text[])
	  AND at < sqlc.arg(cutoff)::timestamptz
	ORDER BY at
	LIMIT sqlc.arg(batch)::bigint
);
