#!/bin/bash
# The job-started hook on Ubuntu and macOS: the guard, which alone may fail the job, then
# Paddock's lines in the job's log and summary.
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
node=
for n in "$here"/externals/node[0-9][0-9]/bin/node; do node=$n; done
"$node" "$here/paddock-guard.js" || exit 1
cat "$here/paddock-notice.md" || true
[ -z "${GITHUB_STEP_SUMMARY:-}" ] || cat "$here/paddock-notice.md" >> "$GITHUB_STEP_SUMMARY" || true
exit 0
