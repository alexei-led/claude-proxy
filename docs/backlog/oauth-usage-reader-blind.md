---
worth: yes
where: internal/relay/auth.go:36
added: 2026-12-16
---

# Usage reader sees no tokens on Anthropic OAuth routes

Priority: medium.

On `oauth_passthrough` routes, request records and stats have no `input_tokens`, `cache_read_tokens`, `cache_write_tokens`, `stop_reason` or `body_reported_model`. All 11 broker logs on the maintainer's machine, `debug` level included, show this for every successful Claude request. Codex routes show the fields. The v0.7.0 live check had to read cache usage from the Claude Code transcript, and the `return_mark` record cannot be paired with the provider's cache read.

Cause, reproduced with a fake upstream: `outboundHeaders` clones every client header on OAuth routes, `Accept-Encoding` included. When the client asks for compression, the provider sends gzip and the relay forwards the compressed bytes. The usage tap parses only plain JSON and SSE, so it finds nothing. With `Accept-Encoding: identity` the same route records the tokens. Other auth modes copy an allowlist without `Accept-Encoding`, and the transport sets `DisableCompression`, so their responses arrive uncompressed.

Fix: drop `Accept-Encoding` in the OAuth branch of `outboundHeaders`, as the other modes do. Add a regression test with an upstream that gzips when asked: the record must carry the tokens and the client must get the uncompressed body.
