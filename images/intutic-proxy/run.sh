#!/bin/sh
# Runs intutic-proxy and keeps two things true it does not do itself:
#   - its SOPs are read once, at start: when the files in INTUTIC_SOPS_DIR change (a ConfigMap
#     edit reaches the mounted volume within a minute or so) it is restarted, so the policy in
#     force is the one mounted;
#   - its local trace logs (~/.intutic/logs, one file a day, each capped at 64 MB by the proxy)
#     are kept for two days, so a long-lived pod's home volume stays bounded.
# With INTUTIC_HOLDS_AT_GATES=1 (the policy runs Intutic's tool-call gates, which hold a
# review_before: or closed_lanes: call for approval before it runs), the proxy reads a copy of the
# SOPs without those two keys: its own check of them comes after the call has run, and with no
# control plane it would refuse the run's next model call even once the call was approved.
# The proxy exiting on its own ends this script with its status, and the kubelet restarts it.
set -u

mounted="${INTUTIC_SOPS_DIR:-}"
sops_sum() {
  [ -d "$mounted" ] || return 0
  # The files directly in the directory and one folder down, as the proxy reads them; a
  # ConfigMap volume's own ..data directories are dot-named, so the globs skip them.
  cat "$mounted"/*.md "$mounted"/*/*.md 2>/dev/null | cksum
}

# without_holds copies the mounted SOPs to $1 with the review_before: and closed_lanes: lines of
# their front matter removed: the proxy reads both a line at a time, at any indentation, between
# the opening --- and the next line starting with ---.
without_holds() {
  rm -rf "$1" && mkdir -p "$1"
  for f in "$mounted"/*.md "$mounted"/*/*.md; do
    [ -f "$f" ] || continue
    rel="${f#"$mounted"/}"
    mkdir -p "$1/$(dirname "$rel")"
    awk '
      state == 0 && /^[ \t\r]*$/ { print; next }
      state == 0 { state = /^---/ ? 1 : 2; print; next }
      state == 1 && /^---/ { state = 2; print; next }
      state == 1 && /^[ \t]*(review_before|closed_lanes):/ { next }
      { print }
    ' "$f" > "$1/$rel"
  done
}

start() {
  if [ "${INTUTIC_HOLDS_AT_GATES:-}" = 1 ]; then
    without_holds "${HOME}/.intutic/agentidp-sops"
    INTUTIC_SOPS_DIR="${HOME}/.intutic/agentidp-sops" intutic-proxy &
  else
    intutic-proxy &
  fi
  pid=$!
}

start
trap 'kill -TERM "$pid" 2>/dev/null; wait "$pid"; exit 0' TERM INT
last="$(sops_sum)"
while kill -0 "$pid" 2>/dev/null; do
  sleep 5 &
  wait $!
  find "${HOME}/.intutic/logs" -type f -mtime +1 -delete 2>/dev/null
  now="$(sops_sum)"
  if [ "$now" != "$last" ]; then
    echo "intutic-proxy-run: SOPs changed, restarting the proxy" >&2
    kill -TERM "$pid" 2>/dev/null
    wait "$pid"
    start
    last="$now"
  fi
done
wait "$pid"
