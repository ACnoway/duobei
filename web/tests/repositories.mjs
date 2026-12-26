import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath ? { executablePath } : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage();
  page.setDefaultTimeout(6000);
  const button = name => page.getByRole('button', { name, exact: true });
  const dialog = page.getByRole('dialog');
  const field = name => dialog.getByLabel(name, { exact: true });
  const cloud = dialog.getByRole('button', { name: /远端网盘/ });
  const errors = [], writes = [], repos = [];
  page.on('pageerror', err => errors.push(err.message));
  let roots = [], installed = false, reject = true, retry = true, releaseSlow;
  const slow = new Promise(resolve => { releaseSlow = resolve; });
  const browsed = [], localRoots = ['/mnt/a', '/mnt/b'], sourceRoots = ['/srv', '/data'];
  await page.route('**/api/v1/**', route => {
    const req = route.request();
    const path = new URL(req.url()).pathname.slice('/api/v1'.length);
    const reply = (json, status = 200) => route.fulfill({ json, status });
    if (path === '/system') return reply({ initialized: true, version: {}, vault: { locked: false } });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ status: 204 });
    if (path === '/nodes') return reply({ items: [
      { id: 'n', name: '本机', isLocal: true, capabilities: { allowedRepos: ['/old'] } },
      { id: 'remote', name: '独立设备', capabilities: { allowedRepos: ['/remote'] } },
    ] });
    const locations = () => ({ agentDir: '/state/agent', localRoots, sourceRoots, rcloneRoots: roots, rcloneAvailable: installed, rcloneInstallable: true, managedRoots: roots.filter(r => r.startsWith('home:')) });
    if (path === '/repository-locations') return reply(locations());
    if (path === '/rclone/install') {
      assert.equal(req.method(), 'POST'); assert.equal(req.headers()['x-csrf-token'], 'test');
      installed = true;
      return reply(locations());
    }
    if (path === '/rclone/connections') {
      const data = req.postDataJSON();
      assert.equal(req.headers()['x-csrf-token'], 'test');
      assert.equal(data.provider, 'webdav');
      assert.equal(data.region, '');
      assert.equal(data.endpoint, 'https://dav.example.com/remote.php/dav/');
      if (data.secret === 'reject') return reply({ message: '目录不可读' }, 422);
      assert.equal(req.method(), roots.length ? 'PUT' : 'POST');
      roots = [`${data.name}:${data.folder}`];
      return reply(locations());
    }
    if (path === '/repository-locations/browse') {
      const payload = req.postDataJSON();
      browsed.push({ payload, method: req.method(), csrf: req.headers()['x-csrf-token'] });
      const { kind, root, directory, query } = payload;
      if (kind === 'source') {
        if (directory === '网站') return reply({ items: [], sourcePath: `${root}/网站` });
        return reply({ items: ['网站'] });
      }
      if (kind === 'rclone') {
        if (root === 'drive:backups') return slow.then(() => reply({ items: ['过期目录'] }));
        return reply({ items: ['网站', '长目录'.repeat(50)] });
      }
      if (directory === 'sites') {
        if (retry) { retry = false; return reply({ message: '磁盘暂时不可用' }, 422); }
        return reply({ items: ['blog'], totalBytes: 4096, freeBytes: 0 });
      }
      if (directory === 'sites/blog') return reply({ items: [] });
      return reply({ items: query === 'none' ? [] : ['sites'], truncated: !query, totalBytes: 8192, freeBytes: 2048 });
    }
    if (req.method() === 'POST') {
      const { name, locator } = req.postDataJSON();
      writes.push([path, locator, req.headers()['x-csrf-token'], !!req.headers()['idempotency-key']]);
      if (reject) { reject = false; return reply({ message: '目标目录非空' }, 409); }
      const importing = path.endsWith('/imports');
      const repository = { name, locator, id: 'r' + repos.length, canWrite: !importing, origin: importing ? 'imported' : 'managed' };
      repos.unshift(repository);
      return reply(importing ? { repository, importedSnapshots: 3 } : repository, 201);
    }
    if (path === '/repositories') return reply({ items: repos });
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await button('添加仓库').click();
  await cloud.click();
  await button('一键安装 Rclone').click();
  await dialog.getByText(/还没有授权/).waitFor();
  assert.equal(await button('创建仓库').count(), 0);
  await page.setViewportSize({ width: 360, height: 740 });
  await dialog.getByLabel('网盘服务').selectOption('r2');
  await field('Secret Access Key').fill('discard');
  await dialog.getByLabel('网盘服务').selectOption('webdav');
  assert.equal(await field('密码或应用密码').inputValue(), '');
  await field('连接名').fill('home');
  await field('已建好的网盘目录').fill('备份');
  await field('WebDAV 接入点').fill('https://dav.example.com/remote.php/dav/');
  await field('WebDAV 用户名').fill('test@example.org');
  await field('密码或应用密码').fill('reject');
  await button('验证并保存连接').click();
  await dialog.getByText('目录不可读').waitFor();
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth));
  await field('密码或应用密码').fill('fixture-only');
  await button('验证并保存连接').click();
  assert.equal(await dialog.getByLabel('已授权网盘').inputValue(), 'home:备份');
  assert.equal(await field('仓库密码（至少 8 位）').inputValue(), '');
  await field('仓库名称').fill('草稿');
  await button('更新凭据').click();
  assert.equal(await field('密码或应用密码').inputValue(), '');
  await field('WebDAV 接入点').fill('https://dav.example.com/remote.php/dav/');
  await field('WebDAV 用户名').fill('test@example.org');
  await field('密码或应用密码').fill('changed-fixture');
  await button('验证并更新').click();
  await button('更新凭据').waitFor();
  assert.equal(await field('仓库名称').inputValue(), '草稿');
  await page.setViewportSize({ width: 1280, height: 800 });
  await dialog.getByRole('button', { name: /设备硬盘/ }).click();
  await field('仓库名称').fill('移动硬盘');
  assert.equal(await field('仓库完整路径').inputValue(), '/mnt/a/移动硬盘');
  await field('仓库完整路径').fill('/mnt/a/../outside');
  assert.ok(await button('创建仓库').isDisabled());
  await field('仓库完整路径').fill('/mnt/abc/site');
  assert.ok(await button('创建仓库').isDisabled());
  await dialog.getByText('添加其他硬盘或目录').click();
  await field('要授权的已有目录').fill('/mnt/abc');
  await dialog.getByText(/duobei allow .*--repo '\/mnt\/abc'/).waitFor();
  localRoots.push('/mnt/abc');
  await button('刷新目录').click();
  await dialog.getByText('已授权，可直接选择此目录。').waitFor();
  assert.equal(await field('仓库完整路径').inputValue(), '/mnt/abc/site');
  assert.ok(await button('创建仓库').isEnabled());
  await button('浏览目录').click();
  const disk = dialog.getByLabel('从这里开始浏览');
  assert.deepEqual(await disk.locator('option').allTextContents(), localRoots);
  assert.equal(await disk.inputValue(), '/mnt/abc');
  await disk.selectOption('/mnt/b');
  await dialog.getByText(/仅列出前 200/).waitFor();
  assert.match(await dialog.innerText(), /2.0 KB.*8.0 KB/);
  await field('搜索当前目录').fill('none');
  await button('搜索').click();
  await dialog.getByText('没有匹配的目录。').waitFor();
  await button('清空搜索').click();
  await button('进入 sites').click();
  await dialog.getByText(/磁盘暂时不可用/).waitFor();
  await button('重试').click();
  await dialog.getByText('0 B', { exact: true }).waitFor();
  await button('进入 blog').click();
  await dialog.getByText(/没有可列出的子目录/).waitFor();
  await button('↑ 上一级').click();
  await button('选择 blog').click();
  assert.equal(await field('仓库名称').inputValue(), '移动硬盘');
  assert.equal(await field('仓库完整路径').inputValue(), '/mnt/b/sites/blog');
  await dialog.getByText('/mnt/b/sites/blog', { exact: true }).waitFor();
  await field('仓库密码（至少 8 位）').fill('fixture-only');
  await button('浏览目录').click();
  await button('进入 sites').waitFor();
  await page.keyboard.press('Escape');
  await button('浏览目录').waitFor();
  assert.equal(await field('仓库完整路径').inputValue(), '/mnt/b/sites/blog');
  assert.equal(await field('仓库密码（至少 8 位）').inputValue(), 'fixture-only');
  await field('确认仓库密码').fill('different');
  await button('创建仓库').click();
  await dialog.getByText(/不一致/).waitFor();
  assert.equal(writes.length, 0);
  await field('确认仓库密码').fill('fixture-only');
  await button('创建仓库').click();
  await dialog.getByText('目标目录非空').waitFor();
  await button('导入已有仓库').click();
  assert.equal(await field('原仓库密码').inputValue(), '');
  await field('原仓库密码').fill('old');
  await button('只读导入').click();
  await page.getByText('移动硬盘', { exact: true }).waitFor();
  await page.getByText('只读', { exact: true }).waitFor();

  roots = ['drive:backups', 'other:bucket/backups'];
  await page.setViewportSize({ width: 360, height: 740 });
  await button('添加仓库').click();
  await cloud.click();
  const requested = page.waitForRequest(req => req.url().endsWith('/repository-locations/browse'));
  await button('浏览目录').click();
  await requested;
  await dialog.getByLabel('已授权网盘').selectOption(roots[1]);
  releaseSlow();
  await field('仓库名称').fill('异地');
  await field('网盘文件夹名').fill('sub/path');
  assert.ok(await button('创建仓库').isDisabled());
  await button('浏览目录').click();
  await dialog.getByText('此位置暂未提供容量信息').waitFor();
  assert.equal(await dialog.getByText('过期目录').count(), 0);
  assert.equal(await dialog.getByRole('button', { name: /^进入 / }).count(), 0);
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth));
  await button('选择 网站').click();
  assert.equal(await field('网盘文件夹名').inputValue(), '网站');
  await field('仓库密码（至少 8 位）').fill('fixture-only');
  await field('确认仓库密码').fill('fixture-only');
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth));
  await button('创建仓库').click();
  await page.getByText('网盘 · other', { exact: true }).waitFor();
  await button('添加仓库').click();
  await cloud.click();
  await dialog.getByLabel('已授权网盘').selectOption(roots[1]);
  await field('网盘文件夹名').fill('网站');
  await dialog.getByText(/该位置已添加/).waitFor();
  await page.keyboard.press('Escape');
  await button('新建备份').click();
  assert.equal(await page.getByLabel('保存到哪个仓库').inputValue(), 'r1');
  assert.deepEqual(writes, [
    ['/repositories', '/mnt/b/sites/blog', 'test', true],
    ['/repositories/imports', '/mnt/b/sites/blog', 'test', true],
    ['/repositories', 'rclone:other:bucket/backups/网站', 'test', true],
  ]);
  for (const { payload, method, csrf } of browsed) {
    assert.equal(method, 'POST');
    assert.equal(csrf, 'test');
    assert.deepEqual(Object.keys(payload).sort(), ['directory', 'kind', 'query', 'root']);
  }
  assert.deepEqual(browsed.at(-1).payload, { kind: 'rclone', root: roots[1], directory: '', query: '' });
  const paths = page.getByLabel(/要备份的目录（每行一个）/);
  await paths.fill('/opt/compose');
  await page.getByText(/未找到「.*compose」的读取授权/).waitFor();
  await button('选择备份目录').click();
  await dialog.getByText('添加其他备份源').click();
  assert.equal(await field('要授权的已有目录').inputValue(), '/opt/compose');
  sourceRoots.push('/opt/compose');
  await button('刷新目录').click();
  await dialog.getByText('已授权，可直接选择此目录。').waitFor();
  assert.equal(await dialog.getByLabel('从这里开始浏览').inputValue(), '/opt/compose');
  await dialog.getByRole('button', { name: '取消', exact: true }).click();
  assert.equal(await page.getByText(/未找到「.*compose」的读取授权/).count(), 0);
  await paths.fill('/srv/demo');
  for (let i = 0; i < 2; i++) {
    await button('选择备份目录').click();
    await dialog.getByLabel('从这里开始浏览').selectOption('/data');
    await dialog.getByText(/当前目录包含受保护位置/).waitFor();
    assert.equal(await button('添加当前目录').count(), 0);
    await button('进入 网站').click();
    await button('添加当前目录').click();
    assert.equal(await paths.inputValue(), '/srv/demo\n/data/网站');
  }
  await page.getByText('这个目录已在列表中').waitFor();
  assert.deepEqual(browsed.at(-1).payload, { kind: 'source', root: '/data', directory: '网站', query: '' });
  await button('设置').click();
  await button('备份任务').click();
  assert.equal(await paths.inputValue(), '/srv/demo\n/data/网站');
  assert.deepEqual(errors, []);
  console.log('Repositories: storage selection, folder browsing, space, retry, isolation, import, mobile and flow handoff passed');
} finally {
  await browser.close();
  await server?.close();
}
