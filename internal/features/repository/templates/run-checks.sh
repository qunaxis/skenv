# Each check starts from a clean tree, even if a previous check wrote files.
failed=""
for s in $skills; do
  echo "== skills/$s/check (Python $PYTHON)"
  tree=$(mktemp -d)
  git worktree add --quiet --detach "$tree" HEAD
  trap 'git worktree remove --force "$tree"' EXIT
  (cd "$tree/skills/$s" && CHECK_PYTHON="$PYTHON" UV_PYTHON="$PYTHON" ./check) || failed="$failed $s"
  git worktree remove --force "$tree"
  trap - EXIT
done
if [ -n "$failed" ]; then
  echo "failed on Python $PYTHON:$failed"
  exit 1
fi
