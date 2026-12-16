---
worth: maybe
where: internal/relay/returnmark.go
added: 2026-12-16
---

# Keep the cache of a Claude model warm after the router leaves it

Priority: decide after measuring the return mark.

The return mark lets a return to a Claude model read the entry the model wrote before it left. It does not help if that entry expired: 5 minutes for subagents, 1 hour for main on a subscription. A keep-warm would repeat the model's last request with `max_tokens: 0` and `stream: false` before the TTL ends, while a return is still likely. The API reads the prompt, refreshes the entry and returns no output.

Open points:

- These are requests that Claude Code did not send. On a subscription they use the user's plan.
- The proxy must keep the client's OAuth token in memory between requests. Today it keeps no credential.
- The API rejects a pre-warm with streaming, `thinking.type: enabled`, `output_config.format`, a forced `tool_choice` or compaction, so the repeated request needs those fields changed or removed.
- The setting must be opt-in, have a time limit and stop after the first miss.

Measure first: count the returns that the mark still misses, by the gap since the model left. The `return_mark` request field and the provider's cache read tokens give these counts.
