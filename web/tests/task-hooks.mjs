// Exercise the shared form/canvas draft and the actual request bodies, without running scripts.
import assert from 'node:assert/strict';
import { chromium } from 'playwright-core';
import { preview } from 'vite';

const executablePath = process.env.BROWSER_PATH || (process.platform === 'linux' ? '/usr/bin/chromium' : '');
const browser = await chromium.launch(executablePath ? { executablePath } : { channel: process.platform === 'win32' ? 'msedge' : 'chromium' });
let server;
try {
  server = await preview({ preview: { host: '127.0.0.1', port: 0 } });
  const page = await browser.newPage();
  page.setDefaultTimeout(5000);
  const button = name => page.getByRole('button', { name, exact: true });
  const submissions = [];
  const options = [
    { id: 'first', phase: 'pre', nodeId: 'local', name: '准备', activeRev: 2 },
    { id: 'last', phase: 'finally', nodeId: 'local', name: '结束', activeRev: 3 },
    { id: 'remote-script', phase: 'pre', nodeId: 'other', name: '其他设备', activeRev: 1 },
  ];
  const task = { id: 'flow', name: '站点', activeRev: 1, steps: [{
    id: 'capture', op: 'capture', runnerId: 'local', targetId: 'repo', schedule: { trigger: 'manual' },
    config: { paths: ['/demo'], hooks: { pre: { id: 'first', rev: 1 } } },
  }] };
  await page.route('**/api/v1/**', async route => {
    const request = route.request();
    const path = new URL(request.url()).pathname.slice('/api/v1'.length);
    const reply = json => route.fulfill({ json });
    if (path === '/system') return reply({ initialized: true, version: {}, vault: { locked: false } });
    if (path === '/auth/me') return reply({ user: { login: 'test' }, csrfToken: 'test' });
    if (path === '/events') return route.fulfill({ contentType: 'text/event-stream', body: '' });
    if (path === '/hooks') return reply({ items: options.map(h => ({ ...h, digest: 'fixture' })) });
    if (path === '/nodes') return reply({ items: [{ id: 'local', isLocal: true, name: '本机', capabilities: { scriptsEnabled: true } }] });
    if (path === '/repositories') return reply({ items: [
      { id: 'repo', name: '测试仓库', canWrite: true }, { id: 'target', name: '第二硬盘', canWrite: true },
    ] });
    if (path === '/flows/flow/state') {
      assert.equal(request.headers()['if-match'], '"v2"');
      assert.deepEqual(request.postDataJSON(), { enabled: true });
      task.enabled = true;
      return reply({});
    }
    if (path === '/flows/flow' && request.postDataJSON().steps.length === 2) {
      Object.assign(task, request.postDataJSON(), { activeRev: 2 });
      task.steps.reverse(); // the capture need not sort first
      task.steps[0].pendingCopies = 2;
      task.steps[0].failedCopies = 1;
      return reply({ flow: task, rev: 2 });
    }
    if (path === '/flows') return reply({ items: [task] });
    if (path === '/flows/flow/layout') return reply({ layoutRev: 0, layout: {} });
    if (path === '/flows/preview' || path === '/flows/flow') {
      submissions.push(request.postDataJSON().steps[0].config.hooks);
      return reply({ flow: task, rev: 2 });
    }
    return reply({ items: [] });
  });
  await page.goto(server.resolvedUrls.local[0]);
  await button('备份任务').click();
  await button('编辑').click();
  const hooks = page.locator('details.task-hooks');
  await hooks.locator('summary').click();
  const selects = hooks.locator('select');
  assert.equal(await selects.first().inputValue(), 'pinned');
  assert.equal(await hooks.locator('option[value=remote-script]').count(), 0);
  await selects.last().selectOption('last');
  await button('管理脚本').click();
  await button('返回备份草稿').click();
  await button('流程图视图').click();
  if (!await hooks.evaluate(el => el.open)) await hooks.locator('summary').click();
  assert.equal(await selects.last().inputValue(), 'last');
  await button('保存并发布').click();
  await button('编辑').waitFor();
  const expected = { pre: { id: 'first', rev: 1 }, finally: { id: 'last', rev: 3 } };
  assert.deepEqual(submissions, [expected, expected]);
  console.log('Task scripts: device filtering, pinned version, library round-trip, canvas and publication passed');

  delete task.steps[0].config.hooks;
  task.steps[0].schedule = { trigger: 'interval', seconds: 3600 };
  await page.reload();
  await button('备份任务').click();
  await button('编辑').click();
  await button('加一步').click();
  await button('保存并发布').click();
  await page.getByText('待传 2 批').waitFor();
  await page.getByText('失败 1 批，请查看运行记录').waitFor();
  const branch = task.steps[0];
  assert.equal(branch.sourceId, 'repo');
  assert.equal(branch.targetId, 'target');
  assert.deepEqual(branch.requires, ['capture']);
  assert.deepEqual(branch.config, { obligation: 'every' });
  assert.deepEqual(branch.schedule, { trigger: 'on_success', select: 'all' });
  await button('开启定时').click();
  await button('暂停定时').waitFor();
  console.log('On-success copy: defaults, pending and failed counts, revision and activation passed');
} finally {
  await browser.close();
  await server?.close();
}
