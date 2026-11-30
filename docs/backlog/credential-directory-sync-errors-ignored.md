---
worth: yes
where: internal/chatgpt/codex.go:731
added: 2026-11-30
---

# Credential persistence ignores directory sync errors

Priority: low.

The persist path syncs the temporary file and renames it, but ignores open, `Sync`, and `Close` errors on the parent directory.

A crash after a reported success can lose the directory entry. The old, already spent refresh grant then returns, which forces a new login.

Fix: propagate directory sync errors into the existing in-memory fallback and repair path. Do not report durable persistence after a sync failure.
