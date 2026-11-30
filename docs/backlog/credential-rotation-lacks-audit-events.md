---
worth: yes
where: internal/chatgpt/codex.go:283
added: 2026-11-30
---

# Credential rotation and fallback have no audit events

Priority: medium.

A failed persist keeps the rotated grant in memory and returns success. Lock contention can silently reuse an older grant. Request handling reduces these failures to generic status responses.

After a restart the saved grant can be stale, and no event records when rotation, lock failure, or fallback began.

Fix: emit non-secret events for refresh start and result, lock timeout, persist failure, fallback, and repair. Key each event by upstream name and a safe credential scope. Do not log tokens or file contents.
