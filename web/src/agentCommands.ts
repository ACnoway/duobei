// Never interpolate device names or enrollment codes into shell commands or download URLs.
declare const __AGENT_BOOTSTRAP_SHA256__: string;
export const platforms = {
  Docker: 'Docker Engine · 一键部署',
  Linux: 'systemd · 自动识别架构',
  Windows: '图形安装包 · 无需 PowerShell',
  macOS: 'LaunchAgent · 自动识别架构',
};
export type Platform = keyof typeof platforms;
export type Arch = 'amd64' | 'arm64';
export const releases = 'https://github.com/ACnoway/duobei/releases';

export function panelOrigin(value: string) {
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

export function installerLinks(arch: Arch, version?: string) {
  const tag = releaseVersion(version);
  const base = `${releases}/${tag ? `download/v${tag}` : 'latest/download'}`;
  return {
    setup: `${base}/duobei-agent-setup-windows-${arch}.exe`, sums: `${base}/SHA256SUMS.txt`,
    script: `https://raw.githubusercontent.com/ACnoway/duobei/${tag ? `v${tag}` : 'master'}/deploy/get-agent.sh`,
  };
}

export function installCommand(platform: Platform, address: string, version?: string) {
  const panel = panelOrigin(address);
  if (!panel || platform === 'Windows') return '';
  const tag = releaseVersion(version);
  const { script } = installerLinks('amd64', tag);
  // Fail closed on partial downloads and on a moving preview branch. The hash is embedded at build time.
  const check = platform === 'macOS' ? 'shasum -a 256 -c -' : platform === 'Linux' ? 'sha256sum -c -' : '(if command -v sha256sum >/dev/null; then sha256sum -c -; else shasum -a 256 -c -; fi)';
  return `(f=$(mktemp) && trap 'rm -f "$f"' EXIT && curl -fsSL --proto '=https' '${script}' -o "$f" && echo "${__AGENT_BOOTSTRAP_SHA256__}  $f" | ${check} && bash "$f" ${platform.toLowerCase()} '${panel}' ${tag || 'latest'})`;
}
