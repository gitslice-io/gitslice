#!/usr/bin/env bash
# Builds gs release archives for the tags that need it. Run by
# ops/release/cloudbuild.yaml in a golang image, from /workspace.
#
# In:  /workspace/published.txt (tags already in R2), TAG (the tag a webhook
#      named, or empty for all), FORCE (1: rebuild TAG even if published),
#      SINCE (only build tags newer than this), GIT_URL, MODULE_DIR.
# Out: /workspace/dist/<tag>/{gs_<os>_<arch>.tar.gz|.zip, checksums.txt},
#      /workspace/built.txt (tags built), /workspace/latest.json.
# The archive layout is the one install.sh and gs upgrade expect (the same as
# the GitHub release workflow used until 2026-11-17).
set -euo pipefail

cd /workspace
touch published.txt
: > built.txt

# TAG_RE checks that a tag is safe to pass around (inputs). Only plain
# releases (RELEASE_RE, vX.Y.Z) are built and can become latest.json:
# sort -V ranks v1.2.0-rc1 above v1.2.0, so a pre-release must never take part
# in semver_gt.
TAG_RE='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
RELEASE_RE='^v[0-9]+\.[0-9]+\.[0-9]+$'
if [ -n "${TAG:-}" ] && [[ ! "$TAG" =~ $TAG_RE ]]; then
  echo "invalid release tag: $TAG" >&2
  exit 1
fi
if [[ ! "${SINCE:-}" =~ $TAG_RE ]]; then
  echo "invalid SINCE tag: ${SINCE:-}" >&2
  exit 1
fi

tags_file="$(mktemp)"
tags_map="$(mktemp)"
list_tags() {
  git ls-remote --tags -- "$GIT_URL" 'refs/tags/v*' > "$tags_map"
  awk '{ sub("refs/tags/", "", $2); sub(/\^\{\}$/, "", $2); print $2 }' "$tags_map" | sort -u > "$tags_file"
}
list_tags
# A webhook fires as the tag is created; give the Git endpoint a moment to
# list it rather than miss the release.
if [ -n "${TAG:-}" ]; then
  for _ in 1 2 3 4 5 6 7 8 9 10 11 12; do
    grep -Fxq -- "$TAG" "$tags_file" && break
    echo "waiting for $TAG at $GIT_URL"
    sleep 10
    list_tags
  done
  grep -Fxq -- "$TAG" "$tags_file" || { echo "no tag $TAG at $GIT_URL" >&2; exit 1; }
fi

# semver_gt A B: true when release tag A is newer than B (vMAJOR.MINOR.PATCH).
semver_gt() {
  [ "$1" = "$2" ] && return 1
  [ "$(printf '%s\n%s\n' "${1#v}" "${2#v}" | sort -V | tail -n 1)" = "${1#v}" ]
}

pending=()
if [ -n "${TAG:-}" ] && [ "${FORCE:-}" = 1 ]; then
  # release.sh run <tag>: rebuild it even if it is published.
  pending=("$TAG")
else
  # A webhook names one tag; the daily reconcile names none. Either way only
  # release tags (vX.Y.Z) newer than SINCE that are not published are built,
  # so a repeated or stray event builds nothing.
  while IFS= read -r tag; do
    [ -n "${TAG:-}" ] && [ "$tag" != "$TAG" ] && continue
    [[ "$tag" =~ $RELEASE_RE ]] || continue
    semver_gt "$tag" "$SINCE" || continue
    grep -Fxq -- "$tag" published.txt && continue
    pending+=("$tag")
  done < "$tags_file"
  if [ -n "${TAG:-}" ] && [ "${#pending[@]}" -eq 0 ]; then
    echo "$TAG is not an unpublished release tag newer than $SINCE"
  fi
fi

# latest.json names the newest tag that is (or will be) published.
latest=""
published_tags=()
while IFS= read -r ptag; do
  [ -n "$ptag" ] && published_tags+=("$ptag")
done < published.txt
for tag in "${published_tags[@]+"${published_tags[@]}"}" "${pending[@]+"${pending[@]}"}"; do
  [[ "$tag" =~ $RELEASE_RE ]] || continue
  if [ -z "$latest" ] || semver_gt "$tag" "$latest"; then latest="$tag"; fi
done
printf '{"tag":"%s"}\n' "$latest" > latest.json

if [ "${#pending[@]}" -eq 0 ]; then
  echo "no tags to build (latest $latest)"
  exit 0
fi

apt-get update -qq && apt-get install -y -qq zip >/dev/null

# json_escape encodes a single line as a JSON string literal.
json_escape() {
  awk 'BEGIN { ORS=""; s="" } {
    if (NR > 1) s = s " "
    s = s $0
  } END {
    gsub(/\\/, "\\\\", s)
    gsub(/"/, "\\\"", s)
    gsub(/\t/, "\\t", s)
    gsub(/[\r\001-\037]/, "", s)
    printf "\"%s\"", s
  }'
}

for tag in "${pending[@]}"; do
  echo "== building $tag"
  src="$(mktemp -d)"
  git clone -q --depth 50 --branch "$tag" -- "$GIT_URL" "$src"
  commit="$(git -C "$src" rev-parse HEAD)"
  date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  date_short="${date%%T*}"
  pkg="gitslice.io/gitslice/internal/cli"
  ldflags="-s -w -X ${pkg}.Version=${tag} -X ${pkg}.BuildCommit=${commit} -X ${pkg}.BuildDate=${date}"
  out="/workspace/dist/$tag"
  mkdir -p "$out"

  # Generate release notes JSON from commits since the previous vX.Y.Z tag.
  prev_tag=""
  while IFS= read -r candidate; do
    [[ "$candidate" =~ $RELEASE_RE ]] || continue
    semver_gt "$tag" "$candidate" || continue
    if [ -z "$prev_tag" ] || semver_gt "$candidate" "$prev_tag"; then
      prev_tag="$candidate"
    fi
  done < "$tags_file"
  prev_commit=""
  if [ -n "$prev_tag" ]; then
    prev_commit="$(awk -v t="refs/tags/$prev_tag^{}" '$2 == t { print $1; exit }' "$tags_map")"
    if [ -z "$prev_commit" ]; then
      prev_commit="$(awk -v t="refs/tags/$prev_tag" '$2 == t { print $1; exit }' "$tags_map")"
    fi
  fi
  notes_items=()
  while IFS=$'\t' read -r csha csubj; do
    [ -z "$csha" ] && continue
    if [ -n "$prev_commit" ] && [ "$csha" = "$prev_commit" ]; then
      break
    fi
    if [[ "$csubj" =~ ^release:\ publish\ CLI\ v[0-9]+\.[0-9]+\.[0-9]+\ notes ]]; then
      continue
    fi
    notes_items+=("${csubj} (${csha:0:12})")
    [ "${#notes_items[@]}" -ge 25 ] && break
  done < <(git -C "$src" log --no-merges -n 40 --format=$'%H\t%s')
  if [ "${#notes_items[@]}" -eq 0 ]; then
    head_subj="$(git -C "$src" log -1 --format='%s')"
    [ -n "$head_subj" ] && notes_items+=("${head_subj} (${commit:0:12})")
  fi
  if [ "${#notes_items[@]}" -eq 1 ]; then
    summary="${notes_items[0]% (*)}"
  elif [ -n "$prev_tag" ]; then
    summary="Includes ${#notes_items[@]} changes since ${prev_tag}."
  else
    summary="Includes ${#notes_items[@]} changes."
  fi
  {
    printf '{\n'
    printf '  "tag": %s,\n' "$(printf '%s' "$tag" | json_escape)"
    printf '  "date": %s,\n' "$(printf '%s' "$date_short" | json_escape)"
    printf '  "commit": %s,\n' "$(printf '%s' "${commit:0:12}" | json_escape)"
    printf '  "summary": %s,\n' "$(printf '%s' "$summary" | json_escape)"
    printf '  "items": ['
    for i in "${!notes_items[@]}"; do
      [ "$i" -gt 0 ] && printf ','
      printf '\n    %s' "$(printf '%s' "${notes_items[$i]}" | json_escape)"
    done
    [ "${#notes_items[@]}" -gt 0 ] && printf '\n  '
    printf ']\n}\n'
  } > "$out/notes.json"
  (
    cd "$src/$MODULE_DIR"
    go mod download
    targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64)
    pids=()
    for target in "${targets[@]}"; do
      (
        os="${target%/*}"; arch="${target#*/}"
        name="gs_${os}_${arch}"
        bin="gs"; [ "$os" = windows ] && bin="gs.exe"
        work="$(mktemp -d)"
        trap 'rm -rf "$work"' EXIT
        CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" GOFLAGS=-mod=readonly go build -trimpath -ldflags "$ldflags" -o "$work/$bin" ./cmd/gs
        cp LICENSE* "$work/" 2>/dev/null || true
        if [ "$os" = windows ]; then
          (cd "$work" && zip -q "$out/${name}.zip" ./*)
        else
          tar -C "$work" -czf "$out/${name}.tar.gz" .
        fi
      ) &
      pids+=("$!")
    done
    rc=0
    for pid in "${pids[@]}"; do
      wait "$pid" || rc=1
    done
    exit "$rc"
  )
  # The release also carries the install script at this tag, so it can be
  # checked (checksums.txt, or the same file in the slice at the tag)
  # before it is run. Tags from before it existed have none.
  installer="$src/$MODULE_DIR/web/public/install.sh"
  if [ -f "$installer" ]; then
    cp "$installer" "$out/install.sh"
  fi
  (cd "$out" && sha256sum gs_* $( [ -f install.sh ] && echo install.sh ) > checksums.txt)
  # Smoke test before anything is published.
  check="$(mktemp -d)"
  tar -C "$check" -xzf "$out/gs_linux_amd64.tar.gz"
  "$check/gs" version | grep -q "gs version ${tag}" || { echo "built gs does not report $tag" >&2; exit 1; }
  ls -l "$out"
  echo "$tag" >> built.txt
done
