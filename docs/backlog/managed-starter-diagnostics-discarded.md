---
worth: yes
where: internal/managed/client.go:92
added: 2026-11-30
---

# Managed startup discards the starter diagnostics

Priority: medium.

`Ensure` sends starter stdout and stderr to `io.Discard` and returns only `cannot start managed proxy`. `StartDetached` already produces sanitized startup errors.

If the executable or its configuration identity changes, the client receives no usable cause and the broker log can be absent.

Fix: capture bounded starter stderr and return its sanitized category. Add a test for a failed start.
