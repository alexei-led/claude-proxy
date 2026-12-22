---
worth: maybe
where: internal/relay/process.go:39
added: 2026-11-30
---

# Unauthenticated connections have no accept-time limit

The server limits forwarding slots, not open connections. A local process can open many connections before authentication.

Fix: add a connection limit at accept time.
