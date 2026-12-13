# Git

Agents may commit, but only after a human has reviewed the change.

## Stop before committing

Before any `git add` or `git commit`:

1. Run `git status`, `git diff` (unstaged), `git diff --cached` (staged) and `git log -10 --oneline`. No other exploration is needed.
2. Show the paths to stage, a short summary of each change, the commit message, and whether you will push and what a push triggers.
3. **Stop and wait** for a new message that approves it. "Commit and push" said before the review is not approval, and neither is approval of an earlier commit.

After approval, stage exactly the listed paths and commit only those paths, with the message you showed. If anything changed since the review, show it again first.

`git add` replaces what is already staged for a path with its working tree version. If a listed path has staged edits that its working tree lacks, show that difference and wait for approval before you stage it.

After the commit, compare `git show HEAD` with what was approved. A hook can rewrite or stage files during a commit that succeeds. If they differ, show the difference and wait for a new approval before you push or do anything else.

If the human would rather commit themselves, give them the ready-to-run commands.

## Never

- Commit to save progress, or create an empty commit
- Amend a pushed commit, or amend anything without approval
- Use `git add -A` or `git add .`, or stage a file you did not list
- Commit secrets (`.env`, `credentials.json`, tokens, keys); warn when you see them
- Push unless the user explicitly asks
- Change git config, global or local
- Run destructive commands (`push --force`, `reset --hard`), or skip hooks or signing (`--no-verify`, `--no-gpg-sign`), unless the user explicitly asks
- Force-push to `main` or `master`; warn the user if they ask for it
- Use interactive git (`git add -i`, `git rebase -i`)

If a hook fails, fix the reported issue and stop for review again.

## Message style

Use 1–2 sentences on **why**, not a file list. Use the [Conventional Commits](https://www.conventionalcommits.org/) prefix that matches the main intent:

| Prefix | Use for |
|---|---|
| `feat:` | New behavior or capability |
| `fix:` | Bug fix |
| `refactor:` | Internal restructure, no behavior change |
| `chore:` | Tooling, CI, dependencies, housekeeping |
| `fixup:` | Small follow-up on a prior change |

A scope is welcome (`fix(app): …`). Add a short body when the subject does not carry enough of the why, and reference the issue or PR when there is one (`(#973)`).

```sh
git add <listed paths>
git commit -m "$(cat <<'EOF'
Subject line here.

Optional body when several changes need context.
EOF
)" -- <listed paths>
git show HEAD    # must match what was approved
git status
```

The paths after `--` keep files that someone else had already staged out of the commit.

## Pull requests

Follow the user's PR workflow if they have one. Otherwise use `gh`, and read the full diff against the base branch before opening.
