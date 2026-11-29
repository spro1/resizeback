#!/bin/sh
# Fails when a commit in the given range (base..head) has no Signed-off-by line from its author.
# Fix with: git commit --amend -s, or git rebase --signoff <base>
bad=0
commits=$(git rev-list --no-merges "$1") || exit 2 # a bad range must not pass as "nothing to check"
for c in $commits; do
	author=$(git log -1 --format='%an <%ae>' "$c")
	case "$author" in 'dependabot[bot] '*) continue ;; esac # a bot's updates are not a contribution to certify
	if ! git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "$c" | grep -qxF "$author"; then
		echo "no sign-off by the author: $(git log -1 --format='%h %s' "$c")"
		bad=1
	fi
done
exit $bad
