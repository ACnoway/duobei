import { useEffect, useRef, useState } from 'react';
import { apiFetch } from './api';
import { Arch, composeStart, composeYaml, installCommand, installerLinks, panelOrigin, Platform, platforms, releases, releaseVersion } from './agentCommands';
import { fmtTime } from './ui';

type Enrollment = { id: string; token: string; expiresAt: number };
type PairingStatus = {
  state: 'pending' | 'registered' | 'online' | 'revoked' | 'expired' | 'cancelled';
  nodeId?: string;
  nodeName?: string;
};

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

function PairingCode({ windows }: { windows: boolean }) {
  const [name, setName] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [code, setCode] = useState<Enrollment>();
  const [reveal, setReveal] = useState(false);
  const [progress, setProgress] = useState<PairingStatus>();
  const [pollError, setPollError] = useState(false);
  const pending = useRef<AbortController>();
  const id = code?.id;
  const watching = !!id && (progress?.state === 'pending' || progress?.state === 'registered');
  useEffect(() => () => pending.current?.abort(), []);

  function applyStatus(status: PairingStatus) {
    setPollError(false);
    setProgress(status);
    if (status.state !== 'pending') {
      setReveal(false);
      setCode(prev => prev?.token ? { ...prev, token: '' } : prev);
      setError('');
    }
    if (status.state === 'cancelled' || status.state === 'expired') {
      setCode(undefined);
      setError(status.state === 'cancelled' ? '接入码已撤销，不能再用于注册。' : '接入码已过期，请重新生成。');
    }
  }

  useEffect(() => {
    if (!id) return;
    // Bound secret lifetime even if the status endpoint becomes unreachable.
    const timer = window.setTimeout(() => {
      setCode(prev => prev?.id === id ? { ...prev, token: '' } : prev);
    }, 600000);
    return () => window.clearTimeout(timer);
  }, [id]);

  useEffect(() => {
    if (!id || !watching || busy) return;
    const controller = new AbortController();
    let timer: number;
    async function poll() {
      let delay = 2500;
      try {
        const status = await apiFetch<PairingStatus>(`/nodes/enrollments/${id}`, { signal: controller.signal });
        if (controller.signal.aborted) return;
        applyStatus(status);
        if (status.state !== 'pending' && status.state !== 'registered') return;
      } catch {
        if (controller.signal.aborted) return;
        setPollError(true);
        delay = 6000;
      }
      timer = window.setTimeout(poll, delay);
    }
    void poll();
    return () => { controller.abort(); window.clearTimeout(timer); };
  }, [id, watching, busy]);

  async function cancel() {
    if (!id || busy) return;
    setBusy(true);
    setError('');
    const request = new AbortController();
    pending.current = request;
    try {
      const result = await apiFetch<PairingStatus>(`/nodes/enrollments/${id}`, { method: 'DELETE', signal: request.signal });
      if (!request.signal.aborted) applyStatus(result);
    } catch {
      setError('未能确认撤销结果，正在重新查询。');
    } finally {
      setBusy(false);
    }
  }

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
      if (!request.signal.aborted) {
        setCode(result);
        setProgress({ state: 'pending' });
        setPollError(false);
      }
    } catch (err) {
      if (!request.signal.aborted) setError(err instanceof Error ? err.message : '生成失败，请重试');
    } finally {
      setBusy(false);
    }
  }
  if (progress?.state === 'registered' || progress?.state === 'online' || progress?.state === 'revoked') {
    return <section className="agent-pairing" role="status">
      <h3>2. {progress.nodeName || progress.nodeId} · {progress.state === 'online' ? '已确认上线' : progress.state === 'registered' ? '已注册，等待上线' : '设备已停用'}</h3>
      <p className="hint">设备编号：{progress.nodeId}</p>
      {progress.state === 'registered' && <p className="hint">接入码已使用，请勿重复安装。若长时间未上线，请检查 Agent 服务、HTTPS 证书和 WebSocket 代理。</p>}
      {progress.state === 'online' && <p className="banner ok">设备已连接到面板。在线不代表已完成备份。</p>}
      {pollError && <p className="banner warn">暂时无法确认在线状态，正在重试。</p>}
    </section>;
  }
  return <section className="agent-pairing">
    <h3>2. 粘贴一次性接入码</h3>
    {code ? <>
      <p className="hint">仅在{windows ? '安装窗口的接入码输入框' : '终端的 Enrollment code 提示处'}粘贴。关闭或返回修改后不再显示，未使用的码有效至 {fmtTime(code.expiresAt)}。</p>
      {code.token && <div className="cmd-box">
        <code>{reveal ? code.token : '••••••••••••••••'}</code>
        <button className="text-btn" onClick={() => setReveal(!reveal)}>{reveal ? '隐藏' : '显示'}</button>
        <CopyButton value={code.token} label="复制接入码" onFailure={() => setReveal(true)} />
      </div>}
      <div className="space-between mt-8">
        <span className="muted" role="status">{pollError ? '状态查询失败，正在重试…' : '等待设备注册，完成后会自动更新…'}</span>
        <button className="btn danger sm" disabled={busy} onClick={cancel}>{busy ? '正在撤销…' : '撤销接入码'}</button>
      </div>
    </> : <>
      <p className="hint">{windows ? '打开安装包后再生成，粘贴到安装窗口并点击「安装」。' : '等终端提示 Enrollment code 再生成，粘贴后按回车，输入时不会显示字符。'}有效期 10 分钟。</p>
      <form className="row" onSubmit={create}>
        <input className="compact" aria-label="设备名称" placeholder="设备名称（选填，默认使用主机名）" value={name} maxLength={80} disabled={busy} onChange={e => setName(e.target.value)} />
        <button type="submit" disabled={busy} className="btn secondary">{busy ? '正在生成…' : '生成接入码'}</button>
      </form>
    </>}
    {error && <p className="banner warn" role="alert">{error}</p>}
  </section>;
}

function DockerChoice({ compose, onChange }: { compose: boolean; onChange: (value: boolean) => void }) {
  return <div className="agent-method" role="group" aria-label="Docker 部署方式">
    <button type="button" aria-pressed={!compose} onClick={() => onChange(false)}>一键安装</button>
    <button type="button" aria-pressed={compose} onClick={() => onChange(true)}>Compose 自行部署</button>
  </div>;
}

function ComposeInstall({ panel, tag }: { panel: string; tag: string }) {
  const yaml = composeYaml(panel, tag);
  return <>
    <div className="space-between">
      <h3>1. 保存 compose.yml</h3>
      <div className="row">
        <a href={`data:text/yaml;charset=utf-8,${encodeURIComponent(yaml)}`} download="compose.yml">下载文件</a>
        <CopyButton value={yaml} label="复制 compose.yml" />
      </div>
    </div>
    <p className="hint">在目标设备新建独立目录，保存以下文件。已填入面板地址和镜像版本，不含接入码。</p>
    <pre className="log-box" tabIndex={0}>{yaml}</pre>
    <div className="space-between">
      <strong>首次注册并启动</strong>
      <CopyButton value={composeStart} label="复制启动命令" />
    </div>
    <p className="hint">在文件所在目录的 Bash 终端执行。只需注册一次，之后用 <code>docker compose up -d</code> 启动，保留身份卷。</p>
    <pre className="log-box" tabIndex={0}>{composeStart}</pre>
  </>;
}

function InstallDialog({ version, onClose }: { version?: string; onClose: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const [deploy, setDeploy] = useState(false);
  const [platform, setPlatform] = useState<Platform>('Docker');
  const [useCompose, setUseCompose] = useState(false);
  const [verify, setVerify] = useState(false);
  const [arch, setArch] = useState<Arch>('amd64');
  const [address, setAddress] = useState(() => panelOrigin(window.location.origin));
  const panel = panelOrigin(address);
  const tag = releaseVersion(version);
  const windows = platform === 'Windows';
  const links = installerLinks(arch, tag);
  const compose = platform === 'Docker' && useCompose;
  const dockerChoice = platform === 'Docker' && <DockerChoice compose={compose} onChange={setUseCompose} />;
  const command = installCommand(platform, panel, tag, verify);
  const terminal = platform === 'macOS' ? 'macOS 终端' : 'Bash 终端';
  useEffect(() => { dialog.current?.showModal(); }, []);
  useEffect(() => {
    body.current?.scrollTo(0, 0);
    dialog.current?.querySelector<HTMLElement>('h2')?.focus();
  }, [deploy]);
  return <dialog ref={dialog} className="agent-dialog" aria-labelledby="add-device-title" onClose={onClose}>
    <div className="dialog-head">
      <h2 tabIndex={-1} id="add-device-title">添加设备</h2>
      <button type="button" className="btn secondary sm" onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    {!deploy ? <form className="dialog-form" onSubmit={e => { e.preventDefault(); if (panel) setDeploy(true); }}>
      <div className="dialog-body" ref={body}>
        <h3>选择目标设备的安装方式</h3>
        <div className="agent-platforms">
          {(Object.keys(platforms) as Platform[]).map(p => <button type="button" key={p} aria-pressed={platform === p} onClick={() => setPlatform(p)}>
            <strong>{p}</strong><span>{platforms[p]}</span>
          </button>)}
        </div>
        {dockerChoice}
        {windows && <label>目标设备架构
          <select value={arch} onChange={e => setArch(e.target.value as Arch)}>
            <option value="amd64">x86-64 / Intel / AMD</option>
            <option value="arm64">ARM64</option>
          </select>
        </label>}
        <label>面板地址
          <input type="url" value={address} onChange={e => setAddress(e.target.value)} placeholder="https://panel.example.com" autoComplete="off" required />
        </label>
        {address && !panel ? <p className="banner warn" role="alert">请输入 HTTPS 域名或 IPv4 地址，可带端口。不能使用本机回环地址、路径、账号或参数。</p>
          : <p className="hint">请确认目标设备能访问此 HTTPS 地址，并且代理支持 WebSocket。本机备份不需要安装 Agent。</p>}
        <p className="hint mb-0">接入只建立连接。要从设备页手动备份，还需在远端 Agent 上单独指定源目录、已有仓库及原生 ID，密码留在设备上。</p>
      </div>
      <div className="dialog-foot">
        <a href="https://github.com/ACnoway/duobei/blob/master/docs/AGENT_INSTALL.md" target="_blank" rel="noreferrer">安装与升级说明</a>
        <button type="submit" className="btn" disabled={!panel}>下一步：{windows ? '下载安装包' : compose ? '获取 compose.yml' : '获取部署命令'}</button>
      </div>
    </form> : <div className="dialog-form">
      <div className="dialog-body" ref={body}>
        <div className="row mb-12">
          <span className="badge">{platform}{windows ? ` · ${arch}` : ''}</span>
          <span className="muted">{panel}</span>
          <button type="button" className="text-btn" onClick={() => setDeploy(false)}>修改安装选项</button>
        </div>
        {dockerChoice}
        {!tag && <p className="banner warn">当前为预览版本，将使用<a href={releases} target="_blank" rel="noreferrer">最新稳定版</a>。首次发布前不可下载。</p>}
        {windows ? <>
          <h3>1. 下载并双击 Windows 安装包</h3>
          <div className="row mb-12">
            <a className="btn" href={links.setup}>下载 EXE · {arch}</a>
            <a href={links.sums} target="_blank" rel="noreferrer">SHA256 校验清单</a>
          </div>
          <p className="hint">核对安装包后，以管理员身份安装。无需 PowerShell。请将以下地址粘贴到安装窗口的「面板地址」。</p>
          <div className="cmd-box mb-12">
            <code>{panel}</code>
            <CopyButton value={panel} label="复制面板地址" />
          </div>
        </> : compose ? <ComposeInstall panel={panel} tag={tag} /> : <>
          <div className="space-between">
            <h3>1. 在目标设备运行命令</h3>
            <CopyButton key={command} value={command} label="复制部署命令" />
          </div>
          <p className="hint">粘贴到 {terminal} 运行。{verify ? '先校验再运行' : '直接运行'} GitHub 上的<a href={links.script} target="_blank" rel="noreferrer">安装脚本</a>，{platform === 'Docker' ? '从 GHCR 拉取镜像。' : '自动识别架构并核对安装包。'}</p>
          <pre className="log-box" tabIndex={0}>{command}</pre>
          <label className="agent-verify"><input type="checkbox" checked={verify} onChange={e => setVerify(e.target.checked)} />执行前校验脚本 SHA256（命令较长）</label>
        </>}
        <PairingCode windows={windows} />
      </div>
      <div className="dialog-foot">
        <span className="muted small">启动后，请在设备列表确认新设备显示「在线」。</span>
        <button type="button" className="btn secondary" onClick={() => dialog.current?.close()}>返回设备列表</button>
      </div>
    </div>}
  </dialog>;
}

export default function AgentInstall({ version, onRefresh }: { version?: string; onRefresh: () => void }) {
  const [open, setOpen] = useState(false);
  return <>
    <button className="btn" onClick={() => setOpen(true)}>添加设备</button>
    {open && <InstallDialog version={version} onClose={() => { setOpen(false); onRefresh(); }} />}
  </>;
}
