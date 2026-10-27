#!/bin/sh
# Runs intutic-proxy and keeps two things true it does not do itself:
#   - its SOPs are read once, at start: when the files in INTUTIC_SOPS_DIR change (a ConfigMap
#     edit reaches the mounted volume within a minute or so) it is restarted, so the policy in
#     force is the one mounted;
#   - its local trace logs (~/.intutic/logs, one file a day, each capped at 64 MB by the proxy)
#     are kept for two days, so a long-lived pod's home volume stays bounded.
# The proxy exiting on its own ends this script with its status, and the kubelet restarts it.
set -u

sops_sum() {
  [ -d "${INTUTIC_SOPS_DIR:-}" ] || return 0
  # The files directly in the directory and one folder down, as the proxy reads them; a
  # ConfigMap volume's own ..data directories are dot-named, so the globs skip them.
  cat "${INTUTIC_SOPS_DIR}"/*.md "${INTUTIC_SOPS_DIR}"/*/*.md 2>/dev/null | cksum
}

intutic-proxy &
pid=$!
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
    intutic-proxy &
    pid=$!
    last="$now"
  fi
done
wait "$pid"
