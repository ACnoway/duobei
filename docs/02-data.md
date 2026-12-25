# 02　SQLite 模型、事务和演进

[设计目录](README.md) · [可执行核心 DDL](reference/core.sql) · [调度规则](03-scheduler.md)

## v12 升级：独立的远端手动备份记录

`0012_remote_captures.sql` 新增 `remote_captures`，不迁移本机仓库、不启用旧任务、不保存密码或工具输出。记录所有者、节点、代次、发起连接、目录、原生 ID、请求键、状态、创建与结束时间、结果序号及成功快照 ID。请求键按所有者和节点唯一。`finished_at IS NULL` 的两条部分唯一索引分别独占节点与原生仓库 ID；`unknown` 也占用。已在 `repositories` 登记的同 ID 不予派发，远端占用中也禁止本机登记同 ID。设备上其他程序及外部挂载仍需管理员隔离。

预留与审计同事务，确认接受后先提交 `running` 再传 start；网络与 Restic 不在数据库事务内。写入可确认的成功或失败结果与释放占用原子完成。记录不产生 `flows`、`jobs`、`batches` 或 `replicas`，不得当作面板可恢复证据。见[对账约定](04-agent.md#profile-capture)。升级前备份数据库和密钥；回退须恢复升级前的配套备份，不能用旧版打开 v12，且须单独核对远端未决任务。

## v11 升级：失败复制的重试时点

`0011_copy_retries.sql` 为 `deliveries` 增加 `retry_count`（已启动的自动重试次数，不含首次和手动补传）与 `retry_at`（可再次派发的 UTC 毫秒时点）。升级后均为 0 和 NULL，不激活历史失败项，不改已有时钟。回退须恢复升级前的数据库和配套密钥，旧程序不能直接打开 v11。

只有 `required=1` 且已固定源副本的 `failed` 项可带时点。失败收尾、写入下次重试时间及释放锁同事务提交。派发时复查原版本、启用状态、系统暂停、时点与次数；`failed → transferring`、清空时点、自动重试计数递增、登记固定输入与取得资源同事务提交，冲突全部回滚。旧版时点即使保留也不再生效。手动接管不递增计数，后续失败不再排期。见[重试范围](03-scheduler.md#copy-retry)。

## v10 升级：独立复制时钟

`step_schedules.armed_at` 是定时复制分支首次启用的 UTC 毫秒时间。无显式锚点时按它计算固定间隔及日历，`cursor_at` 初值为启用时间，之后是最后完成选版的计划时点，`next_at` 是下次选版时间。暂停不重置复制时钟。v9 的单步和立即复制不改动，旧原型分支不自动启用。先备份数据库和匹配密钥；回退需恢复升级前的配套备份，不能直接使用旧程序打开 v10。

每个候选都先以 `waiting_window`、`required=1` 固定到原批次和源副本。选版事务按版本、步骤、原游标与时点、启用状态和系统暂停状态复核，选中转 `pending`，未选转 `skipped` 并置 `required=0`；有候选的窗口同时写入 `schedule_windows`，键包含版本和触发毫秒。空窗只推进时点。选版不获取仓库锁；后续派发复用原有持久化锁及输入校验。详见[复制时钟](03-scheduler.md#copy-clock)。

## v9 升级：固定复制输入

`deliveries.source_replica_id` 引用采集成功时登记的源副本。旧记录保持 NULL，不追溯派发。v8 已启用的单步任务保持原定时。升级前备份数据库与配套密钥，旧程序不能直接打开 v9 数据库。

定时采集的副本、每个直接复制分支的必达记录（`pending`）和采集成功状态同事务提交。仅当前启用版本的待传项可自动抢占；`transferring` 与运行、固定输入和锁一起提交。确认成功转 `verified`，失败转 `failed`，未确认不自动重发。详见[调度约定](03-scheduler.md#local-clock)。

## v8 升级：本机采集时钟

`0008_capture_clock.sql` 在 `flow_versions` 增加 `defaults_json`，随版本保存时区、错过窗口策略和重试配置；`step_schedules.dispatch_error` 保存脱敏的派发阻塞原因。旧版未存默认值，迁移不猜测原时区，保留规则和历史游标，清空计划时间并暂停流程。旧流程需确认并重新发布后才能启用。`system_state` 缺省时补入未暂停行，已有灾备暂停不变；运行时无法读取该行则禁止派发。

`next_at`、`cursor_at` 为 UTC 毫秒。派发以版本、步骤和原 `next_at` 条件更新，和运行记录、尝试、仓库写锁、事件、作业一起提交；`cursor_at` 指上次已派发时点，不表示备份成功。真实结果看作业及完整快照。升级前保留数据库与配套密钥，旧程序不可直接打开 v8 数据库。

## 实体和关系

```mermaid
erDiagram
    ENDPOINTS ||--o{ REPOSITORIES : hosts
    FLOWS ||--o{ FLOW_VERSIONS : publishes
    FLOW_VERSIONS ||--|{ FLOW_STEPS : defines
    FLOW_STEPS ||--o{ STEP_DEPENDENCIES : requires
    FLOW_VERSIONS ||--o{ FLOW_RUNS : triggers
    FLOW_RUNS ||--|{ STEP_RUNS : groups
    STEP_RUNS ||--o{ ATTEMPTS : retries
    STEP_RUNS ||--o{ STEP_INPUTS : fixes
    STEP_RUNS o|--o| BATCHES : captures
    BATCHES ||--o{ REPLICAS : stored
    REPOSITORIES ||--o{ REPLICAS : contains
    REPLICAS ||--o{ CHECKS : verifies
    BATCHES ||--o{ DELIVERIES : selects
    REPLICAS ||--o{ STEP_INPUTS : supplies
```

核心 DDL 面向空库验证。它覆盖主干约束，下面的配套表和业务校验由对应阶段迁移补全。示例使用短 ID，实际由 Server 生成不含路径信息的不透明 ID。内部时间为 UTC Unix 毫秒，接口用带时区的 RFC 3339，容量为字节。每条连接开启外键，写事务短小，工具运行和网络请求都在事务外。

| 概念 | 主键与含义 | 必须避免的混淆 |
| --- | --- | --- |
| endpoint / repository | 端点是访问方式。仓库绑定具体物理位置，离线归档目录也有独立绑定 | 同一桶中可有多个仓库。导入别名解析成同一 physical_key。复制出的物理仓库可能具有相同 native_id |
| flow / version / layout | 版本由 flow_id、rev 唯一确定。步骤 ID 跨版本稳定，位置按独立 layout_rev 更新 | 执行参数改变必须发新版本。移动画布不重新排期，已删除步骤的 ID 不复用 |
| flow_run / step_run | 一次触发只包含本轮应运行的步骤。同一步骤一次触发对应一个 step_run | 未来一周的任务不占用当前运行。多个输入由 step_inputs 固定 |
| batch / replica | batch 对应一次采集或导入。replica 对应该批在某一仓库的实际快照或归档清单 | 使用完整快照 ID 或签名清单路径，不能用展示用短 ID 或日期当唯一标识 |
| delivery | 稳定分支、目标、批次唯一，rev 保存第一次决定交付时的版本 | 选版和交付分开。成功回执有唯一输出。多个尝试不增加副本计数 |
| attempt / hold / event | 尝试关联设备、租约和单调序号。hold 记录正在操作的物理仓库 | 清理保护可跨周，执行读写锁只覆盖实际操作。未知结果的操作继续持锁 |

### 例子

A 的周一采集产生批次 b1，B 保存快照 sB1。C 的独立仓库记录 sC1，D 读取超时。周二已生成 b2。周三补传时，新 attempt 仍引用第一批 step_inputs 指向的 B 副本。D 校验成功后只写入 b1 对应的 D 副本。查看周二需要 b2 的实际位置，不能按 D 最后上传时间排序取最近一份。

## 数据一致性

| 事务 | 一起提交的写操作 | 提交前的检查 |
| --- | --- | --- |
| 发布 | 新版本、步骤、依赖、计划、活动版本指针、审计 | 对比当前版本与 If-Match。规范化后计算摘要。检查拓扑、输入类型、资源归属、路径与目的地变化 |
| 时间触发 | 插入唯一 trigger_key、运行、选版结果、输入引用、下一触发时间和事件 | 在待执行窗口内重查活动版本。相同触发键已存在即返回已有运行 |
| 派发 | 创建 attempt、占用所有仓库、写待发事件 | 单写事务检查读写冲突、节点配额、权限版本和设备代次。若任何一项不符则整体回滚 |
| 结果 | 插入去重事件、更新 seq、保存副本和证据、交付状态、释放锁、生成后继事件 | 对比设备、attempt、epoch 与序号。结果不明不能释放，迟到事件只进入对账 |
| 清理 | 先标记待清理集合与独占锁。工具结束后另一个事务记录实际结果 | 重新计算保护集合并比对预览摘要。中途崩溃需重新列举仓库，不根据调用已发出推断删除成功 |

SQLite 唯一索引只能阻止两个写锁，读写互斥还要在同一个 `BEGIN IMMEDIATE` 事务内检查所有现有 holds。依赖外键阻止跨版本，任意长度的环由拓扑排序拒绝。副本链需要检查 parent_replica 与当前副本属于同一物理目的地且不成环。仓库 ID、密钥引用和不可变标签不原地改为另一目标。

### 快照索引

首次导入先以只读方式探测并列举快照，成功后将新凭据、仓库和首批索引一起提交。已登记仓库刷新先取得 `maintenance_holds` 独占锁，遇到冲突返回 `409 REPO_BUSY`。复核本机节点、路径、凭据和 Restic 原生仓库 ID 后才同步。导入仓库始终使用 `--no-lock`，缓存放在工作目录。

刷新按仓库和完整快照 ID 去重，只补录未知快照，不重写既有副本状态，也不把未列出的历史当成已删除。快照 ID 或时间异常、索引写入失败时整批回滚，不用当前时间代替历史采集时间。外部工具执行期间不持有数据库事务。

### 本机复制的事务边界

绑定流程的复制在一次事务中固定 `step_inputs`、登记运行和尝试并取得 `repo_holds`。不绑定流程时没有可关联的尝试，复用 `maintenance_holds`，同一 `copy_` 标识独占两端。成功时把副本、证据、绑定步骤的交付和终态、释放两端锁一起提交。外部操作出错或登记回滚时，用独立于 HTTP 请求的短事务记录失败并释锁，不覆盖之前已成功的交付。

SQLite 回滚不会撤销已复制的快照或分卷。异常退出或失败收尾事务本身无法提交时，先核对外部进程、两端实际内容、运行记录和持锁者，再处理遗留锁。升级不会自动改写历史 `running` 记录。

## 配套表与保留策略

| 阶段 | 建议补充的表和关键字段 | 生命周期 |
| --- | --- | --- |
| P1 | sessions(token_hash, user_id, expires_at)、schema_migrations(version, checksum)、request_keys(actor, route, key, body_hash, result_ref) | 会话可撤销。幂等结果不含明文恢复包或口令。迁移记录永久保留 |
| P1 | repository_aliases(endpoint, locator, repo_id)、credential_versions(id, version, sealed_value, key_version)、maintenance_plans(id, digest, expires_at, actor, state) | 解绑用软删除。旧解密材料保留至无引用且已有独立恢复资料 |
| P2 | enrollments(token_hash, expires_at, used_at)、device_sessions(node, generation, connection_id)、hook_versions(id, rev, digest, sealed_body)、hook_runs(attempt, phase, state, exit_code) | 注册码单次消费。脚本日志只留脱敏摘要与受限日志引用 |
| P2 | schedule_windows(step, rev, start, end, state)、protections(replica, reason, ref_id)、delivery_attempts(delivery_key, attempt_id, outcome) | 唯一窗口去重。保护随选版、恢复或补传事务变化，禁止按年龄清空 |
| P3 | archive_parts(set_id, ordinal, bytes, sha256, remote_path, verified_at)、kit_exports(repo, key_ids, exported_at, actor)、notifications(dedupe_key, state, next_at) | 清单签名在仓库独立保存。分卷断点与同一 set_id 绑定。恢复包只存审计信息 |
| P4+ | restore_jobs(batch, source, dest, state)、chain_members(chain, version, predecessor)、roles、resource_grants | 恢复临时文件有到期时间，保留依赖不能被日志清理误删。实际多用户界面另定版本 |

## 仓库互斥（迁移 0007）

`maintenance_holds(repo_id, holder_id, created_at)` 表示单仓独占维护。数据库触发器让它与 `repo_holds` 以及 `restore_jobs` 中未终结的读取双向互斥。恢复可与普通读并行，不可与写并行。仅 `succeeded`、`failed`、`canceled`、`cancelled` 是恢复终态；新状态默认保留保护。解绑在同一条更新中检查这三类占用。

手动维护以同一事务确认预览摘要、抢占计划并申请锁；自动清理也必须先取锁。外部工具运行时保留已提交的锁而不长期占用数据库事务。维护仅凭本次持有者标识释放锁。进程异常退出或终态更新失败时，先核对任务、外部进程、实际仓库与索引，再人工对账，不按超时自动解锁。

## 迁移与回退

1. 启动前校验迁移校验和、版本和空闲空间。只允许一个迁移者，先制作一致性数据库副本并记录对应主密钥版本。
2. 先扩表、分批回填、检查行数和外键，再切换读写。破坏性删除列延后到已验证回退路径的版本。旧二进制遇到更高 schema 版本应停止写入。
3. 失败时停止派发，恢复匹配的二进制和数据库副本，再对账外部仓库与 Agent。数据库回退无法撤销已完成的云端操作。
4. 列表按 (时间, ID) 游标分页，日志按 attempt 分段，定期归档已确认的事件。对账未结束、仍在重试或有审计保留要求的数据先排除。
