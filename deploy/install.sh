#!/usr/bin/env bash
# Native Linux/systemd installer. Never starts services or moves identities.
set -euo pipefail
umask 077
unset CDPATH

ACTION="${1:-install}"
DEPLOY_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
ROOT_DIR="$(dirname -- "$DEPLOY_DIR")"
BIN_SRC="${2:-}"
UNIT_DIR=/usr/local/lib/systemd/system
STATE=/var/lib/duobei
CONFIG=/etc/duobei

fail() { echo "Duobei: $*" >&2; exit 1; }

check_sources() {
  if [[ -z "$BIN_SRC" ]]; then
    # Release archive first, then a source checkout built with make.
    BIN_SRC="$ROOT_DIR/duobei"
    [[ -f "$BIN_SRC" ]] || BIN_SRC="$ROOT_DIR/bin/duobei"
  fi
  [[ -f "$BIN_SRC" && -x "$BIN_SRC" ]] || fail "Missing executable: $BIN_SRC (pass the binary path explicitly)."
  for unit in duobei-server duobei-agent; do
    [[ -f "$DEPLOY_DIR/systemd/$unit.service" ]] || fail "Missing template: $unit.service"
  done
  printf 'Binary: %s\nUnits: %s/systemd\n' "$BIN_SRC" "$DEPLOY_DIR"
}

require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    echo "Please run as root (sudo)." >&2
    exit 1
  fi
}

service_account() {
  local user=$1 home=$2
  getent group "$user" >/dev/null || groupadd --system "$user"
  if ! id -u "$user" >/dev/null 2>&1; then
    useradd --system --gid "$user" --home-dir "$home" --no-create-home --shell /usr/sbin/nologin "$user"
  fi
  [[ $(id -u "$user") != 0 ]] || fail "Refusing privileged service account: $user"
}

private_dir() {
  local user=$1 dir=$2
  [[ ! -L "$dir" ]] || fail "Refusing symlink: $dir"
  if [[ -e "$dir" ]]; then
    [[ -d "$dir" && $(stat -c %u -- "$dir") == "$(id -u "$user")" ]] || fail "Check ownership before upgrading: $dir must belong to $user. Never reassign a different node's identity."
  fi
  install -d -m 0700 -o "$user" -g "$user" -- "$dir"
}

create_env() {
  local file=$1
  [[ ! -L "$file" ]] || fail "Refusing symlink: $file"
  if [[ -e "$file" ]]; then
    [[ -f "$file" && $(stat -c %u -- "$file") == 0 ]] || fail "Review configuration ownership: $file must be a regular file owned by root."
    printf 'Preserving %s\n' "$file"
    return
  fi
  # PID 1 reads these files before dropping privileges. No service needs to write them.
  (set -o noclobber; cat > "$file")
}

install_duobei() {
  check_sources
  require_root
  for dir in "$STATE" "$CONFIG"; do
    [[ ! -L "$dir" ]] || fail "Refusing symlink: $dir"
  done
  for old in "$CONFIG/master.key"{,.next,.retiring}; do
    if [[ -e "$old" || -L "$old" ]]; then
      fail "Legacy key at $old: stop services, back up DB and keys, migrate matching files to $CONFIG/keys/ before upgrading."
    fi
  done
  for unit in duobei-server duobei-agent; do
    if [[ -e /etc/systemd/system/$unit.service || -L /etc/systemd/system/$unit.service ]]; then
      fail "Existing /etc/systemd/system/$unit.service overrides the new unit. Review it and migrate customizations to a drop-in first."
    fi
  done

  service_account duobei "$STATE/server"
  service_account duobei-agent "$STATE/agent"
  [[ $(id -u duobei) != "$(id -u duobei-agent)" ]] || fail 'Services require separate UIDs.'
  install -d -m 0711 -o root -g root -- "$CONFIG" "$STATE"
  private_dir duobei "$CONFIG/keys"
  for dir in server local-agent repos restores; do
    private_dir duobei "$STATE/$dir"
  done
  for dir in agent agent-repos agent-restores; do
    private_dir duobei-agent "$STATE/$dir"
  done

  create_env "$CONFIG/server.env" <<'EOF'
DUOBEI_LISTEN=127.0.0.1:8090
DUOBEI_DATA_DIR=/var/lib/duobei/server
DUOBEI_KEY_FILE=/etc/duobei/keys/master.key
DUOBEI_AGENT_DIR=/var/lib/duobei/local-agent
DUOBEI_WORK_DIR=/var/lib/duobei/local-agent/work
DUOBEI_ALLOWED_SOURCES=/srv,/var/www
DUOBEI_ALLOWED_REPOS=/var/lib/duobei/repos
DUOBEI_ALLOWED_RESTORES=/var/lib/duobei/restores
DUOBEI_ENABLE_DOCKER=false
DUOBEI_ENABLE_SCRIPTS=false
EOF
  create_env "$CONFIG/agent.env" <<'EOF'
# Use the HTTPS base URL only, without /agent/v1/connect.
# DUOBEI_SERVER_URL=https://panel.example.com
# Remove the next setting immediately after successful enrollment.
# DUOBEI_ENROLL_TOKEN=one-time-value
# DUOBEI_TLS_CA=/etc/duobei/ca.pem
DUOBEI_AGENT_DIR=/var/lib/duobei/agent
DUOBEI_WORK_DIR=/var/lib/duobei/agent/work
DUOBEI_ALLOWED_SOURCES=/srv,/var/www
DUOBEI_ALLOWED_REPOS=/var/lib/duobei/agent-repos
DUOBEI_ALLOWED_RESTORES=/var/lib/duobei/agent-restores
DUOBEI_ENABLE_DOCKER=false
DUOBEI_ENABLE_SCRIPTS=false
EOF

  install -D -m 0755 -- "$BIN_SRC" /usr/local/bin/duobei
  for unit in duobei-server duobei-agent; do
    install -D -m 0644 -- "$DEPLOY_DIR/systemd/$unit.service" "$UNIT_DIR/$unit.service"
  done
  systemctl daemon-reload
  cat <<'EOF'
Installed without starting, enabling or restarting services. Review /etc/duobei/*.env.
Control plane (includes the local agent): systemctl enable --now duobei-server.service
First-run token: read setup.token in DUOBEI_DATA_DIR, not the journal.
Standalone node: set DUOBEI_SERVER_URL and an initial DUOBEI_ENROLL_TOKEN in agent.env,
then systemctl enable --now duobei-agent.service. Remove the token after enrollment.
On upgrade, restart the intended service manually after checking its configuration.
EOF
}

uninstall_duobei() {
  require_root
  systemctl disable --now duobei-server.service duobei-agent.service 2>/dev/null || true
  rm -f -- "$UNIT_DIR/duobei-server.service" "$UNIT_DIR/duobei-agent.service"
  rm -f /usr/local/bin/duobei
  systemctl daemon-reload
  echo "Duobei binaries and systemd units removed."
  echo "Backup data and config in /var/lib/duobei and /etc/duobei were PRESERVED."
}

case "${ACTION}" in
  check) check_sources ;;
  install) install_duobei ;;
  uninstall) uninstall_duobei ;;
  *) echo "Usage: $0 [check [binary] | install [binary] | uninstall]" >&2; exit 2 ;;
esac
