// Run history against the production bundle and a read-only API fixture (except the explicit start).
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
  const errors = [], writes = [], keys = [];
  page.on('pageerror', e => errors.push(e.message));
  const button = (name, scope = page) => scope.getByRole('button', { name, exact: true });
  const dialog = page.getByRole('dialog');
  const search = page.getByRole('searchbox');
  const rows = page.getByRole('article');
  const start = Date.UTC(2026, 9, 1, 2);
  const runs = Array.from({ length: 12 }, (_, i) => ({
    id: `run_${100 + i}`, flowId: `task_${i}`, flowName: i === 1 ? 'Site 文档' : `每日备份 ${i}`,
    flowRev: 2, triggerKey: i % 2 ? 'schedule:2:0' : 'manual:test',
    startedAt: start - i * 100000, finishedAt: start - i * 100000 + 63000,
    state: i === 1 ? 'failed' : i === 11 ? 'partial_failed' : 'success',
  }));
  const live = { ...runs[0], id: 'run_live', finishedAt: undefined, state: 'running' };
  let listReads = 0, liveReads = 0, failRead = false, resumeReplay, jobOnly = false;
  const replayGate = new Promise(resolve => { resumeReplay = resolve; });
  await page.route('**/api/v1/**', async route => {
    const req = route.request();
    const path = new URL(req.url()).pathname.slice('/api/v1'.length);
    if (req.method() !== 'GET') writes.push(path);
    const reply = json => route.fulfill({ json });
    if (path === '/system') return reply({ initialized: true, version: {}, vault: { locked: false } });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ status: 204 }); // no SSE fallback in this test
    if (path === '/flows') return reply({ items: [{ id: 'task_0', name: live.flowName, steps: [] }] });
    if (path === '/flows/task_0/runs') {
      const key = req.headers()['idempotency-key'];
      assert.ok(key);
      assert.equal(req.postDataJSON().triggerKey, `manual:${key}`);
      keys.push(key);
      if (keys.length === 1) return route.abort('failed');
      if (jobOnly) return reply({ jobId: 'job' });
      runs.unshift(live);
      return reply({ runId: live.id, jobId: 'job' });
    }
    if (path === '/runs') { listReads++; return reply({ items: runs }); }
    if (path.startsWith('/runs/')) {
      const run = runs.find(r => r.id === path.split('/')[2]);
      if (!run) return route.fulfill({ status: 404 });
      if (path.endsWith('/replay')) {
        if (run === live) await replayGate;
        return reply({ runId: run.id, flowName: run.flowName, pinnedFlowRev: 2, currentActiveRev: 4,
          configDrifted: true, digest: 'demo', attempts: [], historicalSteps: [
            { id: 'daily', op: 'capture', config: { paths: ['/demo/site'] }, runnerId: 'local', targetId: 'test' },
          ] });
      }
      if (run === live && ++liveReads === 2) Object.assign(live, { state: 'success', finishedAt: start + 63000 });
      if (failRead) return route.fulfill({ status: 503, json: { message: '模拟断线' } });
      const result = run.state === 'failed' ? { safeMessage: '源目录不可读' } : run.finishedAt && {
        snapshotId: 'abcd'.repeat(16), complete: true, filesNew: 2, dataAddedBytes: 1024,
      };
      return reply({ run, flowName: run.flowName, stepRuns: [{ id: 'step', stepId: 'daily' }],
        attempts: [{ id: 'a', attemptNo: 1, stepRunId: 'step', state: run.state, result }],
        logs: [ { id: 1, attemptId: 'a', level: 'info', seq: 1, createdAt: start, message: '开始读取' },
          { id: 2, attemptId: 'a', level: 'warn', seq: 2, createdAt: start, message: '路径' + 'x'.repeat(180) } ],
      });
    }
    return reply({ items: [] });
  });
  await page.clock.install();
  await page.goto(server.resolvedUrls.local[0]);
  await button('运行记录').click();
  await rows.nth(9).waitFor();
  const reads = listReads;
  await button('下一页').click();
  assert.equal(await rows.count(), 2);
  await button('失败 2').click();
  await rows.getByText('部分失败').waitFor();
  await search.fill('  sITe ');
  assert.equal(await rows.count(), 1);
  await rows.getByText('自动定时', { exact: false }).waitFor();
  await search.fill('RUN_111');
  assert.match(await rows.innerText(), /部分失败/);
  await search.fill('missing');
  await button('清空筛选').click();
  assert.equal(listReads, reads);

  await button('查看日志', rows.nth(1)).click();
  await dialog.getByText('源目录不可读').waitFor();
  await button('只看警告和错误 (1)', dialog).click();
  assert.doesNotMatch(await dialog.innerText(), /开始读取/);
  failRead = true;
  await button('刷新日志', dialog).click();
  await dialog.getByText(/刷新失败.*模拟断线/).waitFor();
  assert.match(await dialog.innerText(), /源目录不可读/);
  failRead = false;
  await button('重试', dialog).click();
  await dialog.getByRole('alert').waitFor({ state: 'hidden' });
  await button('当时配置', dialog).click();
  await dialog.getByText(/第 2 版.*第 4 版/).waitFor();
  await dialog.getByText('/demo/site', { exact: true }).waitFor();
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'hidden' });
  assert.deepEqual(writes, []);

  await page.setViewportSize({ width: 360, height: 740 });
  await button('概览').click();
  await button('立即备份').click();
  await page.getByText(/在本页面重试会沿用原请求编号/).waitFor();
  await button('立即备份').click();
  await dialog.getByText(/每 4 秒刷新/).waitFor();
  assert.equal(keys[0], keys[1]);
  await page.clock.fastForward(4200);
  await dialog.getByText(/新增 2 个文件.*1.0 KB/).waitFor();
  await page.clock.fastForward(9000);
  assert.equal(liveReads, 2, 'terminal state stops polling');
  assert.equal(await dialog.evaluate(el => el.scrollWidth <= el.clientWidth), true);
  await button('当时配置', dialog).click();
  await dialog.getByText('正在读取…').waitFor();
  await button('运行日志', dialog).click();
  await dialog.getByText(/完整快照/).waitFor();
  resumeReplay();
  await button('关闭', dialog).click();
  await rows.first().getByText('run_live').waitFor();
  await button('查看日志', rows.nth(2)).click();
  await dialog.getByText('源目录不可读').waitFor();
  assert.doesNotMatch(await dialog.innerText(), /demo\/site|run_live/);
  await button('关闭', dialog).click();
  assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true);
  assert.deepEqual(writes, Array(2).fill('/flows/task_0/runs'));
  jobOnly = true;
  await button('概览').click();
  await button('立即备份').click();
  await page.getByText(/备份请求已受理/).waitFor();
  await rows.first().waitFor();
  assert.equal(await dialog.count(), 0);
  assert.deepEqual(writes, Array(3).fill('/flows/task_0/runs'));
  assert.notEqual(keys[1], keys[2]);
  assert.deepEqual(errors, []);
  console.log('Runs: search, status, paging, log refresh/retry, replay isolation, manual start, polling and mobile layout passed');
} finally {
  await browser.close();
  await server?.close();
}
