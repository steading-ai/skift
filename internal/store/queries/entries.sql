-- The entry under one key, locked for the operation about to change it.
-- name: GetEntryForUpdate :one
SELECT * FROM entries
WHERE org_id = $1 AND node_id = $2 AND namespace = $3 AND key = $4
FOR UPDATE;

-- Adds an entry under a key that holds none. A concurrent insert of the
-- same key wins the race and this returns no row, so the caller reads the
-- entry that won and treats the write as a replacement of it.
-- name: InsertEntry :one
INSERT INTO entries (org_id, node_id, namespace, key, value, written_by)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT ON CONSTRAINT entries_pkey DO NOTHING
RETURNING *;

-- Replaces an entry's value, making the actor its writer. An equal value
-- is no change and returns no row: jsonb compares by value, so key order
-- and whitespace do not make two equal values differ.
-- name: ReplaceEntry :one
UPDATE entries
SET value = sqlc.arg(value), written_by = sqlc.arg(written_by), written_at = now()
WHERE org_id = $1 AND node_id = sqlc.arg(node_id)
  AND namespace = sqlc.arg(namespace) AND key = sqlc.arg(key)
  AND value IS DISTINCT FROM sqlc.arg(value)
RETURNING *;

-- name: DeleteEntry :one
DELETE FROM entries
WHERE org_id = $1 AND node_id = $2 AND namespace = $3 AND key = $4
RETURNING *;

-- A page of a node's entries in namespace then key order, optionally of
-- one namespace, after the namespace and key the previous page ended on.
-- Keyset rather than offset, so a page is not shifted by entries set or
-- removed between reads.
-- name: ListEntries :many
SELECT * FROM entries
WHERE org_id = $1 AND node_id = sqlc.arg(node_id)
  AND (sqlc.narg(namespace)::text IS NULL OR namespace = sqlc.narg(namespace))
  AND (namespace, key) > (sqlc.arg(after_namespace)::text, sqlc.arg(after_key)::text)
ORDER BY namespace, key
LIMIT sqlc.arg(page_size);

-- How many entries each namespace holds on each of the nodes, derived on
-- every read.
-- name: CountEntries :many
SELECT node_id, namespace, count(*)::bigint AS entries
FROM entries
WHERE org_id = $1 AND node_id = ANY (sqlc.arg(node_ids)::text[])
GROUP BY node_id, namespace
ORDER BY node_id, namespace;
