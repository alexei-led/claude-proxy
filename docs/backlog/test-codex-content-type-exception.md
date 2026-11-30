---
worth: yes
where: internal/relay/plan.go:141
added: 2026-11-30
---

# The Codex Content-Type exception has no test

Priority: low.

Plan routes permit Codex SSE without a `Content-Type` header. Every test sets `text/event-stream`, so removing the exception leaves all tests green and breaks the documented backend behavior.

Fix: add direct-plan strict-type tests and Codex cases for missing, valid, and invalid types.
