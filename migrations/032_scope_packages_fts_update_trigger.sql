-- +goose Up
-- Only resync the FTS index when an indexed column actually changes. The
-- trigger used to fire on every UPDATE of packages (install counters, sync
-- state, deployed_hash, ...), deleting and reinserting the FTS entry each time
-- while holding the database write lock. The WHEN clause also skips pipeline
-- upserts that rewrite an unchanged description.
DROP TRIGGER packages_fts_update;

-- +goose StatementBegin
CREATE TRIGGER packages_fts_update AFTER UPDATE OF name, display_name, description ON packages
WHEN OLD.name IS NOT NEW.name
    OR OLD.display_name IS NOT NEW.display_name
    OR OLD.description IS NOT NEW.description
BEGIN
    INSERT INTO packages_fts(packages_fts, rowid, name, display_name, description)
        VALUES ('delete', OLD.id, OLD.name, COALESCE(OLD.display_name, ''), COALESCE(OLD.description, ''));
    INSERT INTO packages_fts(rowid, name, display_name, description)
        VALUES (NEW.id, NEW.name, COALESCE(NEW.display_name, ''), COALESCE(NEW.description, ''));
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER packages_fts_update;

-- +goose StatementBegin
CREATE TRIGGER packages_fts_update AFTER UPDATE ON packages BEGIN
    INSERT INTO packages_fts(packages_fts, rowid, name, display_name, description)
        VALUES ('delete', OLD.id, OLD.name, COALESCE(OLD.display_name, ''), COALESCE(OLD.description, ''));
    INSERT INTO packages_fts(rowid, name, display_name, description)
        VALUES (NEW.id, NEW.name, COALESCE(NEW.display_name, ''), COALESCE(NEW.description, ''));
END;
-- +goose StatementEnd
