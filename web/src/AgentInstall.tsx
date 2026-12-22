import { useState } from 'react';

const release = 'https://github.com/ACnoway/duobei/releases';

export default function AgentInstall({ version }: { version?: string }) {
  const [platform, setPlatform] = useState('Docker');
  const [arch, setArch] = useState('amd64');
  const published = version && /^\d+\.\d+\.\d+(?:-[\w.-]+)?$/.test(version);
  const os = platform === 'macOS' ? 'darwin' : platform.toLowerCase();
  const file = platform === 'Docker' ? `duobei-compose_${version}.tar.gz`
    : `duobei-agent_${version}_${os}_${arch}.${os === 'windows' ? 'zip' : 'tar.gz'}`;
  const panel = window.location.protocol === 'https:' ? window.location.origin : 'https://panel.example.com';
  return (
    <details className="inset-card mb-12">
      <summary>安装独立 Agent · Docker / Linux / Windows / macOS</summary>
      <p className="hint">备份本机只需点「启用本机」。其他设备需主动连接面板，目前支持注册、心跳和对账，暂不执行远程备份。</p>
      <div className="grid-2">
        <label>安装方式<select value={platform} onChange={e => setPlatform(e.target.value)}>
          {['Docker', 'Linux', 'Windows', 'macOS'].map(p => <option key={p}>{p}</option>)}
        </select></label>
        {platform !== 'Docker' && <label>目标设备架构<select value={arch} onChange={e => setArch(e.target.value)}>
          <option value="amd64">x86-64 / Intel / AMD</option><option value="arm64">ARM64 / Apple 芯片</option>
        </select></label>}
      </div>
      <p className="hint">1. {published ? <a href={`${release}/download/v${version}/${file}`}>下载 {file}</a> : <a href={release} target="_blank" rel="noreferrer">前往发布页选择版本</a>}，核对 SHA256SUMS.txt 后解压。<a href="https://github.com/ACnoway/duobei/blob/master/docs/AGENT_INSTALL.md" target="_blank" rel="noreferrer">安装说明</a></p>
      <p className="hint">2. 在此页生成一次性接入码，在目标设备上使用。请使用目标设备能访问的 HTTPS 面板基址，不要填本机回环地址。</p>
      {platform === 'Linux' && <code>sudo bash install-agent.sh {panel}</code>}
      {platform === 'Docker' && <pre className="log-box">{`export DUOBEI_SERVER_URL=${panel}
agent() { docker compose -p duobei-agent -f docker-compose.agent.yml "$@"; }
agent pull
read -rsp '接入码: ' code; echo
printf '%s\\n' "$code" | agent run --rm -T agent --enroll-stdin --probe && agent up -d
unset code`}</pre>}
      {platform === 'Windows' && <p className="hint">在管理员 PowerShell 中按包内 AGENT_INSTALL.md 操作，使用 install-agent.ps1 注册 Windows 服务。</p>}
      {platform === 'macOS' && <p className="hint">按包内 AGENT_INSTALL.md 注册后加载 com.duobei.agent.plist。不要在 plist 中保存接入码。</p>}
    </details>
  );
}
