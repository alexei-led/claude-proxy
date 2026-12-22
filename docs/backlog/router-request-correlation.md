---
worth: later
where: internal/relay/log.go:125
added: 2026-12-14
---

# Match a router decision to the corresponding relay request

Priority: P2. Coordinate with `claude-model-router`.

The [request records](../configuration.md#request-records) distinguish
requested, forwarded and provider-reported models. The relay returns
`X-Relay-Request-Id`. Find out whether a supported Claude Code hook exposes
that ID for a completed request. Do not infer a match from time or model name.

Use synthetic concurrent requests, retries and interrupted streams to test the
match. Keep conflicting body and header reports separate. If the ID is missing,
show the association as unknown. Do not record prompt text or credentials, or
send local IDs upstream.
