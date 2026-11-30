---
worth: yes
where: internal/relay/examples_test.go:103
added: 2026-11-30
---

# Three shipped example profiles are never validated

Priority: low.

`TestExampleConfigs` loads only `personal.json` and `work.json`. No test references `chatgpt-personal.json`, `chatgpt-accounts.json`, or `codex-reuse.json`, so these files can drift from the schema.

Fix: materialize each shipped example with temporary account, Codex, and Pi fixtures. Run schema and `LoadConfig` validation for every example.
