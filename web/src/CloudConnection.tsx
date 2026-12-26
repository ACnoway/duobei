import { FormEvent, useState } from 'react';
import { apiFetch } from './api';

export interface Locations {
  localRoots: string[];
  rcloneRoots: string[];
  managedRoots?: string[];
  rcloneAvailable: boolean;
  rcloneInstallable: boolean;
}

export default function CloudConnection({ locations, updating, busy, setBusy, onDone, onCancel }: {
  locations: Locations; updating?: string; busy: boolean; setBusy: (busy: boolean) => void;
  onDone: (locations: Locations, root?: string) => void; onCancel?: () => void;
}) {
  const [provider, setProvider] = useState('jianguoyun');
  const [error, setError] = useState('');
  const dav = provider === 'jianguoyun';
  const r2 = provider === 'r2';
  const installing = !locations.rcloneAvailable;

  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (busy) return;
    const data = new FormData(e.currentTarget);
    const field = (key: string) => String(data.get(key) ?? '').trim();
    const name = field('name'), folder = field('folder');
    setError(''); setBusy(true);
    try {
      const result = installing
        ? await apiFetch<Locations>('/rclone/install', { method: 'POST' })
        : await apiFetch<Locations>('/rclone/connections', {
          method: updating ? 'PUT' : 'POST',
          body: { name, folder, provider, region: field('region'), user: field('user'), secret: data.get('secret') },
        });
      const root = `${name}:${folder}`;
      if (!result.rcloneAvailable || (!installing && !result.managedRoots?.includes(root))) {
        throw new Error('未能确认结果，请重新打开「添加仓库」查看。');
      }
      onDone(result, installing ? undefined : root);
    } catch (err) { setError((err as Error).message); }
    finally { setBusy(false); }
  }

  return <form className="cloud-setup inset" onSubmit={submit} onChange={() => setError('')} autoComplete="off">
    <div className="space-between">
      <h3>{installing ? '本机还没有 Rclone' : updating ? '更新网盘凭据' : '连接网盘'}</h3>
      {onCancel && <button type="button" className="text-btn" onClick={onCancel}>返回仓库</button>}
    </div>
    {installing ? <p className="hint">{locations.rcloneInstallable
      ? '从 Rclone 官网下载并校验，安装在面板数据目录。无需管理员权限或挂载配置，安装后即可连接网盘。'
      : '当前环境不支持面板安装。请在面板所在设备安装 Rclone，再重新打开此窗口。'}</p> : <>
      <p className="hint">{updating ? '选择原服务，填写同一账号的新凭据。连接名和目录不能更改。' : '无需挂载配置文件。先验证能否列出目录，成功后加密保存凭据，不会创建仓库。'}</p>
      <label>网盘服务<select value={provider} onChange={e => setProvider(e.target.value)}>
        <option value="jianguoyun">坚果云 · WebDAV</option>
        <option value="r2">Cloudflare R2</option>
        <option value="aws">Amazon S3</option>
      </select></label>
      <label>连接名<input name="name" required pattern="[a-z][a-z0-9]{1,23}" title="2–24 位小写字母或数字，以字母开头" placeholder="例如 home，2–24 位小写字母或数字，字母开头" defaultValue={updating?.split(':')[0]} readOnly={!!updating} /></label>
      <div key={provider}>
        <label>{dav ? '已建好的网盘目录' : '存储桶或桶内目录'}<input name="folder" required placeholder={dav ? '例如 备份，不加开头的 /' : '例如 my-bucket/backups'} defaultValue={updating?.split(':')[1]} readOnly={!!updating} /></label>
        {dav ? <p className="hint">在坚果云网页版「账户信息 → 安全选项」添加应用，生成应用密码。请勿填写登录密码。</p> : <>
          <label>{r2 ? 'Cloudflare 账户 ID' : '存储桶所在区域'}<input name="region" required pattern={r2 ? '[a-f0-9]{32}' : undefined} placeholder={r2 ? '32 位小写十六进制字符' : '例如 ap-southeast-1'} /></label>
          <p className="hint">使用仅限此桶的访问密钥，需能列出和读取对象。新建或备份还需要写入及删除锁文件的权限。</p>
        </>}
        <label>{dav ? '坚果云账号' : 'Access Key ID'}<input name="user" required maxLength={1024} placeholder={dav ? '登录邮箱' : '访问密钥 ID'} spellCheck={false} /></label>
        <label>{dav ? '应用密码' : 'Secret Access Key'}<input name="secret" type="password" required maxLength={512} autoComplete="new-password" /></label>
      </div>
    </>}
    {error && <div role="alert" className="banner warn">{error}</div>}
    {(!installing || locations.rcloneInstallable) && <button className="btn block" type="submit" disabled={busy}>
      {installing ? busy ? '下载并校验中…' : '一键安装 Rclone' : busy ? '正在验证目录权限…' : updating ? '验证并更新' : '验证并保存连接'}
    </button>}
  </form>;
}
