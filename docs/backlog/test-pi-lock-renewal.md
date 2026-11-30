---
worth: yes
where: internal/chatgpt/codex_lock.go:85
added: 2026-11-30
---

# Pi lock renewal has no behavioral test

Priority: low.

Tests cover stale acquisition and release, but never hold a lock through renewal. A broken ticker lets Pi reclaim a live lock without any test failure.

Fix: make the renewal interval configurable in tests. Test renewal, replacement, and release while the lock is held.
