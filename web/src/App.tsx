import React, { useCallback, useEffect, useState } from 'react';
import {
  apiFetch,
  AuditItem,
  EndpointItem,
  FlowItem,
  getCsrfToken,
  HookItem,
  JobItem,
  newIdempotencyKey,
  NodeItem,
  RepoItem,
  RunItem,
  setCsrfToken,
  SnapshotReplica,
  SystemInfo,
} from './api';
import FlowDualEditor from './FlowDualEditor';

type Tab = 'overview' | 'nodes' | 'repos' | 'flows' | 'hooks' | 'runs' | 'restore' | 'engines' | 'settings';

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
  const [sseConnected, setSseConnected] = useState(false);

  // Auth states
  const [setupToken, setSetupToken] = useState('');
  const [loginName, setLoginName] = useState('admin');
  const [password, setPassword] = useState('');
  const [vaultMode, setVaultMode] = useState<'auto' | 'manual'>('auto');
  const [vaultPass, setVaultPass] = useState('');
  const [unlockPass, setUnlockPass] = useState('');

  // Domain states
  const [nodes, setNodes] = useState<NodeItem[]>([]);
  const [endpoints, setEndpoints] = useState<EndpointItem[]>([]);
  const [repos, setRepos] = useState<RepoItem[]>([]);
  const [flows, setFlows] = useState<FlowItem[]>([]);
  const [hooksList, setHooksList] = useState<HookItem[]>([]);
  const [runs, setRuns] = useState<RunItem[]>([]);
  const [audit, setAudit] = useState<AuditItem[]>([]);
  const [notifications, setNotifications] = useState<any[]>([]);
  const [overviewSummary, setOverviewSummary] = useState<any[]>([]);
  const [selfBackups, setSelfBackups] = useState<any[]>([]);
  const [maintPreview, setMaintPreview] = useState<any>(null);
  const [kitResult, setKitResult] = useState<{ id: string; downloadUrl: string; expiresAt: number } | null>(null);

  // Enrollment modal state
  const [enrollNameHint, setEnrollNameHint] = useState('vps-a');
  const [enrollResult, setEnrollResult] = useState<{ token: string; expiresAt: number } | null>(null);

  // Endpoint creation wizard
  const [epName, setEpName] = useState('');
  const [epKind, setEpKind] = useState<'rest_server' | 's3' | 'rclone' | 'webdav'>('rest_server');
  const [epUrl, setEpUrl] = useState('');

  // Repo forms & snapshot viewer
  const [repoAction, setRepoAction] = useState<'none' | 'import' | 'create'>('none');
  const [repoName, setRepoName] = useState('');
  const [repoLocator, setRepoLocator] = useState('');
  const [repoPassword, setRepoPassword] = useState('');
  const [selectedRepoId, setSelectedRepoId] = useState('');
  const [snapshots, setSnapshots] = useState<SnapshotReplica[]>([]);

  // Hook form
  const [hookName, setHookName] = useState('导出前置脚本');
  const [hookNodeId, setHookNodeId] = useState('');
  const [hookPhase, setHookPhase] = useState<'pre' | 'post_success' | 'finally'>('pre');
  const [hookBody, setHookBody] = useState('#!/bin/sh\necho "hook ok"\n');

  // Run detail viewer
  const [runDetail, setRunDetail] = useState<any>(null);

  // Restore form + P4 file tree browser
  const [restoreRepoId, setRestoreRepoId] = useState('');
  const [restoreSnaps, setRestoreSnaps] = useState<SnapshotReplica[]>([]);
  const [restoreSnapId, setRestoreSnapId] = useState('');
  const [restoreReplicaId, setRestoreReplicaId] = useState('');
  const [restoreTargetDir, setRestoreTargetDir] = useState('');
  const [restoreJob, setRestoreJob] = useState<JobItem | null>(null);
  const [treeEntries, setTreeEntries] = useState<Array<{ name: string; type: string; path: string; size?: number }>>([]);
  const [treeSubPath, setTreeSubPath] = useState('/');
  const [treeNextCursor, setTreeNextCursor] = useState(0);

  // P4 Ops states (patrols, receivers, cleanup policies)
  const [patrols, setPatrols] = useState<any[]>([]);
  const [receivers, setReceivers] = useState<any[]>([]);
  const [cleanupPolicies, setCleanupPolicies] = useState<any[]>([]);

  // P5 Extended Engine states (incremental chains, DB templates, raw sync, restricted SSH, templates, run replay)
  const [archiveChains, setArchiveChains] = useState<any[]>([]);
  const [duplicityProbe, setDuplicityProbe] = useState<any>(null);
  const [dbCompat, setDbCompat] = useState<any[]>([]);
  const [syncJobs, setSyncJobs] = useState<any[]>([]);
  const [sshSources, setSshSources] = useState<any[]>([]);
  const [flowTemplates, setFlowTemplates] = useState<any[]>([]);
  const [runReplay, setRunReplay] = useState<any>(null);
  const [syncPreview, setSyncPreview] = useState<any>(null);

  // P6 Desktop & Optional E2EE Relay states
  const [platformMatrix, setPlatformMatrix] = useState<any[]>([]);
  const [relayRoutes, setRelayRoutes] = useState<any[]>([]);

  // Settings vault & webhook
  const [switchPass, setSwitchPass] = useState('');
  const [webhookName, setWebhookName] = useState('告警 Webhook');
  const [webhookUrl, setWebhookUrl] = useState('');

  const flash = (type: 'ok' | 'danger' | 'warn', text: string) => setNotice({ type, text });

  const loadSystem = useCallback(async () => {
    const info = await apiFetch<SystemInfo>('/system');
    setSys(info);
    return info;
  }, []);

  const loadAllData = useCallback(async () => {
    const [n, ep, r, f, hk, rn, au, nt, ov, sb, ptl, rcv, clp, chn, dbc, syn, sshs, ftpl, pmat, rrt] = await Promise.all([
      apiFetch<{ items: NodeItem[] }>('/nodes'),
      apiFetch<{ items: EndpointItem[] }>('/endpoints'),
      apiFetch<{ items: RepoItem[] }>('/repositories'),
      apiFetch<{ items: FlowItem[] }>('/flows'),
      apiFetch<{ items: HookItem[] }>('/hooks'),
      apiFetch<{ items: RunItem[] }>('/runs'),
      apiFetch<{ items: AuditItem[] }>('/audit?limit=30'),
      apiFetch<{ items: any[] }>('/notifications'),
      apiFetch<{ destinations: any[] }>('/overview/summary'),
      apiFetch<{ items: any[] }>('/self-backups'),
      apiFetch<{ items: any[] }>('/patrols'),
      apiFetch<{ items: any[] }>('/receivers'),
      apiFetch<{ items: any[] }>('/cleanup-policies'),
      apiFetch<{ items: any[]; duplicityProbe: any }>('/archive-chains'),
      apiFetch<{ templates: any[] }>('/db-templates/compat'),
      apiFetch<{ items: any[] }>('/sync-jobs'),
      apiFetch<{ items: any[] }>('/ssh-sources'),
      apiFetch<{ items: any[] }>('/flow-templates'),
      apiFetch<{ platforms: any[] }>('/platforms/matrix'),
      apiFetch<{ items: any[] }>('/relay/routes'),
    ]);
    setNodes(n.items);
    setEndpoints(ep.items);
    setRepos(r.items);
    setFlows(f.items);
    setHooksList(hk.items);
    setRuns(rn.items);
    setAudit(au.items);
    setNotifications(nt.items);
    setOverviewSummary(ov.destinations || []);
    setSelfBackups(sb.items || []);
    setPatrols(ptl.items || []);
    setReceivers(rcv.items || []);
    setCleanupPolicies(clp.items || []);
    setArchiveChains(chn.items || []);
    setDuplicityProbe(chn.duplicityProbe || null);
    setDbCompat(dbc.templates || []);
    setSyncJobs(syn.items || []);
    setSshSources(sshs.items || []);
    setFlowTemplates(ftpl.items || []);
    setPlatformMatrix(pmat.platforms || []);
    setRelayRoutes(rrt.items || []);
    if (!hookNodeId && n.items.length > 0) setHookNodeId(n.items[0].id);
  }, [hookNodeId]);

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

  // Live SSE subscription when authenticated
  useEffect(() => {
    if (!user) return;
    const es = new EventSource('/api/v1/events', { withCredentials: true });
    es.onopen = () => setSseConnected(true);
    es.onerror = () => setSseConnected(false);
    const refresh = () => {
      loadAllData().catch(() => {});
    };
    es.addEventListener('node.online', refresh);
    es.addEventListener('node.offline', refresh);
    es.addEventListener('node.revoked', refresh);
    es.addEventListener('task.result', refresh);
    es.addEventListener('capture.changed', () => {
      Promise.all([apiFetch<{ items: FlowItem[] }>('/flows'), apiFetch<{ items: RunItem[] }>('/runs')])
        .then(([f, rn]) => { setFlows(f.items); setRuns(rn.items); })
        .catch(() => {});
    });
    es.addEventListener('flow.state', refresh);
    es.addEventListener('reset', refresh);
    return () => {
      es.close();
      setSseConnected(false);
    };
  }, [user, loadAllData]);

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
      const res = await apiFetch('/sessions', { method: 'POST', body: { login: loginName, password } });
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

  const handleCreateEnrollment = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      const res = await apiFetch<{ token: string; expiresAt: number }>('/nodes/enrollments', {
        method: 'POST',
        body: { nameHint: enrollNameHint, ttlSeconds: 600 },
      });
      setEnrollResult(res);
      flash('ok', '一次性节点注册码已生成（仅展示一次，10 分钟内有效）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleRevokeNode = async (node: NodeItem) => {
    if (!window.confirm(`确认吊销节点「${node.name}」？吊销后将立即断开 WSS 连接并拒绝后续认证。`)) return;
    try {
      await apiFetch(`/nodes/${node.id}/revoke`, { method: 'POST' });
      await loadAllData();
      flash('warn', `节点 ${node.name} 已吊销`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleCreateEndpoint = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await apiFetch('/endpoints', {
        method: 'POST',
        body: { name: epName, kind: epKind, config: { url: epUrl } },
      });
      setEpName('');
      setEpUrl('');
      await loadAllData();
      flash('ok', '远程存储端点已创建，可点击能力探测验证连通性');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleProbeEndpoint = async (epId: string) => {
    try {
      const res = await apiFetch(`/endpoints/${epId}/probes`, { method: 'POST' });
      await loadAllData();
      flash(res.reachable ? 'ok' : 'warn', `探测结果：${res.hopDiagnosis} · 建议模式: ${res.recommendedMode}`);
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

  const handleCreateHook = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await apiFetch('/hooks', {
        method: 'POST',
        body: { name: hookName, nodeId: hookNodeId, phase: hookPhase, body: hookBody, timeoutSeconds: 30 },
      });
      await loadAllData();
      flash('ok', '版本化脚本已加密保存（仅节点本机显式开启脚本权限后方可执行）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleRunHook = async (hookId: string) => {
    try {
      const res = await apiFetch(`/hooks/${hookId}/run`, { method: 'POST' });
      flash('ok', `脚本执行完成：state=${res.result.state} exit=${res.result.exitCode} 输出=${res.result.outputExcerpt || '(空)'}`);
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
      flash('ok', `已启动备份运行 ${res.runId}`);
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
    setRestoreReplicaId('');
    setRestoreSnaps([]);
    setTreeEntries([]);
    if (!repoId) return;
    try {
      const res = await apiFetch<{ items: SnapshotReplica[] }>(`/repositories/${repoId}/snapshots`);
      setRestoreSnaps(res.items);
      if (res.items.length > 0) {
        setRestoreSnapId(res.items[0].locator);
        setRestoreReplicaId(res.items[0].id);
      }
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const loadReplicaTree = async (replicaId: string, subPath = '/', cursor = 0) => {
    if (!replicaId) return;
    try {
      const res = await apiFetch<{ items: any[]; nextCursor: number }>(
        `/replicas/${replicaId}/entries?path=${encodeURIComponent(subPath)}&cursor=${cursor}&limit=50`
      );
      setTreeSubPath(subPath);
      setTreeEntries(res.items || []);
      setTreeNextCursor(res.nextCursor || 0);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const downloadSingleFile = async (replicaId: string, filePath: string) => {
    try {
      const res = await fetch('/api/v1/downloads', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': getCsrfToken() },
        credentials: 'same-origin',
        body: JSON.stringify({ replicaId, filePath }),
      });
      if (!res.ok) throw new Error(`下载失败 (HTTP ${res.status})`);
      const blob = await res.blob();
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = filePath.split('/').pop() || 'file';
      a.click();
      URL.revokeObjectURL(url);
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
        body: { repoId: restoreRepoId, snapshotId: restoreSnapId, targetDir: restoreTargetDir },
      });
      flash('ok', `恢复作业 ${res.jobId} 已启动...`);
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

  const revision = sys?.version.commit;
  const sourceLink = (
    <a href={`https://github.com/ACnoway/duobei${revision && /^[a-f0-9]{7,40}$/i.test(revision) ? `/tree/${revision}` : ''}`}
       target="_blank" rel="noopener noreferrer" style={{ color: 'inherit', fontSize: 12 }}>
      获取源码 · AGPL-3.0
    </a>
  );

  if (sys && !sys.initialized) {
    return (
      <div className="auth-wrap">
        <div className="card auth-card">
          <h2>多备一份 · 首次初始化</h2>
          <p style={{ color: 'var(--muted)', fontSize: 13 }}>
            创建唯一管理员账户并初始化主凭据库。请从服务端数据目录中的 <code>setup.token</code> 读取一次性令牌，启动日志仅提示文件位置。
          </p>
          {notice && <div className={`banner ${notice.type}`}>{notice.text}</div>}
          <form onSubmit={handleSetup}>
            <label>一次性初始化令牌 (setup.token)</label>
            <input value={setupToken} onChange={(e) => setSetupToken(e.target.value)} required />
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
                <label>凭据库解锁口令</label>
                <input type="password" value={vaultPass} onChange={(e) => setVaultPass(e.target.value)} required minLength={8} />
              </>
            )}
            <button className="btn" type="submit" style={{ width: '100%' }}>完成初始化</button>
          </form>
          {sourceLink}
        </div>
      </div>
    );
  }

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
          {sourceLink}
        </div>
      </div>
    );
  }

  return (
    <div className="layout">
      <aside className="sidebar">
        <div className="brand">
          <h1>多备一份</h1>
          <span>Duobei {sys?.version.version}</span>
          {sourceLink}
        </div>
        {([
          ['overview', '概览'],
          ['nodes', '节点与接入'],
          ['repos', '存储与端点'],
          ['flows', '流程双视图'],
          ['hooks', '脚本钩子'],
          ['runs', '运行记录'],
          ['restore', '快照恢复'],
          ['engines', '扩展引擎'],
          ['settings', '设置与告警'],
        ] as [Tab, string][]).map(([key, label]) => (
          <button key={key} className={`nav-btn ${tab === key ? 'active' : ''}`} onClick={() => setTab(key)}>
            {label}
          </button>
        ))}
        <div style={{ marginTop: 'auto', paddingTop: 14, borderTop: '1px solid var(--border)' }}>
          <div style={{ fontSize: 12, color: 'var(--muted)', marginBottom: 6 }}>
            实时通道：<span className={`badge ${sseConnected ? 'ok' : 'warn'}`}>{sseConnected ? 'SSE 在线' : '重连中'}</span>
          </div>
          <div style={{ fontSize: 12, color: 'var(--muted)', marginBottom: 8 }}>当前用户：{user.login}</div>
          <button className="btn secondary" style={{ width: '100%' }} onClick={handleLogout}>退出登录</button>
        </div>
      </aside>

      <main className="main">
        {sys?.paused && (
          <div className="banner danger space-between">
            <div>
              <strong>控制面处于灾备暂停模式</strong>（原因：{sys.pauseReason || 'rebuild'}）。核验主密钥、历史与节点对账前禁止新调度派发。
            </div>
            <button
              className="btn"
              onClick={async () => {
                await apiFetch('/system/resume', { method: 'POST' });
                await loadSystem();
                flash('ok', '已显式恢复控制面调度');
              }}
            >
              核验完成 · 恢复调度
            </button>
          </div>
        )}

        {sys?.vault.locked && (
          <div className="banner warn">
            <strong>凭据库处于锁定状态</strong>（模式：{sys.vault.mode}，原因：{sys.vault.reason || '待解锁'}）。锁定期间禁止派发任务。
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
          <div className="card">
            <div className="space-between">
              <div>
                <h2 style={{ marginBottom: 4 }}>控制台概览</h2>
                <div style={{ color: 'var(--muted)', fontSize: 13 }}>
                  查看节点连接、流程运行记录和存储状态。远端任务执行与后台定时派发尚未接通。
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
                <div className="label">已接入节点</div>
                <div className="value">{nodes.length}</div>
                <div className="label">在线: {nodes.filter((n) => n.online && !n.revokedAt).length}</div>
              </div>
              <div className="stat">
                <div className="label">端点 / 仓库</div>
                <div className="value">{endpoints.length} / {repos.length}</div>
                <div className="label">只读导入: {repos.filter((r) => r.origin === 'imported').length}</div>
              </div>
              <div className="stat">
                <div className="label">流程 / 运行 / 脚本</div>
                <div className="value">{flows.length} / {runs.length} / {hooksList.length}</div>
                <div className="label">Schema v{sys?.schemaVersion}</div>
              </div>
            </div>

            {overviewSummary.length > 0 && (
              <div style={{ marginTop: 18 }}>
                <h3>各目的地最新可恢复源数据时间（按源采集时点统计，旧批补传不虚增）</h3>
                <table>
                  <thead>
                    <tr><th>目的地仓库</th><th>已验证副本</th><th>待验证副本</th><th>最新可恢复源时点</th><th>RPO 差距</th></tr>
                  </thead>
                  <tbody>
                    {overviewSummary.map((d) => (
                      <tr key={d.repoId}>
                        <td><strong>{d.name}</strong> <code>{d.repoId}</code></td>
                        <td><span className="badge ok">{d.verifiedReplicas}</span></td>
                        <td><span className={`badge ${d.unverifiedReplicas > 0 ? 'warn' : ''}`}>{d.unverifiedReplicas}</span></td>
                        <td>{d.latestRestorableCapturedAt ? fmtTime(d.latestRestorableCapturedAt) : '尚无可用版本'}</td>
                        <td>{d.rpoGapSeconds >= 0 ? `${Math.round(d.rpoGapSeconds / 60)} 分钟` : '-'}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}

        {tab === 'nodes' && (
          <>
            <div className="card">
              <div className="space-between" style={{ marginBottom: 14 }}>
                <h2 style={{ margin: 0 }}>节点管理与主动 WSS 接入</h2>
                <button className="btn" onClick={handleEnableLocalNode}>一键启用 / 刷新本机节点</button>
              </div>
              <form onSubmit={handleCreateEnrollment} className="row" style={{ marginBottom: 12 }}>
                <input
                  style={{ maxWidth: 260, marginBottom: 0 }}
                  value={enrollNameHint}
                  onChange={(e) => setEnrollNameHint(e.target.value)}
                  placeholder="新节点名称提示（如 vps-a 或 nas-b）"
                />
                <button className="btn secondary" type="submit">生成一次性远程注册码 (10 分钟)</button>
              </form>
              {enrollResult && (
                <div className="banner ok">
                  <strong>一次性注册码（仅显示本次，过期时间 {fmtTime(enrollResult.expiresAt)}）：</strong>
                  <div style={{ marginTop: 6 }}>
                    <code>duobei agent --server={window.location.origin} --enroll-token={enrollResult.token}</code>
                  </div>
                </div>
              )}

              {nodes.map((n) => (
                <div key={n.id} className="card" style={{ background: 'var(--surface-2)' }}>
                  <div className="space-between">
                    <div>
                      <strong>{n.name}</strong> <code>{n.id}</code>{' '}
                      {n.isLocal && <span className="badge ok">本机节点</span>}{' '}
                      {n.revokedAt ? (
                        <span className="badge danger">已吊销</span>
                      ) : (
                        <span className={`badge ${n.online ? 'ok' : 'warn'}`}>{n.online ? '在线' : '离线'}</span>
                      )}
                    </div>
                    <div className="row">
                      <span style={{ fontSize: 12, color: 'var(--muted)' }}>gen {n.generation} · 心跳 {fmtTime(n.seenAt)}</span>
                      {!n.isLocal && !n.revokedAt && (
                        <button className="btn danger" style={{ padding: '4px 10px' }} onClick={() => handleRevokeNode(n)}>吊销设备</button>
                      )}
                    </div>
                  </div>
                  <div className="row" style={{ marginTop: 10 }}>
                    {Object.entries(n.capabilities?.tools || {}).map(([name, info]) => (
                      <span key={name} className={`badge ${info.available ? 'ok' : 'warn'}`}>
                        {name}: {info.available ? info.version || '已安装' : '未检测到'}
                      </span>
                    ))}
                    <span className={`badge ${n.capabilities?.scriptsEnabled ? 'warn' : 'ok'}`}>
                      自定义脚本: {n.capabilities?.scriptsEnabled ? '本机已开启' : '本机关闭'}
                    </span>
                  </div>
                </div>
              ))}
            </div>
          </>
        )}

        {tab === 'repos' && (
          <>
            <div className="card">
              <h2>存储端点（S3/R2、rest-server、Rclone/OneDrive、WebDAV/OpenList）</h2>
              <form onSubmit={handleCreateEndpoint} className="row" style={{ marginBottom: 14 }}>
                <input style={{ maxWidth: 180, marginBottom: 0 }} placeholder="端点名称" value={epName} onChange={(e) => setEpName(e.target.value)} required />
                <select style={{ maxWidth: 180, marginBottom: 0 }} value={epKind} onChange={(e) => setEpKind(e.target.value as any)}>
                  <option value="rest_server">rest-server (大盘机 B)</option>
                  <option value="s3">S3 / Cloudflare R2</option>
                  <option value="rclone">Rclone (OneDrive 等)</option>
                  <option value="webdav">WebDAV / OpenList</option>
                </select>
                <input style={{ maxWidth: 320, marginBottom: 0 }} placeholder="端点 URL (如 https://b.example:8443)" value={epUrl} onChange={(e) => setEpUrl(e.target.value)} required />
                <button className="btn secondary" type="submit">添加端点</button>
              </form>
              <table>
                <thead>
                  <tr><th>端点</th><th>类型</th><th>配置</th><th>探测结论</th><th>操作</th></tr>
                </thead>
                <tbody>
                  {endpoints.map((ep) => (
                    <tr key={ep.id}>
                      <td><strong>{ep.name || ep.id}</strong><div><code>{ep.id}</code></div></td>
                      <td><span className="badge">{ep.kind}</span></td>
                      <td><code>{ep.config?.url || ep.config?.type || '-'}</code></td>
                      <td>
                        {ep.probe ? (
                          <div>
                            <span className={`badge ${ep.probe.reachable ? 'ok' : 'danger'}`}>
                              {ep.probe.reachable ? '可达' : '不可达'} · 建议 {ep.probe.recommendedMode}
                            </span>
                            <div style={{ fontSize: 11, color: 'var(--muted)' }}>{ep.probe.hopDiagnosis} ({ep.probe.latencyMs}ms)</div>
                          </div>
                        ) : (
                          <span style={{ color: 'var(--muted)' }}>未探测</span>
                        )}
                      </td>
                      <td><button className="btn secondary" onClick={() => handleProbeEndpoint(ep.id)}>能力探测</button></td>
                    </tr>
                  ))}
                </tbody>
              </table>

              {kitResult && (
                <div className="banner ok" style={{ marginTop: 12 }}>
                  <strong>Recovery Kit 就绪 ({kitResult.id})</strong>（有效期至 {fmtTime(kitResult.expiresAt)}，仅允许下载一次）：{' '}
                  <a href={kitResult.downloadUrl} style={{ color: '#fff', textDecoration: 'underline' }}>点击立即下载 .duobei-kit.enc</a>
                </div>
              )}

              {maintPreview && (
                <div className="card" style={{ background: 'var(--surface-2)', marginTop: 12 }}>
                  <div className="space-between">
                    <strong>手动维护预览 ({maintPreview.planId}) · 摘要 <code>{maintPreview.digest.slice(0, 12)}</code></strong>
                    <button
                      className="btn danger"
                      onClick={async () => {
                        const adminPassword = window.prompt('执行手动 forget 需再次验证管理员密码：');
                        if (!adminPassword) return;
                        try {
                          const res = await apiFetch('/maintenance/executions', {
                            method: 'POST',
                            body: { planId: maintPreview.planId, digest: maintPreview.digest, adminPassword, runPrune: false },
                          });
                          setMaintPreview(null);
                          await loadAllData();
                          flash('ok', `手动维护执行完成：${res.forgetResult?.forgetMessage}`);
                        } catch (err: any) {
                          flash('danger', err.message);
                        }
                      }}
                    >
                      二次认证并执行手动 Forget
                    </button>
                  </div>
                  <div style={{ fontSize: 12, color: 'var(--muted)', marginTop: 8 }}>
                    预计移除：{maintPreview.payload.willForget.length} 个精确快照 · 受保护跳过：{maintPreview.payload.protected.length} 个（外部导入、未关闭窗口或缺少远端验证副本均受保护）
                  </div>
                </div>
              )}
            </div>

            <div className="card">
              <div className="space-between" style={{ marginBottom: 14 }}>
                <h2 style={{ margin: 0 }}>Restic 仓库（只读导入 / 新建分离）</h2>
                <div className="row">
                  <button className="btn secondary" onClick={() => setRepoAction('import')}>导入已有仓库（只读）</button>
                  <button className="btn" onClick={() => setRepoAction('create')}>新建托管仓库</button>
                </div>
              </div>

              {repoAction !== 'none' && (
                <form onSubmit={handleSubmitRepo} className="card" style={{ background: 'var(--surface-2)' }}>
                  <h3>{repoAction === 'import' ? '导入已有仓库（零写入探测）' : '新建空白托管仓库'}</h3>
                  <div className="grid-2">
                    <div>
                      <label>仓库名称</label>
                      <input value={repoName} onChange={(e) => setRepoName(e.target.value)} required />
                    </div>
                    <div>
                      <label>仓库本地路径</label>
                      <input value={repoLocator} onChange={(e) => setRepoLocator(e.target.value)} required />
                    </div>
                  </div>
                  <label>仓库密码</label>
                  <input type="password" value={repoPassword} onChange={(e) => setRepoPassword(e.target.value)} required />
                  <div className="row">
                    <button className="btn" type="submit">{repoAction === 'import' ? '验证并只读导入' : '初始化新仓库'}</button>
                    <button className="btn secondary" type="button" onClick={() => setRepoAction('none')}>取消</button>
                  </div>
                </form>
              )}

              <table>
                <thead>
                  <tr><th>仓库名称 / ID</th><th>路径</th><th>来源</th><th>权限边界</th><th>操作</th></tr>
                </thead>
                <tbody>
                  {repos.map((r) => (
                    <tr key={r.id}>
                      <td><strong>{r.name}</strong><div><code>{r.id}</code></div></td>
                      <td><code>{r.locator}</code></td>
                      <td><span className={`badge ${r.origin === 'imported' ? 'warn' : 'ok'}`}>{r.origin === 'imported' ? '外部导入' : '托管'}</span></td>
                      <td>
                        <div className="row">
                          <span className="badge ok">只读: 开</span>
                          <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => toggleGrant(r, 'canWrite')}>写入: {r.canWrite ? '开' : '关'}</button>
                          <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => toggleGrant(r, 'canMaintain')}>维护: {r.canMaintain ? '开' : '关'}</button>
                        </div>
                      </td>
                      <td>
                        <div className="row">
                          <button className="btn secondary" onClick={() => loadRepoSnapshots(r.id, false)}>快照</button>
                          <button className="btn secondary" onClick={() => loadRepoSnapshots(r.id, true)}>刷新</button>
                          <button
                            className="btn secondary"
                            onClick={async () => {
                              const adminPassword = window.prompt('导出加密恢复包需再次验证管理员密码：');
                              if (!adminPassword) return;
                              const kitPassphrase = window.prompt('请输入独立恢复包加密口令（至少 8 位，请与恢复包分开保管）：');
                              if (!kitPassphrase) return;
                              try {
                                const res = await apiFetch(`/repositories/${r.id}/kits`, {
                                  method: 'POST',
                                  body: { adminPassword, kitPassphrase },
                                });
                                setKitResult(res);
                                flash('ok', '独立口令加密 Recovery Kit 已生成（限时单次下载）');
                              } catch (err: any) {
                                flash('danger', err.message);
                              }
                            }}
                          >
                            导出恢复包
                          </button>
                          <button
                            className="btn secondary"
                            onClick={async () => {
                              try {
                                const res = await apiFetch('/maintenance/previews', {
                                  method: 'POST',
                                  body: { repoId: r.id, includeImported: false, requireVerifiedRemote: 0 },
                                });
                                setMaintPreview(res);
                                flash('ok', `维护预览已生成 (${res.planId})，v0.1 自动清理关闭，仅支持二次确认手动执行`);
                              } catch (err: any) {
                                flash('danger', err.message);
                              }
                            }}
                          >
                            维护预览
                          </button>
                          <button className="btn danger" onClick={() => detachRepo(r)}>解绑</button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>

              {kitResult && (
                <div className="banner ok" style={{ marginTop: 12 }}>
                  <strong>Recovery Kit 就绪 ({kitResult.id})</strong>（有效期至 {fmtTime(kitResult.expiresAt)}，仅允许下载一次）：{' '}
                  <a href={kitResult.downloadUrl} style={{ color: '#fff', textDecoration: 'underline' }}>点击立即下载 .duobei-kit.enc</a>
                </div>
              )}

              {maintPreview && (
                <div className="card" style={{ background: 'var(--surface-2)', marginTop: 12 }}>
                  <div className="space-between">
                    <strong>手动维护预览 ({maintPreview.planId}) · 摘要 <code>{maintPreview.digest.slice(0, 12)}</code></strong>
                    <button
                      className="btn danger"
                      onClick={async () => {
                        const adminPassword = window.prompt('执行手动 forget 需再次验证管理员密码：');
                        if (!adminPassword) return;
                        try {
                          const res = await apiFetch('/maintenance/executions', {
                            method: 'POST',
                            body: { planId: maintPreview.planId, digest: maintPreview.digest, adminPassword, runPrune: false },
                          });
                          setMaintPreview(null);
                          await loadAllData();
                          flash('ok', `手动维护执行完成：${res.forgetResult?.forgetMessage}`);
                        } catch (err: any) {
                          flash('danger', err.message);
                        }
                      }}
                    >
                      二次认证并执行手动 Forget
                    </button>
                  </div>
                  <div style={{ fontSize: 12, color: 'var(--muted)', marginTop: 8 }}>
                    预计移除：{maintPreview.payload.willForget.length} 个精确快照 · 受保护跳过：{maintPreview.payload.protected.length} 个（外部导入、未关闭窗口或缺少远端验证副本均受保护）
                  </div>
                </div>
              )}
            </div>

            {selectedRepoId && (
              <div className="card">
                <h3>快照历史（<code>{selectedRepoId}</code>）</h3>
                <table>
                  <thead><tr><th>完整快照 ID</th><th>采集时间</th><th>完整性</th><th>状态</th></tr></thead>
                  <tbody>
                    {snapshots.map((s) => (
                      <tr key={s.id}>
                        <td><code>{s.locator}</code></td>
                        <td>{fmtTime(s.capturedAt)}</td>
                        <td><span className={`badge ${s.complete ? 'ok' : 'danger'}`}>{s.complete ? '完整' : '不完整'}</span></td>
                        <td>{stateBadge(s.state)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}

        {tab === 'flows' && (
          <FlowDualEditor
            nodes={nodes}
            repos={repos}
            flows={flows}
            onSaved={loadAllData}
            onTriggerRun={handleTriggerRun}
            onFlash={flash}
          />
        )}

        {tab === 'hooks' && (
          <div className="grid-2">
            <div className="card">
              <h2>新增版本化脚本钩子</h2>
              <p style={{ fontSize: 12, color: 'var(--muted)' }}>
                脚本正文加密存储。实际执行时由目标节点本机配置决定授权，控制面无法远程打开脚本开关。
              </p>
              <form onSubmit={handleCreateHook}>
                <label>脚本名称</label>
                <input value={hookName} onChange={(e) => setHookName(e.target.value)} required />
                <label>执行节点</label>
                <select value={hookNodeId} onChange={(e) => setHookNodeId(e.target.value)} required>
                  <option value="">-- 选择节点 --</option>
                  {nodes.map((n) => (
                    <option key={n.id} value={n.id}>
                      {n.name} ({n.capabilities?.scriptsEnabled ? '脚本已授权' : '脚本默认关闭'})
                    </option>
                  ))}
                </select>
                <label>执行时机</label>
                <select value={hookPhase} onChange={(e) => setHookPhase(e.target.value as any)}>
                  <option value="pre">pre（采集前，失败中止）</option>
                  <option value="post_success">post_success（成功后置，失败保留快照）</option>
                  <option value="finally">finally（收尾清理）</option>
                </select>
                <label>脚本正文</label>
                <textarea value={hookBody} onChange={(e) => setHookBody(e.target.value)} required />
                <button className="btn" type="submit">加密保存新脚本</button>
              </form>
            </div>
            <div className="card">
              <h2>已保存脚本</h2>
              {hooksList.length === 0 ? (
                <p style={{ color: 'var(--muted)' }}>尚无自定义脚本。</p>
              ) : (
                hooksList.map((h) => (
                  <div key={h.id} className="card" style={{ background: 'var(--surface-2)' }}>
                    <div className="space-between">
                      <div>
                        <strong>{h.name}</strong> <span className="badge">v{h.activeRev}</span> <span className="badge">{h.phase}</span>
                        <div style={{ fontSize: 12, color: 'var(--muted)' }}>节点: <code>{h.nodeId}</code> · 摘要: <code>{h.digest.slice(0, 12)}</code></div>
                      </div>
                      <button className="btn secondary" onClick={() => handleRunHook(h.id)}>测试运行</button>
                    </div>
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
              <thead><tr><th>运行 ID</th><th>流程 / 版本</th><th>状态</th><th>开始时间</th><th>操作</th></tr></thead>
              <tbody>
                {runs.map((rn) => (
                  <tr key={rn.id}>
                    <td><code>{rn.id}</code></td>
                    <td>{rn.flowName} <span className="badge">rev {rn.flowRev}</span>
                      {rn.triggerKey.startsWith('schedule:') && <span className="badge">定时采集</span>}
                    </td>
                    <td>{stateBadge(rn.state)}</td>
                    <td>{fmtTime(rn.startedAt)}</td>
                    <td>
                      <button className="btn secondary" onClick={() => openRunDetail(rn.id)}>详情与日志</button>{' '}
                      <button className="btn secondary" onClick={async () => {
                        try {
                          const rp = await apiFetch<any>(`/runs/${rn.id}/replay`);
                          setRunReplay(rp);
                        } catch (e: any) { flash('danger', e.message); }
                      }}>只读回放</button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
            {runReplay && (
              <div className="card" style={{ background: 'var(--surface-2)', marginTop: 16 }}>
                <div className="space-between">
                  <h3 style={{ margin: 0 }}>
                    历史运行只读回放：{runReplay.runId}（固定版本 rev {runReplay.pinnedFlowRev}
                    {runReplay.configDrifted ? ` · 当前活跃 rev ${runReplay.currentActiveRev}` : ''}）
                  </h3>
                  <button className="btn secondary" onClick={() => setRunReplay(null)}>关闭回放</button>
                </div>
                <div style={{ fontSize: 12, color: 'var(--muted)', marginTop: 6 }}>
                  只读模式（不以当前配置重跑）· 历史计划摘要 <code>{String(runReplay.digest || '').slice(0, 16)}</code> · 步骤数 {runReplay.historicalSteps?.length || 0}
                </div>
                <pre style={{ marginTop: 8, maxHeight: 240, overflow: 'auto', fontSize: 12 }}>
                  {JSON.stringify({ steps: runReplay.historicalSteps, attempts: runReplay.attempts }, null, 2)}
                </pre>
              </div>
            )}
            {runDetail && (
              <div className="card" style={{ background: 'var(--surface-2)', marginTop: 16 }}>
                <div className="space-between">
                  <h3 style={{ margin: 0 }}>运行详情：{runDetail.run.id} ({runDetail.flowName})</h3>
                  <button className="btn secondary" onClick={() => openRunDetail(runDetail.run.id)}>刷新日志</button>
                </div>
                <div className="log-box" style={{ marginTop: 10 }}>
                  {(runDetail.logs || []).length === 0
                    ? '暂无日志输出...'
                    : runDetail.logs.map((l: any) => `[#${l.seq}][${l.level}] ${l.message}`).join('\n')}
                </div>
              </div>
            )}
          </div>
        )}

        {tab === 'restore' && (
          <>
            <div className="card">
              <h2>快照恢复与在线文件树单文件下载</h2>
              <form onSubmit={handleStartRestore}>
                <label>选择源仓库</label>
                <select value={restoreRepoId} onChange={(e) => handleSelectRestoreRepo(e.target.value)} required>
                  <option value="">-- 请选择仓库 --</option>
                  {repos.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
                </select>
                <label>选择明确快照版本</label>
                <select
                  value={restoreReplicaId}
                  onChange={(e) => {
                    const sel = restoreSnaps.find((x) => x.id === e.target.value);
                    setRestoreReplicaId(e.target.value);
                    setRestoreSnapId(sel?.locator || '');
                  }}
                  required
                >
                  <option value="">-- 请选择快照 --</option>
                  {restoreSnaps.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.locator.slice(0, 12)} · {fmtTime(s.capturedAt)} · {s.format} ({s.provenance})
                    </option>
                  ))}
                </select>
                <div className="row" style={{ marginBottom: 10 }}>
                  <button
                    className="btn secondary"
                    type="button"
                    disabled={!restoreReplicaId}
                    onClick={() => loadReplicaTree(restoreReplicaId, '/', 0)}
                  >
                    懒加载浏览文件树
                  </button>
                </div>
                <label>整份恢复目标空目录路径</label>
                <input value={restoreTargetDir} onChange={(e) => setRestoreTargetDir(e.target.value)} required placeholder="/var/lib/duobei/restores/site-v1" />
                <button className="btn" type="submit">执行空目录完整恢复</button>
              </form>
              {restoreJob && (
                <div className="card" style={{ background: 'var(--surface-2)', marginTop: 14 }}>
                  <div>作业 ID：<code>{restoreJob.id}</code> · 状态：{stateBadge(restoreJob.state)}</div>
                  {restoreJob.error && <div className="banner danger" style={{ marginTop: 8 }}>{restoreJob.error.message}</div>}
                </div>
              )}
            </div>

            {treeEntries.length > 0 && (
              <div className="card">
                <div className="space-between" style={{ marginBottom: 10 }}>
                  <h3 style={{ margin: 0 }}>快照文件树（路径：<code>{treeSubPath}</code>）</h3>
                  {treeNextCursor > 0 && (
                    <button className="btn secondary" onClick={() => loadReplicaTree(restoreReplicaId, treeSubPath, treeNextCursor)}>下一页</button>
                  )}
                </div>
                <table>
                  <thead><tr><th>类型</th><th>路径</th><th>大小</th><th>操作</th></tr></thead>
                  <tbody>
                    {treeEntries.map((en) => (
                      <tr key={en.path}>
                        <td><span className="badge">{en.type}</span></td>
                        <td><code>{en.path}</code></td>
                        <td>{en.size ?? '-'}</td>
                        <td>
                          {en.type === 'file' ? (
                            <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => downloadSingleFile(restoreReplicaId, en.path)}>
                              流式下载
                            </button>
                          ) : (
                            <button className="btn secondary" style={{ padding: '3px 8px', fontSize: 12 }} onClick={() => loadReplicaTree(restoreReplicaId, en.path, 0)}>
                              进入目录
                            </button>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}

        {tab === 'engines' && (
          <>
            <div className="card">
              <h2>增量归档链与清理依赖保护 (P5.01 / 5.02)</h2>
              {duplicityProbe && (
                <div className="banner ok" style={{ marginBottom: 12 }}>
                  <strong>增量引擎探测：</strong> {duplicityProbe.note} {duplicityProbe.version ? `(${duplicityProbe.version})` : ''}
                </div>
              )}
              {archiveChains.length === 0 ? (
                <p style={{ color: 'var(--muted)' }}>尚无增量归档链。支持周期全量、最大增量次数限制、无缓存中间版本恢复与缺卷影响范围定位。</p>
              ) : (
                <table>
                  <thead><tr><th>链名称</th><th>引擎 / 格式</th><th>全量周期 / 增量上限</th><th>当前增量数</th><th>状态</th></tr></thead>
                  <tbody>
                    {archiveChains.map((c) => (
                      <tr key={c.id}>
                        <td><strong>{c.name}</strong><div style={{ fontSize: 11, color: 'var(--muted)' }}><code>{c.id}</code></div></td>
                        <td><code>{c.engine}</code> / <code>{c.format}</code></td>
                        <td>{c.fullIntervalDays} 天 / {c.maxIncrementals} 次</td>
                        <td>{c.incrementCount}</td>
                        <td>{stateBadge(c.state)}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </div>

            <div className="card">
              <h2>数据库导出 / 隔离验证模板兼容矩阵 (P5.03)</h2>
              <table>
                <thead><tr><th>引擎</th><th>兼容版本</th><th>导出工具</th><th>导入验证工具</th><th>一致性参数</th></tr></thead>
                <tbody>
                  {dbCompat.map((t) => (
                    <tr key={t.engine}>
                      <td><strong>{t.engine}</strong></td>
                      <td>{(t.supportedVersions || []).join(', ')}</td>
                      <td><code>{t.exportBinary}</code></td>
                      <td><code>{t.importBinary}</code></td>
                      <td><code>{(t.consistentFlags || []).join(' ')}</code></td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            <div className="card">
              <h2>原文件复制 / 镜像预览 (Rclone / Rsync · P5.04)</h2>
              <p style={{ fontSize: 12, color: 'var(--muted)' }}>
                默认复制不删除目标文件；镜像模式执行前必须生成并核验差异删除预览摘要；已注册快照仓库路径严格禁止作为裸文件同步目录。
              </p>
              {syncJobs.length === 0 ? (
                <p style={{ color: 'var(--muted)' }}>尚无原文件同步任务。</p>
              ) : (
                <table>
                  <thead><tr><th>名称</th><th>引擎 / 模式</th><th>源 → 目标</th><th>状态</th><th>操作</th></tr></thead>
                  <tbody>
                    {syncJobs.map((j) => (
                      <tr key={j.id}>
                        <td><strong>{j.name}</strong> {j.cryptEnabled && <span className="badge">crypt</span>}</td>
                        <td><code>{j.engine}</code> / <span className="badge">{j.mode}</span></td>
                        <td><code>{j.sourcePath}</code> → <code>{j.targetPath}</code></td>
                        <td>{stateBadge(j.state)}</td>
                        <td>
                          <button className="btn secondary" onClick={async () => {
                            try {
                              const pv = await apiFetch<any>(`/sync-jobs/${j.id}/preview`, { method: 'POST' });
                              setSyncPreview({ jobId: j.id, ...pv });
                            } catch (e: any) { flash('danger', e.message); }
                          }}>差异预览</button>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
              {syncPreview && (
                <div className="card" style={{ background: 'var(--surface-2)', marginTop: 12 }}>
                  <div className="space-between">
                    <strong>同步预览摘要 <code>{String(syncPreview.digest || '').slice(0, 14)}</code>（新增 {syncPreview.toCopy?.length || 0} / 更新 {syncPreview.toUpdate?.length || 0} / 删除 {syncPreview.toDelete?.length || 0}）</strong>
                    <button className="btn" onClick={async () => {
                      try {
                        await apiFetch(`/sync-jobs/${syncPreview.jobId}/execute`, { method: 'POST', body: { confirmedDigest: syncPreview.digest } });
                        setSyncPreview(null);
                        await loadAllData();
                        flash('ok', '原文件同步已按确认预览执行完成');
                      } catch (e: any) { flash('danger', e.message); }
                    }}>按预览摘要执行</button>
                  </div>
                </div>
              )}
            </div>

            <div className="grid-2" style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(340px, 1fr))', gap: 16 }}>
              <div className="card">
                <h2>受限无 Agent SSH 采集源 (P5.06)</h2>
                <p style={{ fontSize: 12, color: 'var(--muted)' }}>
                  固定主机公钥 SHA-256 指纹与允许源目录，仅执行固定只读采集模板，主机身份变化立即暂停，禁止扩展为任意远程脚本。
                </p>
                {sshSources.length === 0 ? (
                  <p style={{ color: 'var(--muted)' }}>尚无受限 SSH 源。</p>
                ) : (
                  <table>
                    <thead><tr><th>名称</th><th>主机</th><th>指纹</th><th>状态</th></tr></thead>
                    <tbody>
                      {sshSources.map((s) => (
                        <tr key={s.id}>
                          <td><strong>{s.name}</strong></td>
                          <td><code>{s.username}@{s.host}:{s.port}</code></td>
                          <td><code>{String(s.hostKeyFingerprint || '').slice(0, 18)}…</code></td>
                          <td>{stateBadge(s.status)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                )}
              </div>

              <div className="card">
                <h2>无秘密多级流程模板 (P5.05)</h2>
                <p style={{ fontSize: 12, color: 'var(--muted)' }}>
                  模板自动剥离全部凭据与秘密字段，支持三跳级联、源机直传与局部重试不重复上游。
                </p>
                {flowTemplates.length === 0 ? (
                  <p style={{ color: 'var(--muted)' }}>尚无已保存流程模板。</p>
                ) : (
                  <ul style={{ fontSize: 13 }}>
                    {flowTemplates.map((t) => (
                      <li key={t.id}><strong>{t.name}</strong> — {t.description || '无描述'}</li>
                    ))}
                  </ul>
                )}
              </div>
            </div>
            <div className="card">
              <h2>跨平台桌面 Agent 差异矩阵与可选加密中继 (P6.01–6.04)</h2>
              <table>
                <thead><tr><th>平台</th><th>服务管理</th><th>长路径 / 中文</th><th>休眠唤醒对账</th><th>不支持项说明</th></tr></thead>
                <tbody>
                  {platformMatrix.map((p) => (
                    <tr key={p.os}>
                      <td><strong>{p.displayName}</strong> <code>({p.os})</code></td>
                      <td><code>{p.serviceManager}</code></td>
                      <td>{p.longPathsSupported && p.unicodeCjkSafe ? '支持' : '受限'}</td>
                      <td>{p.sleepWakeAware ? '先对账拒旧租约' : '-'}</td>
                      <td style={{ fontSize: 12, color: 'var(--muted)' }}>{(p.unsupportedItems || []).join('；')}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
              <h3 style={{ marginTop: 16 }}>用户显式授权的端到端加密中继路由（仅直连失败时启用，不存副本）</h3>
              {relayRoutes.length === 0 ? (
                <p style={{ color: 'var(--muted)', fontSize: 13 }}>尚无已配置中继路由。默认优先直连，仅直连诊断失败且用户显式授权时按配额启用端到端加密转发。</p>
              ) : (
                <table>
                  <thead><tr><th>路由名称</th><th>源 → 目标</th><th>直连策略</th><th>配额使用</th><th>状态</th></tr></thead>
                  <tbody>
                    {relayRoutes.map((rt) => (
                      <tr key={rt.id}>
                        <td><strong>{rt.name}</strong></td>
                        <td><code>{rt.sourceNodeId}</code> → <code>{rt.targetNodeId}</code> ({rt.targetAddr})</td>
                        <td>{rt.onlyOnDirectFailure ? '仅直连失败时启用' : '允许按策略启用'}</td>
                        <td>{rt.usedBytes} / {rt.quotaBytes} B</td>
                        <td><span className={`badge ${rt.enabled ? 'ok' : 'warn'}`}>{rt.enabled ? '已授权' : '关闭'}</span></td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
            </div>
          </>
        )}

        {tab === 'settings' && (
          <>
            <div className="card">
              <h2>凭据库与主密钥管理</h2>
              <p style={{ fontSize: 13, color: 'var(--muted)' }}>
                当前模式：<strong>{sys?.vault.mode}</strong> · Key ID：<code>{sys?.vault.keyId || '-'}</code> · 版本：v{sys?.vault.activeKeyVersion}
              </p>
              <div className="row" style={{ marginBottom: 14 }}>
                <button className="btn secondary" onClick={async () => { await apiFetch('/vault/lock', { method: 'POST' }); await loadSystem(); flash('warn', '凭据库已锁定'); }}>立即锁定</button>
                <button className="btn" onClick={async () => {
                  try {
                    await apiFetch('/vault/rotate', { method: 'POST', body: { passphrase: switchPass } });
                    await loadSystem();
                    flash('ok', '主密钥已轮换');
                  } catch (e: any) { flash('danger', e.message); }
                }}>轮换主密钥</button>
                <button className="btn secondary" onClick={async () => {
                  try {
                    const res = await apiFetch('/self-backups', { method: 'POST' });
                    await loadAllData();
                    flash('ok', `面板 SQLite 一致性自备已导出：${res.id} (SHA-256 ${res.sha256.slice(0, 12)})`);
                  } catch (e: any) { flash('danger', e.message); }
                }}>导出面板一致性自备</button>
              </div>
              {selfBackups.length > 0 && (
                <div style={{ fontSize: 12, color: 'var(--muted)', marginBottom: 12 }}>
                  最近面板自备：<code>{selfBackups[0].id}</code> ({selfBackups[0].bytes} bytes, Schema v{selfBackups[0].schemaVersion}, {fmtTime(selfBackups[0].createdAt)})
                </div>
              )}
              <div className="row">
                <input type="password" style={{ maxWidth: 320, marginBottom: 0 }} placeholder="手动模式口令（至少 8 位）" value={switchPass} onChange={(e) => setSwitchPass(e.target.value)} />
                <button className="btn secondary" onClick={async () => {
                  try {
                    const target = sys?.vault.mode === 'auto' ? 'manual' : 'auto';
                    await apiFetch('/vault/mode', { method: 'POST', body: { mode: target, passphrase: switchPass } });
                    setSwitchPass('');
                    await loadSystem();
                    flash('ok', `已切换凭据库模式为 ${target}`);
                  } catch (e: any) { flash('danger', e.message); }
                }}>切换为 {sys?.vault.mode === 'auto' ? '手动解锁' : '自动解锁'}</button>
              </div>
            </div>

            <div className="card">
              <h2>失败通知 Webhook</h2>
              <form className="row" onSubmit={async (e) => {
                e.preventDefault();
                try {
                  await apiFetch('/notifications', { method: 'POST', body: { name: webhookName, targetUrl: webhookUrl } });
                  setWebhookUrl('');
                  await loadAllData();
                  flash('ok', 'Webhook 通知目标已添加');
                } catch (err: any) { flash('danger', err.message); }
              }}>
                <input style={{ maxWidth: 200, marginBottom: 0 }} value={webhookName} onChange={(e) => setWebhookName(e.target.value)} placeholder="名称" required />
                <input style={{ maxWidth: 360, marginBottom: 0 }} value={webhookUrl} onChange={(e) => setWebhookUrl(e.target.value)} placeholder="https://hooks.example.com/duobei" required />
                <button className="btn secondary" type="submit">保存 Webhook</button>
                <button className="btn secondary" type="button" onClick={async () => {
                  await apiFetch('/notifications/tests', { method: 'POST' });
                  flash('ok', '已向所有已启用的 Webhook 发送测试告警');
                }}>发送测试告警</button>
              </form>
              {notifications.length > 0 && (
                <ul style={{ fontSize: 13, marginTop: 10 }}>
                  {notifications.map((n) => (
                    <li key={n.id}><strong>{n.name}</strong> → <code>{n.targetUrl}</code></li>
                  ))}
                </ul>
              )}
            </div>

            <div className="card">
              <h2>运维巡检、托管接收端与可选自动清理（默认关闭）</h2>
              <div className="grid-3" style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(220px, 1fr))', gap: 12 }}>
                <div className="stat">
                  <div className="label">托管接收端 (失挂保护)</div>
                  <div className="value">{receivers.length}</div>
                  <div className="label">挂载健康: {receivers.filter((x) => x.lastMountOk).length}/{receivers.length}</div>
                </div>
                <div className="stat">
                  <div className="label">仓库巡检策略</div>
                  <div className="value">{patrols.length}</div>
                  <div className="label">健康: {patrols.filter((x) => x.lastState === 'healthy').length}</div>
                </div>
                <div className="stat">
                  <div className="label">自动清理策略 (逐仓显式开启)</div>
                  <div className="value">{cleanupPolicies.length}</div>
                  <div className="label">已启用: {cleanupPolicies.filter((x) => x.enabled).length}</div>
                </div>
              </div>
            </div>

            <div className="card">
              <h2>近期安全审计记录</h2>
              <table>
                <thead><tr><th>序号</th><th>操作者</th><th>动作</th><th>资源</th><th>决策</th><th>时间</th></tr></thead>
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

              {kitResult && (
                <div className="banner ok" style={{ marginTop: 12 }}>
                  <strong>Recovery Kit 就绪 ({kitResult.id})</strong>（有效期至 {fmtTime(kitResult.expiresAt)}，仅允许下载一次）：{' '}
                  <a href={kitResult.downloadUrl} style={{ color: '#fff', textDecoration: 'underline' }}>点击立即下载 .duobei-kit.enc</a>
                </div>
              )}

              {maintPreview && (
                <div className="card" style={{ background: 'var(--surface-2)', marginTop: 12 }}>
                  <div className="space-between">
                    <strong>手动维护预览 ({maintPreview.planId}) · 摘要 <code>{maintPreview.digest.slice(0, 12)}</code></strong>
                    <button
                      className="btn danger"
                      onClick={async () => {
                        const adminPassword = window.prompt('执行手动 forget 需再次验证管理员密码：');
                        if (!adminPassword) return;
                        try {
                          const res = await apiFetch('/maintenance/executions', {
                            method: 'POST',
                            body: { planId: maintPreview.planId, digest: maintPreview.digest, adminPassword, runPrune: false },
                          });
                          setMaintPreview(null);
                          await loadAllData();
                          flash('ok', `手动维护执行完成：${res.forgetResult?.forgetMessage}`);
                        } catch (err: any) {
                          flash('danger', err.message);
                        }
                      }}
                    >
                      二次认证并执行手动 Forget
                    </button>
                  </div>
                  <div style={{ fontSize: 12, color: 'var(--muted)', marginTop: 8 }}>
                    预计移除：{maintPreview.payload.willForget.length} 个精确快照 · 受保护跳过：{maintPreview.payload.protected.length} 个（外部导入、未关闭窗口或缺少远端验证副本均受保护）
                  </div>
                </div>
              )}
            </div>
          </>
        )}
      </main>
    </div>
  );
}
