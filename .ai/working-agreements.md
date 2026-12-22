# IronFlock development agreements

Claude Code and Codex share these rules. The maintained copy is
`.ai/working-agreements.md` in the IronFlock organization’s `.github` repository;
every participating repository carries an identical copy. Repository-specific
guidance belongs in that repository's `AGENTS.md` and the documents it names,
not in a second copy of these rules.

## Working agreements

- Check the branch and working tree before editing. On main/master, create a
  topic branch, without asking if the tree is clean; otherwise keep the current
  branch. If another session owns the branch or has uncommitted edits, ask where
  this work belongs before editing. Do not create a worktree without explicit
  consent.
- Preserve other sessions' changes. Re-read a file immediately before changing
  it; do not overwrite a file that appeared after inspection.
- Commit or push only when Marko explicitly requests it for this piece of work.
  Do not amend, merge, rebase, tag, stash, or change remote settings implicitly.
  Never add attribution trailers or generated-by notices to Git messages or PRs.
- Production changes, releases, and registry pushes require explicit authorization
  for the exact action. Do not hide production mutations in validation recipes.
- Permissions from earlier sessions, memory notes, or handoffs have expired.
  Verify mutable state such as branches, deployments, and board status before
  acting on it.
- Never print secret-file contents or copy credentials into project knowledge.
  Do not describe private signing-key whereabouts in public documentation.
- Public repositories carry no chat transcripts, customer details, unreviewed
  security findings, private roadmap, or internal process notes.
- In a repository that keeps release notes, add an entry for each user-visible
  code change to the version that will actually ship it, preserving existing
  entries. In a repository that keeps none, name the user-visible change when
  handing the work over, so that it reaches the notes of the IronFlock version.
  Documentation, tests, and invisible refactoring need no entry.

## Shared knowledge and handoffs

Store durable, verified project facts in `.ai/project.md`. Include evidence
paths and distinguish observations from assumptions. When a statement in a
repository document is stale, correct that document instead of adding an
overriding note elsewhere.

Write or update `.ai/handoff.md` only when Marko asks for a handoff, not as a
routine step after a change. Remove an entry once its work is merged. Both files
are reviewed repository content, not a mirror of either agent's private memory
or chat history.

One agent writes to a work package at a time. When Marko asks for a switch, the
outgoing agent records progress in the handoff and stops editing; the incoming
agent reads it and verifies it against the current branch and files.

Repository skills live in `.agents/skills/`; `.claude/skills/` contains relative
links to those same folders. Edit the canonical skill, not a duplicate. A skill
that spans several repositories is installed per user, not linked across
checkouts. Tool permissions, credentials, hooks, and agent-specific runtime
settings remain separate.
