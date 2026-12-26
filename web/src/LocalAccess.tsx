import { useState } from 'react';
import { apiFetch } from './api';
import type { Locations } from './CloudConnection';

// Only for matching the UI to an advertised starting point. The server
// independently resolves links, checks protected paths and rechecks at use.
export function localRoot(roots: string[], path: string) {
  const normalize = (p: string) => /^[a-z]:[\\/]|^\\\\/i.test(p) ? p.replace(/\\/g, '/').toLowerCase() : p;
  const target = normalize(path);
  if (target.split('/').some(p => p === '..' || p === '.')) return undefined;
  return roots.find(root => {
    const base = normalize(root).replace(/\/$/, '');
    return target === base || target.startsWith(base + '/');
  });
}

export default function LocalAccess({ kind, locations, suggestion, onRefresh }: {
  kind: 'source' | 'repo'; locations: Locations; suggestion: string;
  onRefresh: (next: Locations, path: string) => void;
}) {
  const [input, setInput] = useState<string>();
  const [compose, setCompose] = useState(false);
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState('');
  const path = (input ?? suggestion).trim();
  const state = locations.agentDir ?? '';
  const windows = state.includes('\\');
  const absolute = windows ? /^[a-z]:[\\/].+/i : /^\/.+/;
  // Only render commands for simple, single-quoted literals safe in both
  // POSIX sh and PowerShell (including its alternative quote characters).
  const safe = [state, path].every(p => absolute.test(p) && /^[\p{L}\p{M}\p{N} ._:/\\-]+$/u.test(p) && !p.split(/[\\/]/).includes('..'));
  const prefix = windows ? 'duobei.exe' : compose ? 'docker compose exec duobei duobei' : 'duobei';
  const command = `${prefix} allow --agent-dir '${state}' --${kind} '${path}'`;
  const source = kind === 'source';
  async function refresh() {
    setBusy(true); setMessage('');
    try {
      const next = await apiFetch<Locations>('/repository-locations');
      const roots = source ? next.sourceRoots : next.localRoots;
      const root = roots.includes(path) ? path : localRoot(roots, path);
      onRefresh(next, root || '');
      setMessage(root ? '已授权，可直接选择此目录。' : '尚未找到该目录，请检查命令、挂载和服务账号。');
    } catch (err) { setMessage((err as Error).message); }
    finally { setBusy(false); }
  }
  return <details className="local-access inset">
    <summary>{source ? '添加其他备份源' : '添加其他硬盘或目录'}</summary>
    <p className="hint">只需授权一次，之后可直接选择该目录和下级目录。{source ? '只允许读取备份源，不授予仓库写入权限。' : '请选择盘上专门存放仓库的文件夹，不要授权整台设备。'}</p>
    <label>要授权的已有目录<input value={input ?? suggestion} onKeyDown={e => { if (e.key === 'Enter') e.preventDefault(); }} placeholder={windows ? 'D:\\Backups' : source ? '/opt/compose' : '/mnt/usb/backups'} onChange={e => { setInput(e.target.value); setMessage(''); }} /></label>
    {!windows && <label className="agent-verify"><input type="checkbox" checked={compose} onChange={e => setCompose(e.target.checked)} />使用 Docker Compose</label>}
    <p className="hint">{compose ? `先将目录${source ? '只读' : '可写'}映射到容器，填写容器内路径。在 Compose 项目目录执行：` : `在面板所在设备上，以运行面板的账号执行${windows ? '（PowerShell）' : ''}：`}</p>
    {safe ? <code>{command}</code> : <p className="hint">请输入绝对路径。特殊字符路径请在本机使用 duobei allow --{kind} 手动授权。</p>}
    <div className="row mt-8">
      {safe && navigator.clipboard && <button type="button" className="btn secondary sm" onClick={() => navigator.clipboard.writeText(command).then(() => setMessage('命令已复制'), () => setMessage('请手动复制命令'))}>复制命令</button>}
      <button type="button" className="btn secondary sm" disabled={busy} onClick={refresh}>刷新目录</button>
      {message && <span role="status" className="hint">{message}</span>}
    </div>
  </details>;
}
