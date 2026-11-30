---
worth: done
where: internal/relay/forward.go:44
added: 2026-11-30
---

# Logs and client errors flatten distinct failure causes

Status: done. The relay now records bounded failure origins and causes. Credential failures are separate from local capacity limits.

Priority: medium.

The ReverseProxy error log goes to `io.Discard`. A rejected gateway redirect, a TLS failure, and a DNS failure all become `upstream_unreachable`. ChatGPT failure bodies select only a status code, so `usage_limit_reached` and a transient rate limit both surface as 429. A credential-service 503 is counted as local `busy`.

Each cause needs a different operator action, but the record does not distinguish them.

Fix: record bounded cause enums such as `redirect_rejected`, `tls`, and `dial`. Preserve an allowlisted `upstream_code`. Classify outcomes by failure origin, not by status alone. Keep raw bodies and headers out of logs.
