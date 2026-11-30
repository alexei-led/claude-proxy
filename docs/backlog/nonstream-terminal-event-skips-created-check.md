---
worth: yes
where: internal/relay/plan.go:240
added: 2026-11-30
---

# Non-stream plan responses skip the response.created check

Priority: low.

`validateTerminal` accepts an empty `created` value. The `missing response.created` rejection exists only in the streaming branch. A non-stream terminal event passes without any start event, and the integrity test always supplies a start event.

The two modes enforce different initialization contracts.

Fix: decide the contract for both modes. If initialization is mandatory, move the check before the branch. Pin the decision with tests in both modes.
