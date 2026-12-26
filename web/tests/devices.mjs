// Use the built console and a fake clipboard. Do not issue real enrollment codes or run installers.
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath ? { executablePath } : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  const button = name => page.getByRole('button', { name, exact: typeof name === 'string' });
  const enrollments = [];
  const capture = { source: '/srv/家庭相册', repo: '/media/backup disk/repo', nativeId: 'ab12'.repeat(16) };
  const device = { isLocal: false, online: true, generation: 1, capabilities: { capture: { ...capture, extra: 'not sent' } } };
  const nodes = [
    { ...device, id: 'local', name: '面板主机', isLocal: true },
    { ...device, id: 'ready', name: '相册服务器' },
    { ...device, id: 'offline', name: '备用服务器', online: false },
    { ...device, id: 'revoked', name: '旧服务器', revokedAt: Date.now() },
    { ...device, id: 'unset', name: '普通设备', capabilities: { allowedSources: [capture.source], allowedRepos: [capture.repo] } },
  ];
  const reads = [], posts = [];
  const record = { ...capture, id: 'backup-1', state: 'offered', createdAt: Date.now() };
  let history = [], confirmedKey;
  let failRead = false, postMode = 'accept', finishPost;
  const pendingPost = new Promise(resolve => { finishPost = resolve; });
  let pairing = 'pending';
  let version = '1.2.3-rc.1';
  await page.addInitScript(() => Object.defineProperty(navigator, 'clipboard', { value: {
    writeText: async text => { if (window.denyCopy) throw new Error(); window.copied = text; },
  } }));
  await page.route('**/api/v1/**', async route => {
    const req = route.request();
    const path = new URL(req.url()).pathname.slice('/api/v1'.length);
    const reply = json => route.fulfill({ json });
    if (path === '/system') return reply({ initialized: true, version: { version }, vault: { locked: false } });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ contentType: 'text/event-stream', body: '' });
    if (path === '/nodes') return reply({ items: nodes });
    if (path.endsWith('/captures')) {
      if (req.method() === 'GET') {
        reads.push(path);
        if (failRead) return route.fulfill({ status: 503, json: { message: '记录暂不可用' } });
        return reply({ matchedId: confirmedKey && req.headers()['idempotency-key'] === confirmedKey ? history[0].id : undefined, items: path === '/agents/ready/captures' ? history : [{ ...record, id: 'past', state: 'failed' }] });
      }
      posts.push({ path, method: req.method(), headers: req.headers(), body: req.postDataJSON() });
      if (postMode === 'reject') return route.fulfill({ status: 409, json: { message: '设备配置已变化' } });
      if (postMode === 'disconnect') return route.abort();
      await pendingPost;
      history = [record];
      return route.fulfill({ status: 202, json: record });
    }
    if (path === '/nodes/enrollments') {
      enrollments.push(req.postDataJSON());
      return reply({ id: 'invite-' + enrollments.length, token: 'example-code', expiresAt: Date.now() + 600000 });
    }
    if (path.startsWith('/nodes/enrollments/')) {
      if (req.method() === 'DELETE') return reply({ state: 'cancelled' });
      return reply({ state: pairing, nodeName: 'test-agent', nodeId: 'node-01' });
    }
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await button('设备').click();
  assert.equal(await page.locator('input:visible').count(), 0);
  await button('添加设备').click();
  const dialog = page.getByRole('dialog');
  const next = button('下一步：获取部署命令');
  const address = page.getByLabel('面板地址');
  for (const invalid of ['https://127.1', 'https://localhost:8000', 'http://panel.example.com', 'https://user@host', 'https://host/agent/v1/connect', 'https://host;echo', "https://host'", 'https://host?x']) {
    await address.fill(invalid);
    assert.ok(await next.isDisabled(), invalid);
  }
  const panel = 'https://panel.example.com:8443';
  await address.fill(panel + '/');
  await button(/^Windows/).click();
  await page.getByLabel('目标设备架构').selectOption('arm64');
  await button('下一步：下载安装包').click();
  assert.equal(await dialog.locator('pre').count(), 0);
  const release = 'https://github.com/ACnoway/duobei/releases/download/v1.2.3-rc.1';
  assert.equal(await dialog.getByRole('link', { name: /下载 EXE/ }).getAttribute('href'), `${release}/duobei-agent-setup-windows-arm64.exe`);
  assert.equal(await dialog.getByRole('link', { name: /SHA256/ }).getAttribute('href'), `${release}/SHA256SUMS.txt`);
  await button('复制面板地址').click();
  assert.equal(await page.evaluate(() => window.copied), panel);
  await button('修改安装选项').click();
  const digest = createHash('sha256').update(readFileSync('../deploy/get-agent.sh')).digest('hex');
  for (const platform of ['Docker', 'Linux', 'macOS']) {
    await button(new RegExp('^' + platform)).click();
    await next.click();
    const command = await dialog.locator('pre').innerText();
    const script = 'https://raw.githubusercontent.com/ACnoway/duobei/v1.2.3-rc.1/deploy/get-agent.sh';
    assert.equal(command, `curl -fsSL ${script} | bash -s -- ${platform.toLowerCase()} ${panel} 1.2.3-rc.1`);
    await button('复制部署命令').click();
    assert.equal(await page.evaluate(() => window.copied), command);
    const verify = dialog.getByRole('checkbox', { name: /SHA256/ });
    await verify.check();
    const checked = await dialog.locator('pre').innerText();
    assert.ok(checked.includes(script) && checked.includes(digest) && checked.includes('bash "$f"'));
    await button('复制部署命令').click();
    assert.equal(await page.evaluate(() => window.copied), checked);
    await verify.uncheck();
    if (platform === 'Docker') {
      await button('Compose 自行部署').click();
      await button('复制 compose.yml').click();
      const yaml = await page.evaluate(() => window.copied);
      assert.ok(yaml.includes(`DUOBEI_SERVER_URL: "${panel}"`) && yaml.includes('ghcr.io/acnoway/duobei-agent:1.2.3-rc.1'));
      assert.ok(yaml.includes('remote_agent_data:/var/lib/duobei/agent') && !/ENROLL|\$\{|docker[.]sock/.test(yaml));
      const link = dialog.getByRole('link', { name: '下载文件' });
      assert.equal(await link.getAttribute('download'), 'compose.yml');
      assert.equal(decodeURIComponent((await link.getAttribute('href')).split(',').slice(1).join(',')), yaml);
      await button('复制启动命令').click();
      const start = await page.evaluate(() => window.copied);
      assert.ok(start.includes('docker compose run --rm -T agent --enroll-stdin --probe') && start.includes('docker compose up -d agent'));
      await button('一键安装').click();
      assert.equal(await dialog.locator('pre').innerText(), command);
    }
    if (platform !== 'macOS') await button('修改安装选项').click();
  }
  assert.equal(enrollments.length, 0);
  await page.getByLabel('设备名称').fill('  home-office  ');
  await button('生成接入码').click();
  await button('复制接入码').click();
  assert.deepEqual(enrollments, [{ nameHint: 'home-office', ttlSeconds: 600 }]);
  assert.equal(await page.evaluate(() => window.copied), 'example-code');
  assert.ok(!(await dialog.innerText()).includes('example-code'));
  await button('复制部署命令').click();
  assert.ok(!(await page.evaluate(() => window.copied)).includes('example-code'));
  await page.evaluate(() => { window.denyCopy = true; });
  await button('复制接入码').click();
  await dialog.getByText('example-code').waitFor();
  await button('撤销接入码').click();
  await dialog.getByText(/已撤销/).waitFor();
  assert.equal(await dialog.getByText('example-code').count(), 0);
  pairing = 'registered';
  await button('生成接入码').click();
  await dialog.getByText(/test-agent · 已注册，等待上线/).waitFor();
  assert.equal(await button('复制接入码').count(), 0);
  pairing = 'online';
  await dialog.getByText(/test-agent · 已确认上线/).waitFor();
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'detached' });
  await button('添加设备').click();
  assert.equal(await page.getByText('example-code').count(), 0);
  await button('关闭').click();
  version = 'preview';
  await page.setViewportSize({ width: 360, height: 780 });
  await page.reload();
  await button('设备').click();
  await button('添加设备').click();
  await address.fill(panel);
  await button('Compose 自行部署').click();
  await button('下一步：获取 compose.yml').click();
  await dialog.getByText(/首次发布前/).waitFor();
  assert.ok((await dialog.locator('pre').first().innerText()).includes('ghcr.io/acnoway/duobei-agent:latest'));
  assert.ok(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth));
  await button('一键安装').click();
  assert.ok((await dialog.locator('pre').innerText()).includes('/master/deploy/get-agent.sh'));
  assert.ok(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth));
  await button('返回设备列表').click();
  await dialog.waitFor({ state: 'detached' });
  const card = name => page.locator('.node-card').filter({ hasText: name });
  const openCapture = name => card(name).getByRole('button', { name: '远端备份' }).click();
  const send = button('立即备份');
  const refresh = button('刷新记录');
  const close = async () => {
    await button('关闭').click();
    await dialog.waitFor({ state: 'detached' });
  };
  const ready = card('相册服务器');
  for (const value of Object.values(capture)) await ready.getByText(value, { exact: true }).waitFor();
  assert.ok(await ready.evaluate(el => el.scrollWidth <= el.clientWidth));
  assert.equal(await card('面板主机').getByText('远端备份').count(), 0);
  assert.deepEqual(reads, []);
  for (const name of ['备用服务器', '旧服务器', '普通设备']) {
    await openCapture(name);
    await dialog.getByText('失败', { exact: true }).waitFor();
    assert.ok(await send.isDisabled());
    if (name === '普通设备') {
      for (const flag of ['--capture-source', '--capture-repo', '--capture-native-id', 'state-dir/capture.password']) {
        await dialog.getByText(flag, { exact: true }).waitFor();
      }
    }
    await close();
  }
  assert.deepEqual(reads, ['/agents/offline/captures', '/agents/revoked/captures', '/agents/unset/captures']);
  failRead = true;
  await openCapture('相册服务器');
  await dialog.getByText(/记录暂不可用/).waitFor();
  assert.ok(await send.isDisabled());
  failRead = false;
  await refresh.click();
  await dialog.getByText('暂无远端备份记录。').waitFor();
  await dialog.getByText(/成功仅表示 Agent.*不代表可在面板恢复/).waitFor();
  assert.equal(await dialog.locator('input').count(), 0);
  const confirmBox = page.getByRole('dialog', { name: /确认远端备份/ });
  await send.click();
  await confirmBox.waitFor();
  const confirmText = await confirmBox.innerText();
  for (const text of ['相册服务器', ...Object.values(capture)]) assert.ok(confirmText.includes(text));
  await page.keyboard.press('Escape');
  await confirmBox.waitFor({ state: 'detached' });
  await dialog.waitFor({ state: 'visible' });
  assert.equal(posts.length, 0);
  await send.click();
  await confirmBox.getByRole('button', { name: '确认备份', exact: true }).click();
  assert.ok(await button('提交中…').isDisabled());
  assert.ok(await refresh.isDisabled());
  finishPost();
  await dialog.getByText('等待开始', { exact: true }).waitFor();
  assert.ok(await send.isDisabled());
  assert.equal(posts.length, 1);
  assert.equal(posts[0].method, 'POST');
  assert.equal(posts[0].path, '/agents/ready/captures');
  assert.deepEqual(posts[0].body, capture);
  assert.equal(posts[0].headers['x-csrf-token'], 'test');
  assert.match(posts[0].headers['idempotency-key'], /^[\da-f]{8}-[\da-f]{4}-4[\da-f]{3}-[89ab][\da-f]{3}-[\da-f]{12}$/i);
  for (const [state, label] of [['running', '运行中'], ['unknown', '状态待确认']]) {
    history = [{ ...record, state }];
    await refresh.click();
    await dialog.getByText(label, { exact: true }).waitFor();
    assert.ok(await send.isDisabled());
  }
  await dialog.getByText(/不能重发/).waitFor();
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'detached' });
  await openCapture('相册服务器');
  await dialog.getByText('状态待确认', { exact: true }).waitFor();
  assert.ok(await send.isDisabled());
  history = [{ ...record, state: 'succeeded', snapshotId: 'cdef'.repeat(16), finishedAt: Date.now() }];
  await refresh.click();
  await dialog.getByText('成功', { exact: true }).waitFor();
  await dialog.getByText('快照 ID：' + history[0].snapshotId).waitFor();
  assert.ok(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth));
  postMode = 'reject';
  await send.click();
  await confirmBox.getByRole('button', { name: '确认备份', exact: true }).click();
  await dialog.getByText(/设备配置已变化/).waitFor();
  assert.ok(await send.isDisabled());
  await refresh.click();
  postMode = 'disconnect';
  await send.click();
  await confirmBox.getByRole('button', { name: '确认备份', exact: true }).click();
  await dialog.getByText(/不能重发/).waitFor();
  await close();
  await openCapture('相册服务器');
  await dialog.getByText('成功', { exact: true }).waitFor();
  assert.ok(await send.isDisabled());
  // A different submission with identical paths cannot confirm a lost response.
  history = [{ ...history[0], id: 'other-request' }];
  await refresh.click();
  await dialog.getByText(/other-request/).waitFor();
  assert.ok(await send.isDisabled());
  confirmedKey = posts[2].headers['idempotency-key'];
  history = [{ ...history[0], id: 'confirmed-request' }];
  await refresh.click();
  await dialog.getByText(/confirmed-request/).waitFor();
  assert.ok(await send.isEnabled());
  assert.equal(posts.length, 3);
  assert.equal(new Set(posts.map(post => post.headers['idempotency-key'])).size, 3);
  await close();
  await button('添加设备').click();
  await address.waitFor();
  await close();
  assert.deepEqual(errors, []);
  console.log('Device onboarding, remote capture confirmation, request isolation, history, disconnect guards and mobile layout passed');
} finally {
  await browser.close();
  await server?.close();
}
