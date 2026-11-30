---
worth: yes
where: internal/chatgpt/session.go:84
added: 2026-11-30
---

# A transient upstream 5xx response erases the saved refresh grant

Priority: high.

`exchange` treats only 429 and 503 as temporary. A 500, 502, or 504 response becomes `ErrLogin`. `Access` saves `Refresh = ""` before the exchange and restores the grant only in the `ErrUnavailable` branch. One transient 502 response deletes the grant on disk. The next access forces an interactive login after the access token expires.

The spent marker protects against an interrupted exchange. A definitive upstream error response is not an ambiguous outcome.

Fix:

1. Treat 408 and retryable 5xx responses as temporary.
2. Restore the grant and save it with a cooldown.
3. Add a regression test for each status code. The test must show that the grant on disk survives.
