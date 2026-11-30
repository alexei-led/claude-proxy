---
worth: yes
where: internal/relay/plan.go:332
added: 2026-11-30
---

# The pinned translator copies large tool arguments quadratically

Priority: medium. External dependency.

CLIProxyAPI v8.1.8 clones each event and accumulates argument deltas with string concatenation (`internal/translator/codex/claude/codex_claude_response.go:717-724` in the module cache). Multi-megabyte tool arguments in many small deltas cause repeated full-string copies.

Fix: report the defect upstream with the cited lines. Upgrade the pin after an upstream fix. Do not reimplement the translator locally.
