// Production UI against a controlled API. Run after npm run build.
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath
  ? { executablePath }
  : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const button = name => page.getByRole('button', { name, exact: true });
  const repo = page.getByLabel('存储仓库', { exact: true });
  const version = page.getByLabel(/备份时间与编号/);
  const errors = [], downloads = [], submissions = [], files = [];
  page.on('pageerror', e => errors.push(e.message));
  page.on('download', d => files.push(d.suggestedFilename()));
  const repos = [{ id: 'r', name: '本机仓库' }, { id: 'slow', name: '归档仓库' }];
  const versions = ['a', 'b', 'c', 'd'].map((id, i) => ({
    id, repoId: 'r', locator: id.repeat(64), capturedAt: 1736000000000 - i * 86400000,
    state: id === 'd' ? 'forgotten' : 'verified', format: id === 'c' ? 'tar_zst' : 'restic', complete: true,
  }));
  // Node 20 doesn't have Promise.withResolvers yet.
  let releaseRepo, releaseTree;
  const lateRepo = new Promise(resolve => { releaseRepo = resolve; });
  const lateTree = new Promise(resolve => { releaseTree = resolve; });
  let failList = true, failJob = true, omitB = false;
  const longName = '长文件名'.repeat(15) + '.txt';
  const entry = (name, type = 'file') => ({ name, path: '/' + name, type, size: 3 });
  await page.route('**/api/v1/**', async route => {
    const request = route.request();
    const { pathname, searchParams } = new URL(request.url());
    const path = pathname.slice('/api/v1'.length);
    const reply = (json, status = 200) => route.fulfill({ json, status });
    if (path === '/system') return reply({ initialized: true, version: {}, vault: { locked: false } });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ contentType: 'text/event-stream', body: '' });
    if (path === '/overview/summary') return reply({ destinations: [
      { repoId: 'r', name: '本机仓库', verifiedReplicas: 2, unverifiedReplicas: 1, latestRestorableCapturedAt: versions[0].capturedAt, rpoGapSeconds: 3600 },
      { repoId: 'slow', name: '归档仓库', verifiedReplicas: 0, unverifiedReplicas: 0, latestRestorableCapturedAt: 0, rpoGapSeconds: -1 },
    ] });
    if (path === '/repositories') return reply({ items: repos });
    if (path.endsWith('/snapshots/refresh')) return reply({ message: '仓库暂时不可用' }, 409);
    if (path === '/repositories/slow/snapshots') {
      await lateRepo;
      return reply({ items: [{ ...versions[0], id: 'old', repoId: 'slow' }] });
    }
    if (path === '/repositories/r/snapshots') {
      const older = Array.from({ length: 7 }, (_, i) => ({ ...versions[0], id: `old-${i}`, locator: String(i).repeat(64) }));
      const list = [versions[3], versions[2], { ...older[0], complete: false }, versions[0], versions[1], ...older.slice(1)];
      return reply({ items: list.filter(s => !omitB || s.id !== 'b') });
    }
    if (path.endsWith('/entries')) {
      assert.equal(searchParams.get('scope'), 'children');
      if (path.includes('/a/')) {
        await lateTree;
        return reply({ items: [entry('旧版本')], total: 1 });
      }
      if (failList) { failList = false; return reply({ message: '仓库忙' }, 409); }
      if (searchParams.get('path') === '/空目录') return reply({ items: [], total: 0, nextCursor: 0 });
      if (searchParams.get('cursor') === '50') return reply({ items: [entry('空目录', 'dir')], total: 51, nextCursor: 0 });
      const items = [entry(longName), entry('链接', 'symlink'), ...Array.from({ length: 48 }, (_, i) => entry(`file${i}`))];
      return reply({ items, total: 51, nextCursor: 50 });
    }
    if (path === '/downloads') {
      assert.equal(request.headers()['x-csrf-token'], 'test');
      downloads.push(request.postDataJSON());
      return route.fulfill({ contentType: 'application/octet-stream', body: downloads.length === 1 ? 'x' : 'abc' });
    }
    if (path === '/restores') {
      assert.ok(request.headers()['idempotency-key']);
      submissions.push(request.postDataJSON());
      return reply({ jobId: 'job1' }, 202);
    }
    if (path === '/jobs/job1') {
      if (failJob) { failJob = false; return reply({ message: '连接中断' }, 503); }
      return reply({ id: 'job1', state: 'succeeded' });
    }
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await page.getByText('1 / 2 个仓库有可用版本').waitFor();
  assert.ok(await button('选版本恢复').last().isDisabled());
  await button('选版本恢复').first().click();
  assert.equal(await repo.inputValue(), 'r');
  await version.waitFor();
  assert.equal(await version.inputValue(), 'a');
  await page.getByText(/已跳过较新/).waitFor();
  await version.selectOption('old-0');
  await page.getByText(/这次备份可能不完整/).waitFor();
  const slow = page.waitForRequest('**/slow/snapshots');
  await repo.selectOption('slow');
  await slow;
  await repo.selectOption('r');
  await button('浏览文件').click();
  releaseRepo();
  await page.getByText('正在读取目录…').waitFor();
  await version.selectOption('b');
  assert.equal(await page.getByRole('region', { name: '快照文件' }).count(), 0);
  await button('浏览文件').click();
  await button('重试').click();
  releaseTree();
  await button('下一页').waitFor();
  assert.equal(await version.inputValue(), 'b');
  assert.equal(await page.getByText('旧版本').count(), 0);
  assert.equal(await button('打开 链接').count(), 0);
  if (process.env.SCREEN_DIR) await page.screenshot({ path: `${process.env.SCREEN_DIR}/desktop.png` });
  await page.setViewportSize({ width: 360, height: 850 });
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 360);
  if (process.env.SCREEN_DIR) await page.screenshot({ path: `${process.env.SCREEN_DIR}/mobile.png` });
  await button('下一页').click();
  await button('打开 空目录').click();
  await page.getByText('这个目录是空的。').waitFor();
  await button('返回上一级').click();
  await button('上一页').click();
  await button('下载 file0').click();
  await page.getByText(/大小与快照不符/).waitFor();
  const received = page.waitForEvent('download');
  await button('下载 file0').click();
  await received;
  assert.deepEqual(files, ['file0']);
  assert.deepEqual(downloads, Array(2).fill({ replicaId: 'b', filePath: '/file0' }));
  await version.selectOption('c');
  assert.equal(await button('下载 file0').count(), 0);
  assert.equal(await button('整份恢复').count(), 0);
  await version.selectOption('d');
  assert.equal(await button('浏览文件').count(), 0);
  await version.selectOption('b');
  await button('整份恢复').click();
  await page.getByLabel('服务器上的目标空目录').fill('/restore/new');
  await button('确认整份恢复').click();
  await button('重新查询').waitFor();
  assert.ok(await button('已有恢复作业待确认').isDisabled());
  await button('重新查询').click();
  await page.getByText('成功', { exact: true }).waitFor();
  assert.deepEqual(submissions, [{ repoId: 'r', replicaId: 'b', snapshotId: 'b'.repeat(64), targetDir: '/restore/new' }]);
  await button('存储仓库').click();
  await button('查看快照').first().click();
  await button('恢复此版本').nth(1).waitFor();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 360);
  await button('下一页').click();
  await page.getByText('第 11–11 项，共 11 项').waitFor();
  const search = page.getByRole('searchbox', { name: '搜索快照编号' });
  await search.fill('BBB');
  assert.equal(await button('恢复此版本').count(), 1);
  await button('重新读取仓库').click();
  await page.getByText(/仍显示上次的索引/).waitFor();
  omitB = true;
  await button('恢复此版本').click();
  await version.waitFor();
  assert.equal(await version.inputValue(), '');
  assert.equal(await button('浏览文件').count(), 0);
  await page.getByText('成功', { exact: true }).waitFor();
  assert.deepEqual(errors, []);
  console.log('Restore UI: version isolation, paging, download integrity, job tracking and mobile layout passed');
} finally {
  await browser.close();
  await server?.close();
}
