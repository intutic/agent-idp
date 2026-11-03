#!/bin/sh
# Put the deploy key (from the Secret, as an env value) where ssh wants it, and route ssh through the egress proxy.
D=/tmp/ssh; mkdir -p "$D"; chmod 700 "$D"
if [ -n "$DEPLOY_KEY" ]; then printf '%s\n' "$DEPLOY_KEY" > "$D/id_ed25519"; chmod 600 "$D/id_ed25519"; fi
unset DEPLOY_KEY
export GIT_SSH_COMMAND="ssh -i $D/id_ed25519 -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile=$D/known_hosts -o ProxyCommand='python3 /app/ssh-proxy.py %h %p'"
export GIT_AUTHOR_NAME="Architect plan-run agent" GIT_AUTHOR_EMAIL="plan-run@users.noreply.github.com"
export GIT_COMMITTER_NAME="$GIT_AUTHOR_NAME" GIT_COMMITTER_EMAIL="$GIT_AUTHOR_EMAIL"
# DCO: every commit the agent makes carries "Signed-off-by:" as the agent's own identity (the author), so a repo that runs the DCO check accepts it.
mkdir -p /tmp/hooks
cat > /tmp/hooks/prepare-commit-msg <<'H'
#!/bin/sh
git interpret-trailers --in-place --if-exists doNothing --trailer "Signed-off-by: $GIT_AUTHOR_NAME <$GIT_AUTHOR_EMAIL>" "$1"
H
chmod 755 /tmp/hooks/prepare-commit-msg
export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/tmp/hooks
exec python3 /app/main.py
