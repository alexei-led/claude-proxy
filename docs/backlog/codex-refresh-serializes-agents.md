---
worth: later
where: internal/chatgpt/codex.go:135
added: 2026-11-30
---

# Credential renewal serializes same-account agents across network I/O

The Codex per-source mutex is not context-aware and is held through lock acquisition, renewal, and persistence. The exchange can take 30 seconds, and the file lock can add 10 seconds. The plan registration path also holds an exclusive flock during the exchange.

Unknown: whether users observe these stalls. `docs/design.md:61` also says the lock serializes writes and not the network exchange, which needs reconciliation with the code. Collect evidence of stalls before a rework of this tested state machine.
