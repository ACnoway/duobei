# 06　Web API 与控制台交互

[设计目录](README.md) · [流程请求体](reference/flow.json) · [调度合同](03-scheduler.md)

## 控制台常用操作

- **概览**：还没创建任务时，按「1. 启用本机 → 2. 准备仓库 → 3. 创建备份任务」引导下一步。已有任务时显示前四项，可以直接「立即备份」或点上次结果查看日志；完整列表和定时开关在「备份任务」。
- **存储仓库**：「新建仓库」和「导入已有仓库」分开入口。展开「查看快照」只读面板索引，点「重新读取仓库」才会重新查询磁盘仓库。写入/清理开关、恢复包、清理预览和移除绑定收在「权限与更多操作」里；导出恢复包与确认清理都在页内使用遮罩密码框二次验证，不使用浏览器明文弹窗。「远程存储地址」折叠在列表下方，支持「测试连接」并展示中文诊断结论。
- **备份任务**：默认先显示列表。点「新建备份」进入表单，默认本机、可写仓库和每 6 小时，需要手动填写要备份的目录；跳过规则和 SQLite 数据库按需展开。表单视图与流程图视图共用同一份草稿，切换视图或侧栏页面会保留草稿（仅保存在当前页面内存中，不跨刷新或退出保存）。
- **发布与运行**：「预览时间表」可查看接下来的触发时间，改动执行参数后需要重新预览。点「保存并发布」会自动请求服务端校验，成功后回到列表，自动备份默认保持暂停。只有符合[本机定时采集](03-scheduler.md#local-clock)范围的任务才能点「开启定时」。点「立即备份」会自动打开本次运行的日志，不改变定时开关。
- **恢复数据**：选择仓库和版本，或从「存储仓库 → 查看快照 → 恢复此版本」直达。只读索引，直达的版本如果已消失，不自动换成最新版本。选中后先核对时间、编号和完整性，再点「浏览文件」或「整份恢复」。离线归档需要单独解包，已清理的版本不可操作。
- **浏览文件**：只列当前目录的直接子项，每页 50 条。支持前后翻页、返回上一级、回到根目录和原地重试；空目录也能返回。只有普通文件提供下载，浏览器会先接收完整文件再保存。切换版本会清空目录、翻页位置和目标目录，并取消未完成的浏览器读取。
- **整份恢复**：输入服务器允许范围内的空目录，核对版本与目的地后再提交。请求同时携带 `repoId`、`replicaId`、`snapshotId` 和 `targetDir`。作业卡单独显示本次来源、目标和状态，切换侧栏再回来仍可查看；查询失败可重新查询，不会重复发起恢复。页面刷新或退出不保留作业卡，也不会取消已提交的作业。
- **加载与异常**：概览会加载设备、仓库、任务、运行记录和最新可恢复摘要；其他页面按需加载。实时更新连接后会刷新当前页面；部分请求失败时保留已有数据并提供重试，不会把普通接口错误当成登录失效。

## 本机定时采集接口

- `GET /api/v1/flows` 的每项及详情中的 `flow` 包含 `defaults`。列表与详情的 `steps[]` 返回 `schedule`、可选 `nextAt`（UTC 毫秒）和 `dispatchError`。编辑器回填时区、补跑策略、锚点、表达式、周期及选版字段。
- `PATCH /api/v1/flows/{id}/state` 提交 `{"enabled":true}` 或 `{"enabled":false}`，控制台携带当前版本 `If-Match: "v2"`（示例）。版本过期返回 412；超出[本机时钟范围](03-scheduler.md#local-clock)返回 422 `SCHEDULE_UNAVAILABLE`。升级前的版本缺少时区，需重新发布。
- `schedule:<版本>:<原计划毫秒>` 为系统保留的触发键，手动请求不能指定。`capture.changed` SSE 不携带业务内容，收到后重新查询流程和运行列表。`dispatchError` 表示还未派发；已派发的运行失败查对应作业与日志。

## 通用约定

首版同源部署，基址 `/api/v1`。除初始化、登录、最小存活探针外均需认证。浏览器采用安全会话 Cookie，变更操作校验来源与 CSRF 令牌。敏感操作要求近期再次认证。节点注册和控制通道使用独立的 /agent/v1 路径和设备身份。权限判断始终在服务端与 Agent 复核。

- JSON 使用 camelCase，时间带偏移。成功单条直接返回对象，集合用 items、nextCursor。默认 50 条，上限建议 200。日志和事件可按游标继续读取。
- 创建运行、重试、导入、恢复、导出和执行维护要求 Idempotency-Key。相同操作者、路由和键且请求摘要相同返回同一资源，正文不同返回 409。仅存响应引用，秘密不进入缓存。
- 编辑已发布对象要求 If-Match。规则改变发新版本，布局有自己的 ETag。冲突 412 返回当前版本和可合并的字段路径。异步操作 202 返回 jobId 和 statusUrl，完成后通过查询或 SSE 取得结果。
- 401 会话无效，403 无权限，409 目标冲突，422 计划不合法，423 密钥库未解锁或资源隔离，429 节流。错误带 code、message、field、stepId、requestId、retryable。不得回显后端 URL 中的凭据。

首次启动从服务端数据目录下的 `setup.token` 读取一次性令牌；启动日志只显示文件位置。令牌文件不可读、内容无效或创建失败时服务拒绝启动。请检查目录权限，确保只有服务账户可以读取令牌。未初始化时如需重置，请先停服，移走失效文件再启动。

受保护的写请求优先使用 `duobei_session` Cookie，此时即使反向代理附带 `Authorization`，也必须发送登录响应中的 `X-CSRF-Token`（值取 `csrfToken`）。仅用 Bearer 认证的请求不需要此头。

## 接口分组

下表省略基址。逐阶段实现，后续操作由能力列表控制，不在首版展示无效按钮。

| 阶段 | 方法与资源 | 关键输入 → 输出及副作用 |
| --- | --- | --- |
| P1 | POST /setup、/sessions，DELETE /sessions/current | 首次本机初始化令牌、登录或退出 → 账户摘要及会话。禁止二次初始化 |
| P1 | GET /system，POST /vault/unlock、/vault/lock | 返回版本、功能、锁定状态与就绪原因。解锁成功先对账，不重放已完成任务 |
| P1 | POST /nodes/local，GET /nodes、/nodes/{id} | 预置 Agent 配对 → 身份、能力、心跳和可用目录。重复调用返回已有节点 |
| P1–2 | POST /credentials，PUT /credentials/{id} | 类型、通过 HTTPS 提交的新秘密 → 引用、版本、更新时间。禁止取回明文 |
| P1–2 | POST /endpoints、/endpoints/{id}/probes | 访问方式、非敏感配置、凭据引用、runnerId、测试范围 → 实测能力与失败原因 |
| P1–2 | POST /repositories/imports、/repositories | 分别导入和初始化。使用当前用户的本机端点，`password` 和有效的 `secretRef` 二选一。导入只读检查，新建验证目标为空。导入响应含 `repository` 和 `importedSnapshots`；新版幂等键重放保留首次导入数量，旧键按当前索引计数 |
| P1–2 | GET /repositories/{id}/snapshots，POST /repositories/{id}/snapshots/refresh | GET 只读面板索引。旧 `?refresh=true` 返回 405，改用 POST 刷新，无需请求体；Cookie 会话必须带 CSRF 头。两者成功均返回按采集时间倒序的 `items` |
| P1–2 | PATCH /repositories/{id}/grants，POST /repositories/{id}/detach | 修改 canWrite、canMaintain、凭据引用及 grantRev。解绑有活动任务则先显示阻塞项 |
| P1–3 | POST /flows/preview、/flows，PUT /flows/{id}，GET /flows/{id} | 见样例。预览无副作用，创建初始暂停，发布返回 flowId、rev、ETag 与校验摘要 |
| P1–3 | POST /flows/{id}/runs、/restores，GET /jobs/{id} | flowRev、stepId、batchIds 或 replicaId、目标节点及空目录 → 异步作业。恢复须独立校验目标写权限 |
| P2 | POST /nodes/enrollments、/nodes/{id}/revoke | 能力上限、到期时间 → 仅展示一次配对信息。吊销后禁止续约 |
| P2 | GET /hooks，POST /hooks、/hooks/{id}/versions | 生效节点、脚本正文、超时、运行身份 → 不可变版本及摘要。节点能力通过只读接口显示 |
| P2 | GET、PUT /flows/{id}/layout，PATCH /flows/{id}/state | 独立布局修订号。启停时返回将受影响的计划，暂停不默认取消正在运行的任务 |
| P2–3 | GET /runs、/runs/{id}、/events，POST /step-runs/{id}/retry、/attempts/{id}/cancel | 重试按失败输入子集，取消返回待确认状态。SSE 支持 Last-Event-ID，过期后重取详情 |
| P3 | GET /batches/{id}/replicas，POST /repositories/{id}/kits | 同批副本、验证证据、所需工具。重新认证后生成限时单次下载，不写长期公开链接 |
| P3 | POST /maintenance/previews、/maintenance/executions | 仓库、目标 ID、策略 → previewId、摘要、排除原因、到期时间。执行要求摘要匹配、再次鉴权和独占复查 |
| P3–4 | GET /audit、/notifications，POST /notifications/tests | 操作者、时间和资源过滤 → 事件或测试投递 ID。告警无法投递时保留原始故障 |
| P4 | GET /replicas/{id}/entries，POST /downloads、/self-backups | 分页浏览、授权单文件下载、一致性自备。文件树请求固定副本，拒绝越界路径 |

文件树示例：`GET /replicas/{id}/entries?scope=children&path=%2F&cursor=0&limit=50`。`scope=children` 只返回直接子项，不含目录自身与更深层后代；`items`、`total` 和偏移量 `nextCursor` 均按该层计算，末页 `nextCursor` 为 0。省略 `scope` 保持原有 Restic 列举行为（根目录递归），其他非空值返回 422。`POST /downloads` 发送同一 `replicaId` 和条目完整路径 `filePath`。

### 一次编辑与故障处理

[flow.json](reference/flow.json) 是发布请求体，示例 ID 指向虚构的 A、B 节点与三个仓库。前端先请求预览，再保存并显式启用。requires 存执行依赖，sourceId 指向读仓库。review 汇合的是该批实际要求的校验，weekly 没选中某批时无需伪造一条成功记录。未关闭的选版窗口仍受保护。

```json
{
  "code": "SELECTION_CONFLICT",
  "message": "每批必达不能只传最后一份，请改为全部待传或仅对选中批次必达。",
  "field": "steps[2].config.obligation", "stepId": "weekly",
  "requestId": "req82", "retryable": false
}
```

运行详情响应节选。上次恢复验证留空时界面明确显示“尚未演练”。

```json
{
  "runId": "run8", "flowRev": 1, "state": "partial_failed",
  "deliveries": [
    {"stepId": "daily", "batchId": "b1", "state": "verified", "replicaId": "rc1", "restoredAt": null},
    {"stepId": "daily", "batchId": "b2", "state": "failed", "errorCode": "RATE_LIMITED"}
  ]
}
```

点击重试只提交 b2，Server 校验权限和不可变输入。若目标已换仓，返回 TARGET_CHANGED 并引导创建新的显式复制。禁止自动把旧任务改为复制最新版本。

## 页面与状态

| 入口 | 首屏需要回答的问题 | 关键交互与异常 |
| --- | --- | --- |
| 概览 | 最近可恢复的数据是多久前的 | 分开显示任务状态、各仓库最新备份时间与距今多久；首次使用提供三步引导 |
| 设备 | 这台机器装好工具没、是否在线 | 启用本机、生成接入码（支持一键复制命令）、查看工具状态与停用设备 |
| 存储仓库 | 仓库能不能直接用 | 新建与只读导入分开入口；写入/清理双开关、页内密码框导出恢复包与清理预览、远程存储测试连接 |
| 备份任务 | 什么时候把哪份数据存到哪里 | 列表查看定时状态与下次备份时间；编辑默认表单视图，可切到流程图视图连线和调整位置 |
| 运行记录 | 某次备份成没成、报错是什么 | 查看脱敏日志与「当时配置」（只读回看历史版本，不重跑） |
| 恢复数据 | 哪个版本还能下单个文件或整份恢复 | 从快照列表直达，逐层浏览并下载普通文件，或恢复到空目录；整份作业可重新查询状态 |
| 自定义脚本 | 哪台设备在什么时机运行脚本 | 脚本正文加密保存，是否允许运行只能由目标设备本机决定 |
| 高级功能 | 扩展引擎和跨平台能力状态 | 增量归档链、数据库模板、文件直接同步预览、无 Agent SSH、流程模板、跨平台差异与加密中继 |
| 设置 | 重启会不会自动解锁、谁动过什么 | 密钥库解锁模式与轮换、备份面板数据、Webhook 失败通知、巡检与自动清理统计、操作记录 |

**双视图约束**　页面只持有一个规范化草稿，布局、选中项和运行进度另存。相互切换不请求发布。拖拽连接与表单选前置步骤调用同一编辑命令。不可表达的步骤显示只读详情并保留原值。保存冲突允许对照差异，禁止覆盖远端新版本。键盘可在表单完成全部首版操作，风险和状态同时使用文字与图标。

**组件验收**　用样例连续执行画布改时间、表单改预算、画布移动卡片、刷新和回放旧批次。断言执行摘要仅前两次改变、依赖不丢、预览来自服务端、旧执行仍引用原版本。另测未解锁、空节点、部分失败、事件断线、混合语言长路径和窄屏表单。
