import { FormEvent, useState } from 'react';
import { apiFetch } from './api';

type SetupResult = { user: { id: string; login: string }; csrfToken?: string };

export default function SetupForm({ onCreated }: { onCreated: (result: SetupResult) => void }) {
  const [manual, setManual] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [uncertain, setUncertain] = useState(false);

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (busy || uncertain) return;
    const form = event.currentTarget;
    const data = new FormData(form);
    const value = (key: string) => String(data.get(key) ?? '');
    if (value('password') !== value('repeat')) { setError('两次输入的登录密码不一致'); return; }
    if (manual && value('vault') !== value('vaultRepeat')) { setError('两次输入的解锁口令不一致'); return; }
    setBusy(true); setError('');
    try {
      const result = await apiFetch<SetupResult>('/setup', { method: 'POST', body: {
        setupToken: value('token').trim(), login: value('login').trim(), password: value('password'),
        vaultMode: manual ? 'manual' : 'auto', vaultPassphrase: manual ? value('vault') : '',
      } });
      form.reset();
      if (!result.user) { setUncertain(true); return; }
      onCreated(result);
    } catch (err) {
      const failure = err as Error & { status?: number };
      if (!failure.status || failure.status === 409 || failure.status >= 500) {
        form.reset(); setUncertain(true);
      } else { setError(failure.message); setBusy(false); }
    }
  }

  if (uncertain) return <div role="alert">
    <p>还不能确认初始化结果。请重新读取状态，若已创建账号，请直接登录。</p>
    <button className="btn block" onClick={() => window.location.reload()}>重新读取状态</button>
  </div>;
  return <form onSubmit={submit} className="setup-form" onChange={() => setError('')}>
    <fieldset disabled={busy}>
      <legend>1 · 验证你是这台服务器的管理员</legend>
      <label>一次性初始化口令<input name="token" type="password" required autoComplete="off" placeholder="粘贴 setup.token 文件中的内容" /></label>
      <details>
        <summary>在哪里找到 setup.token？</summary>
        <p>使用默认 Compose 模板时，在服务器上进入模板所在目录，运行：</p>
        <code>docker compose exec duobei cat /var/lib/duobei/server/setup.token</code>
        <p>直接运行程序时，打开服务端数据目录中的 setup.token。启动日志会显示文件路径。请勿把口令发给别人。</p>
      </details>
      <h3>2 · 创建登录账号</h3>
      <label>管理员账号<input name="login" defaultValue="admin" required autoComplete="username" /></label>
      <div className="setup-passwords">
        <label>登录密码（至少 8 位）<input name="password" type="password" required minLength={8} autoComplete="new-password" /></label>
        <label>确认登录密码<input name="repeat" type="password" required autoComplete="new-password" /></label>
      </div>
      <h3>3 · 保管备份凭据</h3>
      <label>重启后如何解锁密钥库<select value={manual ? 'manual' : 'auto'} onChange={e => setManual(e.target.value === 'manual')}>
        <option value="auto">自动解锁（推荐）</option>
        <option value="manual">每次重启后手动解锁</option>
      </select></label>
      {!manual ? <p className="hint">面板从独立密钥文件解锁。请单独备份 master.key，使用默认 Compose 时请保留 duobei_keys 卷。</p> : <>
        <p className="hint">解锁前定时任务不能运行。请单独保存解锁口令，登录密码不能替代它。</p>
        <div className="setup-passwords">
          <label>解锁口令（至少 8 位）<input name="vault" type="password" required minLength={8} autoComplete="new-password" /></label>
          <label>确认解锁口令<input name="vaultRepeat" type="password" required autoComplete="new-password" /></label>
        </div>
      </>}
      {error && <div className="banner danger" role="alert">{error}</div>}
      <button className="btn block" type="submit">{busy ? '正在创建账号…' : '开始使用'}</button>
    </fieldset>
  </form>;
}
