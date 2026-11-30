---
worth: done
where: internal/relay/log.go:64
added: 2026-11-30
---

# Requests have no end-to-end identifier and successes leave no default record

Status: done. The relay now returns a local request ID and records it in the completion log. Successful Messages requests have a short `info` record.

Priority: high.

The access record has only the optional upstream response ID. Successful Messages requests log at `debug`, and detached brokers default to `info`. Normal traffic leaves no per-request evidence at the default level.

An operator cannot correlate client retries, streams, and upstream responses after a wrong-model reply.

Fix:

1. Generate a request ID at admission.
2. Return this ID in a response header and attach it to access, retry, and credential events.
3. Log a minimal success record at `info` and keep details at `debug`.
