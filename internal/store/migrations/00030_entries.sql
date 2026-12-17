-- Entries: structured data a consumer keeps on a node, as a map from a
-- namespace and a key to a JSON value. See the Entries section of
-- docs/domain-model.md and docs/adrs/019-entries-and-traits.md.
--
-- An entry is set and replaced in place, and removed by deleting its row:
-- the event log keeps every value it held, as it keeps a removed edge.
-- Skift never reads a value's meaning, so the schema checks only that
-- there is one.

-- +goose Up

CREATE TABLE entries (
    org_id     text        NOT NULL,
    node_id    text        NOT NULL,
    namespace  text        NOT NULL,
    key        text        NOT NULL,
    value      jsonb       NOT NULL,
    written_by text        NOT NULL,
    written_at timestamptz NOT NULL DEFAULT now(),

    -- One value per key: a vote cast twice is one row. The key leads with
    -- the node and namespace, so a node's entries, and its count per
    -- namespace, are an index range.
    CONSTRAINT entries_pkey              PRIMARY KEY (node_id, namespace, key),
    CONSTRAINT entries_node_fkey         FOREIGN KEY (org_id, node_id)
        REFERENCES nodes (org_id, id),
    CONSTRAINT entries_written_by_fkey   FOREIGN KEY (org_id, written_by)
        REFERENCES principals (org_id, id),
    CONSTRAINT entries_namespace_nonempty CHECK (namespace <> ''),
    CONSTRAINT entries_key_nonempty      CHECK (key <> ''),
    CONSTRAINT entries_value_not_null    CHECK (jsonb_typeof(value) <> 'null')
);

-- +goose Down

DROP TABLE entries;
