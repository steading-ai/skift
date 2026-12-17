-- Traits: what a project's namespaces of entries mean, and the shape each
-- must take. See the Traits section of docs/domain-model.md and
-- docs/adrs/019-entries-and-traits.md.
--
-- A project's traits are one JSON array on its row: they are read with the
-- project, replaced whole by UpdateProject, and bounded in number, so they
-- need no table of their own. The service validates each declaration; the
-- schema checks only that the column holds an array.

-- +goose Up

ALTER TABLE projects
    ADD COLUMN traits jsonb NOT NULL DEFAULT '[]'
        CONSTRAINT projects_traits_array CHECK (jsonb_typeof(traits) = 'array');

-- +goose Down

ALTER TABLE projects DROP COLUMN traits;
