#!/usr/bin/env bash
# Public bootstrap. Usage: bash get-agent.sh [linux|macos|docker|auto] HTTPS_PANEL [VERSION] [ARCH]
# Supports curl | bash. Prompts must never read from the script stream.
set -euo pipefail
umask 077
unset CDPATH DUOBEI_ENROLL_TOKEN code
fail() { printf 'Duobei Agent: %s\n' "$*" >&2; exit 1; }

# Parse the complete function before invoking it, even when stdin is a pipe.
main() {
  mode=${1:-auto}
  panel=${2:-}
  if (( $# == 0 )); then
    read -rp 'Install method [docker/auto, default docker]: ' mode </dev/tty || fail 'Use an interactive terminal.'
    mode=${mode:-docker}
    read -rp 'Panel URL (https://...): ' panel </dev/tty || fail 'Use an interactive terminal.'
  fi
  version=${3:-latest}
  arch=${4:-auto}
  version=${version#v}
  [[ $# -le 4 && $panel =~ ^https://([a-zA-Z0-9.-]+)(:([0-9]{1,5}))?/?$ ]] || fail 'Usage: bash get-agent.sh auto https://panel.example.com [version] [arch]'
  host=$(printf '%s' "${BASH_REMATCH[1]}" | tr '[:upper:]' '[:lower:]')
  port=${BASH_REMATCH[3]:-443}
  case ${host%.} in localhost|*.localhost|127.*|0.0.0.0|'') fail 'Use an HTTPS address reachable from this device.';; esac
  (( 10#$port > 0 && 10#$port <= 65535 )) || fail 'Invalid HTTPS port.'
  panel=${panel%/}
  [[ $version == latest || $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*)?$ ]] || fail 'Invalid release version.'
  [[ $arch == auto || $arch == amd64 || $arch == arm64 ]] || fail 'Invalid architecture.'

  prompt() {
    read -rsp 'Enrollment code: ' code </dev/tty || fail 'Use an interactive terminal.'
    echo
    [[ -n $code ]] || fail 'Missing enrollment code.'
  }

  if [[ $mode == docker ]]; then
    image="ghcr.io/acnoway/duobei-agent:$version"
    if docker container inspect duobei-agent >/dev/null 2>&1; then fail 'duobei-agent already exists. Do not reinstall.'; fi
    docker pull "$image"
    args=(--init --read-only --tmpfs '/tmp:rw,nosuid,nodev,mode=1777'
      --cap-drop ALL --security-opt no-new-privileges
      -e "DUOBEI_SERVER_URL=$panel" -v duobei-agent-data:/var/lib/duobei/agent)
    prompt
    printf '%s\n' "$code" | docker run --rm -i "${args[@]}" "$image" --enroll-stdin --probe
    unset code
    docker run -d --name duobei-agent --restart unless-stopped "${args[@]}" "$image"
    exit 0
  fi

  case $(uname -s) in
    Linux) os=linux; platform=linux; checksum=(sha256sum);;
    Darwin) os=darwin; platform=macos; checksum=(shasum -a 256);;
    *) fail 'Use Linux, macOS or the Windows setup executable.';;
  esac
  [[ $mode == auto || $mode == "$platform" ]] || fail 'Selected platform does not match the operating system.'
  case $(uname -m) in
    x86_64|amd64) cpu=amd64;;
    arm64|aarch64) cpu=arm64;;
    *) fail 'Unsupported architecture.';;
  esac
  if [[ $os == darwin && $(sysctl -n hw.optional.arm64 2>/dev/null || :) == 1 ]]; then cpu=arm64; fi
  [[ $arch == auto || $arch == "$cpu" ]] || fail "Selected architecture does not match $cpu."
  if [[ $os == darwin && $EUID == 0 ]]; then fail 'Run as your macOS desktop user, not root.'; fi

  base=https://github.com/ACnoway/duobei/releases
  if [[ $version == latest ]]; then
    base+=/latest/download
    pattern='[0-9]+[.][0-9]+[.][0-9]+'
  else
    base+="/download/v$version"
    pattern=${version//./[.]}
  fi
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  cd "$tmp"
  fetch() { curl -fsSL --proto '=https' "$base/$1" -o "$1"; }
  fetch SHA256SUMS.txt
  file=$(awk -v re="^duobei-agent_${pattern}_${os}_${cpu}[.]tar[.]gz$" '$2 ~ re {print $2}' SHA256SUMS.txt)
  [[ -n $file && $file != *$'\n'* ]] || fail 'No unique Agent archive in the release manifest.'
  fetch "$file"
  awk -v f="$file" '$2 == f {print $1 "  " f}' SHA256SUMS.txt | "${checksum[@]}" -c -
  tar -xzf "$file"
  cd "${file%.tar.gz}"
  if [[ $os == linux ]]; then
    exec 0</dev/tty
    if (( EUID == 0 )); then bash install-agent.sh "$panel"
    else sudo bash install-agent.sh "$panel"; fi
    exit 0
  fi

  bin=/usr/local/bin/duobei-agent
  plist="$HOME/Library/LaunchAgents/com.duobei.agent.plist"
  state="$HOME/Library/Application Support/Duobei"
  if [[ -e $bin || -L $bin || -e $plist || -L $plist ]]; then fail 'Duobei Agent already installed.'; fi
  plutil -replace EnvironmentVariables.DUOBEI_SERVER_URL -string "$panel" com.duobei.agent.plist
  sudo mkdir -p /usr/local/bin
  prompt
  printf '%s\n' "$code" | ./duobei-agent --server "$panel" --state-dir "$state" --enroll-stdin --probe
  unset code
  sudo install -m 755 duobei-agent "$bin"
  mkdir -p "$HOME/Library/LaunchAgents"
  install -m 600 com.duobei.agent.plist "$plist"
  launchctl bootstrap "gui/$(id -u)" "$plist"
}

main "$@"
