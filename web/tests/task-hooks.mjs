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
  const previews = [];
  const publications = [];
  const prototypes = [];
  const queries = [];
  const replications = [];
  const failures = new Map();
  const cursorFor = batchId => `after+/${batchId}=&?`;
  let loadError = false;
  let replicationStatus = 200;
  let holdReplication;
  const options = [
    { id: 'first', phase: 'pre', nodeId: 'local', name: '准备', activeRev: 2 },
    { id: 'last', phase: 'finally', nodeId: 'local', name: '结束', activeRev: 3 },
    { id: 'remote-script', phase: 'pre', nodeId: 'other', name: '其他设备', activeRev: 1 },
  ];
  const cloud = { id: 'cloud', name: '异地库', locator: 'rclone:test:backups/site', canWrite: true, nativeId: 'native-cloud' };
  const timedCloud = { id: 'cloud-timed', name: '归档库', locator: 'rclone:test:backups/archive', canWrite: true, rcloneRootAllowed: true };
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
      cloud, timedCloud,
      { id: 'cloud-denied', name: '旧网盘', locator: 'rclone:test:backups/old', canWrite: true, rcloneRootAllowed: false },
      { id: 'cloud-ro', name: '只读库', locator: 'rclone:test:backups/readonly', canWrite: false, rcloneRootAllowed: true },
      { id: 'cloud-alias', name: '异地库别名', locator: 'rclone:other:backups/site', canWrite: true, nativeId: 'native-cloud' },
      { id: 'interval', name: '增量盘', canWrite: true }, { id: 'calendar', name: '轮换盘', canWrite: true },
      { id: 'cron', name: '每日盘', canWrite: true },
    ] });
    const failed = path.match(/^\/flows\/([^/]+)\/failed-copies$/);
    if (failed) {
      assert.equal(request.method(), 'GET');
      const search = new URL(request.url()).search;
      queries.push([failed[1], search]);
      if (loadError) return route.fulfill({ status: 500, json: { message: 'private-tool-error' } });
      const cursor = new URL(request.url()).searchParams.get('cursor');
      const rows = failures.get(failed[1]) ?? [];
      const start = cursor ? rows.findIndex(row => cursorFor(row.batchId) === cursor) + 1 : 0;
      assert.ok(!cursor || start > 0, 'cursor must round-trip unchanged');
      const items = rows.slice(start, start + 20);
      return reply({ items, nextCursor: rows.length > start + 20 ? cursorFor(items.at(-1).batchId) : undefined });
    }
    if (path === '/replications') {
      assert.equal(request.method(), 'POST');
      assert.equal(request.headers()['x-csrf-token'], 'test');
      const body = request.postDataJSON();
      replications.push(body);
      await holdReplication;
      if (replicationStatus !== 200) return route.fulfill({ status: replicationStatus, json: { message: 'private-tool-error' } });
      const rows = failures.get(body.flowId);
      failures.set(body.flowId, rows.filter(row => row.batchId !== body.batchId));
      return reply({ batchId: body.batchId });
    }
    if (path === '/flows/flow/state') {
      assert.equal(request.method(), 'PATCH');
      assert.equal(request.headers()['if-match'], `"v${task.activeRev}"`);
      assert.deepEqual(request.postDataJSON(), { enabled: !task.enabled });
      task.enabled = !task.enabled;
      return reply({}); // Pausing intentionally retains branch nextAt.
    }
    if (path === '/flows/flow') {
      assert.equal(request.method(), 'PUT');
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
    if (path === '/flows/preview') {
      const spec = request.postDataJSON();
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
  await page.getByLabel('保存到哪个仓库').selectOption('cloud');
  await page.getByLabel('多久备份一次').selectOption('interval');
  await button('保存并发布').click();
  await button('开启定时').click();
  await button('暂停定时').waitFor();
  const expected = { pre: { id: 'first', rev: 1 }, finally: { id: 'last', rev: 3 } };
  assert.deepEqual(previews.at(-1).steps[0].config.hooks, expected);
  assert.deepEqual(publications.at(-1), previews.at(-1));
  assert.equal(task.steps[0].targetId, 'cloud');
  assert.equal(task.defaults.copyRetries, undefined);
  console.log('Task scripts: device filtering, pinned version, library round-trip, canvas and direct cloud backup passed');

  delete task.steps[0].config.hooks;
  task.steps[0].schedule = { trigger: 'interval', seconds: 3600 };
  task.defaults = { retries: 5 };
  await page.reload();
  await button('备份任务').click();
  await button('编辑').click();
  const copyRetries = page.getByLabel('复制失败自动重试次数');
  assert.equal(await copyRetries.count(), 0);
  const fields = page.locator('section.step-fields').last();
  const source = fields.getByLabel('从哪个仓库读取');
  const target = fields.getByLabel('保存到哪个仓库');
  const sourceWarning = page.getByText(/网盘不能作为复制源.*本机硬盘/);
  await button('加一步').click();
  assert.equal(await source.inputValue(), ''); // Never inherit a cloud capture as the source.
  await sourceWarning.waitFor();
  assert.equal(await button('预览时间表').isDisabled(), true);
  await button('流程图视图').click();
  await sourceWarning.waitFor();
  assert.equal(await button('保存并发布').isDisabled(), true);
  assert.equal(await source.locator('option[value=cloud]').isDisabled(), true);
  assert.equal(await target.locator('option[value=cloud-ro]').isDisabled(), true);
  await button('移除').click();
  await target.selectOption('repo');
  await button('表单视图').click();
  await button('加一步').click();
  assert.equal(await source.inputValue(), 'repo');
  assert.equal(await target.inputValue(), 'target');
  assert.equal(await copyRetries.inputValue(), '0');
  assert.deepEqual(await copyRetries.locator('option').evaluateAll(opts => opts.map(o => o.value)), ['0', '1', '2', '3']);
  await page.getByText(/Restic 临时锁冲突.*30 秒.*翻倍.*手动补传失败不自动重试/).waitFor();
  await button('保存并发布').click();
  await page.getByText('待传 2 批').waitFor();
  await page.getByText('失败 1 批', { exact: true }).waitFor();
  assert.equal(publications.at(-1).defaults.copyRetries, 0);
  assert.equal(publications.at(-1).defaults.retries, 5);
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
  assert.equal(await target.inputValue(), 'interval'); // Skip writable clouds listed ahead of the next disk.
  const trigger = fields.getByLabel('何时复制');
  const selection = fields.getByLabel('复制哪些版本');
  await trigger.selectOption('interval');
  await fields.getByLabel('间隔时长').fill('2');
  await button('加一步').click();
  await trigger.selectOption('calendar');
  await fields.getByRole('spinbutton').fill('3');
  await selection.selectOption('latest_in_window');
  await copyRetries.selectOption('3');
  await button('流程图视图').click();
  assert.equal(await copyRetries.inputValue(), '3');
  assert.equal(await selection.inputValue(), 'latest_in_window');
  await button('加一步').click();
  await trigger.selectOption('cron');
  await fields.getByLabel('Cron 时间表').fill('15 2 * * *');
  await selection.selectOption('last_per_day');
  await page.locator('.react-flow__node').filter({ hasText: '每日盘' }).filter({ hasText: '每天最后一份' }).waitFor();
  await button('加一步').click();
  assert.equal(await target.inputValue(), ''); // No disks left; uploading requires an explicit choice.
  assert.equal(await button('保存并发布').isDisabled(), true);
  assert.equal(await source.inputValue(), 'repo');
  await target.selectOption('cloud');
  const uploadWarning = page.getByText(/目标网盘：异地库.*会上传.*可写的独立仓库.*目标不可用时不会自动初始化/);
  await uploadWarning.waitFor();
  await page.locator('.react-flow__node').filter({ hasText: /异地库（网盘 · 会上传）.*上一步完成后/s }).waitFor();
  await button('表单视图').click();
  await uploadWarning.waitFor();
  assert.equal(await target.inputValue(), 'cloud');
  assert.equal(await source.locator('option[value=cloud]').isDisabled(), true);
  assert.equal(await target.locator('option[value=cloud-ro]').isDisabled(), true);
  await button('加一步').click();
  assert.equal(await target.inputValue(), '');
  await target.selectOption('cloud');
  await page.getByText(/此计划暂不能开启定时.*目标仓库不能重复/).waitFor();
  await target.selectOption('cloud-timed');
  await trigger.selectOption('interval');
  await selection.selectOption('latest_in_window');
  await button('流程图视图').click();
  assert.equal(await target.inputValue(), 'cloud-timed');
  await button('预览时间表').click();
  await page.getByText('执行预览', { exact: true }).waitFor();
  await page.getByText(/复制到 归档库（网盘 · 会上传）.*每个时段最后一份/).waitFor();
  await page.getByText(/复制到 异地库（网盘 · 会上传）.*上一步完成后/).waitFor();
  assert.equal(await page.getByText(/接下来 1 次选版时间/).count(), 4);
  const previewSpec = previews.at(-1);
  assert.deepEqual(previewSpec.defaults, { timezone: 'Asia/Tokyo', missed: 'merge', retries: 5, copyRetries: 3 });
  const expectedCopies = [
    ['cloud', 'every', { trigger: 'on_success', select: 'all' }],
    ['cloud-timed', 'selected', { trigger: 'interval', seconds: 21600, select: 'latest_in_window', selectionWindow: 'since_previous' }],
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
  assert.equal(await page.getByText(/下次选版：.*2030/).count(), 4);
  assert.equal(await page.getByText('候选 4 批').count(), 4);
  await page.getByText(/复制到 归档库（网盘 · 会上传）.*下次选版/).waitFor();
  await page.getByText(/复制到 异地库（网盘 · 会上传）.*上一步完成后/).waitFor();
  await page.getByText('选版延迟：cron').waitFor();

  // Directory access and write grants can be withdrawn independently while a task remains enabled.
  cloud.rcloneRootAllowed = false;
  timedCloud.canWrite = false;
  await page.reload();
  await button('备份任务').click();
  const branchLine = name => page.locator('.muted-line').filter({ hasText: `复制到 ${name}` });
  await branchLine('异地库').getByText(/网盘目录授权已移除.*恢复授权后仍启用的任务会上传积压批次/).waitFor();
  await branchLine('归档库').getByText(/网盘仓库写入授权已移除.*上传积压批次/).waitFor();
  assert.equal(await page.getByText(/上传积压批次/).count(), 2);
  await button('暂停定时').click();
  await page.getByText(/当前配置不支持自动定时.*授权已移除/).waitFor();
  assert.equal(await button('开启定时').count(), 0);
  assert.equal(await page.getByText(/上传积压批次/).count(), 0);
  timedCloud.canWrite = true;
  await page.reload();
  await button('备份任务').click();
  await page.getByText(/当前配置不支持自动定时.*异地库.*网盘目录授权已移除/).waitFor();
  assert.equal(await button('开启定时').count(), 0);
  await button('编辑').click();
  for (const select of await page.getByLabel('保存到哪个仓库').all()) {
    assert.equal(await select.locator('option[value=cloud]').isDisabled(), true);
    assert.equal(await select.locator('option[value=cloud-timed]').isEnabled(), true);
  }
  assert.equal(await button('保存并发布').isDisabled(), true);
  await button('流程图视图').click();
  await page.getByText(/异地库.*网盘目录授权已移除/).waitFor();
  assert.equal(await button('预览时间表').isDisabled(), true);
  cloud.rcloneRootAllowed = true;
  await page.reload();
  await button('备份任务').click();
  await button('开启定时').waitFor();
  console.log('Cloud grants: narrowing warns on each active branch, permits pause and blocks reactivation until restored');
  assert.equal(await page.getByText(/下次选版/).count(), 0);
  assert.equal(await page.getByText('候选 4 批').count(), 4);
  await button('编辑').click();
  assert.equal(await copyRetries.inputValue(), '3');
  await copyRetries.selectOption('0');
  const daily = page.locator('section.step-fields').filter({ has: page.locator('.mono-id', { hasText: 'step_5' }) });
  assert.equal(await daily.getByLabel('复制哪些版本').inputValue(), 'last_per_day');
  await daily.getByLabel('何时复制').selectOption('on_success');
  await button('预览时间表').click();
  await page.getByText('执行预览', { exact: true }).waitFor();
  assert.equal(previews.at(-1).defaults.copyRetries, 0);
  assert.equal(previews.at(-1).defaults.retries, 5);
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

  const immediateBranch = task.steps.find(s => s.targetId === 'cloud');
  delete immediateBranch.schedule.select;
  delete immediateBranch.config.obligation; // Old on_success defaults remain eligible.
  for (const [id, mutate] of Object.entries({
    duplicate: copy => { copy.targetId = 'target'; },
    duplicateCloud: copy => { copy.targetId = 'cloud-alias'; },
    readonly: copy => { copy.targetId = 'cloud-ro'; },
    deniedDirect: (_, flow) => {
      const capture = flow.steps.find(s => s.op === 'capture');
      flow.steps = [{ ...capture, targetId: 'cloud-denied' }];
    },
    missing: copy => { copy.targetId = 'detached'; },
    cloudSource: copy => { copy.sourceId = 'cloud'; },
    cloudCapture: (_, flow) => { flow.steps.find(s => s.op === 'capture').targetId = 'cloud-alias'; },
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
  assert.equal(await sourceWarning.count(), 2);
  assert.equal(await page.getByText(/当前配置不支持自动定时.*目标仓库不能重复/).count(), 2);
  await page.locator('.list-entry').filter({ hasText: 'cloudSource' }).getByRole('button', { name: '编辑' }).click();
  await sourceWarning.waitFor();
  assert.equal(await button('保存并发布').isDisabled(), true);
  assert.equal(await button('预览时间表').isDisabled(), true);
  console.log('Activation guards: old on-success defaults accepted; cloud sources, inaccessible and duplicate targets gated');

  const current = {
    flowRev: task.activeRev, stepId: immediateBranch.id, batchId: 'current-batch', sourceRepoId: 'repo', targetRepoId: 'cloud',
    capturedAt: Date.UTC(2026, 4, 1), retryCount: 1, retryAt: Date.UTC(2031, 4, 1),
  };
  const old = { flowRev: 1, stepId: 'removed-step', batchId: 'old-batch', sourceRepoId: 'old-source', targetRepoId: 'cron',
    capturedAt: Date.UTC(2025, 1, 1), retryCount: 2 };
  const batches = Array.from({ length: 39 }, (_, i) => ({ ...current, batchId: `batch-${i}`, retryAt: undefined, retryCount: 3 }));
  failures.set(task.id, [current, ...batches.slice(0, 19), old, ...batches.slice(19)]);
  // A separate task has no copy steps or counters anymore; the original batch is still addressable.
  prototypes.splice(0, prototypes.length, { id: 'archive', name: '历史任务', activeRev: 2, enabled: false,
    steps: [task.steps.find(step => step.op === 'capture')] });
  failures.set('archive', [old]);
  await page.reload();
  await button('备份任务').click();
  const open = name => page.locator('.list-entry').filter({ has: page.getByText(name, { exact: true }) }).getByRole('button', { name: '失败复制' });
  const dialog = page.getByRole('dialog');
  const close = async () => {
    await button('关闭').click();
    await dialog.waitFor({ state: 'hidden' });
  };
  await open('历史任务').waitFor();
  assert.deepEqual(queries, []);
  await open('站点').click();
  await dialog.getByText(/任务已暂停/).waitFor();
  await dialog.getByText(/已重试 1 次.*自动重试已暂停.*2031/).waitFor();
  assert.equal(await button('手动补传').count(), 20);
  assert.equal(await dialog.getByText(/无待执行的自动重试/).count(), 19);
  assert.deepEqual(queries, [['flow', '']]);
  // A successful automatic retry removes an earlier row between requests. Do not skip old-batch.
  failures.get(task.id).splice(1, 1);
  const secondPage = ['flow', `?cursor=${encodeURIComponent(cursorFor('batch-18'))}`];
  const thirdPage = ['flow', `?cursor=${encodeURIComponent(cursorFor('batch-37'))}`];
  await button('下一页').click();
  await dialog.getByText(/第 1 版.*removed-step/).waitFor();
  await dialog.getByText(/old-batch.*2025/).waitFor();
  await dialog.getByText(/旧版，仅可手动补传/).waitFor();
  await button('下一页').click();
  await dialog.getByText(/batch-38.*2026/).waitFor();
  assert.equal(await button('下一页').isDisabled(), true);
  await button('上一页').click();
  await dialog.getByText(/old-batch.*2025/).waitFor();
  await button('刷新').click();
  await dialog.getByText(/old-source.*每日盘/).waitFor();
  await button('上一页').click();
  await dialog.getByText(/current-batch.*2026/).waitFor();
  assert.deepEqual(queries.slice(1), [secondPage, thirdPage, secondPage, secondPage, ['flow', '']]);
  await button('下一页').click();
  await dialog.getByText(/batch-38.*2026/).waitFor();
  await close();
  await button('开启定时').first().click();
  await button('暂停定时').waitFor();
  await open('站点').click();
  await dialog.getByText(/下次自动重试：.*2031/).waitFor();
  assert.deepEqual(queries.at(-1), ['flow', '']);
  assert.equal(await button('上一页').isDisabled(), true);
  const retry = button('手动补传').first();
  const confirmBox = page.getByRole('dialog', { name: '确认手动补传' });
  const confirmRetry = async () => {
    await retry.click();
    await confirmBox.getByRole('button', { name: '确认补传', exact: true }).click();
  };
  await dialog.locator('.list-entry').filter({ hasText: 'current-batch' }).getByText(/异地库.*rclone:test:backups\/site.*会上传备份数据/).waitFor();
  await retry.click();
  await confirmBox.waitFor();
  assert.match(await confirmBox.innerText(), /站点.*current-batch.*测试仓库.*异地库.*rclone:test:backups\/site.*会上传备份数据.*不会重新采集.*手动接管后.*不再自动重试/s);
  await page.keyboard.press('Escape');
  await confirmBox.waitFor({ state: 'detached' });
  await dialog.waitFor({ state: 'visible' });
  assert.equal(replications.length, 0);
  replicationStatus = 409;
  await confirmRetry();
  await dialog.getByText(/忙碌或批次状态已变化/).waitFor();
  await dialog.getByText(/下次自动重试：.*2031/).waitFor();
  assert.deepEqual(replications, [{ flowId: 'flow', flowRev: task.activeRev, stepId: current.stepId, batchId: 'current-batch',
    sourceRepoId: 'repo', targetRepoId: 'cloud', mode: 'online', retryFailedOnly: true }]);
  replicationStatus = 422;
  delete current.retryAt; // A manual attempt took over, even though the copy failed.
  await confirmRetry();
  await dialog.getByText(/补传未确认成功/).waitFor();
  await dialog.getByText(/已重试 1 次.*无待执行的自动重试/).waitFor();
  assert.equal(await page.getByText(/private-tool-error/).count(), 0);
  await close();

  loadError = true;
  await open('历史任务').click();
  await dialog.getByText(/加载失败/).waitFor();
  assert.equal(await button('手动补传').count(), 0);
  assert.equal(await page.getByText(/private-tool-error/).count(), 0);
  loadError = false;
  await button('刷新').click();
  await dialog.getByText(/第 1 版.*removed-step/).waitFor();
  assert.deepEqual(queries.at(-1), ['archive', '']);
  replicationStatus = 200;
  let release;
  holdReplication = new Promise(resolve => { release = resolve; });
  const posted = page.waitForRequest(req => req.url().endsWith('/replications'));
  await confirmRetry();
  await posted;
  await button('补传中…').waitFor();
  assert.equal(await button('补传中…').isDisabled(), true);
  await dialog.getByText(/关闭弹窗不会取消补传/).waitFor();
  await button('刷新').click();
  await button('补传中…').waitFor();
  await page.keyboard.press('Escape');
  await dialog.waitFor({ state: 'hidden' });
  await button('编辑').first().click(); // The editor remounts the task list on return.
  await button('返回列表').click();
  await open('历史任务').click();
  await button('补传中…').waitFor();
  assert.equal(await button('补传中…').isDisabled(), true);
  await close();
  await open('站点').click();
  const other = dialog.locator('.list-entry').filter({ hasText: 'old-batch' });
  assert.equal(await other.getByRole('button', { name: '手动补传' }).isEnabled(), true);
  const queryCount = queries.length;
  const refreshed = page.waitForResponse(resp => resp.url().endsWith('/api/v1/flows'));
  release();
  await refreshed;
  await page.locator('.feedback').filter({ hasText: /历史任务.*old-batch 补传成功/ }).waitFor();
  assert.equal(queries.length, queryCount);
  assert.equal(await dialog.getByText(/补传成功/).count(), 0);
  assert.equal(await other.isVisible(), true);
  await close();
  await open('历史任务').click();
  await dialog.getByText('暂无失败复制。').waitFor();
  assert.equal(replications.length, 3);
  assert.deepEqual(replications.at(-1), { flowId: 'archive', flowRev: 1, stepId: 'removed-step', batchId: 'old-batch',
    sourceRepoId: 'old-source', targetRepoId: 'cron', mode: 'online', retryFailedOnly: true });
  assert.equal(await button('手动补传').count(), 0);
  await close();

  // Resolve old targets from the failure itself, not from the current plan (which has no copies).
  failures.set('archive', [
    { ...old, batchId: 'removed-root', targetRepoId: 'cloud-denied' },
    { ...old, batchId: 'removed-write', targetRepoId: 'cloud-ro' },
    old,
  ]);
  await open('历史任务').click();
  const failedRow = id => dialog.locator('.list-entry').filter({ hasText: id });
  await failedRow('removed-root').getByText(/rclone:test:backups\/old.*会上传备份数据/).waitFor();
  await failedRow('removed-root').getByText(/网盘目录授权已移除.*不能手动补传/).waitFor();
  await failedRow('removed-write').getByText(/网盘仓库写入授权已移除.*不能手动补传/).waitFor();
  for (const id of ['removed-root', 'removed-write']) {
    assert.equal(await failedRow(id).getByRole('button', { name: '手动补传' }).isDisabled(), true);
  }
  assert.equal(await failedRow('old-batch').getByRole('button', { name: '手动补传' }).isEnabled(), true);
  await close();
  console.log('Cloud retries: address and upload confirmation, per-target grants and historical failures passed');

  // Completing a closed request refreshes only a reopened dialog for that same task and page.
  await open('站点').click();
  await button('下一页').click();
  await dialog.getByText(/batch-19.*2026/).waitFor();
  holdReplication = new Promise(resolve => { release = resolve; });
  await confirmRetry();
  await button('补传中…').waitFor();
  await close();
  await open('站点').click();
  await button('下一页').click();
  await button('补传中…').waitFor();
  const lastCursor = queries.at(-1);
  release();
  await dialog.getByText(/batch-19.*2026/).waitFor({ state: 'hidden' });
  await dialog.getByText(/batch-20.*2026/).waitFor();
  assert.deepEqual(queries.at(-1), lastCursor);
  assert.equal(await button('补传中…').count(), 0);

  // Finishing in the background must not discard an unrelated edit or expose a tool error.
  replicationStatus = 422;
  holdReplication = new Promise(resolve => { release = resolve; });
  await confirmRetry();
  await button('补传中…').waitFor();
  await close();
  await button('编辑').last().click();
  const name = page.getByLabel('任务名称');
  await name.fill('保留当前草稿');
  release();
  await page.locator('.feedback').filter({ hasText: /站点.*batch-20.*补传未确认成功/ }).waitFor();
  assert.equal(await name.inputValue(), '保留当前草稿');
  assert.equal(await dialog.count(), 0);
  assert.equal(await page.getByText(/private-tool-error/).count(), 0);
  console.log('Copy retries and failed copies: cursor stack, automatic removals, deleted branches, safe errors, close/reopen and background completion passed');
} finally {
  await browser.close();
  await server?.close();
}
