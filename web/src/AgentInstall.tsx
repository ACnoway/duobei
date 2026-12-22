import { useEffect, useRef, useState } from 'react';
import { apiFetch } from './api';
import { Arch, installCommand, panelOrigin, Platform, platforms, releases, releaseVersion } from './agentCommands';
import { fmtTime } from './ui';

type Enrollment = { token: string; expiresAt: number };

function CopyButton({ value, label, onFailure }: { value: string; label: string; onFailure?: () => void }) {
  const [status, setStatus] = useState('');
  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      setStatus('已复制');
    } catch {
      onFailure?.();
      setStatus('请手动选中复制');
    }
  }
  return <div className="row">
    {status && <span role="status" className="muted">{status}</span>}
    <button type="button" className="btn" onClick={copy}>{label}</button>
  </div>;
}

function PairingCode() {
  const [name, setName] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [code, setCode] = useState<Enrollment>();
  const [reveal, setReveal] = useState(false);
  const pending = useRef<AbortController>();
  useEffect(() => () => pending.current?.abort(), []);
  useEffect(() => {
    if (!code) return;
    const timer = window.setTimeout(() => {
      setCode(undefined);
      setError('接入码已过期。若设备尚未注册，请重新生成。');
    }, Math.max(0, code.expiresAt - Date.now()));
    return () => window.clearTimeout(timer);
  }, [code]);

  async function create(e: React.FormEvent) {
    e.preventDefault();
    if (busy || code) return;
    setBusy(true);
    setError('');
    setReveal(false);
    const request = new AbortController();
    pending.current = request;
    try {
      const result = await apiFetch<Enrollment>('/nodes/enrollments', {
        method: 'POST', body: { nameHint: name.trim(), ttlSeconds: 600 }, signal: request.signal,
      });
      if (!request.signal.aborted) setCode(result);
    } catch (err) {
      if (!request.signal.aborted) setError(err instanceof Error ? err.message : '生成失败，请重试');
    } finally {
      setBusy(false);
    }
  }
  return <section className="agent-pairing">
    <h3>2. 粘贴一次性接入码</h3>
    {code ? <>
      <p className="hint">仅在 Enrollment code 提示处粘贴。关闭或返回修改后不再显示，未使用的码有效至 {fmtTime(code.expiresAt)}。</p>
      <div className="cmd-box">
        <code>{reveal ? code.token : '••••••••••••••••'}</code>
        <button className="text-btn" onClick={() => setReveal(!reveal)}>{reveal ? '隐藏' : '显示'}</button>
        <CopyButton value={code.token} label="复制接入码" onFailure={() => setReveal(true)} />
      </div>
    </> : <>
      <p className="hint">等终端提示 Enrollment code 再生成，有效期 10 分钟。粘贴后按回车，输入时不会显示字符。</p>
      <form className="row" onSubmit={create}>
        <input className="compact" aria-label="设备名称" placeholder="设备名称（选填，默认使用主机名）" value={name} maxLength={80} disabled={busy} onChange={e => setName(e.target.value)} />
        <button type="submit" disabled={busy} className="btn secondary">{busy ? '正在生成…' : '生成接入码'}</button>
      </form>
    </>}
    {error && <p className="banner warn" role="alert">{error}</p>}
  </section>;
}

function InstallDialog({ version, onClose }: { version?: string; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [deploy, setDeploy] = useState(false);
  const [platform, setPlatform] = useState<Platform>('Docker');
  const [arch, setArch] = useState<Arch>('amd64');
  const [address, setAddress] = useState(() => panelOrigin(window.location.origin));
  const panel = panelOrigin(address);
  const tag = releaseVersion(version);
  const command = installCommand(platform, arch, panel, tag);
  const terminal = platform === 'Windows' ? '管理员 PowerShell' : platform === 'macOS' ? 'macOS 终端' : 'Bash 终端';
  useEffect(() => { dialog.current?.showModal(); }, []);
  useEffect(() => {
    dialog.current?.scrollTo(0, 0);
    dialog.current?.querySelector<HTMLElement>('h2')?.focus();
  }, [deploy]);
  return <dialog ref={dialog} className="agent-dialog" aria-labelledby="add-device-title" onClose={onClose}>
    <div className="space-between section-head">
      <h2 tabIndex={-1} id="add-device-title">添加设备</h2>
      <button type="button" className="text-btn" onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    {!deploy ? <form onSubmit={e => { e.preventDefault(); if (command) setDeploy(true); }}>
      <h3>选择目标设备的安装方式</h3>
      <div className="agent-platforms">
        {(Object.keys(platforms) as Platform[]).map(p => <button type="button" key={p} aria-pressed={platform === p} onClick={() => setPlatform(p)}>
          <strong>{p}</strong><span>{platforms[p]}</span>
        </button>)}
      </div>
      {platform !== 'Docker' && <label>目标设备架构
        <select value={arch} onChange={e => setArch(e.target.value as Arch)}>
          <option value="amd64">x86-64 / Intel / AMD</option>
          <option value="arm64">ARM64{platform === 'macOS' ? ' / Apple 芯片' : ''}</option>
        </select>
      </label>}
      <label>面板地址
        <input type="url" value={address} onChange={e => setAddress(e.target.value)} placeholder="https://panel.example.com" autoComplete="off" required />
      </label>
      {address && !panel ? <p className="banner warn" role="alert">请输入 HTTPS 域名或 IPv4 地址，可带端口。不能使用本机回环地址、路径、账号或参数。</p>
        : <p className="hint">请确认目标设备能访问此 HTTPS 地址，并且代理支持 WebSocket。本机备份不需要安装 Agent。</p>}
      <p className="hint">远程设备目前支持注册、心跳和对账，暂不执行远程备份。</p>
      <div className="space-between agent-footer">
        <a href="https://github.com/ACnoway/duobei/blob/master/docs/AGENT_INSTALL.md" target="_blank" rel="noreferrer">安装与升级说明</a>
        <button type="submit" className="btn" disabled={!command}>下一步：获取部署命令</button>
      </div>
    </form> : <>
      <div className="row mb-12">
        <span className="badge">{platform}{platform === 'Docker' ? '' : ` · ${arch}`}</span>
        <span className="muted">{panel}</span>
        <button className="text-btn" onClick={() => setDeploy(false)}>修改安装选项</button>
      </div>
      {!tag && <p className="banner warn">当前面板没有正式版本号，命令使用<a href={releases} target="_blank" rel="noreferrer">最新稳定版</a>。首次发布前不可下载。</p>}
      <div className="space-between">
        <h3>1. 在目标设备运行命令</h3>
        <CopyButton value={command} label="复制部署命令" />
      </div>
      <p className="hint">粘贴到 {terminal} 运行。{platform === 'Docker' ? '自动拉取 GHCR 镜像并启动容器。' : '自动下载、校验 SHA256 并安装。'}{tag && `版本 v${tag}。`}仅用于首次安装。</p>
      <pre className="log-box" tabIndex={0}>{command}</pre>
      <PairingCode />
      <div className="space-between agent-footer">
        <span className="muted">启动后，请在设备列表确认新设备显示「在线」。</span>
        <button className="btn secondary" onClick={() => dialog.current?.close()}>返回设备列表</button>
      </div>
    </>}
  </dialog>;
}

export default function AgentInstall({ version, onRefresh }: { version?: string; onRefresh: () => void }) {
  const [open, setOpen] = useState(false);
  return <>
    <button className="btn" onClick={() => setOpen(true)}>添加设备</button>
    {open && <InstallDialog version={version} onClose={() => { setOpen(false); onRefresh(); }} />}
  </>;
}
