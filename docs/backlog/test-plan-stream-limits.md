---
worth: yes
where: internal/relay/plan.go:277
added: 2026-11-30
---

# Plan SSE limits and parsing boundaries have no tests

Priority: low.

`readPlanEvent` bounds one event, and `maxPlanStreamBytes` bounds the stream. No test covers these limits or the parser boundaries.

Fix: add cases for multiline `data:`, CRLF, comments, malformed events, and sizes at the limit minus one, the limit, and the limit plus one.
