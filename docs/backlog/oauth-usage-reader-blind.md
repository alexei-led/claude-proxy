---
worth: yes
where: internal/relay/usage.go:58
added: 2026-12-16
---

# Usage reader sees no tokens on Anthropic OAuth routes

Priority: medium.

On `oauth_passthrough` routes, request records and stats have no `input_tokens`, `cache_read_tokens`, `cache_write_tokens`, `stop_reason` or `body_reported_model`. All 11 broker logs on the maintainer's machine, `debug` level included, show this for every successful Claude request. Codex routes show the fields. The v0.7.0 live check had to read cache usage from the Claude Code transcript, and the `return_mark` record cannot be paired with the provider's cache read.

Likely cause, not yet verified: these routes keep the client's `Accept-Encoding`, so the provider compresses the response. Go's transport does not decompress a response when the request set that header, and the tap parses only plain JSON and SSE.

Fix: confirm the response `Content-Encoding` with a fake upstream that compresses. Then either decompress a copy inside the tap, or send `Accept-Encoding: gzip` upstream and return the response uncompressed. Add a test with a gzip SSE response.
