---
worth: later
where: docs/design.md
added: 2026-12-14
---

# Evaluate an optional local Decisions API broker

Priority: P2. Only pursue this if several agents need the same classifier
credentials.

[Design constraint D5](../design.md#design-constraints) keeps model selection in the router. The proxy has separate [direct adapters for Auto Mode review](../configuration.md#auto-mode-tool-review). Compare those adapters with a shared broker only when credential reuse is needed. Limit a broker to authentication and protocol translation; keep model selection and session state in the agent.

Use synthetic fixtures to compare System One and OpenAI Decisions requests.
Reject unapproved destinations and unsupported questions. Keep work and personal
credentials separate. If the direct adapters meet the need, close this item.
