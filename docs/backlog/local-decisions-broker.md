---
worth: later
where: docs/design.md
added: 2026-12-14
---

# Evaluate an optional local Decisions API broker

Priority: P2. Only pursue this if several agents need the same classifier
credentials.

[Design constraint D5](../design.md#design-constraints) keeps classifier calls
in the router. Compare direct adapters with a separate local broker before
changing that boundary. Limit the broker to authentication and protocol
translation. Keep model selection and session state in the agent.

Use synthetic fixtures to compare System One and OpenAI Decisions requests.
Reject unapproved destinations and unsupported questions. Keep work and personal
credentials separate. If direct adapters meet the need, retain D5 and close this
item.
