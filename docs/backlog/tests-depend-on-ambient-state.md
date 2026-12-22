---
worth: yes
where: internal/chatgpt/codex.go:44
added: 2026-11-30
---

# Package-global test hooks block parallel tests

Priority: low.

Tests replace package globals to reach fake services and to shorten waits:
`client`, `codexTokenEndpoint`, `codexRotationWait` and `codexPersistRetry` in `internal/chatgpt`,
and `codexEndpoint` in `internal/relay/config.go`. Such tests cannot run in parallel.

Fix: capture endpoint, client and timing dependencies per instance at construction.
`CodexSource` already does this for `client` and `tokenURL`.
