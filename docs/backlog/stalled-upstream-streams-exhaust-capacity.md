---
worth: yes
where: internal/relay/process.go:34
added: 2026-11-30
---

# Stalled upstream streams can occupy every forwarding slot

Priority: high.

The HTTP server has read timeouts but no write timeout. The transport limits only the wait for response headers. No deadline applies to an idle response body on native or plan routes. Each slot is held for the whole stream, and the default limit is 8 slots.

If eight upstreams send SSE headers and then stop, all later requests receive 429. Active streams also block managed idle shutdown.

Fix:

1. Add an upstream read-idle deadline that resets on each successful read.
2. Keep the total stream lifetime unbounded.
3. Add a connection limit at accept time, before authentication.
4. Test a silent upstream and a client that stops reading.
