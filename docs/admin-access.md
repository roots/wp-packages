# Admin Access

## Security Model

Admin access is protected by in-app authentication. Email/password login and admin authorization are required for all protected `/admin/*` routes.

**Note:** The app always trusts `X-Real-IP` / `X-Forwarded-For` headers for client IP resolution (used for login rate limiting and telemetry dedupe). It must be deployed behind a trusted reverse proxy (Caddy) — never exposed directly to the internet. Caddy sets `X-Real-IP` from Cloudflare's `CF-Connecting-IP`, which it only trusts from the ranges in `cloudflare_ip_ranges` (`deploy/ansible/group_vars/production/main.yml`).

Login and API rate limits apply per client IP; IPv6 clients are grouped by /64.

## Admin Bootstrap

### Create initial admin user

```bash
echo 'secure-password' | wppackages admin create --email admin@example.com --name "Admin" --password-stdin
```

### Promote existing user to admin

```bash
wppackages admin promote --email user@example.com
```

### Reset admin password

```bash
echo 'new-password' | wppackages admin reset-password --email admin@example.com --password-stdin
```

## Login/Logout

- **Login:** `GET /admin/login` renders a login form. `POST /admin/login` authenticates with email/password and creates a server-side session.
- **Logout:** `POST /admin/logout` destroys the session and clears the cookie.
- **Session cookie:** `session`, HttpOnly, Secure (in production), SameSite=Lax.
- **Session lifetime:** configurable via `SESSION_LIFETIME_MINUTES` (default 7200 minutes / 5 days).

## Session Cleanup

Expired sessions accumulate in the `sessions` table. Clean them periodically:

```bash
wppackages cleanup-sessions
```

Run via systemd timer or cron (daily recommended).

## Emergency Password Reset

If locked out of the admin panel:

```bash
# SSH to the server
ssh deploy@your-server

# Reset the password
echo 'new-password' | wppackages admin reset-password --email admin@example.com --password-stdin
```

No database access or application restart required.
