-- +goose Up
-- Permanent per-version daily install counts, kept after raw install_events
-- are pruned. Created empty: aggregate-installs fills it from the existing
-- events in small batches. No ON DELETE CASCADE, so deleting a package fails
-- rather than silently erasing its history.
CREATE TABLE daily_installs (
    package_id INTEGER NOT NULL REFERENCES packages(id),
    day TEXT NOT NULL,
    version TEXT NOT NULL,
    installs INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (package_id, day, version)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE daily_installs;
DELETE FROM site_meta WHERE key = 'aggregate_daily_watermark';
