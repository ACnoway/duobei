// Commands are complete pasteable blocks. Never interpolate a device name or enrollment code.
export const platforms = {
  Docker: 'Docker Engine · 自动识别架构',
  Linux: 'systemd · Bash + sudo',
  Windows: '管理员 PowerShell',
  macOS: '当前用户 · LaunchAgent',
};
export type Platform = keyof typeof platforms;
export type Arch = 'amd64' | 'arm64';
export const releases = 'https://github.com/ACnoway/duobei/releases';

export function panelOrigin(value: string) {
  // Keep the same restricted HTTPS origin accepted by install-agent.sh, not an arbitrary URL.
  if (!/^https:\/\/[a-z0-9.-]+(?::\d{1,5})?\/?$/i.test(value.trim())) return '';
  try {
    const url = new URL(value.trim());
    const host = url.hostname.replace(/\.$/, '');
    if (!host || url.port === '0' || /(^|\.)localhost$|^127\.|^0\.0\.0\.0$/.test(host)) return '';
    return url.origin;
  } catch { return ''; }
}

export function releaseVersion(version?: string) {
  return version?.match(/^v?(\d+\.\d+\.\d+(?:-[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*)?)$/)?.[1] ?? '';
}

function bash(body: string) {
  // The shell consumes the whole block before prompting. Read secrets from the terminal, not the heredoc.
  return `bash <<'DUOBEI_INSTALL'
set -euo pipefail
umask 077
unset DUOBEI_ENROLL_TOKEN
${body}
DUOBEI_INSTALL`;
}

const promptCode = `read -rsp 'Enrollment code: ' code </dev/tty; echo`;

export function installCommand(platform: Platform, arch: Arch, address: string, version?: string) {
  const panel = panelOrigin(address);
  if (!panel || (arch !== 'amd64' && arch !== 'arm64')) return '';
  const tag = releaseVersion(version);
  if (platform === 'Docker') return bash(`image='ghcr.io/acnoway/duobei-agent:${tag || 'latest'}'
if docker container inspect duobei-agent >/dev/null 2>&1; then echo 'duobei-agent already exists'; exit 1; fi
docker pull "$image"
args=(--init --read-only --tmpfs /tmp:rw,nosuid,nodev,mode=1777
  --cap-drop ALL --security-opt no-new-privileges
  -e DUOBEI_SERVER_URL='${panel}' -v duobei-agent-data:/var/lib/duobei/agent)
${promptCode}
printf '%s\\n' "$code" | docker run --rm -i "\${args[@]}" "$image" --enroll-stdin --probe
unset code
docker run -d --name duobei-agent --restart unless-stopped "\${args[@]}" "$image"`);

  const base = `${releases}/${tag ? `download/v${tag}` : 'latest/download'}`;
  const os = platform === 'macOS' ? 'darwin' : platform.toLowerCase();
  const pattern = tag ? tag.replace(/\./g, '[.]') : '[0-9]+[.][0-9]+[.][0-9]+';
  const asset = `duobei-agent_${pattern}_${os}_${arch}`;
  if (platform === 'Windows') return String.raw`& {
  $ErrorActionPreference = 'Stop'
  $base = '${base}'
  $dest = Join-Path $env:ProgramFiles 'Duobei\duobei-agent.exe'
  if (Get-Service DuobeiAgent -ErrorAction SilentlyContinue) { throw 'Duobei Agent already installed' }
  $tmp = New-Item -ItemType Directory -Path (Join-Path $env:TEMP ([guid]::NewGuid().ToString()))
  try {
    Invoke-WebRequest -UseBasicParsing "$base/SHA256SUMS.txt" -OutFile "$tmp\sums.txt"
    $row = @(Get-Content "$tmp\sums.txt" | Where-Object { $_ -cmatch '^[a-f0-9]{64}  ${asset}[.]zip$' })
    if ($row.Count -ne 1) { throw 'Agent archive not found' }
    $hash, $file = $row[0] -split '  '
    Invoke-WebRequest -UseBasicParsing "$base/$file" -OutFile "$tmp\$file"
    if ((Get-FileHash "$tmp\$file" -Algorithm SHA256).Hash -ne $hash) { throw 'SHA256 mismatch' }
    Expand-Archive -LiteralPath "$tmp\$file" -DestinationPath $tmp.FullName
    $pkg = Join-Path $tmp.FullName ([IO.Path]::GetFileNameWithoutExtension($file))
    [IO.Directory]::CreateDirectory((Split-Path $dest)) | Out-Null
    if (Test-Path -LiteralPath $dest) {
      if ((Get-FileHash $dest).Hash -ne (Get-FileHash "$pkg\duobei-agent.exe").Hash) { throw 'Different Agent binary already exists' }
    } else { [IO.File]::Copy("$pkg\duobei-agent.exe", $dest, $false) }
    $secret = Read-Host 'Enrollment code' -AsSecureString
    $env:DUOBEI_ENROLL_TOKEN = [Net.NetworkCredential]::new('', $secret).Password
    & "$pkg\install-agent.ps1" -BinaryPath $dest -ServerUrl '${panel}'
  } finally {
    Remove-Item Env:DUOBEI_ENROLL_TOKEN -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath $tmp.FullName -Recurse -Force
  }
}`;

  const unpack = `base='${base}'
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
cd "$tmp"
fetch() { curl -fsSL --proto '=https' "$base/$1" -o "$1"; }
fetch SHA256SUMS.txt
file=$(awk '$2 ~ /^${asset}[.]tar[.]gz$/ {print $2}' SHA256SUMS.txt)
[[ -n "$file" && "$file" != *$'\\n'* ]] || { echo 'Agent archive not found'; exit 1; }
fetch "$file"
awk -v f="$file" '$2 == f {print $1 "  " f}' SHA256SUMS.txt | ${platform === 'macOS' ? 'shasum -a 256' : 'sha256sum'} -c -
tar -xzf "$file"
cd "\${file%.tar.gz}"`;
  if (platform === 'Linux') return bash(`${unpack}
if (( EUID == 0 )); then bash install-agent.sh '${panel}' </dev/tty
else sudo bash install-agent.sh '${panel}' </dev/tty; fi`);
  return bash(`${unpack}
bin=/usr/local/bin/duobei-agent
plist="$HOME/Library/LaunchAgents/com.duobei.agent.plist"
state="$HOME/Library/Application Support/Duobei"
if [[ -e "$bin" || -L "$bin" || -e "$plist" || -L "$plist" ]]; then echo 'Duobei Agent already installed'; exit 1; fi
plutil -replace EnvironmentVariables.DUOBEI_SERVER_URL -string '${panel}' com.duobei.agent.plist
sudo mkdir -p /usr/local/bin
${promptCode}
printf '%s\\n' "$code" | ./duobei-agent --server '${panel}' --state-dir "$state" --enroll-stdin --probe
unset code
sudo install -m 755 duobei-agent "$bin"
mkdir -p "$HOME/Library/LaunchAgents"
install -m 600 com.duobei.agent.plist "$plist"
launchctl bootstrap "gui/$(id -u)" "$plist"`);
}
