---
worth: later
where: internal/relay/config.go:201
added: 2026-11-30
---

# Provider auth policy is dispersed across string switches

The configuration union, the field whitelist, request dispatch, header rewriting, and translation dispatch each switch on the auth mode. A new auth kind touches at least four files, and a missed branch can apply native rewriting to a translated route.

Unknown: whether another auth kind is planned. Colocate each mode's validation and credential policy when the next mode arrives. Do not add a plugin framework.
