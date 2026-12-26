import { useRef, useState } from 'react';
import type { NodeItem } from './api';
import { localRoot } from './LocalAccess';
import RepositoryFolders from './RepositoryFolders';

export type RestoreTarget = { targetNodeId: string; device: string; targetDir: string };
type Props = {
  nodes?: NodeItem[];
  onRefresh: () => void;
  busy: boolean;
  source: string;
  onSubmit: (target: RestoreTarget) => void;
};

function deviceLabel(node: NodeItem) {
  return `${node.name || node.id}（${node.isLocal ? '面板本机' : '远程设备'}）`;
}

function unavailable(node: NodeItem) {
  if (node.revokedAt) return '已停用';
  if (!node.isLocal) {
    if (!node.online) return '离线';
    if (node.capabilities?.restoreReceive !== true) return '请升级代理并启用 --enable-restore';
  }
  if (!node.capabilities?.allowedRestores?.length) return '未授权恢复目录';
  return '';
}

export default function RestoreDestination({ nodes, onRefresh, ...props }: Props) {
  // Only default to the local server once. A refresh must never redirect a restore.
  const [id, setId] = useState(() => nodes?.find(n => n.isLocal && !unavailable(n))?.id ?? '');
  const node = nodes?.find(n => n.id === id);
  const reason = node ? unavailable(node) : '设备已不可用';
  return <div className="restore-panel">
    <div className="space-between mb-12">
      <label htmlFor="restore-node" style={{ marginBottom: 0 }}>目标设备</label>
      <button type="button" className="btn secondary sm" onClick={onRefresh}>刷新设备</button>
    </div>
    <select id="restore-node" value={id} disabled={props.busy || !nodes} onChange={e => setId(e.target.value)}>
      {!node && <option value={id} disabled>{id ? `${id}（不可用）` : '请选择目标设备'}</option>}
      {nodes?.map(n => {
        const why = unavailable(n);
        return <option value={n.id} key={n.id} disabled={!!why}>{deviceLabel(n)}{why && ` · ${why}`}</option>;
      })}
    </select>
    {!nodes ? <p role="status">暂时无法确认设备状态。</p> : <>
      {id && reason && <p className="banner warn mt-8" role="alert">{reason}，请刷新或重新选择目标设备。</p>}
      {!nodes.some(n => !unavailable(n)) && <p className="hint">暂无可用设备。请启用面板本机或为在线代理授权恢复目录。</p>}
      {nodes.some(n => !n.isLocal && !n.revokedAt && n.capabilities?.restoreReceive !== true) &&
        <p className="hint">若远程设备未开启接收，请升级代理，准备专用私有目录（Linux 权限 0700），并使用 <code>--enable-restore</code> 和 <code>--allowed-restores</code> 指定恢复范围。</p>}
      {node && !reason && <DevicePath key={JSON.stringify([node.id, node.capabilities.allowedRestores])} node={node} {...props} />}
    </>}
  </div>;
}

function DevicePath({ node, busy, source, onSubmit }: Omit<Props, 'nodes' | 'onRefresh'> & { node: NodeItem }) {
  const [targetDir, setTargetDir] = useState('');
  const [root, setRoot] = useState('');
  const input = useRef<HTMLInputElement>(null);
  const roots = node.capabilities.allowedRestores;
  const match = targetDir.trim() && localRoot(roots, targetDir);
  const device = deviceLabel(node);
  function finish(path?: string) {
    if (path !== undefined) setTargetDir(path);
    setRoot('');
    window.requestAnimationFrame(() => input.current?.focus());
  }
  return <>
    {node.isLocal ? <p className="hint">写入运行面板的服务器，而非浏览器所在的电脑。Docker 部署请填写容器内路径，并将目标目录挂载为可写的持久卷。</p>
      : <p className="banner warn mt-8">远程恢复仅支持普通文件和目录，不支持符号链接等特殊文件。文件将以私有权限写入，不保留原权限和时间戳。面板和远程代理都需预留足够的私有暂存空间。恢复失败可能在目标目录留下部分文件。</p>}
    {root ? <>
      <label htmlFor="restore-root">从这里开始浏览</label>
      <select id="restore-root" value={root} onChange={e => setRoot(e.target.value)}>
        {roots.map(path => <option key={path} value={path}>{path}</option>)}
      </select>
      <RepositoryFolders key={root} root={root} restoreNodeId={node.id} cloud={false} repos={[]}
        onPick={finish} onCancel={() => finish()} />
    </> : <form onSubmit={e => {
      e.preventDefault();
      if (match && !busy) onSubmit({ targetNodeId: node.id, device, targetDir });
    }}>
      <div className="row repo-folder-input">
        <label htmlFor="restore-target">目标空目录
          <input className="compact" id="restore-target" ref={input} value={targetDir} onChange={e => setTargetDir(e.target.value)}
            required disabled={busy} placeholder="输入目标设备上的绝对路径" />
        </label>
        <button type="button" className="btn secondary" disabled={busy} onClick={() => setRoot(match || roots[0])}>浏览目录</button>
      </div>
      <p className="hint">允许的恢复范围：<code>{roots.join('、')}</code>。可指定新目录或已有空目录，恢复时会检查写入权限和目录是否为空。</p>
      {targetDir && !match && <p className="hint" role="alert">请填写允许范围内的绝对路径。</p>}
      {match && <p className="restore-confirm">将{source}整份恢复到 <bdi>{device}</bdi> · <code>{targetDir}</code></p>}
      <button className="btn" type="submit" disabled={busy || !match}>{busy ? '已有恢复作业待确认' : '确认整份恢复'}</button>
    </form>}
  </>;
}
