---
worth: yes
where: internal/managed/broker.go:186
added: 2026-11-30
---

# A process-watch error leaves a permanent client lease

Priority: medium.

Registration handles only `os.ErrProcessDone`. Any other `watchProcess` error stores a lease with a nil watch. The tick loop skips nil watches, and any lease prevents idle shutdown.

If kqueue creation fails during fd exhaustion, the client registers successfully. After this client exits, its lease stays forever. Idle shutdown never occurs and stop reports `broker_busy`.

Fix: fail or retry registration on a watch error. Alternatively rebuild the watch and remove the lease only after a confirmed exit. Add a test with an injected watch failure.
