#!/bin/sh
# Fails when a commit in the given range (base..head) has no Signed-off-by line from its author.
# Fix with: git commit --amend -s, or git rebase --signoff <base>
bad=0
for c in $(git rev-list --no-merges "$1"); do
	author=$(git log -1 --format='%an <%ae>' "$c")
	if ! git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "$c" | grep -qxF "$author"; then
		echo "no sign-off by the author: $(git log -1 --format='%h %s' "$c")"
		bad=1
	fi
done
exit $bad
