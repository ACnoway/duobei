# 06　Web API 与控制台交互

[设计目录](README.md) · [流程请求体](reference/flow.json) · [调度合同](03-scheduler.md)

## 控制台常用操作

- **概览**：未发布流程时，按本机节点和可写仓库的准备情况提示下一步。已有流程时，概览显示列表前四项，可直接「立即运行」或点击上次结果查看日志。完整列表和调度开关在「备份流程」。
- **存储仓库**：新建与只读导入使用不同入口。展开「查看快照」读取索引，「刷新快照」才会重新查询仓库。授权、恢复包、维护预览与解绑收在每个仓库的「权限与维护」，端点配置在列表下方。已有草稿时「继续编辑备份」不会替换其目标仓库。
- **备份流程**：默认先显示列表。「新建备份」进入表单，默认本机、可写仓库和每 6 小时；源目录需手动填写。排除规则和 SQLite 按需展开。表单与画布共用步骤字段，切换视图或侧栏页面保留当前草稿；草稿仅在当前页面内存中，不跨刷新或退出保存。
- **发布与运行**：「预览计划」可查看未来触发时间，修改执行参数后需重新预览。发布时自动请求服务端校验，成功后回到列表，调度保持暂停。仅符合[本机定时采集](03-scheduler.md#local-clock)范围的流程可启用调度。手动启动后自动打开本次运行的日志，不改变定时开关。
- **加载与异常**：概览加载节点、仓库、流程、运行和目的地摘要；其他页面仅在进入时请求相关数据。实时事件刷新当前页面，部分请求失败时保留已有数据并提供重试，不把业务接口错误当作登录失败。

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
| 概览 | 哪个站点离最近可恢复版本最远 | 分开显示最近完整采集、各目的地最新源数据时间与最近恢复演练。点击缺口进入对应批次 |
| 节点 | A 能否把数据送到 B | 网络跳点、工具版本、目录、容量、脚本开关和授权来源。在线但目的不可达单独标注 |
| 存储 | 能否直接使用仓库 | 导入与新建分入口。只读徽标、写入与维护双开关，展示后端保护实测值和自动降级预算 |
| 流程 | 哪个时间点把哪份数据送到哪里 | 列表查看状态与下次运行时间，编辑默认使用表单，画布可连线并编辑步骤参数 |
| 运行 | 哪个批次在哪个分支失败 | 以批次或运行切换，逐步查看尝试、输入、日志和副本证据，提供局部重试与取消 |
| 恢复 | 某个版本还在哪些位置 | 先选批次再选可用来源。P1 提供完整快照恢复，P3 提供逃生资料，P4 增加文件树与归档重组 |
| 设置 | 断电后会不会自动继续，谁能删数据 | 解锁模式、上次自备、维护权限、审计、告警。密钥异常和灾备暂停持续置顶 |

**双视图约束**　页面只持有一个规范化草稿，布局、选中项和运行进度另存。相互切换不请求发布。拖拽连接与表单选前置步骤调用同一编辑命令。不可表达的步骤显示只读详情并保留原值。保存冲突允许对照差异，禁止覆盖远端新版本。键盘可在表单完成全部首版操作，风险和状态同时使用文字与图标。

**组件验收**　用样例连续执行画布改时间、表单改预算、画布移动卡片、刷新和回放旧批次。断言执行摘要仅前两次改变、依赖不丢、预览来自服务端、旧执行仍引用原版本。另测未解锁、空节点、部分失败、事件断线、混合语言长路径和窄屏表单。
