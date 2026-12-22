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
  assert.deepEqual(errors, []);
  console.log('Device onboarding: short and verified commands, Compose, EXE, validation, copy, code isolation and mobile layout passed');
} finally {
  await browser.close();
  await server?.close();
}
