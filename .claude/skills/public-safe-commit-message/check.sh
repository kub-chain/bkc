#!/usr/bin/env bash
# Scan commit and tag messages for text that must not reach public history.
#
#   check.sh <message-file>          scan one message (works as a commit-msg hook)
#   check.sh -                       scan one message read from stdin
#   check.sh <rev-list arguments>    scan every commit message in the range,
#                                    plus the message of any annotated tag named
#
# Extra patterns, one extended regex per line, are read from
# $(git rev-parse --git-common-dir)/info/public-safe-patterns if it exists.
# Exits 1 when anything matches, 0 when clean, 2 on usage or pattern errors.

set -u

# Words that describe abuse instead of behaviour (case-insensitive).
WORDS='vulnerab|exploit|attack|malicious|proof[ -]of[ -]concept|(^|[^[:alnum:]])poc([^[:alnum:]]|$)|security (fix|issue|bug|hole|patch)|advisory|embargo|severity|pentest|penetration test|(^|[^[:alnum:]])dos([^[:alnum:]]|$)|denial[ -]of[ -]service|audit finding'

# References that point at internal systems (case-insensitive): merge
# request refs in any form, bare issue numbers, the default merge text,
# advisory IDs, GitLab hosts and URLs, internal branch names.
REFS='merge request|![0-9]+|(^|[[:space:](\[])#[0-9]+|^merge branch |(closes|fixes|resolves|refs?)[: ]+#?[0-9]|cve-[0-9]|ghsa-[0-9a-z]|gitlab\.[a-z]|/-/(merge_requests|issues)|(^|[^[:alnum:]_.-])(feat|feature|fix|bugfix|hotfix|chore|release)/[[:alnum:]_.-]+'

# Confidential or generated content (case-insensitive).
CONF='co-authored-by:.*(claude|anthropic|copilot|chatgpt|openai|gemini)|generated (with|by) |(token|password|passwd|secret|api[_-]?key)[[:space:]]*[:=]|ghp_[0-9a-z]|glpat-|akia[0-9a-z]{12}|[0-9a-z._%+-]+@[0-9a-z.-]+\.[a-z]{2,}|(^|[^0-9.])[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}([^0-9.]|$)'

# Ticket and finding IDs such as ABC-123 or F-06 (case-sensitive).
TICKET='(^|[^[:alnum:]])[A-Z][A-Z0-9]{1,9}-[0-9]+|(^|[^[:alnum:]])[A-Z]-[0-9]{2,3}([^[:alnum:]]|$)'

# Removed before matching so they do not count as hits: public standard
# numbers (EIP-1559, SHA-256, ...) and loopback addresses.
ALLOW='(^|[^[:alnum:]])(EIP|ERC|BEP|KIP|RIP|UTF|SHA|AES|BLS12|RFC|ISO|BN|P)-[0-9]+|127\.0\.0\.1|0\.0\.0\.0'

die() {
	echo "public-safe-commit-message: $*" >&2
	exit 2
}

local_patterns=""
if common=$(git rev-parse --git-common-dir 2>/dev/null); then
	f="$common/info/public-safe-patterns"
	if [ -f "$f" ]; then
		while IFS= read -r p || [ -n "$p" ]; do
			p=$(printf '%s' "$p" | sed -E 's/^[[:space:]]+//; s/[[:space:]]+$//')
			case "$p" in '' | '#'*) continue ;; esac
			printf 'x\n' | grep -E -e "$p" >/dev/null 2>&1
			[ $? -eq 2 ] && die "invalid regex in $f: $p"
			printf '\n' | grep -E -e "$p" >/dev/null 2>&1 &&
				die "pattern in $f matches an empty line, so it would match everything: $p"
			local_patterns="${local_patterns:+$local_patterns|}$p"
		done <"$f"
	fi
fi

hits=0

# scan <label> [editor] : reads a message on stdin, prints "label: line"
# per hit. With "editor", the input is git's editor buffer: everything
# from the scissors line (git commit -v) on is dropped, then comment lines.
scan() {
	label=$1
	if [ "${2:-}" = editor ]; then
		cc=$(git config core.commentChar 2>/dev/null || true)
		case "$cc" in ? ) ;; *) cc='#' ;; esac
		msg=$(awk -v cc="$cc" '
			$0 == cc " ------------------------ >8 ------------------------" { exit }
			substr($0, 1, 1) == cc { next }
			{ print }')
	else
		msg=$(cat)
	fi
	[ -z "$msg" ] && return 0
	clean=$(printf '%s\n' "$msg" | sed -E "s/$ALLOW/\\1/g")
	lines=$(
		{
			printf '%s\n' "$clean" | grep -n -i -E -e "$WORDS" -e "$REFS" -e "$CONF"
			printf '%s\n' "$clean" | grep -n -E -e "$TICKET"
			if [ -n "$local_patterns" ]; then
				printf '%s\n' "$clean" | grep -n -i -E -e "$local_patterns"
			fi
		} | cut -d: -f1 | sort -n -u
	)
	[ -z "$lines" ] && return 0
	for n in $lines; do
		printf '%s: %s\n' "$label" "$(printf '%s\n' "$msg" | sed -n "${n}p")"
	done
	hits=1
}

if [ $# -eq 0 ]; then
	echo "usage: $0 <message-file> | - | <rev-list arguments>" >&2
	exit 2
fi

if [ $# -eq 1 ] && [ "$1" = - ]; then
	scan "message" editor
elif [ $# -eq 1 ] && { [ -f "$1" ] || [ -p "$1" ]; }; then
	scan "message" editor <"$1"
else
	if [ $# -eq 1 ]; then
		case "$1" in
		-* | *..* | ^*) ;;
		*) git rev-parse --verify -q "$1^{commit}" >/dev/null ||
			die "no such file or revision: $1" ;;
		esac
	fi
	commits=$(git rev-list "$@") || exit 2
	for c in $commits; do
		scan "$(git rev-parse --short "$c")" < <(git log -1 --format=%B "$c")
	done
	# rev-list peels a tag to its commit, so scan annotated tag messages too.
	for a in "$@"; do
		case "$a" in -*) continue ;; esac
		for t in ${a//../ }; do
			t=${t#^}
			[ "$(git cat-file -t "$t" 2>/dev/null)" = tag ] || continue
			scan "tag $t" < <(git cat-file tag "$t" | sed '1,/^$/d')
		done
	done
fi

if [ "$hits" -ne 0 ]; then
	echo >&2
	echo "public-safe-commit-message: the lines above may not be safe for public history." >&2
	echo "Reword them, or confirm each one is a false positive." >&2
	exit 1
fi
exit 0
