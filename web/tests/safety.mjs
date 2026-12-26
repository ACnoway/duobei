// Production UI only. Never change a real master key or execute a real sync.
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath ? { executablePath } : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage({ viewport: { width: 360, height: 800 } });
  page.setDefaultTimeout(6000);
  const button = name => page.getByRole('button', { name, exact: true });
  const errors = [], changes = [], executions = [];
  const job = { id: 'demo', name: '镜像测试', mode: 'mirror', engine: 'rsync', sourcePath: '/src', targetPath: '/out', state: 'idle' };
  const vault = { activeKeyVersion: 1, mode: 'auto', locked: false };
  let n = 0;
  page.on('pageerror', e => errors.push(e.message));
  await page.route('**/api/v1/**', async route => {
    const req = route.request();
    const path = new URL(req.url()).pathname.slice('/api/v1'.length);
    const reply = (json, status = 200) => route.fulfill({ json, status });
    if (req.method() === 'POST') assert.equal(req.headers()['x-csrf-token'], 'fixture');
    if (path === '/system') return reply({ initialized: true, version: {}, vault });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'fixture' });
    if (path === '/events') return route.fulfill({ status: 204 });
    if (path === '/sync-jobs') return reply({ items: [job] });
    if (path === '/sync-jobs/demo/preview') {
      n++;
      return reply({ ...job, digest: String(n).repeat(64), toDelete: Array.from({ length: 51 }, (_, i) => `${i}/目标文件.txt`),
        toCopy: null, toUpdate: ['目录'.repeat(100) + '/test'] });
    }
    if (path === '/sync-jobs/demo/execute') {
      executions.push(req.postDataJSON());
      if (executions.length === 1) return reply({ code: 'MIRROR_PREVIEW_STALE' }, 409);
      return reply({ mode: 'mirror' });
    }
    if (path.startsWith('/vault/')) {
      changes.push([path, req.postDataJSON()]);
      if (path === '/vault/mode') vault.mode = 'manual';
      if (path === '/vault/rotate') vault.activeKeyVersion++;
      return reply(vault);
    }
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await button('设置').click();
  assert.ok(await button('发一条测试').isDisabled());
  await button('立刻锁定').click();
  await button('取消').click();
  const advanced = page.getByText('高级：解锁方式与主密钥');
  await advanced.click();
  await button('更换主密钥').click();
  assert.equal(await page.getByLabel('确认解锁口令').count(), 0);
  await button('取消').click();
  assert.equal(changes.length, 0);
  await advanced.click();
  await button('改为手动口令解锁').click();
  await page.getByLabel('新解锁口令（至少 8 位）').fill('first-fixture');
  await page.getByLabel('确认解锁口令').fill('different');
  await page.getByLabel(/我已保存原有解锁资料/).check();
  await button('确认改为手动口令解锁').click();
  await page.getByText('两次输入的解锁口令不一致').waitFor();
  assert.equal(changes.length, 0);
  await page.getByLabel('确认解锁口令').fill('first-fixture');
  await button('确认改为手动口令解锁').click();
  await page.getByText(/已切换为手动口令/).waitFor();
  await advanced.click();
  await button('更换主密钥').click();
  assert.equal(await page.getByLabel('确认解锁口令').inputValue(), '');
  await page.getByLabel('新解锁口令（至少 8 位）').fill('second-fixture');
  await page.getByLabel('确认解锁口令').fill('second-fixture');
  await page.getByLabel(/我已保存原有解锁资料/).check();
  await button('确认更换主密钥').click();
  await page.getByText(/主密钥已更换/).waitFor();
  assert.deepEqual(changes, [['/vault/mode', { mode: 'manual', passphrase: 'first-fixture' }], ['/vault/rotate', { passphrase: 'second-fixture' }]]);

  await button('立刻锁定').click();
  vault.activeKeyVersion++;
  await button('确认立刻锁定').click();
  await page.getByText(/密钥库状态已经改变/).waitFor();
  assert.equal(changes.length, 2, 'do not submit a stale vault action');
  await button('高级功能').click();
  await button('预览差异').click();
  const dialog = page.getByRole('dialog');
  await dialog.getByText('0/目标文件.txt', { exact: true }).waitFor();
  await button('再显示 50 项').click();
  await dialog.getByText('50/目标文件.txt', { exact: true }).waitFor();
  await dialog.getByText(/将覆盖的目标文件/).click();
  assert.ok(await dialog.evaluate(d => d.scrollWidth <= d.clientWidth));
  const execute = button('确认同步并删除 51 项');
  for (let attempt = 0; attempt < 2; attempt++) {
    await execute.waitFor();
    assert.ok(await execute.isDisabled());
    await page.getByLabel(/同意删除 51 项/).check();
    await execute.click();
    if (!attempt) {
      await dialog.getByText(/文件已变化/).waitFor();
      assert.equal(await execute.count(), 0);
      await button('关闭').click();
      await button('预览差异').click();
    }
  }
  await page.getByText(/同步已执行完成/).waitFor();
  assert.deepEqual(executions, ['1', '2'].map(x => ({ confirmedDigest: x.repeat(64) })));
  assert.deepEqual(errors, []);
  console.log('Safety: vault confirmation and isolation, sync review, deletion consent and stale preview passed');
} finally {
  await browser.close();
  await server?.close();
}
