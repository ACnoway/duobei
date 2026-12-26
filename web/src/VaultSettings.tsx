import { FormEvent, useEffect, useRef, useState } from 'react';
import { apiFetch, VaultStatus } from './api';
import { fmtBytes, fmtTime, vaultModeLabel } from './ui';

type Action = 'lock' | 'rotate' | 'mode';
export type PanelBackup = { id: string; bytes: number; schemaVersion: number; createdAt: number; sha256: string };

export default function VaultSettings({ vault, latest, onVault, onRefresh }: {
  vault: VaultStatus; latest?: PanelBackup; onVault: (next: VaultStatus) => void; onRefresh: () => void;
}) {
  const [action, setAction] = useState<Action>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [uncertain, setUncertain] = useState(false);
  const check = useRef<AbortController>();
  useEffect(() => () => check.current?.abort(), []);
  const manual = vault.mode === 'manual';
  const nextMode = manual ? 'auto' : 'manual';
  const needPassword = action === 'mode' ? !manual : action === 'rotate' && manual;
  const labels = { lock: '立刻锁定', rotate: '更换主密钥', mode: `改为${manual ? '自动解锁' : '手动口令解锁'}` };

  function choose(next?: Action) {
    setError(''); setNotice(''); setAction(next);
  }

  async function backup() {
    if (busy) return;
    choose(); setBusy(true);
    try {
      const result = await apiFetch<PanelBackup>('/self-backups', { method: 'POST' });
      setNotice(`面板数据已备份：${result.id}（校验码 ${result.sha256.slice(0, 12)}）`);
      onRefresh();
    } catch (e) { setError((e as Error).message); }
    finally { setBusy(false); }
  }

  async function confirm(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!action || busy || uncertain || vault.locked) return;
    const data = new FormData(e.currentTarget);
    const passphrase = needPassword ? String(data.get('passphrase') ?? '') : '';
    if (needPassword && passphrase !== data.get('repeat')) { setError('两次输入的解锁口令不一致'); return; }
    setBusy(true); setError('');
    try {
      // The settings tab may have been open while another session changed the vault.
      check.current = new AbortController();
      const { signal } = check.current;
      const { vault: current } = await apiFetch<{ vault: VaultStatus }>('/system', { signal });
      if (signal.aborted) return;
      if (current.locked || current.mode !== vault.mode || current.keyId !== vault.keyId || current.activeKeyVersion !== vault.activeKeyVersion) {
        setAction(undefined); onVault(current);
        setError('密钥库状态已经改变，未提交操作。请核对当前状态。');
        return;
      }
      const body = action === 'lock' ? undefined : action === 'rotate' ? { passphrase } : { mode: nextMode, passphrase };
      const next = await apiFetch<VaultStatus>(`/vault/${action}`, { method: 'POST', body });
      if (typeof next.locked !== 'boolean' || !next.mode || !next.activeKeyVersion) throw new Error();
      setAction(undefined);
      onVault(next);
      setNotice(action === 'lock' ? '密钥库已锁定，请在页面顶部解锁。' : action === 'rotate'
        ? '主密钥已更换，请重新备份面板数据并保管对应的解锁资料。' : `已切换为${vaultModeLabel(next.mode)}。请重新备份面板数据。`);
      onRefresh();
    } catch {
      // A file transition can commit even when the final response fails.
      setAction(undefined); setUncertain(true);
      setError('无法确认操作结果。请先刷新页面核对锁定状态、解锁方式与密钥版本，检查密钥文件是否可写，不要重复提交。');
    } finally { setBusy(false); }
  }

  return <section className="card">
    <div className="space-between section-head">
      <h2>密钥库与面板备份</h2>
      <span className={`badge ${vault.locked ? 'warn' : 'ok'}`}>{vault.locked ? '已锁定' : '已解锁'} · {vaultModeLabel(vault.mode)}</span>
    </div>
    <p className="hint">密钥库保护仓库密码和网盘凭据。面板备份只保存管理数据，不含业务文件。恢复时还需要对应的密钥文件或手动解锁口令。</p>
    {latest && <p className="hint">最近一次面板备份：<code>{latest.id}</code>（{fmtBytes(latest.bytes)}，结构 v{latest.schemaVersion}，{fmtTime(latest.createdAt)}）</p>}
    {notice && <p className="banner ok" role="status">{notice}</p>}
    {error && !action && <p className="banner warn" role="alert">{error}</p>}
    <fieldset disabled={busy || uncertain}>
      <div className="row">
        <button className="btn" disabled={!!action} onClick={backup}>{busy && !action ? '备份中…' : '备份面板数据'}</button>
        <button className="btn secondary" disabled={vault.locked || !!action} onClick={() => choose('lock')}>立刻锁定</button>
      </div>
      {!action && <details className="mt-12">
        <summary>高级：解锁方式与主密钥</summary>
        <p className="hint">密钥编号：<code>{vault.keyId || '—'}</code> · 版本：v{vault.activeKeyVersion}。只读挂载的密钥不支持在线更换。</p>
        <div className="row">
          <button className="btn secondary" disabled={vault.locked} onClick={() => choose('mode')}>{labels.mode}</button>
          <button className="btn secondary" disabled={vault.locked} onClick={() => choose('rotate')}>更换主密钥</button>
        </div>
      </details>}
      {action && <form key={action} className="inset-card" onSubmit={confirm} onChange={() => setError('')}>
        <h3>{labels[action]}</h3>
        <p className="banner warn">{action === 'lock' ? '锁定后，依赖密钥的备份和恢复将无法启动。请确认你能重新解锁。'
          : action === 'rotate' ? '将更换保护已保存凭据的主密钥，不会修改仓库密码。请先保存旧面板备份和对应的解锁资料。'
          : manual ? '将把主密钥写入服务器的独立密钥文件，重启后不再要求输入口令。请限制文件访问权限。'
          : '确认后将移除当前自动解锁密钥文件。每次重启都需要手动解锁才能备份。请先单独保存旧密钥文件。'}</p>
        {needPassword && <>
          <p className="hint">请填写今后解锁时使用的口令，并单独保管。它不是管理员登录密码。</p>
          <label>新解锁口令（至少 8 位）<input type="password" name="passphrase" autoComplete="new-password" required minLength={8} /></label>
          <label>确认解锁口令<input type="password" name="repeat" autoComplete="new-password" required /></label>
        </>}
        {action !== 'lock' && <label className="agent-verify mt-12"><input required type="checkbox" />我已保存原有解锁资料，了解这次变更的影响</label>}
        {error && <p role="alert" className="banner warn">{error}</p>}
        <div className="row">
          <button type="button" className="btn secondary" onClick={() => choose()}>取消</button>
          <button type="submit" className="btn danger">{busy ? '提交中…' : `确认${labels[action]}`}</button>
        </div>
      </form>}
    </fieldset>
  </section>;
}
