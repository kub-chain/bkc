---
name: public-safe-commit-message
description: Write and check commit, merge-commit, squash and tag messages so they are safe to publish. This repository is also pushed to a public remote, so every message becomes public history. Use whenever you write or edit a commit message, merge or squash an MR (its title and description become the merge commit), tag a release, or before you push to the public remote.
---

# Public-safe commit messages

This repository is pushed to a public remote. Everything in its history
becomes public: commit messages, merge and squash commit messages,
annotated tag messages. Removing it later means rewriting published
history, which is not really possible. Write every message as if it
were public on the day you write it.

## Rules

1. **Describe the behaviour, not the abuse.** Say what the code does
   now and why that is correct. No attack scenario, exploit steps,
   impact ("anyone can…", "could halt the chain"), severity, or words
   such as vulnerability, exploit, attacker, malicious, PoC, security
   fix. A fix reads like any other behaviour change.
2. **No internal references.** No ticket or issue IDs from any internal
   tracker, no merge request numbers or links (`!123`, `See merge
   request …`), no bare `#123`, no advisory IDs (`GHSA-…`, `CVE-…`), no
   audit or report finding IDs, no internal branch names, hostnames,
   URLs or file paths. Those belong in the MR description or the
   tracker, which stay internal. Version numbers are fine (`v2.5.2`,
   `bump version to 3.0.2`); a branch name that carries one
   (`release/v2.5.2`) is still an internal branch name.
3. **No confidential content.** No names of customers, partners or
   colleagues, no private hosts, IP addresses, keys or tokens, no
   unreleased plans or dates, no tool-generated authorship lines.

Public upstream references are fine. Write them in full so nobody
mistakes them for an internal one: `ethereum/go-ethereum#31234` or the
URL. When you cherry-pick an upstream commit, change its `(#31234)`
suffix to that full form.

## Format

Follow the upstream convention:

```
<package(s)>: <short lowercase summary>

<body: what changed and why, in neutral terms, wrapped at 72 columns>
```

- Summary: the package paths you changed, comma-separated, then an
  imperative summary under about 72 characters, no trailing period.
- Body: what the code does now and the behaviour-level reason
  (correctness, consistency with upstream, robustness, simpler code).
  Leave the body out when the summary says it all.

## Example

Bad:

```
fix ABC-123: attacker can flood announcements and OOM the node

A malicious peer can send thousands of far-future announcements and
crash any node. PoC in the advisory. See merge request group/repo!45
```

Good:

```
eth/fetcher: drop announcements far above the local head

Blocks that far ahead cannot be imported yet, so fetching them only
grows the queue. Drop them on arrival and keep the queue bounded.
```

## Merge, squash and tag messages

- The MR title and description go into the merge or squash commit by
  default, together with `Merge branch 'x' into 'y'` and `See merge
  request …`. Write the MR title like a commit summary, and edit the
  merge message before you merge: keep a clean summary and the list of
  commits, remove the branch names and the MR reference.
- Annotated tag messages are public too. Keep them to the version and a
  neutral summary.

## Check before you push

The script next to this file scans messages for the patterns above. It
prints every hit and exits non-zero when there is one.

```sh
S=.claude/skills/public-safe-commit-message/check.sh

# one message, from a file or from stdin
$S .git/COMMIT_EDITMSG
git log -1 --format=%B | $S -

# every commit you are about to push to the public remote
git fetch <public-remote>
$S <public-remote>/<branch>..<branch>

# first push of a branch: exclude the public remote and upstream history
$S <branch> --not --remotes=<public-remote> --remotes=<upstream-remote>

# one annotated tag message, before you push the tag
$S --no-walk <tag>
```

Any other arguments are passed to `git rev-list`, so any range or option
it accepts works. An annotated tag named in the arguments has its own
message scanned too. A single revision without `--no-walk` scans its
whole history, like `git log` does.

To check every commit as you write it, use the script as a commit-msg
hook. It also works with `git commit -v`.

```sh
ln -s "$(git rev-parse --show-toplevel)/.claude/skills/public-safe-commit-message/check.sh" \
  "$(git rev-parse --git-common-dir)/hooks/commit-msg"
```

The hook is shared by every worktree of the clone. On a branch that
does not have the script yet, the link points nowhere and git skips it.

**Local patterns.** The script also reads
`$(git rev-parse --git-common-dir)/info/public-safe-patterns`, one
extended regular expression per line (`#` starts a comment). The file
lives inside `.git`, so it is never committed or pushed. Put the team's
internal tracker prefixes, hostnames and other private patterns there,
and get the current list from the team, not from this file. If a line
is not a valid pattern, or matches an empty line, the script stops with
an error instead of skipping it.

A hit can be a false positive. When unsure, reword.

## When something already leaked

- **Not yet on the public remote:** reword it (`git commit --amend`, or
  an interactive rebase for older commits). On a shared branch, agree
  with the team first, because that rewrites history others have.
- **Already on the public remote:** treat it as published. Tell the
  team lead, and do not force-push the public remote without the
  team's agreement.
