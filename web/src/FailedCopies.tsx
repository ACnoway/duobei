import { useEffect, useRef, useState } from 'react';
import ConfirmDialog from './ConfirmDialog';
import { apiFetch, FailedCopy, FlowItem, RepoItem } from './api';
import { fmtTime } from './ui';

type Page = { items: FailedCopy[]; nextCursor?: string };
export type CopyNotice = { ok: boolean; text: string };

export function copyKey(flowId: string, item: FailedCopy) {
  return JSON.stringify([flowId, item.flowRev, item.stepId, item.batchId, item.sourceRepoId, item.targetRepoId]);
}

export function isCloud(repo?: RepoItem) {
  return repo?.locator?.startsWith('rclone:');
}

export function cloudRootDenied(repo?: RepoItem) {
  return isCloud(repo) && repo?.rcloneRootAllowed === false;
}

export function cloudWriteIssue(repo?: RepoItem) {
  if (cloudRootDenied(repo)) return '网盘目录授权已移除';
  if (isCloud(repo) && repo?.canWrite === false) return '网盘仓库写入授权已移除';
  return '';
}

function targetIssue(repo?: RepoItem) {
  if (!repo) return '未找到目标仓库，请刷新后核对';
  return cloudWriteIssue(repo) || (!repo.canWrite ? '目标仓库不可写' : '');
}

function retryLabel(item: FailedCopy, flow: FlowItem) {
  if (item.flowRev !== flow.activeRev) return '旧版，仅可手动补传';
  if (!item.retryAt) return '无待执行的自动重试';
  return flow.enabled ? `下次自动重试：${fmtTime(item.retryAt)}` : `自动重试已暂停（原计划：${fmtTime(item.retryAt)}）`;
}

export default function FailedCopies({ flow, repos, blocked, sending, refreshKey, onRetry, onFlash, onClose }: {
  flow: FlowItem;
  repos: RepoItem[];
  blocked: boolean;
  sending: ReadonlySet<string>;
  refreshKey: number;
  onRetry: (flow: FlowItem, item: FailedCopy) => Promise<CopyNotice | undefined>;
  onFlash: (type: 'ok' | 'warn', text: string) => void;
  onClose: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const body = useRef<HTMLDivElement>(null);
  const [cursors, setCursors] = useState<string[]>([]);
  const [page, setPage] = useState<Page | null>(); // undefined: loading, null: failed
  const [notice, setNotice] = useState<CopyNotice>();
  const [confirming, setConfirming] = useState<FailedCopy>();

  useEffect(() => { dialog.current?.showModal(); }, []);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const cursor = cursors[cursors.length - 1];
    const query = cursor ? `?cursor=${encodeURIComponent(cursor)}` : '';
    setPage(undefined);
    apiFetch<Page>(`/flows/${encodeURIComponent(flow.id)}/failed-copies${query}`, { signal })
      .then(data => {
        if (!signal.aborted) setPage({ items: data.items ?? [], nextCursor: data.nextCursor });
      })
      .catch(() => { if (!signal.aborted) setPage(null); });
    return () => controller.abort();
  }, [flow.id, flow.activeRev, cursors, refreshKey]);

  const repoLabel = (id: string, target = false) => {
    const repo = repos.find(r => r.id === id);
    if (!repo) return id;
    const label = `${repo.name}（${id}）`;
    return isCloud(repo) ? `${label} · 网盘 ${repo.locator}${target ? '（补传会上传备份数据）' : ''}` : label;
  };

  const changePage = (stack: string[]) => {
    setNotice(undefined);
    setCursors(stack);
    body.current?.scrollTo(0, 0);
  };

  const requestRetry = (item: FailedCopy) => {
    if (blocked || sending.has(copyKey(flow.id, item)) || targetIssue(repos.find(r => r.id === item.targetRepoId))) return;
    setConfirming(item);
  };

  const executeRetry = async (item: FailedCopy) => {
    const { flowRev, stepId } = item;
    setConfirming(undefined);
    setNotice(undefined);
    const result = await onRetry(flow, item);
    if (!result) return;
    if (!dialog.current?.open) {
      onFlash(result.ok ? 'ok' : 'warn', `「${flow.name}」第 ${flowRev} 版 · 步骤 ${stepId} · ${result.text}`);
      return;
    }
    setNotice(result);
    body.current?.scrollTo(0, 0);
  };

  const loading = page === undefined;
  const next = page?.nextCursor;
  return <dialog ref={dialog} className="run-dialog" aria-labelledby="failed-title" onClose={onClose}>
    <div className="dialog-head">
      <h2 id="failed-title">失败复制 · {flow.name}</h2>
      <button type="button" className="btn secondary sm" onClick={() => dialog.current?.close()}>关闭</button>
    </div>
    <div className="dialog-body" ref={body}>
      <p className="hint">包括所有版本和已移除的复制分支。补传只复制原批次，不会重新采集。手动接管后失败不再自动重试。</p>
      <p className="hint">补传可能需要 30 分钟。关闭弹窗不会取消补传，可继续查看其他任务。</p>
      {!flow.enabled && <p className="hint">任务已暂停，恢复定时后才会继续等待中的自动重试。</p>}
      {blocked && <p className="hint">系统暂停或保险库已锁定，暂不能手动补传。</p>}
      <div className="space-between section-head">
        <span className="muted">第 {cursors.length + 1} 页 · 每页 20 条 · 浏览器时区</span>
        <div className="row">
          <button className="btn secondary sm" disabled={loading} onClick={() => changePage([...cursors])}>刷新</button>
          <button className="btn secondary sm" disabled={loading || !cursors.length} onClick={() => changePage(cursors.slice(0, -1))}>上一页</button>
          <button className="btn secondary sm" disabled={!next} onClick={() => next && changePage([...cursors, next])}>下一页</button>
        </div>
      </div>
      {notice && <div role="status" className={`banner ${notice.ok ? 'ok' : 'warn'}`}>{notice.text}</div>}
      {loading && <p role="status">正在查询失败复制…</p>}
      {page === null && <p role="alert">失败复制加载失败，请稍后刷新。</p>}
      {page && !page.items.length && <p className="hint">{cursors.length ? '本页已无记录，请返回上一页。' : '暂无失败复制。'}</p>}
      {page?.items.map(item => {
        const key = copyKey(flow.id, item);
        const pending = sending.has(key);
        const issue = targetIssue(repos.find(r => r.id === item.targetRepoId));
        return <div key={key} className="list-entry space-between">
          <div>
            <strong>第 {item.flowRev} 版 · 步骤 {item.stepId}</strong>
            <div className="muted-line">批次 {item.batchId} · 采集于 {fmtTime(item.capturedAt)}</div>
            <div className="muted-line">源仓库：{repoLabel(item.sourceRepoId)} → 目标仓库：{repoLabel(item.targetRepoId, true)}</div>
            <div className="muted-line">已重试 {item.retryCount} 次 · {pending ? '正在手动补传' : retryLabel(item, flow)}</div>
            {issue && <div className="badge warn">{issue}，暂不能手动补传。</div>}
          </div>
          <button className="btn sm" disabled={blocked || pending || !!issue} onClick={() => requestRetry(item)}>{pending ? '补传中…' : '手动补传'}</button>
        </div>;
      })}
    </div>
    {confirming && (
      <ConfirmDialog
        title="确认手动补传"
        body={<>
          <p>补传「{flow.name}」第 {confirming.flowRev} 版 · 步骤 {confirming.stepId} 的原批次 <code>{confirming.batchId}</code>。</p>
          <p>{repoLabel(confirming.sourceRepoId)} → {repoLabel(confirming.targetRepoId, true)}</p>
          <p className="muted">不会重新采集。手动接管后，即使补传失败也不再自动重试。</p>
        </>}
        confirmLabel="确认补传"
        onConfirm={() => { void executeRetry(confirming); }}
        onCancel={() => setConfirming(undefined)}
      />
    )}
  </dialog>;
}
