import React, { useCallback, useEffect, useState } from 'react';
import {
  apiFetch,
  AuditItem,
  FlowItem,
  JobItem,
  newIdempotencyKey,
  NodeItem,
  RepoItem,
  RunItem,
  setCsrfToken,
  SnapshotReplica,
  SystemInfo,
} from './api';

type Tab = 'overview' | 'nodes' | 'repos' | 'flows' | 'runs' | 'restore' | 'settings';

function fmtTime(ms?: number) {
  if (!ms) return '-';
  return new Date(ms).toLocaleString('zh-CN');
}

function stateBadge(state: string) {
  if (['success', 'succeeded', 'verified', 'verified_upload', 'imported_readonly'].includes(state)) {
    return <span className="badge ok">{state}</span>;
  }
  if (['running', 'queued', 'offered', 'incomplete'].includes(state)) {
    return <span className="badge warn">{state}</span>;
  }
  return <span className="badge danger">{state}</span>;
}

export default function App() {
  const [sys, setSys] = useState<SystemInfo | null>(null);
  const [user, setUser] = useState<{ id: string; login: string } | null>(null);
  const [loading, setLoading] = useState(true);
  const [tab, setTab] = useState<Tab>('overview');
  const [notice, setNotice] = useState<{ type: 'ok' | 'danger' | 'warn'; text: string } | null>(null);

  // Auth form states
  const [setupToken, setSetupToken] = useState('');
  const [loginName, setLoginName] = useState('admin');
  const [password, setPassword] = useState('');
  const [vaultMode, setVaultMode] = useState<'auto' | 'manual'>('auto');
  const [vaultPass, setVaultPass] = useState('');

  // Vault unlock banner state
  const [unlockPass, setUnlockPass] = useState('');

  // Domain states
  const [nodes, setNodes] = useState<NodeItem[]>([]);
  const [repos, setRepos] = useState<RepoItem[]>([]);
  const [flows, setFlows] = useState<FlowItem[]>([]);
  const [runs, setRuns] = useState<RunItem[]>([]);
  const [audit, setAudit] = useState<AuditItem[]>([]);

  // Repo forms & snapshot viewer
  const [repoAction, setRepoAction] = useState<'none' | 'import' | 'create'>('none');
  const [repoName, setRepoName] = useState('');
  const [repoLocator, setRepoLocator] = useState('');
  const [repoPassword, setRepoPassword] = useState('');
  const [selectedRepoId, setSelectedRepoId] = useState('');
  const [snapshots, setSnapshots] = useState<SnapshotReplica[]>([]);

  // Flow creation form
  const [flowName, setFlowName] = useState('网站与 SQLite 备份');
  const [flowRunnerId, setFlowRunnerId] = useState('');
  const [flowTargetId, setFlowTargetId] = useState('');
  const [flowPaths, setFlowPaths] = useState('/srv/site');
  const [flowExcludes, setFlowExcludes] = useState('*.tmp\ncache/');
  const [flowSqlite, setFlowSqlite] = useState('');
  const [flowConsistency, setFlowConsistency] = useState<'online' | 'maintenance'>('online');

  // Run detail viewer
  const [runDetail, setRunDetail] = useState<any>(null);

  // Restore form
  const [restoreRepoId, setRestoreRepoId] = useState('');
  const [restoreSnaps, setRestoreSnaps] = useState<SnapshotReplica[]>([]);
  const [restoreSnapId, setRestoreSnapId] = useState('');
  const [restoreTargetDir, setRestoreTargetDir] = useState('');
  const [restoreJob, setRestoreJob] = useState<JobItem | null>(null);

  // Settings vault mode switch
  const [switchPass, setSwitchPass] = useState('');

  const flash = (type: 'ok' | 'danger' | 'warn', text: string) => setNotice({ type, text });

  const loadSystem = useCallback(async () => {
    const info = await apiFetch<SystemInfo>('/system');
    setSys(info);
    return info;
  }, []);

  const loadAllData = useCallback(async () => {
    const [n, r, f, rn, au] = await Promise.all([
      apiFetch<{ items: NodeItem[] }>('/nodes'),
      apiFetch<{ items: RepoItem[] }>('/repositories'),
      apiFetch<{ items: FlowItem[] }>('/flows'),
      apiFetch<{ items: RunItem[] }>('/runs'),
      apiFetch<{ items: AuditItem[] }>('/audit?limit=30'),
    ]);
    setNodes(n.items);
    setRepos(r.items);
    setFlows(f.items);
    setRuns(rn.items);
    setAudit(au.items);
    if (!flowRunnerId && n.items.length > 0) setFlowRunnerId(n.items[0].id);
    if (!flowTargetId && r.items.length > 0) {
      const writable = r.items.find((x) => x.canWrite);
      if (writable) setFlowTargetId(writable.id);
    }
  }, [flowRunnerId, flowTargetId]);

  useEffect(() => {
    (async () => {
      try {
        const info = await loadSystem();
        if (info.initialized) {
          try {
            const me = await apiFetch<{ user: { id: string; login: string }; csrfToken: string }>('/auth/me');
            setUser(me.user);
            setCsrfToken(me.csrfToken);
            await loadAllData();
          } catch {
            setUser(null);
          }
        }
      } catch (e: any) {
        flash('danger', e.message);
      } finally {
        setLoading(false);
      }
    })();
  }, [loadSystem, loadAllData]);

  const handleSetup = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    try {
      const res = await apiFetch('/setup', {
        method: 'POST',
        body: {
          setupToken,
          login: loginName,
          password,
          vaultMode,
          vaultPassphrase: vaultMode === 'manual' ? vaultPass : '',
        },
      });
      setUser(res.user);
      setCsrfToken(res.csrfToken);
      await loadSystem();
      await loadAllData();
      flash('ok', '管理员与凭据库初始化完成');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleLogin = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    try {
      const res = await apiFetch('/sessions', {
        method: 'POST',
        body: { login: loginName, password },
      });
      setUser(res.user);
      setCsrfToken(res.csrfToken);
      await loadSystem();
      await loadAllData();
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleLogout = async () => {
    await apiFetch('/sessions/current', { method: 'DELETE' }).catch(() => {});
    setUser(null);
    setCsrfToken('');
  };

  const handleUnlockVault = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await apiFetch('/vault/unlock', {
        method: 'POST',
        body: sys?.vault.mode === 'manual' ? { passphrase: unlockPass } : { masterKey: unlockPass },
      });
      setUnlockPass('');
      await loadSystem();
      flash('ok', '凭据库已解锁');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleEnableLocalNode = async () => {
    try {
      await apiFetch('/nodes/local', { method: 'POST' });
      await loadAllData();
      flash('ok', '本机节点已启用并同步工具与目录能力（重复点击不会重复注册）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleSubmitRepo = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    try {
      const endpoint = repoAction === 'import' ? '/repositories/imports' : '/repositories';
      await apiFetch(endpoint, {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
        body: { name: repoName, locator: repoLocator, password: repoPassword },
      });
      setRepoAction('none');
      setRepoName('');
      setRepoLocator('');
      setRepoPassword('');
      await loadAllData();
      flash('ok', repoAction === 'import' ? '已有仓库已按默认只读方式导入（零写入）' : '新托管仓库已初始化');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const loadRepoSnapshots = async (repoId: string, refresh = false) => {
    setSelectedRepoId(repoId);
    try {
      const res = await apiFetch<{ items: SnapshotReplica[] }>(
        `/repositories/${repoId}/snapshots${refresh ? '?refresh=true' : ''}`
      );
      setSnapshots(res.items);
      if (refresh) flash('ok', `已刷新快照列表，共 ${res.items.length} 条`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const toggleGrant = async (repo: RepoItem, field: 'canWrite' | 'canMaintain') => {
    try {
      await apiFetch(`/repositories/${repo.id}/grants`, {
        method: 'PATCH',
        body: { [field]: !repo[field] },
      });
      await loadAllData();
      flash('ok', `已更新仓库 ${repo.name} 授权开关`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const detachRepo = async (repo: RepoItem) => {
    if (!window.confirm(`确认解除仓库「${repo.name}」的面板绑定？原仓库目录与快照不会被删除。`)) return;
    try {
      await apiFetch(`/repositories/${repo.id}/detach`, { method: 'POST' });
      if (selectedRepoId === repo.id) {
        setSelectedRepoId('');
        setSnapshots([]);
      }
      await loadAllData();
      flash('ok', '已解除绑定（未修改或删除底层仓库文件）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleCreateFlow = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    const paths = flowPaths.split('\n').map((s) => s.trim()).filter(Boolean);
    const excludes = flowExcludes.split('\n').map((s) => s.trim()).filter(Boolean);
    const sqlite = flowSqlite.split('\n').map((s) => s.trim()).filter(Boolean);
    const spec = {
      schema: 1,
      name: flowName,
      steps: [
        {
          id: 'capture',
          op: 'capture',
          runnerId: flowRunnerId,
          targetId: flowTargetId,
          requires: [],
          config: { paths, excludes, sqlite, consistency: flowConsistency },
          schedule: { trigger: 'manual' },
        },
      ],
    };
    try {
      await apiFetch('/flows/preview', { method: 'POST', body: spec });
      await apiFetch('/flows', { method: 'POST', body: spec });
      await loadAllData();
      flash('ok', '备份流程校验通过并已发布');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleTriggerRun = async (flowId: string) => {
    setNotice(null);
    try {
      const res = await apiFetch<{ jobId: string; runId: string }>(`/flows/${flowId}/runs`, {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
        body: {},
      });
      flash('ok', `已启动备份运行 ${res.runId}，正在执行...`);
      setTab('runs');
      await loadAllData();
      openRunDetail(res.runId);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const openRunDetail = async (runId: string) => {
    try {
      const data = await apiFetch(`/runs/${runId}`);
      setRunDetail(data);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleSelectRestoreRepo = async (repoId: string) => {
    setRestoreRepoId(repoId);
    setRestoreSnapId('');
    setRestoreSnaps([]);
    if (!repoId) return;
    try {
      const res = await apiFetch<{ items: SnapshotReplica[] }>(`/repositories/${repoId}/snapshots`);
      setRestoreSnaps(res.items);
      if (res.items.length > 0) setRestoreSnapId(res.items[0].locator);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleStartRestore = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    try {
      const res = await apiFetch<{ jobId: string }>('/restores', {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
        body: {
          repoId: restoreRepoId,
          snapshotId: restoreSnapId,
          targetDir: restoreTargetDir,
        },
      });
      flash('ok', `恢复作业 ${res.jobId} 已启动，正在还原到空目录...`);
      // Poll job status
      for (let i = 0; i < 40; i++) {
        const job = await apiFetch<JobItem>(`/jobs/${res.jobId}`);
        setRestoreJob(job);
        if (job.state === 'succeeded' || job.state === 'failed') {
          if (job.state === 'succeeded') flash('ok', '指定快照已成功还原到目标空目录');
          else flash('danger', job.error?.message || '恢复作业失败');
          break;
        }
        await new Promise((r) => setTimeout(r, 500));
      }
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  if (loading) {
    return <div className="auth-wrap">正在连接多备一份控制面...</div>;
  }

  // First-run Setup Wizard
  if (sys && !sys.initialized) {
    return (
      <div className="auth-wrap">
        <div className="card auth-card">
          <h2>多备一份 · 首次初始化</h2>
          <p style={{ color: 'var(--muted)', fontSize: 13 }}>
            创建唯一管理员账户并初始化主凭据库。初始化令牌可在服务端启动日志或 <code>setup.token</code> 文件中查看。
          </p>
          {notice && <div className={`banner ${notice.type}`}>{notice.text}</div>}
          <form onSubmit={handleSetup}>
            <label>一次性初始化令牌 (setup.token)</label>
            <input value={setupToken} onChange={(e) => setSetupToken(e.target.value)} required placeholder="粘贴服务端生成的初始化令牌" />
            <label>管理员用户名</label>
            <input value={loginName} onChange={(e) => setLoginName(e.target.value)} required />
            <label>管理员密码（至少 8 位）</label>
            <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required minLength={8} />
            <label>凭据库解锁模式</label>
            <select value={vaultMode} onChange={(e) => setVaultMode(e.target.value as 'auto' | 'manual')}>
              <option value="auto">自动解锁（独立受限主密钥文件，推荐）</option>
              <option value="manual">手动解锁（每次重启输入独立口令）</option>
            </select>
            {vaultMode === 'manual' && (
              <>
                <label>凭据库解锁口令（与登录密码分离）</label>
                <input type="password" value={vaultPass} onChange={(e) => setVaultPass(e.target.value)} required minLength={8} />
              </>
            )}
            <button className="btn" type="submit" style={{ width: '100%' }}>完成初始化</button>
          </form>
        </div>
      </div>
    );
  }

  // Login Screen
  if (!user) {
    return (
      <div className="auth-wrap">
        <div className="card auth-card">
          <h2>多备一份 · 管理员登录</h2>
          {notice && <div className={`banner ${notice.type}`}>{notice.text}</div>}
          <form onSubmit={handleLogin}>
            <label>用户名</label>
            <input value={loginName} onChange={(e) => setLoginName(e.target.value)} required />
            <label>密码</label>
            <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required />
            <button className="btn" type="submit" style={{ width: '100%' }}>登录控制台</button>
          </form>
        </div>
      </div>
    );
  }

  return (
    <div className="layout">
      <aside className="sidebar">
        <div className="brand">
          <h1>多备一份</h1>
          <span>Duobei {sys?.version.version} · P1</span>
        </div>
        {([
          ['overview', '概览'],
          ['nodes', '节点与能力'],
          ['repos', '存储与仓库'],
          ['flows', '备份流程'],
          ['runs', '运行记录'],
          ['restore', '快照恢复'],
          ['settings', '设置与审计'],
        ] as [Tab, string][]).map(([key, label]) => (
          <button key={key} className={`nav-btn ${tab === key ? 'active' : ''}`} onClick={() => setTab(key)}>
            {label}
          </button>
        ))}
        <div style={{ marginTop: 'auto', paddingTop: 14, borderTop: '1px solid var(--border)' }}>
          <div style={{ fontSize: 12, color: 'var(--muted)', marginBottom: 8 }}>当前用户：{user.login}</div>
          <button className="btn secondary" style={{ width: '100%' }} onClick={handleLogout}>退出登录</button>
        </div>
      </aside>

      <main className="main">
        {sys?.vault.locked && (
          <div className="banner warn">
            <strong>凭据库处于锁定状态</strong>（模式：{sys.vault.mode}，原因：{sys.vault.reason || '待解锁'}）。锁定期间禁止派发任务或读写凭据。
            <form onSubmit={handleUnlockVault} className="row" style={{ marginTop: 10 }}>
              <input
                type="password"
                style={{ maxWidth: 320, marginBottom: 0 }}
                placeholder={sys.vault.mode === 'manual' ? '输入凭据库解锁口令' : '留空重读密钥文件，或输入 64 位 Hex 主密钥'}
                value={unlockPass}
                onChange={(e) => setUnlockPass(e.target.value)}
              />
              <button className="btn" type="submit">立即解锁</button>
            </form>
          </div>
        )}

        {notice && (
          <div className={`banner ${notice.type} space-between`}>
            <span>{notice.text}</span>
            <button className="btn secondary" style={{ padding: '2px 8px' }} onClick={() => setNotice(null)}>关闭</button>
          </div>
        )}

        {tab === 'overview' && (
          <>
            <div className="card">
              <div className="space-between">
                <div>
                  <h2 style={{ marginBottom: 4 }}>控制台概览</h2>
                  <div style={{ color: 'var(--muted)', fontSize: 13 }}>
                    P1 本机原型：支持一键启用本机节点、已有 Restic 仓库只读导入、SQLite 在线一致性导出与空目录恢复。
                  </div>
                </div>
                <button className="btn secondary" onClick={() => { loadSystem(); loadAllData(); }}>刷新状态</button>
              </div>
              <div className="grid-4" style={{ marginTop: 16 }}>
                <div className="stat">
                  <div className="label">凭据库状态</div>
                  <div className="value">{sys?.vault.locked ? '已锁定' : '已解锁'}</div>
                  <div className="label">模式: {sys?.vault.mode} · Key v{sys?.vault.activeKeyVersion}</div>
                </div>
                <div className="stat">
                  <div className="label">已配对节点</div>
                  <div className="value">{nodes.length}</div>
                  <div className="label">本机节点: {nodes.some((n) => n.isLocal) ? '已启用' : '未启用'}</div>
                </div>
                <div className="stat">
                  <div className="label">已管理 / 导入仓库</div>
                  <div className="value">{repos.length}</div>
                  <div className="label">只读导入: {repos.filter((r) => r.origin === 'imported').length}</div>
                </div>
                <div className="stat">
                  <div className="label">备份流程 / 运行次数</div>
                  <div className="value">{flows.length} / {runs.length}</div>
                  <div className="label">Schema v{sys?.schemaVersion}</div>
                </div>
              </div>
            </div>

            {nodes.length === 0 && (
              <div className="card">
                <h3>快速开始：第一步启用本机节点</h3>
                <p style={{ color: 'var(--muted)', fontSize: 13 }}>
                  点击下方按钮完成预置本机 Agent 配对，自动探测本机 Restic、SQLite 工具版本与授权路径白名单。
                </p>
                <button className="btn" onClick={handleEnableLocalNode}>一键启用本机节点</button>
              </div>
            )}
          </>
        )}

        {tab === 'nodes' && (
          <div className="card">
            <div className="space-between" style={{ marginBottom: 14 }}>
              <h2 style={{ margin: 0 }}>节点与本机能力</h2>
              <button className="btn" onClick={handleEnableLocalNode}>一键启用 / 刷新本机节点</button>
            </div>
            {nodes.length === 0 ? (
              <p style={{ color: 'var(--muted)' }}>尚无已配对节点，请点击右上角启用本机节点。</p>
            ) : (
              nodes.map((n) => (
                <div key={n.id} className="card" style={{ background: 'var(--surface-2)' }}>
                  <div className="space-between">
                    <div>
                      <strong>{n.name}</strong> <code>{n.id}</code>{' '}
                      {n.isLocal && <span className="badge ok">本机节点</span>}
                    </div>
                    <span style={{ fontSize: 12, color: 'var(--muted)' }}>最后心跳: {fmtTime(n.seenAt)}</span>
                  </div>
                  <div className="row" style={{ marginTop: 10 }}>
                    {Object.entries(n.capabilities?.tools || {}).map(([name, info]) => (
                      <span key={name} className={`badge ${info.available ? 'ok' : 'warn'}`}>
                        {name}: {info.available ? info.version || '已安装' : '未检测到'}
                      </span>
                    ))}
                    <span className={`badge ${n.capabilities?.dockerAvailable ? 'ok' : 'warn'}`}>
                      Docker 停服能力: {n.capabilities?.dockerAvailable ? '已授权' : '未启用'}
                    </span>
                    <span className={`badge ${n.capabilities?.scriptsEnabled ? 'warn' : 'ok'}`}>
                      自定义脚本: {n.capabilities?.scriptsEnabled ? '本机已开启' : '默认关闭'}
                    </span>
                  </div>
                  <div style={{ marginTop: 12, fontSize: 12, color: 'var(--muted)' }}>
                    <div>允许备份源根目录：<code>{(n.capabilities?.allowedSources || []).join(', ') || '无'}</code></div>
                    <div>允许仓库根目录：<code>{(n.capabilities?.allowedRepos || []).join(', ') || '无'}</code></div>
                    <div>允许恢复目标根目录：<code>{(n.capabilities?.allowedRestores || []).join(', ') || '无'}</code></div>
                  </div>
                </div>
              ))
            )}
          </div>
        )}

        {tab === 'repos' && (
          <>
            <div className="card">
              <div className="space-between" style={{ marginBottom: 14 }}>
                <h2 style={{ margin: 0 }}>存储与 Restic 仓库</h2>
                <div className="row">
                  <button className="btn secondary" onClick={() => setRepoAction('import')}>导入已有仓库（只读）</button>
                  <button className="btn" onClick={() => setRepoAction('create')}>新建托管仓库</button>
                </div>
              </div>

              {repoAction !== 'none' && (
                <form onSubmit={handleSubmitRepo} className="card" style={{ background: 'var(--surface-2)' }}>
                  <h3>{repoAction === 'import' ? '导入已有 Restic 仓库（默认只读，零写入探测）' : '新建空白托管仓库'}</h3>
                  <p style={{ fontSize: 12, color: 'var(--muted)', marginTop: 0 }}>
                    {repoAction === 'import'
                      ? '只执行 --no-lock 只读校验，绝不自动初始化、解锁或修改原仓库。'
                      : '要求目标目录为空，自动调用 restic init 并开启写入权限（维护权限默认关闭）。'}
                  </p>
                  <div className="grid-2">
                    <div>
                      <label>仓库名称</label>
                      <input value={repoName} onChange={(e) => setRepoName(e.target.value)} required placeholder="例如：网站历史仓" />
                    </div>
                    <div>
                      <label>仓库本地路径（需位于节点允许的仓库根目录内）</label>
                      <input value={repoLocator} onChange={(e) => setRepoLocator(e.target.value)} required placeholder="/var/lib/duobei/repos/site" />
                    </div>
                  </div>
                  <label>仓库加密密码（提交后加密存入凭据库，接口永不回显）</label>
                  <input type="password" value={repoPassword} onChange={(e) => setRepoPassword(e.target.value)} required />
                  <div className="row">
                    <button className="btn" type="submit">{repoAction === 'import' ? '验证并只读导入' : '初始化新仓库'}</button>
                    <button className="btn secondary" type="button" onClick={() => setRepoAction('none')}>取消</button>
                  </div>
                </form>
              )}

              <table>
                <thead>
                  <tr>
                    <th>仓库名称 / ID</th>
                    <th>路径 / 原生 ID</th>
                    <th>来源</th>
                    <th>权限边界（写入 / 维护独立）</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {repos.length === 0 ? (
                    <tr><td colSpan={5} style={{ color: 'var(--muted)' }}>暂无仓库，请先导入已有仓库或新建托管仓库。</td></tr>
                  ) : (
                    repos.map((r) => (
                      <tr key={r.id}>
                        <td>
                          <strong>{r.name}</strong>
                          <div><code>{r.id}</code></div>
                        </td>
                        <td>
                          <code>{r.locator}</code>
                          <div style={{ fontSize: 11, color: 'var(--muted)' }}>nativeId: {r.nativeId?.slice(0, 12) || '-'}</div>
                        </td>
                        <td>
                          <span className={`badge ${r.origin === 'imported' ? 'warn' : 'ok'}`}>
                            {r.origin === 'imported' ? '外部导入' : '面板新建'}
                          </span>
                        </td>
                        <td>
                          <div className="row">
                            <span className="badge ok">只读: 开</span>
                            <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => toggleGrant(r, 'canWrite')}>
                              写入: {r.canWrite ? '已开启' : '关闭'}
                            </button>
                            <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => toggleGrant(r, 'canMaintain')}>
                              维护: {r.canMaintain ? '已开启' : '关闭'}
                            </button>
                          </div>
                        </td>
                        <td>
                          <div className="row">
                            <button className="btn secondary" onClick={() => loadRepoSnapshots(r.id, false)}>查看快照</button>
                            <button className="btn secondary" onClick={() => loadRepoSnapshots(r.id, true)}>刷新历史</button>
                            <button className="btn danger" onClick={() => detachRepo(r)}>解绑</button>
                          </div>
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>

            {selectedRepoId && (
              <div className="card">
                <div className="space-between" style={{ marginBottom: 10 }}>
                  <h3 style={{ margin: 0 }}>仓库快照历史（<code>{selectedRepoId}</code>）</h3>
                  <button className="btn secondary" onClick={() => loadRepoSnapshots(selectedRepoId, true)}>只读刷新</button>
                </div>
                <table>
                  <thead>
                    <tr>
                      <th>完整快照 ID</th>
                      <th>采集时间</th>
                      <th>来源 / 完整性</th>
                      <th>状态</th>
                    </tr>
                  </thead>
                  <tbody>
                    {snapshots.length === 0 ? (
                      <tr><td colSpan={4} style={{ color: 'var(--muted)' }}>该仓库当前没有快照。</td></tr>
                    ) : (
                      snapshots.map((s) => (
                        <tr key={s.id}>
                          <td><code>{s.locator}</code></td>
                          <td>{fmtTime(s.capturedAt)}</td>
                          <td>
                            <span className="badge">{s.provenance}</span>{' '}
                            <span className={`badge ${s.complete ? 'ok' : 'danger'}`}>{s.complete ? '完整' : '不完整'}</span>
                          </td>
                          <td>{stateBadge(s.state)}</td>
                        </tr>
                      ))
                    )}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}

        {tab === 'flows' && (
          <div className="grid-2">
            <div className="card">
              <h2>创建备份流程（表单视图）</h2>
              <form onSubmit={handleCreateFlow}>
                <label>流程名称</label>
                <input value={flowName} onChange={(e) => setFlowName(e.target.value)} required />
                <label>执行节点</label>
                <select value={flowRunnerId} onChange={(e) => setFlowRunnerId(e.target.value)} required>
                  <option value="">-- 选择执行节点 --</option>
                  {nodes.map((n) => <option key={n.id} value={n.id}>{n.name} ({n.id})</option>)}
                </select>
                <label>目标仓库（仅列出已授权写入的仓库）</label>
                <select value={flowTargetId} onChange={(e) => setFlowTargetId(e.target.value)} required>
                  <option value="">-- 选择目标仓库 --</option>
                  {repos.filter((r) => r.canWrite).map((r) => <option key={r.id} value={r.id}>{r.name} ({r.locator})</option>)}
                </select>
                <label>备份源目录（每行一个绝对路径）</label>
                <textarea value={flowPaths} onChange={(e) => setFlowPaths(e.target.value)} required />
                <label>SQLite 数据库路径（可选，每行一个，默认走在线一致导出并排除活动 WAL）</label>
                <textarea value={flowSqlite} onChange={(e) => setFlowSqlite(e.target.value)} placeholder="/srv/site/data/app.db" />
                <label>排除规则（每行一条）</label>
                <textarea value={flowExcludes} onChange={(e) => setFlowExcludes(e.target.value)} />
                <label>一致性模式</label>
                <select value={flowConsistency} onChange={(e) => setFlowConsistency(e.target.value as 'online' | 'maintenance')}>
                  <option value="online">在线模式（SQLite 在线备份 API，不停服）</option>
                  <option value="maintenance">维护窗口模式（需要本机开启 Docker 授权与独立看护）</option>
                </select>
                <button className="btn" type="submit">校验并发布流程</button>
              </form>
            </div>

            <div className="card">
              <h2>已发布流程</h2>
              {flows.length === 0 ? (
                <p style={{ color: 'var(--muted)' }}>尚无流程，请在左侧表单创建第一条备份流程。</p>
              ) : (
                flows.map((f) => (
                  <div key={f.id} className="card" style={{ background: 'var(--surface-2)' }}>
                    <div className="space-between">
                      <div>
                        <strong>{f.name}</strong> <span className="badge">rev {f.activeRev}</span>
                        <div><code>{f.id}</code></div>
                      </div>
                      <button className="btn" onClick={() => handleTriggerRun(f.id)}>手动运行</button>
                    </div>
                    {f.steps.map((st) => (
                      <div key={st.id} style={{ marginTop: 8, fontSize: 12, color: 'var(--muted)' }}>
                        步骤 <code>{st.id}</code> ({st.op}) → 仓库 <code>{st.targetId}</code>
                        <div>源路径：{(st.config?.paths || []).join(', ')}</div>
                        {(st.config?.sqlite || []).length > 0 && <div>SQLite：{(st.config?.sqlite || []).join(', ')}</div>}
                      </div>
                    ))}
                  </div>
                ))
              )}
            </div>
          </div>
        )}

        {tab === 'runs' && (
          <div className="card">
            <div className="space-between" style={{ marginBottom: 12 }}>
              <h2 style={{ margin: 0 }}>运行记录与脱敏日志</h2>
              <button className="btn secondary" onClick={loadAllData}>刷新列表</button>
            </div>
            <table>
              <thead>
                <tr>
                  <th>运行 ID</th>
                  <th>流程 / 版本</th>
                  <th>状态</th>
                  <th>开始时间</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {runs.length === 0 ? (
                  <tr><td colSpan={5} style={{ color: 'var(--muted)' }}>暂无运行记录。</td></tr>
                ) : (
                  runs.map((rn) => (
                    <tr key={rn.id}>
                      <td><code>{rn.id}</code></td>
                      <td>{rn.flowName} <span className="badge">rev {rn.flowRev}</span></td>
                      <td>{stateBadge(rn.state)}</td>
                      <td>{fmtTime(rn.startedAt)}</td>
                      <td><button className="btn secondary" onClick={() => openRunDetail(rn.id)}>详情与日志</button></td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>

            {runDetail && (
              <div className="card" style={{ background: 'var(--surface-2)', marginTop: 16 }}>
                <div className="space-between">
                  <h3 style={{ margin: 0 }}>运行详情：{runDetail.run.id} ({runDetail.flowName})</h3>
                  <button className="btn secondary" onClick={() => openRunDetail(runDetail.run.id)}>刷新日志</button>
                </div>
                <div style={{ margin: '10px 0', fontSize: 13 }}>
                  状态：{stateBadge(runDetail.run.state)} · 固定流程版本：rev {runDetail.run.flowRev}
                </div>
                <div className="log-box">
                  {(runDetail.logs || []).length === 0
                    ? '暂无日志输出...'
                    : runDetail.logs.map((l: any) => `[#${l.seq}][${l.level}] ${l.message}`).join('\n')}
                </div>
              </div>
            )}
          </div>
        )}

        {tab === 'restore' && (
          <div className="card">
            <h2>快照恢复（严格还原至独立空目录）</h2>
            <p style={{ color: 'var(--muted)', fontSize: 13 }}>
              禁止使用 <code>latest</code>，必须选定明确的历史快照 ID。目标目录必须为空，防止意外覆盖生产文件。对只读导入仓库执行恢复全程零写入。
            </p>
            <form onSubmit={handleStartRestore}>
              <label>选择源仓库</label>
              <select value={restoreRepoId} onChange={(e) => handleSelectRestoreRepo(e.target.value)} required>
                <option value="">-- 请选择仓库 --</option>
                {repos.map((r) => <option key={r.id} value={r.id}>{r.name} ({r.origin === 'imported' ? '只读导入' : '托管'})</option>)}
              </select>
              <label>选择明确快照版本</label>
              <select value={restoreSnapId} onChange={(e) => setRestoreSnapId(e.target.value)} required>
                <option value="">-- 请选择快照 --</option>
                {restoreSnaps.map((s) => (
                  <option key={s.id} value={s.locator}>
                    {s.locator.slice(0, 12)} · {fmtTime(s.capturedAt)} · {s.complete ? '完整' : '不完整'} ({s.provenance})
                  </option>
                ))}
              </select>
              <label>目标空目录路径（须位于节点允许的恢复根目录内）</label>
              <input value={restoreTargetDir} onChange={(e) => setRestoreTargetDir(e.target.value)} required placeholder="/var/lib/duobei/restores/site-v1" />
              <button className="btn" type="submit">执行安全恢复</button>
            </form>

            {restoreJob && (
              <div className="card" style={{ background: 'var(--surface-2)', marginTop: 14 }}>
                <div>作业 ID：<code>{restoreJob.id}</code> · 状态：{stateBadge(restoreJob.state)}</div>
                {restoreJob.result && (
                  <pre style={{ fontSize: 12, overflowX: 'auto' }}>{JSON.stringify(restoreJob.result, null, 2)}</pre>
                )}
                {restoreJob.error && (
                  <div className="banner danger" style={{ marginTop: 8 }}>{restoreJob.error.message}</div>
                )}
              </div>
            )}
          </div>
        )}

        {tab === 'settings' && (
          <>
            <div className="card">
              <h2>凭据库与主密钥管理</h2>
              <p style={{ fontSize: 13, color: 'var(--muted)' }}>
                当前模式：<strong>{sys?.vault.mode}</strong> · Key ID：<code>{sys?.vault.keyId || '-'}</code> · 版本：v{sys?.vault.activeKeyVersion}
              </p>
              <div className="row" style={{ marginBottom: 14 }}>
                <button className="btn secondary" onClick={async () => { await apiFetch('/vault/lock', { method: 'POST' }); await loadSystem(); flash('warn', '凭据库已手动锁定'); }}>
                  立即锁定凭据库
                </button>
                <button className="btn" onClick={async () => {
                  try {
                    await apiFetch('/vault/rotate', { method: 'POST', body: { passphrase: switchPass } });
                    await loadSystem();
                    flash('ok', '主密钥已轮换并重新封装所有凭据数据密钥');
                  } catch (e: any) { flash('danger', e.message); }
                }}>
                  轮换主密钥
                </button>
              </div>
              <div className="row">
                <input
                  type="password"
                  style={{ maxWidth: 320, marginBottom: 0 }}
                  placeholder="切换到手动模式或手动模式轮换时输入新口令（至少 8 位）"
                  value={switchPass}
                  onChange={(e) => setSwitchPass(e.target.value)}
                />
                <button className="btn secondary" onClick={async () => {
                  try {
                    const target = sys?.vault.mode === 'auto' ? 'manual' : 'auto';
                    await apiFetch('/vault/mode', { method: 'POST', body: { mode: target, passphrase: switchPass } });
                    setSwitchPass('');
                    await loadSystem();
                    flash('ok', `已切换凭据库模式为 ${target}`);
                  } catch (e: any) { flash('danger', e.message); }
                }}>
                  切换为 {sys?.vault.mode === 'auto' ? '手动解锁' : '自动解锁'}
                </button>
              </div>
            </div>

            <div className="card">
              <h2>近期安全审计记录</h2>
              <table>
                <thead>
                  <tr><th>序号</th><th>操作者</th><th>动作</th><th>资源</th><th>决策</th><th>时间</th></tr>
                </thead>
                <tbody>
                  {audit.map((a) => (
                    <tr key={a.seq}>
                      <td>#{a.seq}</td>
                      <td><code>{a.actor}</code></td>
                      <td>{a.action}</td>
                      <td><code>{a.resource}</code></td>
                      <td><span className={`badge ${a.decision.startsWith('allow') ? 'ok' : 'danger'}`}>{a.decision}</span></td>
                      <td>{fmtTime(a.at)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </main>
    </div>
  );
}
