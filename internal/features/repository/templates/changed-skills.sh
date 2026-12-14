# Only a new non-default branch has a useful alternative to a zero before-SHA.
if [ -n "$default_ref" ]; then
  base=$(git merge-base "$default_ref" HEAD 2>/dev/null) || base=
fi
all=false
if [ -z "$base" ] || ! git rev-parse --verify -q "$base^{commit}" >/dev/null; then
  all=true
elif ! git diff --quiet "$base" HEAD -- . ':!skills/*/*' ':!docs/**' ':!README.md'; then
  # Treat unknown shared inputs and diff errors conservatively.
  all=true
fi
skills=""
for check in skills/*/check; do
  [ -f "$check" ] && [ -x "$check" ] || continue
  dir=${check%/check}
  if $all || ! git diff --quiet "$base" HEAD -- "$dir/"; then
    s=${dir#skills/}
    case "$s" in *[!a-z0-9-]*) echo "invalid skill directory" >&2; exit 1 ;; esac
    skills="${skills:+$skills }$s"
  fi
done
echo "all=$all base=${base:-<none>} skills=[$skills]"
