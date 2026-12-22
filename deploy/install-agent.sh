#!/usr/bin/env bash
# Linux standalone Agent installer, run from a verified release archive.
set -euo pipefail
umask 077
unset CDPATH DUOBEI_ENROLL_TOKEN
base=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
binary=${2:-"$base/duobei-agent"}
unit=/etc/systemd/system/duobei-agent.service
state=/var/lib/duobei-standalone
conf=/etc/duobei-standalone
account=duobei-standalone
fail() { echo "Duobei Agent: $*" >&2; exit 1; }
[[ -f $binary && -x $binary ]] || fail 'Missing duobei-agent executable.'
[[ -f $base/duobei-agent.service ]] || fail 'Missing service template.'
if [[ ${1:-} == check ]]; then echo 'Agent package OK'; exit 0; fi
[[ $EUID == 0 ]] || fail 'Run as root.'
enroll() {
  local code
  read -rsp 'Enrollment code: ' code
  echo
  printf '%s\n' "$code" | systemd-run --pipe --wait --collect --quiet --uid="$account" \
    -p "EnvironmentFile=$conf/agent.env" /usr/local/bin/duobei-agent --state-dir="$state/agent" --enroll-stdin --probe \
    || fail 'Enrollment failed. Retry with sudo bash install-agent.sh enroll'
  unset code
  systemctl enable --now duobei-agent
}
if [[ ${1:-} == enroll ]]; then enroll; exit 0; fi
[[ ${1:-} =~ ^https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?/?$ ]] || fail 'Usage: sudo bash install-agent.sh https://panel.example.com'
for path in "$unit" "$conf" "$state" /usr/local/bin/duobei-agent; do
  [[ ! -e $path && ! -L $path ]] || fail "Existing installation: $path. Do not overwrite an enrolled identity."
done
if systemctl cat duobei-agent.service >/dev/null 2>&1; then fail 'Existing duobei-agent service; use its original installer.'; fi
if id "$account" >/dev/null 2>&1; then fail "Existing account: $account"; fi
command -v systemd-run >/dev/null || fail 'Install systemd first.'
useradd --system --user-group --no-create-home --home-dir "$state" --shell /usr/sbin/nologin "$account"
install -d -m 0700 -o "$account" -g "$account" "$state" "$state/agent" "$state/repos" "$state/restores"
install -d -m 0700 "$conf"
printf 'DUOBEI_SERVER_URL=%s\n' "${1%/}" > "$conf/agent.env"
install -m 0755 "$binary" /usr/local/bin/duobei-agent
install -m 0644 "$base/duobei-agent.service" "$unit"
systemctl daemon-reload
enroll
