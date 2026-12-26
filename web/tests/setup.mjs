import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath ? { executablePath } : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage({ viewport: { width: 360, height: 780 } });
  page.setDefaultTimeout(6000);
  const button = name => page.getByRole('button', { name, exact: true });
  const errors = [], posts = [];
  page.on('pageerror', e => errors.push(e.message));
  let initialized = false, failStatus = true, release;
  const setupGate = new Promise(resolve => { release = resolve; });
  const user = { login: 'test', id: 'a' };
  await page.route('**/api/v1/**', async route => {
    const req = route.request();
    const path = new URL(req.url()).pathname.slice('/api/v1'.length);
    const reply = json => route.fulfill({ json });
    if (path === '/system') {
      if (initialized && failStatus) return route.fulfill({ status: 503, json: { message: 'status failed' } });
      return reply({ initialized, version: {}, vault: { locked: false } });
    }
    if (path === '/setup') {
      posts.push(req.postDataJSON());
      await setupGate;
      initialized = true;
      return reply({ user, csrfToken: 'test' });
    }
    if (path === '/auth/me') return reply({ user, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ status: 204 });
    if (path === '/nodes') return reply({ items: [{ id: 'n', isLocal: true, name: '本机', capabilities: {} }] });
    if (path === '/repositories') return reply({ items: [{ id: 'r', locator: 'rclone:old:base/repo', name: '旧网盘', canWrite: true, rcloneRootAllowed: false }] });
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await page.getByText('在哪里找到 setup.token？').click();
  await page.getByText(/docker compose exec/).waitFor();
  await page.getByLabel('一次性初始化口令').fill(' fixture ');
  await page.getByLabel('管理员账号').fill('test');
  await page.getByLabel('登录密码（至少 8 位）').fill('fixture-only');
  await page.getByLabel('确认登录密码').fill('wrong');
  await button('开始使用').click();
  await page.getByRole('alert').getByText(/登录密码不一致/).waitFor();
  assert.equal(posts.length, 0);
  await page.getByLabel('确认登录密码').fill('fixture-only');
  await page.getByLabel('重启后如何解锁密钥库').selectOption('manual');
  await page.getByLabel('解锁口令（至少 8 位）').fill('manual-test');
  await page.getByLabel('确认解锁口令').fill('manual-test');
  await page.getByLabel('重启后如何解锁密钥库').selectOption('auto');
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth));
  const posted = page.waitForRequest('**/api/v1/setup');
  await button('开始使用').click();
  await posted;
  assert.ok(await button('正在创建账号…').isDisabled());
  await page.keyboard.press('Enter');
  release();
  await page.getByText(/不用再次初始化/).waitFor();
  assert.equal(await page.getByLabel('一次性初始化口令').count(), 0);
  failStatus = false;
  await button('重新读取状态').click();
  await page.getByText(/原网盘目录授权已移除/).waitFor();
  assert.equal(posts.length, 1);
  assert.equal(posts[0].vaultPassphrase, '');
  assert.equal(posts[0].setupToken, 'fixture');
  assert.equal(await button('新建备份').count(), 0);
  await button('添加仓库').waitFor();
  const nav = page.getByRole('navigation', { name: '主导航' });
  assert.ok(await nav.evaluate(n => n.scrollWidth <= n.clientWidth && [...n.children].every(b => b.offsetHeight >= 44)));
  await button('备份任务').click();
  await button('前往存储仓库').click();
  await page.getByText('目录授权已移除', { exact: true }).waitFor();
  assert.equal(await button('新建备份').count(), 0);
  assert.deepEqual(errors, []);
  console.log('Setup: validation, single submit, recovery, mobile navigation and revoked cloud guidance passed');
} finally {
  await browser.close();
  await server?.close();
}
