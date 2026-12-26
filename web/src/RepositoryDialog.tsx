import React, { FormEvent, useEffect, useRef, useState } from 'react';
import { apiFetch, newIdempotencyKey, NodeItem, RepoItem } from './api';
import LocalAccess, { localRoot } from './LocalAccess';
import RepositoryFolders from './RepositoryFolders';
import CloudConnection, { Locations } from './CloudConnection';

export default function RepositoryDialog({ local, repos, onClose, onSaved }: {
  local: NodeItem; repos: RepoItem[]; onClose: () => void; onSaved: (message: string) => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [locations, setLocations] = useState<Locations>();
  const [loadError, setLoadError] = useState('');
  const [retry, setRetry] = useState(0);
  const [cloud, setCloud] = useState(false);
  const [root, setRoot] = useState('');
  const [connecting, setConnecting] = useState<'add' | 'update'>();
  const [notice, setNotice] = useState('');
  const [busy, setBusy] = useState(false);
  const [browsing, setBrowsing] = useState(false);
  const [footer, setFooter] = useState<React.ReactNode>(null);
  useEffect(() => { dialog.current?.showModal(); }, []);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<Locations>('/repository-locations', { signal }).then(data => {
      if (!signal.aborted) setLocations(data);
    }).catch(e => { if (!signal.aborted) setLoadError(e.message); });
    return () => controller.abort();
  }, [retry]);

  const roots = (cloud ? locations?.rcloneRoots : locations?.localRoots) ?? [];
  const selected = root || roots[0];
  const editingCloud = cloud && !!locations && (!locations.rcloneAvailable || !roots.length || !!connecting);
  function switchStorage(next: boolean) {
    if (next === cloud) return;
    setCloud(next); setRoot(''); setConnecting(undefined); setNotice('');
  }
  const showForm = !!locations && (!cloud || (!!selected && locations.rcloneAvailable));
  const showFooter = showForm && !editingCloud && !browsing;
  return <dialog ref={dialog} className="repo-dialog" aria-labelledby="repo-title" onClose={onClose}
    onCancel={e => { if (busy || browsing || connecting) e.preventDefault();
      if (!busy) { setBrowsing(false); setConnecting(undefined); } }}>
    <div className="dialog-head">
      <h2 id="repo-title">添加仓库</h2>
      <button type="button" className="btn secondary sm" disabled={busy} onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    <div className="dialog-form">
      <div className="dialog-body">
        <fieldset disabled={busy}>
        {!browsing && <>
          <h3>1. 备份存到哪里？</h3>
          <div className="agent-platforms">
            <button type="button" aria-pressed={!cloud} onClick={() => switchStorage(false)}>
              <strong>设备硬盘</strong><span>本机磁盘、外接硬盘、已挂载的 NAS</span>
            </button>
            <button type="button" aria-pressed={cloud} onClick={() => switchStorage(true)}>
              <strong>远端网盘</strong><span>WebDAV、R2、S3 或已有 Rclone 连接</span>
            </button>
          </div>
        </>}
        {!locations && !loadError && <p role="status">读取存储位置…</p>}
        {loadError && <div role="alert" className="banner warn space-between">{loadError}
          <button type="button" className="btn secondary sm" onClick={() => { setLoadError(''); setRetry(n => n + 1); }}>重试</button>
        </div>}
        {locations && <>
          {!browsing && !cloud && <p className="hint">存储设备：{local.name}。请使用面板本机可访问的路径，Docker 部署请填写容器内路径。</p>}
          {cloud && !browsing && <>
            {notice && <p role="status" className="banner ok">{notice}</p>}
            {locations.rcloneAvailable && <div className="space-between cloud-tools">
              <span>✓ Rclone 已就绪</span>
              {!editingCloud && <div className="row">
                {locations.managedRoots?.includes(selected) && <button type="button" className="text-btn" onClick={() => { setNotice(''); setConnecting('update'); }}>更新凭据</button>}
                <button type="button" className="btn secondary sm" onClick={() => { setNotice(''); setConnecting('add'); }}>连接其他网盘</button>
              </div>}
            </div>}
            {!roots.length && locations.rcloneAvailable && <p className="hint">还没有授权给面板的网盘。连接后就能选择备份位置。</p>}
            {editingCloud && <CloudConnection key={String(locations.rcloneAvailable)} locations={locations} busy={busy} setBusy={setBusy}
              updating={connecting === 'update' ? selected : undefined} onCancel={connecting ? () => setConnecting(undefined) : undefined}
              onDone={(next, location) => {
                setLocations(next); setConnecting(undefined);
                if (location) setRoot(location);
                setNotice(location ? '已验证目录并加密保存凭据。请继续选择新建或导入仓库。' : 'Rclone 安装完成。');
              }} />}
          </>}
          {cloud && !editingCloud && <label>已授权网盘
            <select value={selected} onChange={e => { setNotice(''); setBrowsing(false); setRoot(e.target.value); }}>
              {roots.map(path => <option key={path} value={path}>{path}</option>)}
            </select>
          </label>}
          {showForm && <div hidden={editingCloud}>
            <LocationForm key={cloud ? `cloud:${selected}` : 'disk'} root={selected || ''} locations={locations} refresh={setLocations}
              cloud={cloud} repos={repos} browsing={browsing} setBrowsing={setBrowsing} busy={busy} setBusy={setBusy} onSaved={onSaved}
              onFooter={setFooter} />
          </div>}
        </>}
        </fieldset>
      </div>
      {showFooter && footer && <div className="dialog-foot">{footer}</div>}
    </div>
  </dialog>;
}

function joinFolder(root: string, folder: string) {
  const sep = root.includes('\\') ? '\\' : '/';
  return folder ? root.replace(/[/\\]$/, '') + sep + folder.split('/').join(sep) : root;
}

const formId = 'repo-location-form';

function LocationForm({ root, cloud, locations, refresh, repos, browsing, setBrowsing, busy, setBusy, onSaved, onFooter }: {
  locations: Locations; refresh: (data: Locations) => void;
  browsing: boolean; setBrowsing: (open: boolean) => void;
  root: string; cloud: boolean; repos: RepoItem[]; busy: boolean;
  setBusy: (busy: boolean) => void; onSaved: (message: string) => void;
  onFooter: (node: React.ReactNode) => void;
}) {
  const browseButton = useRef<HTMLButtonElement>(null);
  const wasBrowsing = useRef(false);
  useEffect(() => {
    if (!browsing && wasBrowsing.current) browseButton.current?.focus();
    wasBrowsing.current = browsing;
  }, [browsing]);
  function finishBrowsing(path?: string) {
    if (path !== undefined) {
      setFolder(cloud ? path : joinFolder(start, path));
      setError('');
    }
    setBrowsing(false);
  }
  const [importing, setImporting] = useState(false);
  const [name, setName] = useState('');
  const [manualFolder, setFolder] = useState<string>();
  const [start, setStart] = useState(root);
  const [password, setPassword] = useState('');
  const [confirm, setConfirm] = useState('');
  const [error, setError] = useState('');
  const safeName = (value: string) => /^[\p{L}\p{N}_-][\p{L}\p{N}_. -]*$/u.test(value) && !/[ .]$/.test(value);
  // Suggest a dedicated folder for new repositories, but never change an
  // explicitly selected path when the display name is subsequently edited.
  const suggested = !importing && safeName(name.trim()) ? name.trim() : '';
  const folder = manualFolder ?? (cloud ? suggested : root && suggested ? joinFolder(root, suggested) : '');
  const disk = localRoot(locations.localRoots, folder);
  const destination = cloud ? `${root}/${folder}` : folder.trim();
  const locator = (cloud ? 'rclone:' : '') + destination;
  const duplicate = repos.find(r => r.locator === locator);
  const validFolder = cloud ? safeName(folder) : !!disk && !!folder && folder === folder.trim();
  const submitDisabled = busy || !validFolder || !!duplicate || !name.trim();

  useEffect(() => {
    onFooter(
      <button className="btn block" type="submit" form={formId} disabled={submitDisabled}>
        {busy ? '正在检查存储位置…' : importing ? '只读导入' : '创建仓库'}
      </button>
    );
  }, [onFooter, submitDisabled, busy, importing]);
  useEffect(() => () => onFooter(null), [onFooter]);

  function changeMode(value: boolean) {
    if (value === importing) return;
    setImporting(value); setPassword(''); setConfirm(''); setError('');
  }

  async function submit(e: FormEvent) {
    e.preventDefault();
    if (busy || !validFolder || duplicate || !name.trim()) return;
    if (!importing && password !== confirm) { setError('两次输入的仓库密码不一致'); return; }
    setBusy(true);
    setError('');
    try {
      const result = await apiFetch<{ importedSnapshots?: number }>(importing ? '/repositories/imports' : '/repositories', {
        method: 'POST', idempotencyKey: newIdempotencyKey(), body: { name: name.trim(), locator, password },
      });
      onSaved(importing ? `已只读导入「${name.trim()}」，共 ${result.importedSnapshots ?? 0} 份快照` : `已创建「${name.trim()}」，可在仓库旁点「新建备份」`);
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  }

  if (browsing) return <>
    {!cloud && <label>从这里开始浏览<select value={start} onChange={e => setStart(e.target.value)}>
      {locations.localRoots.map(path => <option key={path}>{path}</option>)}
    </select></label>}
    <RepositoryFolders key={start} root={start} cloud={cloud} repos={repos}
      onPick={finishBrowsing} onCancel={() => finishBrowsing()} />
  </>;

  return <form id={formId} onSubmit={submit} onChange={() => setError('')}>
    <h3>2. 在这里添加仓库</h3>
    <div className="agent-method">
      <button type="button" aria-pressed={!importing} onClick={() => changeMode(false)}>新建仓库</button>
      <button type="button" aria-pressed={importing} onClick={() => changeMode(true)}>导入已有仓库</button>
    </div>
    {importing && <p className="hint">只读接入已有 Restic 仓库，不初始化、不修改原数据。</p>}
    {cloud && !importing && <p className="hint">每个仓库使用独立文件夹，默认按仓库名称填写，可修改或选择空文件夹。</p>}
    <label>仓库名称<input placeholder="例如：网站异地备份" required value={name} onChange={e => setName(e.target.value)} /></label>
    <div className="row repo-folder-input">
      <label>{cloud ? '网盘文件夹名' : '仓库完整路径'}<input className="compact" spellCheck={false}
        placeholder={cloud ? '例如：site' : root ? joinFolder(root, 'site') : '请输入本机绝对路径'} required
        value={folder} onChange={e => setFolder(e.target.value)} /></label>
      <button className="btn secondary" ref={browseButton} type="button" disabled={!root}
        onClick={() => { setStart(cloud ? root : disk || root); setBrowsing(true); }}>浏览目录</button>
    </div>
    {cloud && !validFolder && folder && <p className="hint" role="alert">请填写单层目录名，以文字、数字、下划线或短横线开头，不含路径分隔符。</p>}
    {!cloud && <>
      <p className="hint">{importing ? '请选择已有仓库所在的文件夹。' : '可直接选空文件夹，或输入要新建的完整路径。不会再追加目录。'}</p>
      {!root ? <p role="alert">还没有可用的硬盘目录，请先添加。</p> : folder && !validFolder && <p className="hint" role="alert">请浏览已授权的位置，或先授权新路径所在的目录。</p>}
      <LocalAccess kind="repo" locations={locations} suggestion={!disk && folder ? folder : ''} onRefresh={(next, granted) => {
        refresh(next);
        if (granted && !localRoot([granted], folder)) setFolder(suggested ? joinFolder(granted, suggested) : granted);
      }} />
    </>}
    {validFolder && <div className="inset repo-preview">{importing ? '将从这里读取' : '将备份到这里'}<code>{destination}</code>
      {duplicate && <span role="alert">该位置已添加为「{duplicate.name}」，请选择其他目录。</span>}
    </div>}
    <label>{importing ? '原仓库密码' : '仓库密码（至少 8 位）'}
      <input type="password" autoComplete="new-password" required minLength={importing ? 1 : 8} value={password} onChange={e => setPassword(e.target.value)} />
    </label>
    {!importing && <label>确认仓库密码<input type="password" autoComplete="new-password" required value={confirm} onChange={e => setConfirm(e.target.value)} /></label>}
    <p className="hint mb-0">这是加密备份数据的 Restic 密码，不是设备或网盘的登录密码。请单独妥善保存。</p>
    {error && <div role="alert" className="banner warn mt-12 mb-0">{error}</div>}
  </form>;
}
