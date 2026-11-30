---
worth: yes
where: cmd/claude-proxy/connect.go:192
added: 2026-11-30
---

# connect sends the local token to an unverified listener

Priority: high.

`checkCatalog` sends `X-Claude-Proxy-Key` to the process that owns the configured loopback port. Success requires only HTTP 200 and public model IDs. Unlike `run`, this path does not authenticate the server through the private generation registry.

A different local OS user can bind the port while the broker is down. That user captures the token and can spend every configured route. A single-user machine has less exposure.

Fix:

1. Authenticate and register through the private control socket before the token is sent.
2. Require the expected generation and address.
3. Reject an unregistered listener.
4. Add a test with a fake listener that answers a valid catalog.
