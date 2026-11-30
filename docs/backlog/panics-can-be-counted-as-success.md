---
worth: done
where: internal/relay/server.go:134
added: 2026-11-30
---

# A recovered panic can be logged and counted as success

Status: done. The relay now records unexpected panics as `internal_error` and re-panics with the original value.

Priority: medium.

`finishRequest` recovers every panic but distinguishes only `http.ErrAbortHandler`. Any other panic passes through the normal outcome calculation before the re-panic.

A translator panic before headers can produce status 0 and outcome `ok`, while the connection actually dies.

Fix: assign non-abort panics an `internal_error` outcome and a failure log level before the re-panic. Add a test with an injected panic.
