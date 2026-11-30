---
worth: yes
where: internal/chatgpt/codex_lock.go:50
added: 2026-11-30
---

# Pi stale-lock recovery can admit two owners

Priority: medium.

Stale recovery stats the lock path and removes it without an inode comparison. Acquisition never confirms that the opened directory is the directory that this process created.

Two refreshers can stat the same stale directory. The first removes it and creates a fresh lock. The second removes that fresh lock and creates its own. Both proceed to exchange a single-use rotating grant, which can force a new login.

Fix: revalidate the path and inode before ownership is granted. Serialize stale breaking between contenders. Add a deterministic concurrent recovery test.
