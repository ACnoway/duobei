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
import {
  auditDecisionLabel,
  endpointKindLabel,
  fmtAgo,
  fmtBytes,
  fmtTime,
  formatLabel,
  hookPhaseLabel,
  Icon,
  IconName,
  parentDir,
  probeDiagnosisLabel,
  provenanceLabel,
  recommendedModeLabel,
  serviceManagerLabel,
  StateBadge,
  syncModeLabel,
  unsupportedItemLabel,
  vaultModeLabel,
} from './ui';

type Tab = 'overview' | 'nodes' | 'repos' | 'flows' | 'hooks' | 'runs' | 'restore' | 'engines' | 'settings';

const NAV_ITEMS: Array<{ key: Tab; label: string; icon: IconName }> = [
  { key: 'overview', label: '概览', icon: 'overview' },
  { key: 'flows', label: '备份任务', icon: 'flows' },
  { key: 'runs', label: '运行记录', icon: 'runs' },
  { key: 'restore', label: '恢复数据', icon: 'restore' },
  { key: 'repos', label: '存储仓库', icon: 'repos' },
  { key: 'nodes', label: '设备', icon: 'nodes' },
  { key: 'hooks', label: '自定义脚本', icon: 'hooks' },
  { key: 'engines', label: '高级功能', icon: 'engines' },
  { key: 'settings', label: '设置', icon: 'settings' },
];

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
  const [maintAdminPass, setMaintAdminPass] = useState('');
  const [maintBusy, setMaintBusy] = useState(false);
  const [kitResult, setKitResult] = useState<{ id: string; downloadUrl: string; expiresAt: number } | null>(null);
  const [kitTargetRepo, setKitTargetRepo] = useState<RepoItem | null>(null);
  const [kitAdminPass, setKitAdminPass] = useState('');
  const [kitPassphrase, setKitPassphrase] = useState('');
  const [kitBusy, setKitBusy] = useState(false);

  // Enrollment state
  const [enrollNameHint, setEnrollNameHint] = useState('');
  const [enrollResult, setEnrollResult] = useState<{ token: string; expiresAt: number } | null>(null);

  // Endpoint creation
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
  const [hookName, setHookName] = useState('备份前脚本');
  const [hookNodeId, setHookNodeId] = useState('');
  const [hookPhase, setHookPhase] = useState<'pre' | 'post_success' | 'finally'>('pre');
  const [hookBody, setHookBody] = useState('#!/bin/sh\necho "ok"\n');

  // Run detail viewer
  const [runDetail, setRunDetail] = useState<any>(null);

  // Restore form + file tree browser
  const [restoreRepoId, setRestoreRepoId] = useState('');
  const [restoreSnaps, setRestoreSnaps] = useState<SnapshotReplica[]>([]);
  const [restoreSnapId, setRestoreSnapId] = useState('');
  const [restoreReplicaId, setRestoreReplicaId] = useState('');
  const [restoreTargetDir, setRestoreTargetDir] = useState('');
  const [restoreJob, setRestoreJob] = useState<JobItem | null>(null);
  const [treeEntries, setTreeEntries] = useState<Array<{ name: string; type: string; path: string; size?: number }>>([]);
  const [treeSubPath, setTreeSubPath] = useState('/');
  const [treeNextCursor, setTreeNextCursor] = useState(0);

  // Ops states
  const [patrols, setPatrols] = useState<any[]>([]);
  const [receivers, setReceivers] = useState<any[]>([]);
  const [cleanupPolicies, setCleanupPolicies] = useState<any[]>([]);

  // Extended engine states
  const [archiveChains, setArchiveChains] = useState<any[]>([]);
  const [duplicityProbe, setDuplicityProbe] = useState<any>(null);
  const [dbCompat, setDbCompat] = useState<any[]>([]);
  const [syncJobs, setSyncJobs] = useState<any[]>([]);
  const [sshSources, setSshSources] = useState<any[]>([]);
  const [flowTemplates, setFlowTemplates] = useState<any[]>([]);
  const [runReplay, setRunReplay] = useState<any>(null);
  const [syncPreview, setSyncPreview] = useState<any>(null);

  // Platform & relay states
  const [platformMatrix, setPlatformMatrix] = useState<any[]>([]);
  const [relayRoutes, setRelayRoutes] = useState<any[]>([]);

  // Settings vault & webhook
  const [switchPass, setSwitchPass] = useState('');
  const [webhookName, setWebhookName] = useState('备份告警');
  const [webhookUrl, setWebhookUrl] = useState('');

  const flash = (type: 'ok' | 'danger' | 'warn', text: string) => setNotice({ type, text });

  const loadSystem = useCallback(async () => {
    const info = await apiFetch<SystemInfo>('/system');
    setSys(info);
    return info;
  }, []);

  const [refreshKey, refresh] = React.useReducer((n: number) => n + 1, 0);
  const [loadedTab, setLoadedTab] = useState<Tab>();
  const [loadError, setLoadError] = useState('');
  const [initialRepoId, setInitialRepoId] = useState('');
  const [draft, setDraft] = useState<FlowItem | 'new' | null>(null);
  const [busy, setBusy] = useState('');
  const [snapshotBusy, setSnapshotBusy] = useState(false);
  const [repoBusy, setRepoBusy] = useState(false);
  const [runId, setRunId] = useState('');
  const [runError, setRunError] = useState('');

  // Only load data needed by the active page.
  useEffect(() => {
    if (!user) return;
    let active = true;
    setLoadError('');
    const requests: Promise<void>[] = [];
    function load<T>(path: string, apply: (data: T) => void) {
      requests.push(apiFetch<T>(path).then(data => { if (active) apply(data); }));
    }
    function list<T>(path: string, set: (items: T[]) => void) {
      load<{ items: T[] }>(path, data => set(data.items ?? []));
    }
    if (['overview', 'nodes', 'flows', 'hooks', 'repos'].includes(tab)) {
      list<NodeItem>('/nodes', items => {
        setNodes(items);
        setHookNodeId(id => id || items[0]?.id || '');
      });
    }
    if (['overview', 'repos', 'flows', 'restore'].includes(tab)) list('/repositories', setRepos);
    if (tab === 'overview' || tab === 'flows') list('/flows', setFlows);
    if (tab === 'overview' || tab === 'runs') list('/runs', setRuns);
    if (tab === 'overview') load<{ destinations: any[] }>('/overview/summary', data => setOverviewSummary(data.destinations ?? []));
    if (tab === 'repos') list('/endpoints', setEndpoints);
    if (tab === 'hooks') list('/hooks', setHooksList);
    if (tab === 'settings') {
      list('/audit?limit=30', setAudit);
      list('/notifications', setNotifications);
      list('/self-backups', setSelfBackups);
      list('/patrols', setPatrols);
      list('/receivers', setReceivers);
      list('/cleanup-policies', setCleanupPolicies);
    }
    if (tab === 'engines') {
      load<{ items: any[]; duplicityProbe: any }>('/archive-chains', data => {
        setArchiveChains(data.items ?? []);
        setDuplicityProbe(data.duplicityProbe);
      });
      load<{ templates: any[] }>('/db-templates/compat', data => setDbCompat(data.templates ?? []));
      list('/sync-jobs', setSyncJobs);
      list('/ssh-sources', setSshSources);
      list('/flow-templates', setFlowTemplates);
      load<{ platforms: any[] }>('/platforms/matrix', data => setPlatformMatrix(data.platforms ?? []));
      list('/relay/routes', setRelayRoutes);
    }
    Promise.allSettled(requests).then(results => {
      if (!active) return;
      const failure = results.find(result => result.status === 'rejected');
      if (failure?.status === 'rejected') setLoadError(failure.reason.message);
      setLoadedTab(tab);
    });
    return () => { active = false; };
  }, [user, tab, refreshKey]);

  useEffect(() => {
    window.scrollTo(0, 0);
    document.querySelector('.nav-btn.active')?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  }, [tab, draft, runId]);

  useEffect(() => {
    (async () => {
      try {
        const info = await loadSystem();
        if (info.initialized) {
          try {
            const me = await apiFetch<{ user: { id: string; login: string }; csrfToken: string }>('/auth/me');
            setUser(me.user);
            setCsrfToken(me.csrfToken);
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
  }, [loadSystem]);

  // Live SSE updates when signed in.
  useEffect(() => {
    if (!user) return;
    const es = new EventSource('/api/v1/events', { withCredentials: true });
    es.onopen = () => setSseConnected(true);
    es.onerror = () => setSseConnected(false);
    for (const name of ['node.online', 'node.offline', 'node.revoked', 'task.result', 'capture.changed', 'flow.state', 'reset']) {
      es.addEventListener(name, () => refresh());
    }
    return () => {
      es.close();
      setSseConnected(false);
    };
  }, [user]);

  const selectedRunState = runs.find(run => run.id === runId)?.state;
  useEffect(() => {
    if (tab !== 'runs' || !runId) return;
    let active = true;
    setRunError('');
    apiFetch(`/runs/${runId}`)
      .then(data => { if (active) setRunDetail(data); })
      .catch(err => { if (active) setRunError(err.message); });
    return () => { active = false; };
  }, [runId, tab, selectedRunState, refreshKey]);

  useEffect(() => {
    if (notice?.type !== 'ok') return;
    const timer = window.setTimeout(() => setNotice(null), 5000);
    return () => window.clearTimeout(timer);
  }, [notice]);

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
      setSetupToken('');
      setVaultPass('');
      setPassword('');
      flash('ok', '初始化完成，可以开始使用了');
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
      setPassword('');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleLogout = async () => {
    if (draft && !window.confirm('还有没发布的备份草稿，退出后会丢失，确定退出吗？')) return;
    try {
      await apiFetch('/sessions/current', { method: 'DELETE' });
      setDraft(null);
      setUser(null);
      setCsrfToken('');
      window.setTimeout(() => window.location.reload(), 0);
    } catch (err: any) {
      flash('danger', err.message);
    }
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
      flash('ok', '密钥库已解锁');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleEnableLocalNode = async () => {
    setBusy('node');
    try {
      await apiFetch('/nodes/local', { method: 'POST' });
      refresh();
      flash('ok', '本机已就绪');
    } catch (err: any) {
      flash('danger', err.message);
    } finally {
      setBusy('');
    }
  };

  const handleCreateEnrollment = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      const res = await apiFetch<{ token: string; expiresAt: number }>('/nodes/enrollments', {
        method: 'POST',
        body: { nameHint: enrollNameHint.trim() || 'node', ttlSeconds: 600 },
      });
      setEnrollResult(res);
      flash('ok', '接入码已生成，10 分钟内有效（只显示这一次）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleCopyText = async (text: string, label = '命令') => {
    try {
      await navigator.clipboard.writeText(text);
      flash('ok', `${label}已复制`);
    } catch {
      flash('warn', '浏览器没让自动复制，请手动选中复制');
    }
  };

  const handleRevokeNode = async (node: NodeItem) => {
    if (!window.confirm(`确定要停用「${node.name}」吗？停用后会立刻断开连接，以后也不能再连上来。`)) return;
    try {
      await apiFetch(`/nodes/${node.id}/revoke`, { method: 'POST' });
      refresh();
      flash('warn', `设备「${node.name}」已停用`);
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
      refresh();
      flash('ok', '已添加存储地址，可以点「测试连接」看看通不通');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleProbeEndpoint = async (epId: string) => {
    try {
      const res = await apiFetch(`/endpoints/${epId}/probes`, { method: 'POST' });
      refresh();
      const diag = probeDiagnosisLabel(res.hopDiagnosis);
      flash(res.reachable ? 'ok' : 'warn', `${res.reachable ? '已连通' : '暂未连通'}：${diag} · 建议：${recommendedModeLabel(res.recommendedMode)}`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const openRepoForm = (action: typeof repoAction) => {
    setRepoAction(action);
    setRepoPassword('');
    setRepoName('');
    setRepoLocator('');
    setTab('repos');
  };

  const handleSubmitRepo = async (e: React.FormEvent) => {
    e.preventDefault();
    setNotice(null);
    setRepoBusy(true);
    try {
      const endpoint = repoAction === 'import' ? '/repositories/imports' : '/repositories';
      await apiFetch(endpoint, {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
        body: { name: repoName, locator: repoLocator, password: repoPassword },
      });
      openRepoForm('none');
      refresh();
      flash('ok', repoAction === 'import' ? '已按只读方式导入，不会改动原有文件' : '新仓库已创建');
    } catch (err: any) {
      flash('danger', err.message);
    } finally {
      setRepoBusy(false);
    }
  };

  const loadRepoSnapshots = async (repoId: string, refreshIndex = false) => {
    setSnapshotBusy(true);
    setSnapshots([]);
    setSelectedRepoId(repoId);
    try {
      const res = await apiFetch<{ items: SnapshotReplica[] }>(
        `/repositories/${repoId}/snapshots${refreshIndex ? '/refresh' : ''}`,
        { method: refreshIndex ? 'POST' : 'GET' }
      );
      setSnapshots(res.items);
      if (refreshIndex) flash('ok', `已重新读取快照列表，共 ${res.items.length} 份`);
    } catch (err: any) {
      setSelectedRepoId('');
      flash('danger', err.message);
    } finally {
      setSnapshotBusy(false);
    }
  };

  const toggleGrant = async (repo: RepoItem, field: 'canWrite' | 'canMaintain') => {
    try {
      await apiFetch(`/repositories/${repo.id}/grants`, {
        method: 'PATCH',
        body: { [field]: !repo[field] },
      });
      refresh();
      flash('ok', `已更新「${repo.name}」的${field === 'canWrite' ? '写入' : '清理'}权限`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const detachRepo = async (repo: RepoItem) => {
    if (!window.confirm(`确定将「${repo.name}」从面板中移除吗？硬盘上的仓库文件和备份数据不会被删除。`)) return;
    try {
      await apiFetch(`/repositories/${repo.id}/detach`, { method: 'POST' });
      if (selectedRepoId === repo.id) {
        setSelectedRepoId('');
        setSnapshots([]);
      }
      refresh();
      flash('ok', '已从面板移除，原有文件未改动');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleExportKit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!kitTargetRepo) return;
    setKitBusy(true);
    try {
      const res = await apiFetch(`/repositories/${kitTargetRepo.id}/kits`, {
        method: 'POST',
        body: { adminPassword: kitAdminPass, kitPassphrase },
      });
      setKitResult(res);
      setKitTargetRepo(null);
      setKitAdminPass('');
      setKitPassphrase('');
      flash('ok', '恢复包已生成，请在过期前下载（只能下载一次）');
    } catch (err: any) {
      flash('danger', err.message);
    } finally {
      setKitBusy(false);
    }
  };

  const handleExecuteMaintenance = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!maintPreview) return;
    setMaintBusy(true);
    try {
      const res = await apiFetch('/maintenance/executions', {
        method: 'POST',
        body: { planId: maintPreview.planId, digest: maintPreview.digest, adminPassword: maintAdminPass, runPrune: false },
      });
      setMaintPreview(null);
      setMaintAdminPass('');
      refresh();
      flash('ok', `清理完成：${res.forgetResult?.forgetMessage || '已按预览更新'}`);
    } catch (err: any) {
      flash('danger', err.message);
    } finally {
      setMaintBusy(false);
    }
  };

  const handleCreateHook = async (e: React.FormEvent) => {
    e.preventDefault();
    try {
      await apiFetch('/hooks', {
        method: 'POST',
        body: { name: hookName, nodeId: hookNodeId, phase: hookPhase, body: hookBody, timeoutSeconds: 30 },
      });
      refresh();
      flash('ok', '脚本已加密保存（需目标设备本机允许运行才会执行）');
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleRunHook = async (hookId: string) => {
    try {
      const res = await apiFetch(`/hooks/${hookId}/run`, { method: 'POST' });
      const out = res.result.outputExcerpt ? `，输出：${res.result.outputExcerpt}` : '';
      flash('ok', `试运行结束：状态 ${res.result.state}，退出码 ${res.result.exitCode}${out}`);
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  const handleTriggerRun = async (flowId: string) => {
    setBusy(flowId);
    setNotice(null);
    try {
      const res = await apiFetch<{ jobId: string; runId: string }>(`/flows/${flowId}/runs`, {
        method: 'POST',
        idempotencyKey: newIdempotencyKey(),
        body: {},
      });
      flash('ok', '已开始备份，正在打开运行日志');
      openRunDetail(res.runId);
    } catch (err: any) {
      flash('danger', err.message);
    } finally {
      setBusy('');
    }
  };

  const openRunDetail = (id: string) => {
    setRunReplay(null);
    setRunDetail(null);
    setRunId(id);
    if (tab === 'runs' && id === runId) refresh();
    setTab('runs');
  };

  const handleSelectRestoreRepo = async (repoId: string) => {
    setRestoreRepoId(repoId);
    setRestoreSnapId('');
    setRestoreReplicaId('');
    setRestoreSnaps([]);
    setTreeEntries([]);
    setTreeSubPath('/');
    setTreeNextCursor(0);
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
      if (!res.ok) throw new Error(`下载失败（HTTP ${res.status}）`);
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
      flash('ok', '已开始恢复，请稍候…');
      for (let i = 0; i < 40; i++) {
        const job = await apiFetch<JobItem>(`/jobs/${res.jobId}`);
        setRestoreJob(job);
        if (job.state === 'succeeded' || job.state === 'failed') {
          if (job.state === 'succeeded') flash('ok', '已成功恢复到指定目录');
          else flash('danger', job.error?.message || '恢复失败');
          break;
        }
        await new Promise((r) => setTimeout(r, 500));
      }
    } catch (err: any) {
      flash('danger', err.message);
    }
  };

  if (loading) {
    return <div className="auth-wrap"><span className="muted">正在打开多备一份…</span></div>;
  }

  const revision = sys?.version.commit;
  const sourceLink = (
    <a
      className="source-link"
      href={`https://github.com/ACnoway/duobei${revision && /^[a-f0-9]{7,40}$/i.test(revision) ? `/tree/${revision}` : ''}`}
      target="_blank"
      rel="noopener noreferrer"
    >
      开源源码 · AGPL-3.0
    </a>
  );

  if (sys && !sys.initialized) {
    return (
      <div className="auth-wrap">
        <div className="card auth-card">
          <div className="auth-brand">
            <div className="brand-icon"><Icon name="logo" size={18} /></div>
            <h2>欢迎使用多备一份</h2>
          </div>
          <p className="hint">
            第一次使用，先创建管理员账号并初始化密钥库。一次性初始化口令在服务端数据目录的 <code>setup.token</code> 文件里（启动日志只打印文件路径）。
          </p>
          {notice && <div className={`banner ${notice.type}`}>{notice.text}</div>}
          <form onSubmit={handleSetup}>
            <label>初始化口令（setup.token）</label>
            <input value={setupToken} onChange={(e) => setSetupToken(e.target.value)} required />
            <label>管理员账号</label>
            <input value={loginName} onChange={(e) => setLoginName(e.target.value)} required />
            <label>登录密码（至少 8 位）</label>
            <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required minLength={8} />
            <label>重启后如何解锁密钥库</label>
            <select value={vaultMode} onChange={(e) => setVaultMode(e.target.value as 'auto' | 'manual')}>
              <option value="auto">自动解锁（从独立密钥文件读取，推荐）</option>
              <option value="manual">手动解锁（每次重启自己输入口令）</option>
            </select>
            {vaultMode === 'manual' && (
              <>
                <label>解锁口令（至少 8 位）</label>
                <input type="password" value={vaultPass} onChange={(e) => setVaultPass(e.target.value)} required minLength={8} />
              </>
            )}
            <button className="btn block" type="submit">开始使用</button>
          </form>
          <div className="auth-footer">{sourceLink}</div>
        </div>
      </div>
    );
  }

  if (!user) {
    return (
      <div className="auth-wrap">
        <div className="card auth-card">
          <div className="auth-brand">
            <div className="brand-icon"><Icon name="logo" size={18} /></div>
            <h2>登录多备一份</h2>
          </div>
          {notice && <div className={`banner ${notice.type}`}>{notice.text}</div>}
          <form onSubmit={handleLogin}>
            <label>账号</label>
            <input value={loginName} onChange={(e) => setLoginName(e.target.value)} required />
            <label>密码</label>
            <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} required />
            <button className="btn block" type="submit">登录</button>
          </form>
          <div className="auth-footer">{sourceLink}</div>
        </div>
      </div>
    );
  }

  const localNode = nodes.find(n => n.isLocal && !n.revokedAt);
  const writableCount = repos.filter(r => r.canWrite).length;
  const ready = loadedTab === tab && !loadError;
  const blocked = sys?.paused || sys?.vault.locked;
  const newFlow = (repoId = '') => {
    setNotice(null);
    if (!draft) {
      setInitialRepoId(repoId);
      setDraft('new');
    }
    setTab('flows');
  };
  const setupStep = !localNode ? 1 : !writableCount ? 2 : 3;
  const setupAction = !localNode ? (
    <button className="btn" disabled={!!busy} onClick={handleEnableLocalNode}>{busy === 'node' ? '正在启用…' : '启用本机'}</button>
  ) : !writableCount ? (
    <button className="btn" onClick={() => openRepoForm('create')}>新建仓库</button>
  ) : (
    <button className="btn" onClick={() => newFlow()}>{draft ? '继续编辑备份' : '新建备份'}</button>
  );

  const enrollCommand = enrollResult
    ? `duobei agent --server=${window.location.origin} --enroll-token=${enrollResult.token}`
    : '';

  return (
    <div className="layout">
      <aside className="sidebar">
        <div className="brand">
          <div className="brand-mark">
            <div className="brand-icon"><Icon name="logo" size={18} /></div>
            <div>
              <h1>多备一份</h1>
              <span className="version-text">Duobei {sys?.version.version}</span>
            </div>
          </div>
          {sourceLink}
        </div>
        <nav aria-label="主导航">
          {NAV_ITEMS.map(({ key, label, icon }) => (
            <button
              key={key}
              className={`nav-btn ${tab === key ? 'active' : ''}`}
              aria-current={tab === key ? 'page' : undefined}
              onClick={() => { setTab(key); setNotice(null); }}
            >
              <Icon name={icon} size={16} />
              <span>{label}</span>
            </button>
          ))}
        </nav>
        <div className="account">
          <div className="conn-line">
            <span className={`status-dot ${sseConnected ? 'ok' : 'warn'}`} />
            <span>{sseConnected ? '实时更新已连接' : '正在重连…'}</span>
          </div>
          <div className="account-user">账号：{user.login}</div>
          <button className="btn secondary" onClick={handleLogout}>退出</button>
        </div>
      </aside>

      <main className="main">
        {sys?.paused && (
          <div className="banner danger space-between">
            <div>
              <strong>自动备份已暂停</strong>（原因：{sys.pauseReason || '安全重建'}）。请先确认密钥、历史记录和设备状态无误，再恢复自动备份。
            </div>
            <button
              className="btn"
              onClick={async () => {
                try {
                  await apiFetch('/system/resume', { method: 'POST' });
                  await loadSystem();
                  flash('ok', '已恢复自动备份');
                } catch (e: any) {
                  flash('danger', e.message);
                }
              }}
            >
              确认无误，恢复备份
            </button>
          </div>
        )}

        {sys?.vault.locked && (
          <div className="banner warn">
            <strong>密钥库已锁定</strong>（{vaultModeLabel(sys.vault.mode)}，原因：{sys.vault.reason || '待解锁'}）。解锁前无法执行备份或恢复。
            <form onSubmit={handleUnlockVault} className="row mt-12">
              <input
                type="password"
                className="compact w-320"
                placeholder={sys.vault.mode === 'manual' ? '请输入解锁口令' : '留空则重读密钥文件，也可填入 64 位主密钥'}
                value={unlockPass}
                onChange={(e) => setUnlockPass(e.target.value)}
              />
              <button className="btn" type="submit">解锁</button>
            </form>
          </div>
        )}

        {notice && (
          <div role={notice.type === 'danger' ? 'alert' : 'status'} className={`banner feedback ${notice.type} space-between`}>
            <span>{notice.text}</span>
            <button className="btn secondary sm" onClick={() => setNotice(null)}>知道了</button>
          </div>
        )}

        {loadError && (
          <div className="banner warn space-between" role="alert">
            <span>有部分数据没加载出来：{loadError}</span>
            <button className="btn secondary sm" onClick={refresh}>重试</button>
          </div>
        )}
        {loadedTab !== tab && <p role="status" className="muted">正在加载…</p>}

        {tab === 'overview' && (
          <>
            <div className="page-title space-between">
              <h2>概览</h2>
              <button className="btn secondary" onClick={() => { refresh(); loadSystem().catch(err => flash('danger', err.message)); }}>刷新</button>
            </div>
            {ready && !flows.length && (
              <section className="card setup-card">
                <div className="space-between">
                  <div>
                    <h3>三步开始第一次本机备份</h3>
                    <div className="muted mt-8">
                      {setupStep === 1 && '先启用本机，自动检查备份工具和允许读写的目录。'}
                      {setupStep === 2 && '本机已就绪，接下来新建一个空仓库，或只读导入已有的 Restic 仓库。'}
                      {setupStep === 3 && '仓库已就绪，挑好要备份的目录和时间就行。'}
                    </div>
                  </div>
                  <div className="row">
                    {setupAction}
                    {localNode && !repos.length && <button className="btn secondary" onClick={() => openRepoForm('import')}>导入已有仓库</button>}
                  </div>
                </div>
                <div className="steps-bar">
                  <div className={`step-pill ${setupStep > 1 ? 'done' : 'current'}`}>
                    <span className="step-num">{setupStep > 1 ? '✓' : '1'}</span>启用本机
                  </div>
                  <div className={`step-pill ${setupStep > 2 ? 'done' : setupStep === 2 ? 'current' : ''}`}>
                    <span className="step-num">{setupStep > 2 ? '✓' : '2'}</span>准备仓库
                  </div>
                  <div className={`step-pill ${setupStep === 3 ? 'current' : ''}`}>
                    <span className="step-num">3</span>创建备份任务
                  </div>
                </div>
              </section>
            )}
            <div className="grid-4 metrics">
              <button className="stat" onClick={() => setTab('flows')}>
                <span className="label">自动备份</span>
                <strong>{flows.filter(f => f.enabled).length} / {flows.length}</strong>
                <span className="sub">已开启定时</span>
              </button>
              <button className="stat" onClick={() => setTab('repos')}>
                <span className="label">存储仓库</span>
                <strong>{writableCount} 个可写</strong>
                <span className="sub">共 {repos.length} 个</span>
              </button>
              <button className="stat" onClick={() => setTab('nodes')}>
                <span className="label">设备</span>
                <strong>{nodes.filter(n => n.online && !n.revokedAt).length} 台在线</strong>
                <span className="sub">共 {nodes.length} 台</span>
              </button>
              <button className="stat" onClick={() => setTab('settings')}>
                <span className="label">密钥库</span>
                <strong>{sys?.vault.locked ? '已锁定' : '已解锁'}</strong>
                <span className="sub">{vaultModeLabel(sys?.vault.mode)}</span>
              </button>
            </div>
            {flows.length > 0 && (
              <section className="card">
                <div className="space-between section-head">
                  <h3>备份任务</h3>
                  <button className="btn secondary sm" onClick={() => setTab('flows')}>查看全部</button>
                </div>
                {flows.slice(0, 4).map(f => {
                  const last = runs.find(r => r.flowId === f.id);
                  return (
                    <div key={f.id} className="list-entry space-between">
                      <div>
                        <strong>{f.name}</strong>
                        <div className="muted-line">{!f.enabled ? '未开启定时' : f.steps[0]?.dispatchError || `下次备份：${fmtTime(f.steps[0]?.nextAt)}`}</div>
                      </div>
                      <div className="row">
                        {last && (
                          <button className="text-btn" onClick={() => openRunDetail(last.id)}>
                            上次 {fmtTime(last.startedAt)} <StateBadge state={last.state} />
                          </button>
                        )}
                        <button className="btn" disabled={blocked || !!busy} onClick={() => handleTriggerRun(f.id)}>
                          {busy === f.id ? '启动中…' : '立即备份'}
                        </button>
                      </div>
                    </div>
                  );
                })}
              </section>
            )}
            {overviewSummary.length > 0 && (
              <section className="card">
                <h3>各仓库最新可恢复数据</h3>
                <p className="hint">按数据实际备份的时间计算，补传时间不会影响这里。</p>
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr><th>仓库</th><th>已校验</th><th>待校验</th><th>最新备份时间</th><th>距今多久</th></tr>
                    </thead>
                    <tbody>
                      {overviewSummary.map((d) => (
                        <tr key={d.repoId}>
                          <td><strong>{d.name}</strong></td>
                          <td><span className="badge ok">{d.verifiedReplicas}</span></td>
                          <td><span className={`badge ${d.unverifiedReplicas > 0 ? 'warn' : ''}`}>{d.unverifiedReplicas}</span></td>
                          <td>{d.latestRestorableCapturedAt ? fmtTime(d.latestRestorableCapturedAt) : '还没有可用备份'}</td>
                          <td>{d.rpoGapSeconds >= 0 ? fmtAgo(d.rpoGapSeconds) : '—'}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </section>
            )}
          </>
        )}

        {tab === 'nodes' && (
          <div className="card">
            <div className="space-between section-head">
              <div>
                <h2>设备</h2>
                <p className="page-subtitle">管理本机和远程接入的设备，查看备份工具是否安装。</p>
              </div>
              <button className="btn" disabled={!!busy} onClick={handleEnableLocalNode}>{localNode ? '刷新本机' : '启用本机'}</button>
            </div>
            <form onSubmit={handleCreateEnrollment} className="row mb-12">
              <input
                className="compact w-280"
                value={enrollNameHint}
                onChange={(e) => setEnrollNameHint(e.target.value)}
                placeholder="给新设备起个名字（如 nas、vps-a）"
              />
              <button className="btn secondary" type="submit">生成接入码</button>
            </form>
            {enrollResult && (
              <div className="banner ok">
                <strong>新设备接入码已生成</strong>（10 分钟内有效，只显示这一次，过期时间 {fmtTime(enrollResult.expiresAt)}）。在目标机器上运行：
                <div className="cmd-box">
                  <code>{enrollCommand}</code>
                  <button className="btn secondary sm" type="button" onClick={() => handleCopyText(enrollCommand)}>复制命令</button>
                </div>
              </div>
            )}

            {ready && !nodes.length && (
              <div className="empty-state">还没有设备。点右上角「启用本机」即可开始本机备份。</div>
            )}

            {nodes.map((n) => (
              <div key={n.id} className="node-card">
                <div className="space-between">
                  <div className="row">
                    <strong>{n.name}</strong>
                    {n.isLocal && <span className="badge ok">本机</span>}
                    {n.revokedAt ? (
                      <span className="badge danger">已停用</span>
                    ) : (
                      <span className={`badge ${n.online ? 'ok' : 'warn'}`}>{n.online ? '在线' : '离线'}</span>
                    )}
                  </div>
                  <div className="row">
                    <span className="muted small">第 {n.generation} 代 · 最近在线 {fmtTime(n.seenAt)}</span>
                    {!n.isLocal && !n.revokedAt && (
                      <button className="btn danger sm" onClick={() => handleRevokeNode(n)}>停用设备</button>
                    )}
                  </div>
                </div>
                <div className="inline-tags">
                  {Object.entries(n.capabilities?.tools || {}).map(([name, info]) => (
                    <span key={name} className={`badge ${info.available ? 'ok' : 'warn'}`}>
                      {name}：{info.available ? info.version || '已安装' : '未安装'}
                    </span>
                  ))}
                  <span className={`badge ${n.capabilities?.scriptsEnabled ? 'warn' : ''}`}>
                    自定义脚本：{n.capabilities?.scriptsEnabled ? '已允许' : '默认关闭'}
                  </span>
                </div>
                <div className="mono-id mt-8">设备编号：{n.id}</div>
              </div>
            ))}
          </div>
        )}

        {tab === 'repos' && (
          <>
            <div className="card">
              <div className="space-between section-head">
                <div>
                  <h2>存储仓库</h2>
                  <p className="page-subtitle">存放备份快照的地方。已有 Restic 仓库建议用只读导入，避免误改数据。</p>
                </div>
                {repoAction === 'none' && (
                  <div className="row">
                    <button className="btn secondary" onClick={() => openRepoForm('import')}>导入已有仓库</button>
                    <button className="btn" onClick={() => openRepoForm('create')}>新建仓库</button>
                  </div>
                )}
              </div>

              {repoAction !== 'none' && (
                <form onSubmit={handleSubmitRepo} className="inset-card mb-12">
                  <h3>{repoAction === 'import' ? '导入已有仓库（只读）' : '新建仓库'}</h3>
                  <fieldset disabled={repoBusy}>
                    <p className="hint">
                      {repoAction === 'import'
                        ? '只读取已有 Restic 仓库的信息，不会新建、修改或删除里面的文件。'
                        : '请填写一个空目录。仓库密码丢失后数据无法恢复，记得另外妥善保存。'}
                    </p>
                    {localNode?.capabilities?.allowedRepos?.length ? (
                      <p className="hint">允许的仓库目录：{localNode.capabilities.allowedRepos.join('、')}</p>
                    ) : null}
                    <div className="grid-2">
                      <label>
                        仓库名称
                        <input value={repoName} onChange={(e) => setRepoName(e.target.value)} placeholder="比如：本机备份盘" required />
                      </label>
                      <label>
                        仓库目录路径
                        <input value={repoLocator} onChange={(e) => setRepoLocator(e.target.value)} placeholder="比如：/var/lib/duobei/repos/main" required />
                      </label>
                    </div>
                    <label>
                      仓库密码
                      <input type="password" value={repoPassword} onChange={(e) => setRepoPassword(e.target.value)} required />
                    </label>
                    <div className="row">
                      <button className="btn" type="submit">{repoBusy ? '处理中…' : repoAction === 'import' ? '检查并导入' : '创建仓库'}</button>
                      <button className="btn secondary" type="button" onClick={() => openRepoForm('none')}>取消</button>
                    </div>
                  </fieldset>
                </form>
              )}

              {ready && !repos.length && repoAction === 'none' && (
                <div className="empty-state">还没有仓库。想备份到新目录就点「新建仓库」，已有数据就点「导入已有仓库」。</div>
              )}

              {repos.map(r => (
                <section className="list-entry" key={r.id}>
                  <div className="space-between">
                    <div>
                      <div className="row">
                        <strong>{r.name}</strong>
                        <span className="badge">{r.origin === 'imported' ? '外部导入' : '新建'}</span>
                        <span className={`badge ${r.canWrite ? 'ok' : 'warn'}`}>{r.canWrite ? '可写' : '只读'}</span>
                        {r.canMaintain && <span className="badge warn">允许清理</span>}
                      </div>
                      <code>{r.locator}</code>
                    </div>
                    <div className="row">
                      {r.canWrite && <button className="btn secondary" onClick={() => newFlow(r.id)}>{draft ? '继续编辑' : '新建备份'}</button>}
                      <button className="btn" disabled={snapshotBusy} aria-expanded={selectedRepoId === r.id} onClick={() => selectedRepoId === r.id ? setSelectedRepoId('') : loadRepoSnapshots(r.id)}>
                        {selectedRepoId === r.id ? '收起快照' : '查看快照'}
                      </button>
                    </div>
                  </div>
                  <details>
                    <summary>权限与更多操作</summary>
                    <div className="row">
                      <button className="btn secondary sm" onClick={() => toggleGrant(r, 'canWrite')}>允许写入：{r.canWrite ? '开' : '关'}</button>
                      <button className="btn secondary sm" onClick={() => toggleGrant(r, 'canMaintain')}>允许清理：{r.canMaintain ? '开' : '关'}</button>
                      <button
                        className="btn secondary sm"
                        onClick={() => {
                          setKitTargetRepo(kitTargetRepo?.id === r.id ? null : r);
                          setKitAdminPass('');
                          setKitPassphrase('');
                        }}
                      >
                        导出恢复包
                      </button>
                      <button
                        className="btn secondary sm"
                        onClick={async () => {
                          try {
                            const res = await apiFetch('/maintenance/previews', {
                              method: 'POST',
                              body: { repoId: r.id, includeImported: false, requireVerifiedRemote: 0 },
                            });
                            setMaintPreview(res);
                            setMaintAdminPass('');
                            flash('ok', '已生成清理预览，确认执行前需要输入管理员密码');
                          } catch (err: any) {
                            flash('danger', err.message);
                          }
                        }}
                      >
                        预览可清理快照
                      </button>
                      <button className="btn danger sm" onClick={() => detachRepo(r)}>移除绑定</button>
                      <span className="mono-id">编号：{r.id}</span>
                    </div>
                    {kitTargetRepo?.id === r.id && (
                      <form onSubmit={handleExportKit} className="inset-card">
                        <h3>导出「{r.name}」的恢复包</h3>
                        <p className="hint">恢复包里只有连接信息和索引，不含备份文件本身。请设置独立口令，并和恢复包分开保存。</p>
                        <fieldset disabled={kitBusy}>
                          <div className="grid-2">
                            <label>
                              管理员登录密码
                              <input type="password" value={kitAdminPass} onChange={(e) => setKitAdminPass(e.target.value)} required />
                            </label>
                            <label>
                              恢复包加密口令（至少 8 位）
                              <input type="password" value={kitPassphrase} onChange={(e) => setKitPassphrase(e.target.value)} required minLength={8} />
                            </label>
                          </div>
                          <div className="row">
                            <button className="btn" type="submit">{kitBusy ? '生成中…' : '生成恢复包'}</button>
                            <button className="btn secondary" type="button" onClick={() => setKitTargetRepo(null)}>取消</button>
                          </div>
                        </fieldset>
                      </form>
                    )}
                  </details>
                  {selectedRepoId === r.id && (
                    <div className="inset">
                      <div className="space-between section-head">
                        <strong>快照列表</strong>
                        <button className="btn secondary sm" disabled={snapshotBusy} onClick={() => loadRepoSnapshots(r.id, true)}>重新读取仓库</button>
                      </div>
                      {snapshotBusy ? <p role="status" className="muted mb-0">正在读取快照…</p> : snapshots.length === 0 ? <p className="muted mb-0">还没有快照</p> : (
                        <div className="table-wrap">
                          <table>
                            <thead><tr><th>快照编号</th><th>备份时间</th><th>完整性</th><th>状态</th></tr></thead>
                            <tbody>
                              {snapshots.map((s) => (
                                <tr key={s.id}>
                                  <td><code>{s.locator}</code></td>
                                  <td>{fmtTime(s.capturedAt)}</td>
                                  <td><span className={`badge ${s.complete ? 'ok' : 'danger'}`}>{s.complete ? '完整' : '不完整'}</span></td>
                                  <td><StateBadge state={s.state} /></td>
                                </tr>
                              ))}
                            </tbody>
                          </table>
                        </div>
                      )}
                    </div>
                  )}
                </section>
              ))}

              {kitResult && (
                <div className="banner ok mt-12">
                  <strong>恢复包已准备好</strong>（有效期至 {fmtTime(kitResult.expiresAt)}，只能下载一次）：{' '}
                  <a href={kitResult.downloadUrl}>下载恢复包 (.duobei-kit.enc)</a>
                </div>
              )}

              {maintPreview && (
                <form onSubmit={handleExecuteMaintenance} className="inset-card danger-box">
                  <div className="space-between">
                    <strong>清理预览 <span className="mono-id">({maintPreview.planId} · 校验码 {maintPreview.digest.slice(0, 12)})</span></strong>
                    <button className="btn secondary sm" type="button" onClick={() => { setMaintPreview(null); setMaintAdminPass(''); }}>取消</button>
                  </div>
                  <p className="hint">
                    预计删除 <strong>{maintPreview.payload.willForget.length}</strong> 份快照，保留 <strong>{maintPreview.payload.protected.length}</strong> 份受保护快照（外部导入、还在周期内或异地尚未校验的不会被删）。
                  </p>
                  <fieldset disabled={maintBusy} className="row">
                    <input
                      type="password"
                      className="compact w-280"
                      placeholder="请输入管理员密码确认清理"
                      value={maintAdminPass}
                      onChange={(e) => setMaintAdminPass(e.target.value)}
                      required
                    />
                    <button className="btn danger" type="submit">{maintBusy ? '清理中…' : '验证密码并清理'}</button>
                  </fieldset>
                </form>
              )}
            </div>

            <details className="card">
              <summary>远程存储地址（{endpoints.length}）</summary>
              <form onSubmit={handleCreateEndpoint} className="row mb-12">
                <input className="compact w-180" placeholder="起个名字" value={epName} onChange={(e) => setEpName(e.target.value)} required />
                <select className="compact w-220" value={epKind} onChange={(e) => setEpKind(e.target.value as any)}>
                  <option value="rest_server">rest-server（备份机）</option>
                  <option value="s3">S3 / Cloudflare R2</option>
                  <option value="rclone">Rclone（OneDrive 等）</option>
                  <option value="webdav">WebDAV / OpenList</option>
                </select>
                <input className="compact w-320" placeholder="地址，如 https://backup.example.com:8443" value={epUrl} onChange={(e) => setEpUrl(e.target.value)} required />
                <button className="btn secondary" type="submit">添加地址</button>
              </form>
              {endpoints.length === 0 ? (
                <div className="empty-state">还没有添加远程存储地址。</div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr><th>名称</th><th>类型</th><th>地址</th><th>连接状态</th><th>操作</th></tr>
                    </thead>
                    <tbody>
                      {endpoints.map((ep) => (
                        <tr key={ep.id}>
                          <td><strong>{ep.name || ep.id}</strong><div className="mono-id">{ep.id}</div></td>
                          <td><span className="badge">{endpointKindLabel(ep.kind)}</span></td>
                          <td><code>{ep.config?.url || ep.config?.type || '—'}</code></td>
                          <td>
                            {ep.probe ? (
                              <div>
                                <span className={`badge ${ep.probe.reachable ? 'ok' : 'danger'}`}>
                                  {ep.probe.reachable ? '已连通' : '未连通'} · 建议{recommendedModeLabel(ep.probe.recommendedMode)}
                                </span>
                                <div className="muted small mt-8">{probeDiagnosisLabel(ep.probe.hopDiagnosis)}（{ep.probe.latencyMs} ms）</div>
                              </div>
                            ) : (
                              <span className="muted">还没测过</span>
                            )}
                          </td>
                          <td><button className="btn secondary sm" onClick={() => handleProbeEndpoint(ep.id)}>测试连接</button></td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </details>
          </>
        )}

        {(tab === 'flows' || draft) && (
          <div hidden={tab !== 'flows'}>
            <FlowDualEditor
              key={draft === 'new' ? 'new' : draft?.id || 'list'}
              draft={draft}
              initialRepoId={initialRepoId}
              nodes={nodes}
              repos={repos}
              flows={flows}
              ready={ready}
              blocked={!!blocked}
              running={busy}
              onNew={() => newFlow()}
              onEdit={setDraft}
              onSaved={refresh}
              onTriggerRun={handleTriggerRun}
              onFlash={flash}
            />
          </div>
        )}

        {tab === 'hooks' && (
          <div className="grid-2">
            <div className="card">
              <h2>添加自定义脚本</h2>
              <p className="hint">脚本内容会加密保存。是否允许运行由对应设备自己的配置决定，面板里不能远程打开这个开关。</p>
              <form onSubmit={handleCreateHook}>
                <label>脚本名称</label>
                <input value={hookName} onChange={(e) => setHookName(e.target.value)} required />
                <label>在哪个设备上运行</label>
                <select value={hookNodeId} onChange={(e) => setHookNodeId(e.target.value)} required>
                  <option value="">请选择设备</option>
                  {nodes.map((n) => (
                    <option key={n.id} value={n.id}>
                      {n.name}（{n.capabilities?.scriptsEnabled ? '已允许脚本' : '默认关闭'}）
                    </option>
                  ))}
                </select>
                <label>什么时候运行</label>
                <select value={hookPhase} onChange={(e) => setHookPhase(e.target.value as any)}>
                  <option value="pre">备份前（失败则停止备份）</option>
                  <option value="post_success">备份成功后（失败不影响已有快照）</option>
                  <option value="finally">结束后（不管成功失败都执行）</option>
                </select>
                <label>脚本内容</label>
                <textarea value={hookBody} onChange={(e) => setHookBody(e.target.value)} required />
                <button className="btn" type="submit">加密保存</button>
              </form>
            </div>
            <div className="card">
              <h2>已保存的脚本</h2>
              {hooksList.length === 0 ? (
                <div className="empty-state">还没有自定义脚本。</div>
              ) : (
                hooksList.map((h) => (
                  <div key={h.id} className="node-card">
                    <div className="space-between">
                      <div>
                        <div className="row">
                          <strong>{h.name}</strong>
                          <span className="badge">第 {h.activeRev} 版</span>
                          <span className="badge">{hookPhaseLabel(h.phase)}</span>
                        </div>
                        <div className="muted small mt-8">设备：<code>{h.nodeId}</code> · 校验码：<code>{h.digest.slice(0, 12)}</code></div>
                      </div>
                      <button className="btn secondary sm" onClick={() => handleRunHook(h.id)}>试运行</button>
                    </div>
                  </div>
                ))
              )}
            </div>
          </div>
        )}

        {tab === 'runs' && (
          <div className="card">
            <div className="space-between section-head">
              <div>
                <h2>运行记录</h2>
                <p className="page-subtitle">每次备份的日志和结果都在这里，密码和密钥会自动隐藏。</p>
              </div>
              <button className="btn secondary" onClick={refresh}>刷新</button>
            </div>
            {runId && (
              <section className="inset mb-12">
                <div className="space-between">
                  <div className="row">
                    <strong>{runDetail?.flowName || '运行日志'}</strong>
                    <span className="mono-id">{runId}</span>
                    {runDetail && <StateBadge state={runDetail.run.state} />}
                  </div>
                  <div className="row">
                    <button className="btn secondary sm" onClick={refresh}>刷新日志</button>
                    <button className="btn secondary sm" onClick={() => setRunId('')}>关闭</button>
                  </div>
                </div>
                <div className="log-box mt-12">
                  {runError || (!runDetail ? '正在读取日志…' : !runDetail.logs?.length ? '暂无日志' : runDetail.logs.map((l: any) => `[#${l.seq}][${l.level}] ${l.message}`).join('\n'))}
                </div>
              </section>
            )}
            {runReplay && (
              <div className="inset-card mb-12">
                <div className="space-between">
                  <h3 className="mb-0">
                    当时的配置（第 {runReplay.pinnedFlowRev} 版，只读）
                    {runReplay.configDrifted ? ` · 现在已更新到第 ${runReplay.currentActiveRev} 版` : ''}
                  </h3>
                  <button className="btn secondary sm" onClick={() => setRunReplay(null)}>关闭</button>
                </div>
                <p className="hint">只用来回看当时实际跑了什么，不会重新执行。校验码：<code>{String(runReplay.digest || '').slice(0, 16)}</code> · 共 {runReplay.historicalSteps?.length || 0} 步</p>
                <pre className="json-box">
                  {JSON.stringify({ steps: runReplay.historicalSteps, attempts: runReplay.attempts }, null, 2)}
                </pre>
              </div>
            )}
            {ready && !runs.length ? (
              <div className="empty-state">还没有运行记录。发布任务后可以手动跑一次，或者开启自动定时。</div>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead><tr><th>任务 / 版本</th><th>状态</th><th>开始时间</th><th>记录编号</th><th>操作</th></tr></thead>
                  <tbody>
                    {runs.map((rn) => (
                      <tr key={rn.id}>
                        <td>
                          <strong>{rn.flowName}</strong>{' '}
                          <span className="badge">第 {rn.flowRev} 版</span>{' '}
                          {rn.triggerKey.startsWith('schedule:') && <span className="badge ok">自动定时</span>}
                        </td>
                        <td><StateBadge state={rn.state} /></td>
                        <td>{fmtTime(rn.startedAt)}</td>
                        <td><span className="mono-id">{rn.id}</span></td>
                        <td>
                          <div className="row">
                            <button className="btn secondary sm" onClick={() => openRunDetail(rn.id)}>查看日志</button>
                            <button className="btn secondary sm" onClick={async () => {
                              try {
                                const rp = await apiFetch<any>(`/runs/${rn.id}/replay`);
                                setRunId('');
                                setRunReplay(rp);
                              } catch (e: any) { flash('danger', e.message); }
                            }}>当时配置</button>
                          </div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </div>
        )}

        {tab === 'restore' && (
          <>
            <div className="card">
              <h2>恢复数据</h2>
              <p className="hint">选好仓库和版本后，可以只下载里面的单个文件，也可以把整份快照恢复到一个空目录。</p>
              <form onSubmit={handleStartRestore}>
                <label>从哪个仓库恢复</label>
                <select value={restoreRepoId} onChange={(e) => handleSelectRestoreRepo(e.target.value)} required>
                  <option value="">请选择仓库</option>
                  {repos.map((r) => <option key={r.id} value={r.id}>{r.name}</option>)}
                </select>
                <label>选择要恢复的版本</label>
                <select
                  value={restoreReplicaId}
                  onChange={(e) => {
                    const sel = restoreSnaps.find((x) => x.id === e.target.value);
                    setRestoreReplicaId(e.target.value);
                    setRestoreSnapId(sel?.locator || '');
                  }}
                  required
                >
                  <option value="">请选择快照</option>
                  {restoreSnaps.map((s) => (
                    <option key={s.id} value={s.id}>
                      {fmtTime(s.capturedAt)} · {s.locator.slice(0, 10)} · {formatLabel(s.format)}{provenanceLabel(s.provenance) ? `（${provenanceLabel(s.provenance)}）` : ''}
                    </option>
                  ))}
                </select>
                <div className="row mb-12">
                  <button
                    className="btn secondary"
                    type="button"
                    disabled={!restoreReplicaId}
                    onClick={() => loadReplicaTree(restoreReplicaId, '/', 0)}
                  >
                    浏览里面的文件
                  </button>
                </div>
                <label>恢复到哪个空目录</label>
                <input value={restoreTargetDir} onChange={(e) => setRestoreTargetDir(e.target.value)} required placeholder="/var/lib/duobei/restores/site-v1" />
                <button className="btn" type="submit">开始恢复</button>
              </form>
              {restoreJob && (
                <div className="inset-card">
                  <div className="row">
                    <span>恢复状态：</span>
                    <StateBadge state={restoreJob.state} />
                    <span className="mono-id">作业编号：{restoreJob.id}</span>
                  </div>
                  {restoreJob.error && <div className="banner danger mt-8 mb-0">{restoreJob.error.message}</div>}
                </div>
              )}
            </div>

            {treeEntries.length > 0 && (
              <div className="card">
                <div className="space-between section-head">
                  <h3>快照里的文件：<code>{treeSubPath}</code></h3>
                  <div className="row">
                    {treeSubPath !== '/' && (
                      <>
                        <button className="btn secondary sm" onClick={() => loadReplicaTree(restoreReplicaId, parentDir(treeSubPath), 0)}>返回上一级</button>
                        <button className="btn secondary sm" onClick={() => loadReplicaTree(restoreReplicaId, '/', 0)}>回到根目录</button>
                      </>
                    )}
                    {treeNextCursor > 0 && (
                      <button className="btn secondary sm" onClick={() => loadReplicaTree(restoreReplicaId, treeSubPath, treeNextCursor)}>下一页</button>
                    )}
                  </div>
                </div>
                <div className="table-wrap">
                  <table>
                    <thead><tr><th>类型</th><th>路径</th><th>大小</th><th>操作</th></tr></thead>
                    <tbody>
                      {treeEntries.map((en) => (
                        <tr key={en.path}>
                          <td><span className="badge">{en.type === 'file' ? '文件' : '目录'}</span></td>
                          <td><code>{en.path}</code></td>
                          <td>{en.type === 'file' ? fmtBytes(en.size) : '—'}</td>
                          <td>
                            {en.type === 'file' ? (
                              <button className="btn secondary sm" onClick={() => downloadSingleFile(restoreReplicaId, en.path)}>下载</button>
                            ) : (
                              <button className="btn secondary sm" onClick={() => loadReplicaTree(restoreReplicaId, en.path, 0)}>打开</button>
                            )}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              </div>
            )}
          </>
        )}

        {tab === 'engines' && (
          <>
            <div className="page-title">
              <h2>高级功能</h2>
              <p className="page-subtitle">这里汇总了扩展备份引擎、文件同步、SSH 采集和跨平台支持情况；日常本机备份一般用不到。</p>
            </div>

            <div className="card">
              <h3>增量归档链</h3>
              {duplicityProbe && (
                <div className={`banner ${duplicityProbe.available ? 'ok' : 'warn'}`}>
                  <strong>增量工具状态：</strong>{duplicityProbe.note}{duplicityProbe.version ? `（${duplicityProbe.version}）` : ''}
                </div>
              )}
              {archiveChains.length === 0 ? (
                <div className="empty-state">还没有增量归档链。支持定期全量备份、限制增量次数，以及缺卷影响范围检查。</div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead><tr><th>名称</th><th>方式 / 格式</th><th>全量周期 / 增量上限</th><th>当前增量</th><th>状态</th></tr></thead>
                    <tbody>
                      {archiveChains.map((c) => (
                        <tr key={c.id}>
                          <td><strong>{c.name}</strong><div className="mono-id">{c.id}</div></td>
                          <td>{formatLabel(c.engine)} / <code>{c.format}</code></td>
                          <td>{c.fullIntervalDays} 天 / {c.maxIncrementals} 次</td>
                          <td>{c.incrementCount} 次</td>
                          <td><StateBadge state={c.state} /></td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>

            <div className="card">
              <h3>数据库备份模板</h3>
              <div className="table-wrap">
                <table>
                  <thead><tr><th>数据库</th><th>支持版本</th><th>导出工具</th><th>验证工具</th><th>一致性参数</th></tr></thead>
                  <tbody>
                    {dbCompat.map((t) => (
                      <tr key={t.engine}>
                        <td><strong>{t.engine}</strong></td>
                        <td>{(t.supportedVersions || []).join('、')}</td>
                        <td><code>{t.exportBinary}</code></td>
                        <td><code>{t.importBinary}</code></td>
                        <td><code>{(t.consistentFlags || []).join(' ')}</code></td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </div>

            <div className="card">
              <h3>文件直接同步（Rclone / Rsync）</h3>
              <p className="hint">默认只复制不删除文件。镜像模式执行前必须先预览删除清单，而且不能指向已登记的备份仓库。</p>
              {syncJobs.length === 0 ? (
                <div className="empty-state">还没有文件同步任务。</div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead><tr><th>名称</th><th>工具 / 模式</th><th>源目录 → 目标目录</th><th>状态</th><th>操作</th></tr></thead>
                    <tbody>
                      {syncJobs.map((j) => (
                        <tr key={j.id}>
                          <td><strong>{j.name}</strong> {j.cryptEnabled && <span className="badge">加密</span>}</td>
                          <td><code>{j.engine}</code> · <span className="badge">{syncModeLabel(j.mode)}</span></td>
                          <td><code>{j.sourcePath}</code> → <code>{j.targetPath}</code></td>
                          <td><StateBadge state={j.state} /></td>
                          <td>
                            <button className="btn secondary sm" onClick={async () => {
                              try {
                                const pv = await apiFetch<any>(`/sync-jobs/${j.id}/preview`, { method: 'POST' });
                                setSyncPreview({ jobId: j.id, ...pv });
                              } catch (e: any) { flash('danger', e.message); }
                            }}>预览差异</button>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
              {syncPreview && (
                <div className="inset-card space-between">
                  <div>
                    <strong>差异预览</strong>
                    <div className="muted small mt-8">
                      新增 {syncPreview.toCopy?.length || 0} 项 · 更新 {syncPreview.toUpdate?.length || 0} 项 · 删除 {syncPreview.toDelete?.length || 0} 项 · 校验码 <code>{String(syncPreview.digest || '').slice(0, 14)}</code>
                    </div>
                  </div>
                  <div className="row">
                    <button className="btn secondary sm" onClick={() => setSyncPreview(null)}>取消</button>
                    <button className="btn sm" onClick={async () => {
                      try {
                        await apiFetch(`/sync-jobs/${syncPreview.jobId}/execute`, { method: 'POST', body: { confirmedDigest: syncPreview.digest } });
                        setSyncPreview(null);
                        refresh();
                        flash('ok', '同步已按预览执行完成');
                      } catch (e: any) { flash('danger', e.message); }
                    }}>按预览执行</button>
                  </div>
                </div>
              )}
            </div>

            <div className="grid-2">
              <div className="card">
                <h3>无 Agent SSH 采集</h3>
                <p className="hint">固定主机公钥指纹与允许的目录，只做只读打包；对方主机指纹一旦变化就会自动暂停。</p>
                {sshSources.length === 0 ? (
                  <div className="empty-state">还没有 SSH 采集源。</div>
                ) : (
                  <div className="table-wrap">
                    <table>
                      <thead><tr><th>名称</th><th>主机</th><th>指纹</th><th>状态</th></tr></thead>
                      <tbody>
                        {sshSources.map((s) => (
                          <tr key={s.id}>
                            <td><strong>{s.name}</strong></td>
                            <td><code>{s.username}@{s.host}:{s.port}</code></td>
                            <td><code>{String(s.hostKeyFingerprint || '').slice(0, 18)}…</code></td>
                            <td><StateBadge state={s.status} /></td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                )}
              </div>

              <div className="card">
                <h3>可分享的流程模板</h3>
                <p className="hint">保存模板时会自动去掉所有密码和密钥，方便以后直接复用备份结构。</p>
                {flowTemplates.length === 0 ? (
                  <div className="empty-state">还没有保存过模板。</div>
                ) : (
                  <ul className="simple-list">
                    {flowTemplates.map((t) => (
                      <li key={t.id}><strong>{t.name}</strong> — {t.description || '无说明'}</li>
                    ))}
                  </ul>
                )}
              </div>
            </div>

            <div className="card">
              <h3>跨平台支持情况</h3>
              <div className="table-wrap">
                <table>
                  <thead><tr><th>系统</th><th>后台服务</th><th>长路径 / 中文</th><th>休眠唤醒处理</th><th>暂不支持 / 注意事项</th></tr></thead>
                  <tbody>
                    {platformMatrix.map((p) => (
                      <tr key={p.os}>
                        <td><strong>{p.displayName}</strong> <span className="mono-id">({p.os})</span></td>
                        <td>{serviceManagerLabel(p.serviceManager)}</td>
                        <td>{p.longPathsSupported && p.unicodeCjkSafe ? '支持' : '受限'}</td>
                        <td>{p.sleepWakeAware ? '先核对状态，不沿用旧锁' : '—'}</td>
                        <td className="muted small">{(p.unsupportedItems || []).map(unsupportedItemLabel).join('；')}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>

              <h3 className="mt-12">加密中继路由</h3>
              <p className="hint">默认优先设备直连；只有直连不通且你明确打开时，才会临时加密转发，中继机不会保存任何备份副本。</p>
              {relayRoutes.length === 0 ? (
                <div className="empty-state">还没有配置中继路由。</div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead><tr><th>路由名称</th><th>源 → 目标</th><th>启用策略</th><th>已用 / 配额</th><th>状态</th></tr></thead>
                    <tbody>
                      {relayRoutes.map((rt) => (
                        <tr key={rt.id}>
                          <td><strong>{rt.name}</strong></td>
                          <td><code>{rt.sourceNodeId}</code> → <code>{rt.targetNodeId}</code>（{rt.targetAddr}）</td>
                          <td>{rt.onlyOnDirectFailure ? '仅直连失败时启用' : '按策略启用'}</td>
                          <td>{fmtBytes(rt.usedBytes)} / {fmtBytes(rt.quotaBytes)}</td>
                          <td><span className={`badge ${rt.enabled ? 'ok' : 'warn'}`}>{rt.enabled ? '已开启' : '未开启'}</span></td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          </>
        )}

        {tab === 'settings' && (
          <>
            <div className="card">
              <h2>密钥库</h2>
              <p className="hint">
                当前方式：<strong>{vaultModeLabel(sys?.vault.mode)}</strong> · 密钥编号：<code>{sys?.vault.keyId || '—'}</code> · 版本：v{sys?.vault.activeKeyVersion}
              </p>
              <div className="row mb-12">
                <button className="btn secondary" onClick={async () => {
                  try {
                    await apiFetch('/vault/lock', { method: 'POST' });
                    await loadSystem();
                    flash('warn', '密钥库已锁定');
                  } catch (e: any) { flash('danger', e.message); }
                }}>立刻锁定</button>
                <button className="btn" onClick={async () => {
                  try {
                    await apiFetch('/vault/rotate', { method: 'POST', body: { passphrase: switchPass } });
                    await loadSystem();
                    flash('ok', '主密钥已更换');
                  } catch (e: any) { flash('danger', e.message); }
                }}>更换主密钥</button>
                <button className="btn secondary" onClick={async () => {
                  try {
                    const res = await apiFetch('/self-backups', { method: 'POST' });
                    refresh();
                    flash('ok', `面板数据已备份：${res.id}（校验码 ${res.sha256.slice(0, 12)}）`);
                  } catch (e: any) { flash('danger', e.message); }
                }}>备份面板数据</button>
              </div>
              {selfBackups.length > 0 && (
                <p className="hint">
                  最近一次面板备份：<code>{selfBackups[0].id}</code>（{fmtBytes(selfBackups[0].bytes)}，结构 v{selfBackups[0].schemaVersion}，{fmtTime(selfBackups[0].createdAt)}）
                </p>
              )}
              <div className="row">
                <input
                  type="password"
                  className="compact w-320"
                  placeholder={sys?.vault.mode === 'auto' ? '切换到手动解锁时需填新口令（至少 8 位）' : '可选填当前口令'}
                  value={switchPass}
                  onChange={(e) => setSwitchPass(e.target.value)}
                />
                <button className="btn secondary" onClick={async () => {
                  try {
                    const target = sys?.vault.mode === 'auto' ? 'manual' : 'auto';
                    await apiFetch('/vault/mode', { method: 'POST', body: { mode: target, passphrase: switchPass } });
                    setSwitchPass('');
                    await loadSystem();
                    flash('ok', `已切换为「${vaultModeLabel(target)}」`);
                  } catch (e: any) { flash('danger', e.message); }
                }}>改为{sys?.vault.mode === 'auto' ? '手动口令解锁' : '自动解锁'}</button>
              </div>
            </div>

            <div className="card">
              <h2>失败通知</h2>
              <p className="hint">备份失败时会往这些 Webhook 地址发提醒。</p>
              <form className="row" onSubmit={async (e) => {
                e.preventDefault();
                try {
                  await apiFetch('/notifications', { method: 'POST', body: { name: webhookName, targetUrl: webhookUrl } });
                  setWebhookUrl('');
                  refresh();
                  flash('ok', '已添加通知地址');
                } catch (err: any) { flash('danger', err.message); }
              }}>
                <input className="compact w-180" value={webhookName} onChange={(e) => setWebhookName(e.target.value)} placeholder="名称" required />
                <input className="compact w-360" value={webhookUrl} onChange={(e) => setWebhookUrl(e.target.value)} placeholder="https://hooks.example.com/duobei" required />
                <button className="btn secondary" type="submit">添加通知</button>
                <button className="btn secondary" type="button" onClick={async () => {
                  try {
                    await apiFetch('/notifications/tests', { method: 'POST' });
                    flash('ok', '已发出测试通知');
                  } catch (err: any) { flash('danger', err.message); }
                }}>发一条测试</button>
              </form>
              {notifications.length === 0 ? (
                <div className="empty-state mt-12">还没设置通知地址。</div>
              ) : (
                <ul className="simple-list">
                  {notifications.map((n) => (
                    <li key={n.id}><strong>{n.name}</strong> → <code>{n.targetUrl}</code></li>
                  ))}
                </ul>
              )}
            </div>

            <div className="card">
              <h2>巡检与自动清理</h2>
              <p className="hint">自动清理默认关闭，需要按仓库单独开启。</p>
              <div className="grid-3">
                <div className="stat">
                  <div className="label">接收端（防掉盘保护）</div>
                  <div className="value">{receivers.length}</div>
                  <div className="label">挂载正常：{receivers.filter((x) => x.lastMountOk).length} / {receivers.length}</div>
                </div>
                <div className="stat">
                  <div className="label">仓库巡检</div>
                  <div className="value">{patrols.length}</div>
                  <div className="label">状态正常：{patrols.filter((x) => x.lastState === 'healthy').length}</div>
                </div>
                <div className="stat">
                  <div className="label">自动清理策略</div>
                  <div className="value">{cleanupPolicies.length}</div>
                  <div className="label">已开启：{cleanupPolicies.filter((x) => x.enabled).length}</div>
                </div>
              </div>
            </div>

            <div className="card">
              <h2>操作记录</h2>
              {audit.length === 0 ? (
                <div className="empty-state">暂无操作记录。</div>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead><tr><th>序号</th><th>操作人</th><th>操作</th><th>对象</th><th>结果</th><th>时间</th></tr></thead>
                    <tbody>
                      {audit.map((a) => (
                        <tr key={a.seq}>
                          <td>#{a.seq}</td>
                          <td><code>{a.actor}</code></td>
                          <td>{a.action}</td>
                          <td><code>{a.resource}</code></td>
                          <td><span className={`badge ${a.decision.startsWith('allow') ? 'ok' : 'danger'}`}>{auditDecisionLabel(a.decision)}</span></td>
                          <td>{fmtTime(a.at)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          </>
        )}
      </main>
    </div>
  );
}
