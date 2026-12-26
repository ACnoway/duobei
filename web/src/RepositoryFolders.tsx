import { useEffect, useRef, useState } from 'react';
import { apiFetch, RepoItem } from './api';
import { fmtBytes } from './ui';

interface Listing {
  sourcePath?: string;
  items: string[];
  truncated: boolean;
  freeBytes?: number;
  totalBytes?: number;
}

export default function RepositoryFolders({ root, cloud, repos, onPick, onCancel, source = false }: {
  source?: boolean; root: string; cloud: boolean; repos: RepoItem[];
  onPick: (path: string) => void; onCancel: () => void;
}) {
  const title = useRef<HTMLHeadingElement>(null);
  const [path, setPath] = useState<string[]>([]);
  const [query, setQuery] = useState('');
  const [term, setTerm] = useState('');
  const [revision, setRevision] = useState(0);
  const [result, setResult] = useState<Listing>();
  const [error, setError] = useState('');
  const directory = path.join('/');

  useEffect(() => {
    title.current?.focus();
    title.current?.scrollIntoView({ block: 'nearest' });
  }, [directory]);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    apiFetch<Listing>('/repository-locations/browse', {
      method: 'POST', signal, body: { kind: source ? 'source' : cloud ? 'rclone' : 'local', root, directory, query: term },
    }).then(data => {
      if (!signal.aborted) setResult(data);
    }).catch(e => { if (!signal.aborted) setError(e.message); });
    return () => controller.abort();
  }, [root, cloud, source, directory, term, revision]);

  function reload(next: string) {
    setError(''); setResult(undefined); setTerm(next); setRevision(n => n + 1);
  }

  function navigate(next: string[]) {
    setPath(next); setQuery(''); reload('');
  }

  const separator = !cloud && root.includes('\\') ? '\\' : '/';
  const current = directory ? root.replace(/[/\\]$/, '') + separator + path.join(separator) : root;
  const busy = !result && !error;
  return <section className="repo-folders" aria-label="选择存储目录">
    <div className="space-between">
      <h3 ref={title} tabIndex={-1}>选择已有目录</h3>
      {!source && <button type="button" className="btn secondary sm" onClick={onCancel}>返回填写</button>}
    </div>
    <div className="repo-folder-path">
      {path.length > 0 && <button type="button" className="text-btn" onClick={() => navigate(path.slice(0, -1))}>↑ 上一级</button>}
      <code>{current}</code>
    </div>
    {result && <div className="repo-space">
      {result.freeBytes == null && result.totalBytes == null ? '此位置暂未提供容量信息' : <>
        <span>{cloud ? '网盘配额' : '所在磁盘'} · 可用 <strong>{fmtBytes(result.freeBytes)}</strong> / 总计 {fmtBytes(result.totalBytes)}</span>
        {result.freeBytes != null && !!result.totalBytes && result.freeBytes <= result.totalBytes &&
          <progress aria-label="可用空间占比" value={result.freeBytes} max={result.totalBytes} />}
      </>}
    </div>}
    <form className="row" onSubmit={e => { e.preventDefault(); reload(query.trim()); }}>
      <input className="compact" type="search" aria-label="搜索当前目录" placeholder="按目录名搜索" maxLength={64}
        value={query} onChange={e => { setQuery(e.target.value); if (!e.target.value && term) reload(''); }} />
      <button className="btn secondary sm" disabled={busy} type="submit">{query.trim() ? '搜索' : '刷新'}</button>
    </form>
    {busy && <p role="status" className="muted">正在读取目录…</p>}
    {error && <div role="alert" className="banner warn space-between mt-12">{error}
      <button className="btn secondary sm" type="button" onClick={() => reload(term)}>重试</button>
    </div>}
    {result && <>
      <p className="hint" role="status">
        {term && `“${term}” · `}{result.truncated ? '仅列出前 200 个匹配目录，请缩小搜索范围。' : `共 ${result.items.length} 个可见目录`}
        {term && <button className="text-btn" type="button" onClick={() => { setQuery(''); reload(''); }}>清空搜索</button>}
      </p>
      {!result.items.length && <div className="empty-state">{term ? '没有匹配的目录。' : source ? '没有可列出的子目录。' : '没有可列出的子目录。返回填写可指定新目录名。'}</div>}
      <div className="repo-folder-list">
        {result.items.map(name => {
          const exists = cloud && repos.some(repo => repo.locator === `rclone:${root}/${name}`);
          return <div className="repo-folder" key={name}>
            <strong>{name}</strong>
            {!cloud && <button type="button" className="text-btn" aria-label={`进入 ${name}`} onClick={() => navigate([...path, name])}>进入</button>}
            {!source && <button className="btn secondary sm" type="button" disabled={exists} aria-label={`选择 ${name}`}
              onClick={() => onPick([...path, name].join('/'))}>{exists ? '已添加' : '选择'}</button>}
          </div>;
        })}
      </div>
      <p className="hint mt-8">{cloud ? '网盘仅显示授权位置下的第一层可用目录。能列出目录不代表可以写入。'
        : '只列出目录，不显示文件、隐藏目录、软链接或已登记的本机仓库。选择目录不会写入数据。'}</p>
      {source && (result.sourcePath ? <button className="btn block" type="button" onClick={() => onPick(result.sourcePath!)}>添加当前目录</button>
        : <p className="banner warn">当前目录包含受保护位置或不允许整体备份，请进入子目录。</p>)}
      {!source && !cloud && <button className="btn block" type="button" onClick={() => onPick(directory)}>使用当前目录</button>}
    </>}
  </section>;
}
