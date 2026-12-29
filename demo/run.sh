#!/bin/sh
# Builds draoi and runs it on a tiny project in a new temporary folder. The
# builder and the reviewer are scripted: no model is called. You answer the approval question.
set -eu
here=$(CDPATH= cd "$(dirname "$0")" && pwd -P)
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

cp -R "$here/project" "$work/project"
cd "$work/project"
git init -q
git symbolic-ref HEAD refs/heads/main
git config user.name "Draoi demo"
git config user.email demo@example.com
git add -A
git -c commit.gpgSign=false -c core.hooksPath=/dev/null commit -qm "A tiny project"

echo "The builder and the reviewer in this demo are scripted. No model is called."
echo "First, approve the goal. Read what will run, then answer."
echo
"$work/draoi" approve add

echo
"$work/draoi" run add

attempt=.draoi/goals/add/tasks/add/attempts/1
echo
echo "What the scripted builder said after attempt 1:"
sed 's/^/  | /' "$attempt/agent.log"
echo "What the check said about that work:"
sed 's/^/  | /' "$attempt/check.log"
echo
echo "The report:"
echo
cat .draoi/goals/add/REPORT.md
