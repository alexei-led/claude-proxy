---
worth: yes
where: internal/relay/retry.go:85
added: 2026-11-30
---

# Retry tests ignore delay selection and timeout interplay

Priority: low.

The retrier tests record statuses and call counts but not the selected wait. The only short `Retry-After` case is zero, which cannot distinguish honoring from ignoring. The 504 integration test uses the default no-retry configuration.

Fix: unit-test `next` delays around 0 and 4 seconds. Assert that a timed-out attempt is not replayed when retries are enabled.
