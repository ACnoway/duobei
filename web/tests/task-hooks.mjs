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
  const previews = [];
  const publications = [];
  const prototypes = [];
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
      { id: 'cloud', name: '网盘', locator: 'rclone:test:backup', canWrite: true },
      { id: 'interval', name: '增量盘', canWrite: true }, { id: 'calendar', name: '轮换盘', canWrite: true },
      { id: 'cron', name: '每日盘', canWrite: true },
    ] });
    if (path === '/flows/flow/state') {
      assert.equal(request.method(), 'PATCH');
      assert.equal(request.headers()['if-match'], `"v${task.activeRev}"`);
      assert.deepEqual(request.postDataJSON(), { enabled: !task.enabled });
      task.enabled = !task.enabled;
      return reply({}); // Pausing intentionally retains branch nextAt.
    }
    if (path === '/flows/flow' && request.postDataJSON().steps.length >= 2) {
      assert.equal(request.headers()['if-match'], `"v${task.activeRev}"`);
      publications.push(request.postDataJSON());
      Object.assign(task, request.postDataJSON(), { activeRev: task.activeRev + 1, enabled: false });
      task.steps.reverse(); // the capture need not sort first
      for (const step of task.steps.filter(s => s.op === 'replicate')) {
        step.pendingCopies = 2;
        step.failedCopies = 1;
        if (step.schedule.trigger !== 'on_success') {
          step.waitingCopies = 4;
          step.nextAt = Date.UTC(2030, 0, 1, 1);
          step.dispatchError = `选版延迟：${step.targetId}`;
        }
      }
      return reply({ flow: task, rev: task.activeRev });
    }
    if (path === '/flows') return reply({ items: [task, ...prototypes] });
    if (path === '/flows/flow/layout') return reply({ layoutRev: 0, layout: {} });
    if (path === '/flows/preview' || path === '/flows/flow') {
      const spec = request.postDataJSON();
      if (spec.steps.length === 1) {
        submissions.push(spec.steps[0].config.hooks);
        return reply({ flow: task, rev: 2 });
      }
      previews.push(spec);
      const schedulePreviews = {};
      for (const step of spec.steps) {
        if (step.schedule.trigger === 'on_success') continue;
        schedulePreviews[step.id] = [{ fireAt: '2030-01-01T01:00:00Z', windowStart: '2029-12-31T00:00:00Z', windowEnd: '2030-01-01T00:00:00Z' }];
      }
      return reply({ order: spec.steps.map(s => s.id), digest: 'fixture', schedulePreviews });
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

  await button('编辑').click();
  await page.getByLabel('时区', { exact: true }).fill('Asia/Tokyo');
  await button('加一步').click();
  const fields = page.locator('section.step-fields').last();
  const trigger = fields.getByLabel('何时复制');
  const selection = fields.getByLabel('复制哪些版本');
  await trigger.selectOption('interval');
  await fields.getByLabel('间隔时长').fill('2');
  await button('加一步').click();
  await trigger.selectOption('calendar');
  await fields.getByRole('spinbutton').fill('3');
  await selection.selectOption('latest_in_window');
  await button('流程图视图').click();
  assert.equal(await selection.inputValue(), 'latest_in_window');
  await button('加一步').click();
  await trigger.selectOption('cron');
  await fields.getByLabel('Cron 时间表').fill('15 2 * * *');
  await selection.selectOption('last_per_day');
  await page.locator('.react-flow__node').filter({ hasText: '每日盘' }).filter({ hasText: '每天最后一份' }).waitFor();
  await button('预览时间表').click();
  await page.getByText('执行预览', { exact: true }).waitFor();
  assert.equal(await page.getByText(/接下来 1 次选版时间/).count(), 3);
  const previewSpec = previews.at(-1);
  assert.deepEqual(previewSpec.defaults, { timezone: 'Asia/Tokyo', missed: 'merge', retries: 0 });
  const expectedCopies = [
    ['interval', 'every', { trigger: 'interval', seconds: 7200, select: 'all', selectionWindow: 'since_previous' }],
    ['calendar', 'selected', { trigger: 'calendar', seconds: 259200, select: 'latest_in_window', selectionWindow: 'since_previous' }],
    ['cron', 'selected', { trigger: 'cron', expr: '15 2 * * *', select: 'last_per_day', selectionWindow: 'closed_days' }],
  ];
  for (const [target, obligation, schedule] of expectedCopies) {
    const copy = previewSpec.steps.find(s => s.targetId === target);
    assert.deepEqual(copy.requires, ['capture']);
    assert.equal(copy.sourceId, 'repo');
    assert.deepEqual(copy.schedule, schedule);
    assert.deepEqual(copy.config, { obligation });
  }
  await button('保存并发布').click();
  await button('开启定时').waitFor();
  assert.deepEqual(publications.at(-1), previewSpec);
  assert.equal(await page.getByText(/下次选版/).count(), 0);
  await button('开启定时').click();
  await button('暂停定时').waitFor();
  assert.equal(await page.getByText(/下次选版：.*2030/).count(), 3);
  assert.equal(await page.getByText('候选 4 批').count(), 3);
  await page.getByText('选版延迟：cron').waitFor();
  await button('暂停定时').click();
  await button('开启定时').waitFor();
  assert.equal(await page.getByText(/下次选版/).count(), 0);
  assert.equal(await page.getByText('候选 4 批').count(), 3);
  await button('编辑').click();
  const daily = page.locator('section.step-fields').filter({ has: page.locator('.mono-id', { hasText: 'step_5' }) });
  assert.equal(await daily.getByLabel('复制哪些版本').inputValue(), 'last_per_day');
  await daily.getByLabel('何时复制').selectOption('on_success');
  await button('预览时间表').click();
  await page.getByText('执行预览', { exact: true }).waitFor();
  const immediate = previews.at(-1).steps.find(s => s.targetId === 'cron');
  assert.deepEqual(immediate.schedule, { trigger: 'on_success', select: 'all' });
  assert.deepEqual(immediate.config, { obligation: 'every' });
  console.log('Independent copies: form, canvas, preview, publication, activation, counters and pause passed');

  const legacy = task.steps.find(s => s.targetId === 'calendar');
  legacy.schedule.selectionWindow = 'previous_seven_days';
  legacy.schedule.anchor = '2026-12-01T12:00:00+09:00';
  legacy.config = { mode: 'online', obligation: 'extra' };
  await page.reload();
  await button('备份任务').click();
  await page.getByText(/当前配置不支持自动定时/).waitFor();
  assert.equal(await button('开启定时').count(), 0);
  await button('编辑').click();
  await button('预览时间表').click();
  await page.getByText('执行预览', { exact: true }).waitFor();
  const preserved = previews.at(-1).steps.find(s => s.id === legacy.id);
  assert.deepEqual(preserved.schedule, legacy.schedule);
  assert.deepEqual(preserved.config, legacy.config);
  await page.locator('section.step-fields').filter({ hasText: 'previous_seven_days' }).getByLabel('复制哪些版本').selectOption('all');
  await button('保存并发布').click();
  await button('开启定时').waitFor();
  const converted = publications.at(-1).steps.find(s => s.id === legacy.id);
  assert.deepEqual(converted.schedule, { ...legacy.schedule, select: 'all', selectionWindow: 'since_previous' });
  assert.deepEqual(converted.config, { mode: 'online', obligation: 'every' });
  console.log('Prototype copy: incompatible settings preserved until explicit conversion passed');

  const immediateBranch = task.steps.find(s => s.schedule.trigger === 'on_success');
  delete immediateBranch.schedule.select;
  delete immediateBranch.config.obligation; // Old on_success defaults remain eligible.
  for (const [id, mutate] of Object.entries({
    duplicate: copy => { copy.targetId = 'target'; },
    cloud: copy => { copy.targetId = 'cloud'; },
    indirect: copy => { copy.requires = [immediateBranch.id]; },
    remote: copy => { copy.runnerId = 'other'; },
    mismatch: copy => { copy.config.obligation = 'selected'; },
    replay: (_, flow) => { flow.defaults.missed = 'replay'; },
  })) {
    const clone = { ...structuredClone(task), id, name: id };
    mutate(clone.steps.find(s => s.targetId === 'interval'), clone);
    prototypes.push(clone);
  }
  await page.reload();
  await button('备份任务').click();
  await button('开启定时').waitFor();
  assert.equal(await page.getByText(/当前配置不支持自动定时/).count(), prototypes.length);
  console.log('Activation guards: old on-success defaults accepted; incompatible branches gated');
} finally {
  await browser.close();
  await server?.close();
}
