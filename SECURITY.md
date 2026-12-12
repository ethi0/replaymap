# Security

## Reporting a vulnerability

Please do not open a public issue. Use GitHub's private reporting instead:
**Security → Report a vulnerability** on the repository page. You should get an answer within a week.

## What to keep in mind when running replaymap

- replaymap has no authentication and no TLS of its own. Run it in an internal network or behind a reverse proxy
  that provides both.
- It reads `/metrics` endpoints and the Prometheus API over HTTP or HTTPS. Credentials (a bearer token, basic
  auth, a client certificate) are sent only where the config names an `auth` profile, and are read from files —
  the config itself holds no secrets.
- `/metrics` of replaymap itself is as open as the page: it shows node names and counters.
- The API answers anyone who can reach the port: the topology (names, groups, tags — not addresses or credentials)
  and the whole history. A request for a long window of history costs CPU; there is no rate limit.
- The page loads nothing from other origins (`Content-Security-Policy: default-src 'self'`) and can be embedded
  only by the origins listed in `-frame-ancestors`.
- The container runs as a non-root user on a read-only root filesystem and writes only to its history directory.
- In Kubernetes replaymap needs no access to the API; the Helm chart creates no RBAC and does not mount a service
  account token unless asked.

Only the latest release receives fixes.
