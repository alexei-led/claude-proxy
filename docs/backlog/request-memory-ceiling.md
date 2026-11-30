---
worth: later
where: internal/relay/server.go:21
added: 2026-11-30
---

# Request memory ceiling is high at the configured concurrency limit

Each admitted body is buffered up to 32 MiB, and plan conversion retains several copies through streaming. Eight maximum-size native requests hold about 256 MiB before plan copies. The permitted `max_inflight` of 64 raises the raw total to about 2 GiB.

Unknown: real payload sizes and `max_inflight` values in use. Measure production memory before choosing between a memory-budget admission rule, tiered body limits, or the status quo.
