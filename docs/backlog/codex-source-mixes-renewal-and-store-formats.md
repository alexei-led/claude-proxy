---
worth: later
where: internal/chatgpt/codex.go:91
added: 2026-11-30
---

# CodexSource mixes renewal, store formats, and secure file I/O

One type holds retry and fallback state, the renewal state machine, two store formats, and private file I/O. Several locking preconditions exist only in comments.

Unknown: whether a third store format or a renewal change is expected. Extract format codecs and persistence when such a change arrives, with the current tests as characterization coverage.
