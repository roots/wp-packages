# Telemetry

Install telemetry records installs via Composer's `notify-batch` mechanism.

## Goal

- Count installs initiated through WP Packages package metadata.
- No impact on download latency (notification is sent after install).
- Avoid counting rapid duplicate retries from the same client.

## How It Works

Composer has built-in support for install notifications. When `packages.json` includes a `notify-batch` URL, the Composer client POSTs install data after downloading packages.

### packages.json

```json
{
  "notify-batch": "https://app.example.com/downloads",
  "packages": [],
  ...
}
```

The `notify-batch` URL must be absolute and point to the app domain (not the R2/CDN domain).

### Notification Flow

1. Composer resolves and downloads packages directly from WordPress.org (dist URLs point to `downloads.wordpress.org`).
2. After install, Composer POSTs to `/downloads` with the list of installed packages.
3. The app appends the events to a local spool and responds; a background ingester in `serve` moves them into `install_events` (see [Durable ingestion](#durable-ingestion)).
4. If the server is unreachable, the install still succeeds, but Composer gives up after 3 seconds and never retries, so that notification is lost.

### POST Format

Composer sends:

```json
{
  "downloads": [
    {"name": "wp-plugin/akismet", "version": "5.0.0"},
    {"name": "wp-theme/astra", "version": "4.0.0"}
  ]
}
```

### Response

```json
{"status": "ok"}
```

Always returns `200` — best-effort, non-blocking for client workflows.

## Event Ingestion

Data model:

- Table: `install_events`
- Columns: `package_id`, `version`, `ip_hash`, `user_agent_hash`, `dedupe_bucket`, `dedupe_hash`, `created_at`

### Dedupe Strategy (SQLite)

Uses a rolling time bucket and unique constraint instead of advisory locks:

```
dedupe_bucket = floor(received_unix_timestamp / dedupe_window_seconds)
dedupe_hash   = sha256(ip_hash + package_id + version + user_agent_hash)
```

- Unique constraint on `(dedupe_hash, dedupe_bucket)`.
- Ingest via `INSERT OR IGNORE` — duplicates within the same bucket are silently dropped.
- Default `dedupe_window_seconds`: `3600` (1 hour).
- `ip_hash` is an HMAC of the client IP, keyed with a random value generated at server startup and never stored, so it can't be reversed to an IP. Hashes from before and after a restart aren't comparable.

### Client IP

The client IP comes from Cloudflare: Caddy reads `CF-Connecting-IP`, trusting it only from `cloudflare_ip_ranges` (`deploy/ansible/group_vars/production/main.yml`), and passes it on as `X-Real-IP`. If Cloudflare adds a range, update that list and provision; until then every client arriving through the new range shares a Cloudflare IP, so their installs are deduped together and they share login and API rate limits.

### Tradeoffs

- Dedupe at bucket granularity (close to the Laravel app's rolling-window behavior).
- A client that repeats an install just before and just after a server restart is counted twice.
- Simpler and lock-free under SQLite's write serialization.
- `created_at` and the dedupe bucket come from when the request was received, not when the event was ingested, so replaying a spooled event is a no-op.

### Durable ingestion

Composer's notify request times out after 3 seconds and is never retried, so an event not stored while the request is open is lost for good. The main database's write lock is shared with the pipeline and hourly jobs, so `/downloads` never writes to it:

- The handler appends the batch (up to 1000 packages; Composer sends every installed package from the repository in one request) to `install_spool.db`, next to the main database (`/srv/wp-packages/shared/storage/install_spool.db` in production, `synchronous=FULL`), and only then responds. Only the server process opens this file, so nothing else can hold its lock, and a client disconnect can't cancel the write. Names outside `wp-plugin/*` and `wp-theme/*` are dropped before they reach disk.
- A background ingester moves spooled events into `install_events` in batches of up to 500, one main-database transaction per batch, and deletes them from the spool only after that commits. A crash in between replays the batch, which `INSERT OR IGNORE` on `(dedupe_hash, dedupe_bucket)` ignores. Spool ids are `AUTOINCREMENT`, so they're never reused. Install telemetry writes through its own main-database connection, so waiting for the write lock doesn't stall page requests. (If that connection can't be opened at startup, it shares the server's and logs an error; pages can then stall while the pipeline holds the lock.)
- On any error (lock timeout, disk, schema) the events stay spooled and the batch is retried with backoff up to 1 minute. Every failure is logged as `install ingest failed`; Sentry gets a report once failures have lasted 2 minutes, and every 10 minutes after that. Names that aren't a known package are skipped. Closed packages are counted (Composer still installs them from existing lock files).
- On shutdown the server drains in-flight requests (which finish spooling) before stopping the ingester; anything still spooled is ingested on the next start. During a `systemctl restart` the socket stays open and requests queue until the new process starts. The old one first waits up to 10 seconds for in-flight requests, so a request queued behind a slow page can still pass Composer's 3-second limit and be lost.
- At startup the server proves the spool takes writes. If SQLite reports the file corrupt, it's moved aside as `install_spool.db.broken-<unix time>` and a new one is created. For any other failure (wrong owner, disk full) the file is left in place. Either way, if there's no usable spool, or an append fails at runtime, the events are written directly to the main database (on the telemetry connection, giving up after 8 seconds so a restart never cuts one off) and the failure is logged and reported to Sentry. In that mode events can again be lost to a long-held lock.

The spool isn't replicated by Litestream; events normally sit in it for well under a second. Don't delete it: after a rollback to a release without the spool, events still in it are ingested (with their original receive time) once a release with the spool is deployed again.

To check for a backlog: `sqlite3 /srv/wp-packages/shared/storage/install_spool.db 'SELECT COUNT(*) FROM install_spool'`.

To move the server to another host, stop `wppackages.socket` and `wppackages` (the socket restarts the service on the next request otherwise), then copy `install_spool.db` along with the database, or check that the backlog query above returns 0.

If the server reported the spool unusable but left it in place (e.g. `attempt to write a readonly database`), fix the cause, e.g. `chown deploy:www-data /srv/wp-packages/shared/storage/install_spool.db*` (SQLite gives `-wal` and `-shm` the main file's permissions), then `systemctl restart wppackages`; its pending events are ingested on start.

To recover events from a `.broken-*` spool (at most what was waiting when it broke, normally under a second's worth): Ubuntu's `sqlite3` can't run `.recover`, so do that step on a machine whose `sqlite3` can (Homebrew's works), then insert the rows on the server.

```bash
# Locally
scp deploy@<host>:/srv/wp-packages/shared/storage/install_spool.db.broken-<time> broken.db
sqlite3 broken.db ".recover" | sqlite3 recovered.db
sqlite3 recovered.db ".tables"
# Only if that lists lost_and_found but not install_spool (the schema itself was damaged):
sqlite3 recovered.db "CREATE TABLE install_spool AS SELECT c1 AS package_name, c2 AS version, c3 AS ip_hash, c4 AS user_agent_hash, c5 AS received_at FROM lost_and_found WHERE nfield = 6 AND c1 LIKE 'wp-%/%';"
scp recovered.db deploy@<host>:/tmp/recovered_spool.db

# On the server, as deploy, while it runs
sqlite3 /srv/wp-packages/shared/storage/install_spool.db "ATTACH '/tmp/recovered_spool.db' AS r;
  INSERT INTO install_spool (package_name, version, ip_hash, user_agent_hash, received_at)
  SELECT package_name, version, ip_hash, user_agent_hash, received_at FROM r.install_spool;"
```

The ingester picks them up within seconds; replaying events that were already ingested is harmless.

## Aggregation

Periodic command (run hourly via systemd timer or cron):

```bash
wppackages aggregate-installs
```

Rollups written to `packages`:

| Column | Description |
|--------|-------------|
| `wp_packages_installs_total` | All-time install count |
| `wp_packages_installs_30d` | Installs in the last 30 days |
| `last_installed_at` | Timestamp of most recent install |

Install history is kept in two tables that are never pruned:

| Table | Granularity |
|-------|-------------|
| `monthly_installs` | Package, month |
| `daily_installs` | Package, day (UTC), version |

Raw `install_events` rows are deleted after 365 days, once both tables have counted them (the newest event is always kept, so its ID is never reused). That permanently drops the time of day, the IP and user agent hashes, and which packages were installed together.

Each table tracks the last event it counted in `site_meta` (`aggregate_watermark`, `aggregate_daily_watermark`). `daily_installs` is filled in batches of 50,000 event IDs, one transaction each, so the first run after it is created backfills all existing events without holding the write lock throughout. An interrupted run resumes at the last finished batch.

When reading `daily_installs`:

- `version` is what the client reported, normally Composer's normalized form (`8.3.1.0` for `8.3.1`). It isn't validated against the package's versions.
- Counts before 2026-12-21 were deduped on Cloudflare's IPs rather than the client's, so the series has a step there.

## UI Integration

Public browser and detail pages expose:

- WordPress.org download count (from package metadata).
- WP Packages install counters (when non-zero).
- Sort by Composer installs.

## Operational Notes

- The `/downloads` endpoint is lightweight — validates the POST and appends it to the spool.
- A growing spool (`sqlite3 /srv/wp-packages/shared/storage/install_spool.db "SELECT COUNT(*), MIN(received_at) FROM install_spool"`) or `install ingest failed` log lines mean events are waiting on the main database.
- If the endpoint is down, Composer installs are unaffected (users still download directly from WordPress.org).
- Stale counters indicate `aggregate-installs` hasn't run — check the timer/cron.
