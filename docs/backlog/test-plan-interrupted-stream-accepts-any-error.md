---
worth: yes
where: internal/relay/plan_test.go:203
added: 2026-12-15
---
# TestPlanInterruptedStream passes on any error

The fixture sends `response.created` without a `response` object, so `writePlanEvents` can fail on the
malformed event and the test still passes; it never proves that a stream cut after a valid first event is
reported as truncated. Send a valid `response.created` (with `response.id`) and then EOF, and assert
`errors.Is(err, io.ErrUnexpectedEOF)`. Found in review of claude-proxy PR #32 (`6710e26`); pre-existing.
