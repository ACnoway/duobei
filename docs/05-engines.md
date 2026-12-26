# 05　备份引擎、应用采集和恢复格式

[设计目录](README.md) · [调度与依赖](03-scheduler.md) · [恢复演练](07-operations.md)

## 引擎合同

Server 下达带类型、固定输入、授权和资源预算的计划。Agent 用本机适配器生成参数数组，除显式授权的脚本外禁用 Shell 拼接。逐行解析结构化输出，限制单行长度、日志总量、进度频率与敏感字段。

```go
type Engine interface {
    Probe(ctx context.Context, spec ProbeSpec) (Capabilities, error)
    Execute(ctx context.Context, spec Operation, emit func(Progress)) (Result, error)
    Inspect(ctx context.Context, ref ArtifactRef) (Evidence, error)
}
```

| 记录 | 必要字段 | 约定 |
| --- | --- | --- |
| ProbeSpec | endpointID、runnerID、location、readOnly、scope | 导入只读检查与新建写入探测是两个操作，前者不允许创建测试文件 |
| Operation | op、batchIDs、inputRefs、target、policyRev、budgets、credentialRefs | 输入是实际副本和完整快照 ID。凭据在启动前注入，配置中无明文 |
| Capabilities | toolVersions、list、read、write、lock、maxPartSize、lastProbe、evidence | 未测试的能力保持 unknown。按实际存储、路径、节点及访问身份区分 |
| Progress | attemptID、seq、stage、processedBytes、uploadedBytes、totalBytes | 总量未知时不展示百分比。扫描字节和实际上传字节分开 |
| Result | outcome、exitCode、artifacts[]、evidence、retryClass、safeMessage | 允许部分输入成功。进程成功和副本验证通过分别提交 |

### 工具选择与错误处理

| 操作 | 首选工具 | 产物和异常 |
| --- | --- | --- |
| capture | Restic backup，按批次写稳定标签 | 成功需确认新快照归属。退出码 3 标记 incomplete，保留事实但不能进入选版。缺失 ID 先列举对账 |
| replicate | Restic copy 指定源 ID 到独立目标 | 初始化目标时评估复用分块参数。保存真实目标 ID。已复制跳过时仍核实对应关系，禁止把目标最新快照当作结果 |
| verify | inspect、Restic check、数据回读、隔离恢复 | 记录证据范围。结构检查不等于读取全部数据。对采样报告覆盖率，不能代替全量证据 |
| archive | 快照文件树或临时独立仓库 → 分卷 → Rclone | 失败按同一个归档集合重试，预算不足暂停。读回失败保留本地与已传分卷 |
| restore | Restic restore 或已校验归档解包 | 恢复到独立空目录，不经用户确认不覆盖、不启动生产容器 |
| maintain | Restic forget 指定 ID 后按需 prune | 独立维护凭据。分阶段记录结果，回收失败时不重复删除已不存在的快照 |

相关工具行为见 [Restic 结构化输出](https://restic.readthedocs.io/en/stable/075_scripting.html)、[备份退出码](https://restic.readthedocs.io/en/stable/040_backup.html#exit-status-codes)、[仓库复制与检查](https://restic.readthedocs.io/en/stable/045_working_with_repos.html)。

## 既有仓库与新建存储池

导入已有仓库时，只读列举和恢复先用后端只读账户或只读挂载验证，缓存另放。需要无锁读取时，限定在经当前工具版本验证的只读命令且避开外部维护时段。无法确认安全则阻断该操作，不能自动修锁、初始化或探测写入。解除绑定只标记 detached。导入的历史按原生仓库身份与完整快照 ID 去重，默认排除在自动清理外。

新建池时，B 为每个流程分配独立子路径和凭据。P2 使用部署模板启动受控 HTTPS rest-server，B 本机维护路径与 A 访问路径指向同一个物理仓库。验证 A 可以写新快照但不能删除或篡改旧备份，另测锁操作。P4 由 Agent 托管生命周期。普通本地文件系统写权限可能同时允许删除，界面要分别显示面板权限和后端实测保护能力。[rest-server 使用说明](https://github.com/restic/rest-server)

## Docker、SQLite 与脚本时序

1. 选择允许的 bind mount，定义源到恢复相对路径的映射、排除项、SQLite 文件、容器与健康探针。配置重建材料中用命名引用标记需另行提供的应用密钥。
2. 在线模式用 [SQLite 在线备份 API](https://www.sqlite.org/backup.html) 生成一致副本，校验后按原相对路径代入。仅排除该数据库对应的活动文件和 WAL、SHM、journal。目录与数据库需同一时点时改用维护窗口。
3. 维护模式预检容量、权限、剩余窗口及时间预算。先预复制大目录，记录原本运行的服务和启动依赖，设置不依赖 Agent 的本机复服计时器。未安装独立守护或 Docker 部署缺少必要授权时，不允许执行停服步骤。
4. 运行已授权前置脚本，停写前再次检查时间。优雅停写，在本地做文件系统快照或静止状态下核对并补齐变化和删除项，固定数据库与附件版本。预留重启时间，超时舍弃不完整批次。仅重启本次停止的服务，健康检查后解除计时器。失败告警并记录实际停服时间。
5. 站点健康后再向 B 传输固定数据。成功后置脚本对应步骤成功时才运行。收尾脚本在失败、取消时也尝试，不能替代独立复服机制。后置失败保留有效快照，允许仅重跑脚本。下游补传不重跑采集。
6. 脚本按版本固定解释器、参数、工作目录、身份和超时。禁止继承工具环境或设备密钥。Agent 终止整个超时进程组，回执不明时先查执行记录。内置模板只开放结构化参数，自定义脚本在每个节点显式启用。

### 本机执行的网盘仓库

支持[面板管理的网盘连接](06-console.md#cloud-setup)和管理员预设两种来源，默认均为空。面板只接受固定服务模板，不接收任意后端、端点 URL、命令参数或配置文件。已有本机工具优先；缺少时显式请求安装固定版本 v1.76.1，限 Linux、macOS、Windows 的 amd64 / arm64。通过受限 HTTPS 下载官方 ZIP，禁止跳转，校验内置 SHA-256、指定文件及版本，在数据目录下 `tools/` 原子安装。需要该目录可写且可执行，不写系统 PATH，不安装到远程 Agent。下载受网络与超时限制，离线时可由管理员在 PATH 中预装。面板安装仅用于仓库相关操作，不替换独立的原文件同步工具。

面板连接以 `duobei_rclone_v1` 专用凭据保存在现有 Vault：名称为公开的 `连接名:目录`，账号、区域与密钥在密文中。目录验证仅执行只读列举；WebDAV 应用密码先经 `rclone obscure -` 标准输入转换，再加密保存。执行时按授权根解密，仅注入对应 Rclone 或 Restic 子进程环境，隔离原有 `RCLONE_*` 和配置文件。特权用户仍可读取进程环境。重启只载入授权引用，密钥库锁定时不能取出凭据。旧连接不迁移。

通用 WebDAV 的 HTTPS 接入点也在 Vault 密文中；更新凭据不允许更换账号、接入点或目录。面板为每次操作启动仅监听回环的临时转发器，Rclone 使用 WebDAV `headers` 参数携带临时访问令牌。转发器固定目标与目录、校验证书、禁止重定向，每次新连接按 `internal/outbound` 的地址策略检查与拨号，不使用系统代理。使用支持 WebDAV 自定义请求头的 Rclone；内网接入点及填写示例见[控制台](06-console.md#cloud-setup)。

管理员预设通过 `--rclone-roots` / `DUOBEI_RCLONE_ROOTS` 指定，逗号分隔专用根（如 `drive:backups,r2:bucket/backup`）。每个仓库为根下一个子目录，禁止临时连接串、绝对路径、点段和嵌套根。执行端点仍为已启用的本机；物理键按网盘远端及路径区分，不将远端地址解析为本机路径。网盘授权配置必须单独保管，不能用多个别名或大小写变体指向同一物理仓库，不能映射回本机受保护目录。

新建先用 Rclone 只读列目录，目标非空或无法判断时阻断；只允许在可读的专用根下创建。导入走 Restic 只读探测，禁止初始化。实际读写走 Restic 原生 Rclone 后端，包括本机单步采集、从本机硬盘复制固定快照、刷新索引、浏览、下载和恢复。取消管理员预设的根授权并重启后不得再经该后端访问；面板索引保留。暂不支持网盘清理或以网盘为复制源。不把连通性检查当成读写、锁或可恢复性证明。

[硬盘到网盘复制](03-scheduler.md#cloud-copy)由本机调用 `restic copy`，不用 `rclone sync`。只接受完整源快照 ID，不允许复制命令建仓。复制前核对两端原生仓库 ID，先查目标快照的 `id` / `original` 映射。实际上传前重新探测身份并复查权限，登记结果前也复核身份、设备、两端授权修订和凭据版本。读到已存在的对应快照时不重复上传。授权在传输中改变并不撤销已经写入的数据；处理失败后先查目标，按原批次补传。映射核对不是全仓读回或恢复演练。

远端名称与服务账户的配置属于管理员信任边界。执行时应保持配置和挂载稳定，不能将重查视为对外部配置加锁。以最小权限保管 `RCLONE_CONFIG`，勿将配置放在源目录。网盘错误不向客户端转发提供商原始诊断。不同厂商仍须分别验证权限、锁、限流、流量开销和恢复能力。

### 仓库目录选择

仅在用户主动浏览时读取存储位置。硬盘从已授权根打开受限目录句柄，逐段检查，跳过文件、隐藏目录、符号链接、系统保护路径及已登记的本地仓库。容量按所浏览目录所在文件系统读取，不能相加当作设备容量。网盘只读调用 `rclone lsjson` 列直属目录，`rclone about --json` 获取可选配额，不在后端不支持时递归估算。列表不作授权凭据，提交仍按新建或只读导入流程独立校验。

## 网盘降级与签名清单

R2 走 S3。OneDrive 可用 Restic 的 Rclone 后端。OpenList 由用户部署，Runner 配置 WebDAV 目录与账户。先用独立路径测试列举、读写、锁操作、重复上传和新机器恢复。显示接入成功、仓库可用、恢复通过三个层次。认证过期先重授权，短期限流先退避。确认仓库不兼容后，仅在分支许可且临时空间和流量充足时换到隔离归档前缀。可写但暂时不能读回时允许继续存放，标为待验证，禁止作为清理依据。

| format | 制作入口 | 重组后操作 |
| --- | --- | --- |
| tar_zst | 指定快照的文件树 → tar → zstd，用户显式选明文 | 在隔离目录安全解包，不需仓库密码 |
| tar_zst_age | 同上后以 age 公钥加密 | 用另行保管的身份密钥解密再解包 |
| restic_tar | copy 指定快照到新加密仓库，关闭写入后 tar | 解出仓库，核验仓库 ID，读数据检查，再按目标快照 ID 恢复 |

默认建议文件归档用 tar_zst_age，仓库自动降级用 restic_tar。永不自动切换到明文。每次生成一个 setId，分卷集合位于 `<flow>/<branch>/<batch>/<setId>/`。同批重新加密后字节可能不同，重试上传必须保留原卷或新建整套 setId。签名清单示意，实际使用完整哈希。

```json
{
  "schema": 1, "setId": "set17", "batchId": "b1",
  "capturedAt": "2026-12-14T10:00:00Z", "format": "tar_zst_age",
  "sourceSnapshotId": "sB1", "targetSnapshotId": null,
  "recipientId": "key2", "signerId": "sign3",
  "parts": [{"index": 1, "name": "part-000001", "bytes": 8192, "sha256": "<64 hex>"}]
}
```

先传分卷，再逐卷核对。缺少可信哈希时下载比对，计入预算。签名服务只给已核准批次和核实过的清单签名。建议用标准工具支持的离线可验证签名，签署原始 UTF-8 字节，先写 manifest.json，最后写 manifest.sig 并读回二者。公钥从独立恢复包取，拒绝自带替换公钥。目录列举不稳定时，在独立位置保存已签名的批次索引与最新清单路径，记录索引导出时间。

读取时限制清单大小与卷数，验签成功才解析和请求卷。检查序号连续、无重复、单层相对文件名、字节数和摘要，按数字顺序合并。拒绝绝对路径、越界链接、特殊设备和超预算解压，恢复目标默认不可执行。核对文件清单、SQLite 和站点后再交给管理员切换。

[OpenList WebDAV 权限](https://doc.oplist.org/guide/advanced/webdav) · [Rclone 数据比对](https://rclone.org/commands/rclone_check/) · [age 文件加密](https://github.com/FiloSottile/age)

## 增量归档决策

P0 让 Duplicity 读取固定路径下的历史文件树，用独立目的地和签名缓存生成一次全量、两次增量。对照全量分卷与 Restic，分别测低变更小文件和大文件局部更新。清空缓存后只用该目的地恢复第二个版本，再移除测试链的中间卷查看影响范围。记录元数据、链长度、请求数、读回量、临时空间及恢复时间。

优先复用可脱离面板恢复的原生格式。增量按成功归档顺序串行追加，补旧批次使用独立归档。周期或增量次数任一到限就开新全量。缺卷时保护仍可用的历史，重建新基线不应改变旧链状态。P5 默认交付，若全量超预算且 P0 实测增量满足目标，可提前。另见 [Duplicity 手册](https://duplicity.gitlab.io/stable/duplicity.1.html)。

## P5 与 P6 的接口扩展

| 能力 | 复用的合同 | 新约束与回退 |
| --- | --- | --- |
| 数据库导出和命名卷 | capture 的本地采集阶段 | 模板固定工具版本、输出目录、超时、导入验证命令与健康断言。命名卷单独恢复到新卷，经应用验证后才切换 |
| Rclone / Rsync 文件复制 | 独立的 file_tree 产物 | 普通复制不传播删除。镜像先生成目标差异和删除清单，执行前重验。未提供版本语义时不得计为历史快照副本 |
| SSH 采集 | Runner 在已授权机器上执行固定采集模板 | SSH 主机公钥指纹与允许读取路径绑定。身份变化暂停，禁止将 SSH 接入隐式扩展为任意远程脚本能力 |
| 多级复制 | 子步骤读取直接上游的实际 replica | 每一跳保留原始 batchId。新增目标前校验输入格式和解密权限。回放历史流程只读，不使用当前资源重跑旧命令 |
| 桌面 Agent | 设备身份、日志、租约与恢复协议 | 平台提供路径规范化、休眠唤醒和权限适配。休眠恢复先对账，拒绝把旧租约当作继续写入的许可 |
| 中继 | 复用控制面设备配对并单独申请数据会话 | 用户按路由显式允许，以会话绑定两端身份、目标、过期时间和流量上限。端到端加密，网关不持有仓库密码。断开只重试该跳 |
