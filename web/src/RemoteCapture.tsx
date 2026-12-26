import { useEffect, useRef, useState } from 'react';
import ConfirmDialog from './ConfirmDialog';
import { apiFetch, CaptureConfig, NodeItem, RemoteCaptureItem } from './api';
import { fmtTime, StateBadge } from './ui';

// randomUUID requires a secure context; a LAN console may be served over HTTP.
function captureKey() {
  if (crypto.randomUUID) return crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 15) | 64;
  bytes[8] = (bytes[8] & 63) | 128;
  const hex = Array.from(bytes, byte => byte.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function Config({ value }: { value: CaptureConfig }) {
  return <dl className="capture-config">
    <dt>备份源</dt><dd>{value.source}</dd>
    <dt>目标仓库</dt><dd>{value.repo}</dd>
    <dt>原生 ID</dt><dd>{value.nativeId}</dd>
  </dl>;
}

export default function RemoteCapture({ node, onRefresh }: { node: NodeItem; onRefresh: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [open, setOpen] = useState(false);
  const [revision, setRevision] = useState(0);
  const [items, setItems] = useState<RemoteCaptureItem[]>();
  const [sending, setSending] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [error, setError] = useState('');
  // Only retain the opaque key, never a path or credential. A lost response
  // remains unresolved across page reloads until the server matches that key.
  const storageKey = `duobei:pending-capture:${node.id}`;
  const [uncertain, setUncertain] = useState(() => {
    try { return sessionStorage.getItem(storageKey) || ''; } catch { return ''; }
  });
  const remember = (key: string) => {
    setUncertain(key);
    try {
      if (key) sessionStorage.setItem(storageKey, key);
      else sessionStorage.removeItem(storageKey);
    } catch { /* In-memory guard when browser storage is disabled. */ }
  };
  const path = `/agents/${encodeURIComponent(node.id)}/captures`;
  const capture = node.capabilities?.capture;
  const config = capture && [capture.source, capture.repo, capture.nativeId].every(value =>
    typeof value === 'string' && value.trim()) ? capture : undefined;

  useEffect(() => { if (open) dialog.current?.showModal(); }, [open]);
  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    const { signal } = controller;
    setItems(undefined);
    setError('');
    apiFetch<{ items: RemoteCaptureItem[]; matchedId?: string }>(path, { signal, idempotencyKey: uncertain || undefined }).then(data => {
      if (signal.aborted) return;
      if (!Array.isArray(data.items)) throw new Error('记录格式不正确');
      const recent = data.items.slice(0, 10);
      setItems(recent);
      if (uncertain && data.matchedId) remember('');
    }).catch(err => {
      if (!signal.aborted) setError(`读取备份记录失败：${err.message}`);
    });
    return () => controller.abort();
  }, [open, path, revision]);

  const loading = !items && !error;
  const blocked = node.revokedAt ? '设备已停用，只能查看记录。' : !node.online ? '设备离线，只能查看记录。'
    : !config ? '设备未配置远端备份，只能查看记录。' : '';
  const pending = (!sending && uncertain) || items?.some(item => item.state === 'unknown')
    ? '连接中断或结果尚未确认，不能重发。请刷新记录并核对远端设备。'
    : items?.some(item => item.state === 'offered' || item.state === 'running')
      ? '已有备份等待开始或正在运行，请稍后刷新记录。' : '';
  const disabled = !!(blocked || pending || sending || loading || error);

  const start = () => {
    if (disabled || !config || !items) return;
    setConfirmOpen(true);
  };

  const executeStart = async () => {
    if (disabled || !config || !items) return;
    setConfirmOpen(false);
    const { source, repo, nativeId } = config;
    const key = captureKey();
    setSending(true);
    remember(key);
    try {
      const item = await apiFetch<RemoteCaptureItem>(path, {
        method: 'POST', idempotencyKey: key, body: { source, repo, nativeId },
      });
      if (!item?.id || !item.state) throw new Error('未收到有效的备份记录');
      remember('');
      setItems([item, ...items.filter(old => old.id !== item.id)].slice(0, 10));
    } catch (err: any) {
      if ([400, 401, 403, 404, 409, 423].includes(err.status)) remember('');
      setError(`提交远端备份时出错：${err.message}。请刷新记录。`);
    } finally {
      setSending(false);
    }
  };

  return <div className="remote-capture">
    <div className="space-between">
      <span className="muted">{config ? '已配置单步备份' : '未配置远端备份'}</span>
      <button className="btn secondary sm" disabled={sending} onClick={() => setOpen(true)}>远端备份</button>
    </div>
    {config && <Config value={config} />}
    {open && <dialog ref={dialog} className="agent-dialog" aria-label={`远端备份 · ${node.name}`} onClose={() => setOpen(false)}>
      <div className="dialog-head">
        <h2>远端备份 · {node.name}</h2>
        <button type="button" className="btn secondary sm" onClick={() => dialog.current?.close()}>关闭</button>
      </div>
      <div className="dialog-body">
        <p className="hint">单次手动备份，记录不加入本机流程。成功仅表示 Agent 报告已生成快照，不代表可在面板恢复。</p>
        {config ? <Config value={config} /> : <p className="hint">
          在远端启动 Agent 时同时指定 <code>--capture-source</code>、<code>--capture-repo</code>、<code>--capture-native-id</code>。
          仓库密码仅保存在远端 <code>state-dir/capture.password</code>，不提交给面板。
        </p>}
        {blocked && <p className="hint">{blocked}</p>}
        {error && <div role="alert" className="banner danger">{error}</div>}
        {pending && <div role="status" className="banner warn">{pending}</div>}
        <button className="btn" disabled={disabled} onClick={start}>{sending ? '提交中…' : '立即备份'}</button>
        <div className="space-between mt-12">
          <h3>最近 10 次备份</h3>
          <button className="btn secondary sm" disabled={sending || loading} onClick={() => { setRevision(v => v + 1); onRefresh(); }}>刷新记录</button>
        </div>
        {loading && <p role="status">正在读取记录…</p>}
        {items?.length === 0 && <p className="hint">暂无远端备份记录。</p>}
        {items?.map(item => <div className="list-entry" key={item.id}>
          <div className="row">
            <StateBadge state={item.state} />
            <span className="muted">提交于 {fmtTime(item.createdAt)}{item.finishedAt && ` · 结束于 ${fmtTime(item.finishedAt)}`}</span>
          </div>
          {item.snapshotId && <div className="mono-id mt-8">快照 ID：{item.snapshotId}</div>}
          <details className="mt-8"><summary>备份编号：{item.id}</summary><Config value={item} /></details>
        </div>)}
      </div>
      {confirmOpen && config && (
        <ConfirmDialog
          title={`确认远端备份 · ${node.name}`}
          body={<>
            <p>确认让「{node.name}」立即备份一次？</p>
            <Config value={config} />
            <p className="muted">仅由远端 Agent 执行，不加入本机流程。</p>
          </>}
          confirmLabel="确认备份"
          onConfirm={() => { void executeStart(); }}
          onCancel={() => setConfirmOpen(false)}
        />
      )}
    </dialog>}
  </div>;
}
