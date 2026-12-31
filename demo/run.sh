#!/bin/sh
# Builds draoi and runs it on a tiny project in a new temporary folder. The
# builder and the reviewer are scripted: no model is called. You answer the approval question.
# With the word large, the goal has three tasks, and two of them break together.
set -eu
here=$(CDPATH= cd "$(dirname "$0")" && pwd -P)
case "$*" in
"") goal=add project=$here/project about="A tiny project" ;;
large) goal=checkout project=$here/large/project about="A tiny checkout" ;;
*)
	echo "usage: sh demo/run.sh [large]" >&2
	exit 2
	;;
esac
tmp=${TMPDIR:-/tmp}
work=$(mktemp -d "${tmp%/}/draoi-demo.XXXXXX")
trap 'printf "\nThe demo folder is %s\nDelete it when you are done.\n" "$work"' EXIT

echo "Building draoi ..."
# A build cache in the demo folder, so that yours is not written to.
(cd "$here/.." && GOCACHE="$work/gocache" go build -o "$work/draoi" ./cmd/draoi)

# Draoi's record of the demo goes there too.
export XDG_STATE_HOME="$work/state"
# No personal config, which could put a real agent in place of the scripted ones.
export XDG_CONFIG_HOME="$work/config"

cp -R "$project" "$work/project"
cd "$work/project"
git init -q
git symbolic-ref HEAD refs/heads/main
git config user.name "Draoi demo"
git config user.email demo@example.com
git add -A
if [ "$goal" = checkout ]; then
	# Not committed yet, as after draoi plan.
	git rm -rq --cached --ignore-unmatch .draoi ./*_test.sh
	# For the scripted builder, which waits for lines in run.log.
	cp "$here/large/builder.sh" "$work"
	export DEMO="$work"
fi
git -c commit.gpgSign=false -c core.hooksPath=/dev/null commit -qm "$about"

echo "The builder and the reviewer in this demo are scripted. No model is called."
echo "First, approve the goal. Read what will run, then answer."
echo
"$work/draoi" approve "$goal"

echo
if [ "$goal" = checkout ]; then
	# tee stays until draoi has ended, also after Ctrl-C or if nobody reads on.
	"$work/draoi" run checkout | { trap "" PIPE; tee -i "$work/run.log"; }
	grep -qx "Outcome: accepted" "$work/run.log" # the pipe hides how draoi ended
else
	"$work/draoi" run add

	attempt=.draoi/goals/add/tasks/add/attempts/1
	echo
	echo "What the scripted builder said after attempt 1:"
	sed 's/^/  | /' "$attempt/agent.log"
	echo "What the check said about that work:"
	sed 's/^/  | /' "$attempt/check.log"
fi
echo
echo "The report:"
echo
cat ".draoi/goals/$goal/REPORT.md"

if [ "$goal" = checkout ]; then
	# Last, as this report is long.
	echo
	echo "Shipping passed its own test, and then broke the discount. What the check said:"
	sed 's/^/  | /' .draoi/goals/checkout/tasks/shipping/attempts/1/goal.log
	echo "That went to the next attempt. What the scripted builder said after it:"
	sed 's/^/  | /' .draoi/goals/checkout/tasks/shipping/attempts/2/agent.log
fi
