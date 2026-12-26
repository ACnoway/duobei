# 多备一份 · Duobei

开源自托管多节点备份面板 —— **Go 单二进制（零 CGO）** + **内嵌 React / React Flow 双视图控制台** + **纯 Go SQLite**。

面向个人及中小团队自建场景，支持本机定时备份、已有 Restic 仓库只读导入、可验证离线分卷与增量归档链。**当前为开发版**：后台调度已接通本机在线采集和定时采集成功后从硬盘仓库自动复制到其他硬盘或已授权的 Rclone 网盘仓库；「设备 → 远端备份」可请求已明确授权的 Agent [手动备份一次](docs/AGENT_INSTALL.md#agent-capture)，源和已有 Restic 仓库都在该设备上，密码不离机。多级依赖自动派发、托管接收端进程管理和真实中继转发尚未接通。

**升级到 Schema v12**：新增独立的远端备份记录，不会为现有设备启用执行权限。[自动复制重试](docs/03-scheduler.md#copy-retry)默认关闭，升级不会重发历史失败项，也不会把旧版 `retries` 当作授权。[独立复制时钟](docs/03-scheduler.md#copy-clock)仅对明确启用的计划生效，保留 v8 单步定时和 v9 立即复制设置，不自动补传历史批次。从 v7 或更早版本升级时，因旧版没有保存任务时区，原有任务统一暂停。请在编辑器里核对时区、备份目录、目标仓库和定时规则，重新保存并发布后再点「开启定时」。操作与补跑规则见[本机定时采集](docs/03-scheduler.md#local-clock)。

许可：[GNU AGPL-3.0](LICENSE) · [项目源码](https://github.com/ACnoway/duobei)。修改后通过网络提供服务时，请向用户提供对应版本完整源码的获取入口。

> 路线与文档：[开发路线图](ROADMAP.md) · [技术设计目录](docs/README.md) · [分阶段任务清单](docs/TASKS.md) · [独立恢复手册](docs/RECOVERY_GUIDE.md) · [贡献指南](CONTRIBUTING.md) · [安全反馈](SECURITY.md)

---

## 核心特性与开发范围

### 1. 服务端、身份安全与密钥库
- **单二进制多入口**：`duobei server`（控制面 + 内嵌控制台）、`duobei agent`（主动出站 WSS 节点）、`duobei watchdog`（脱离进程组的独立停服复服看护）、`duobei kit decrypt`（离线解密恢复包）、`duobei version`。
- **SQLite 版本化迁移（Schema v12）**：严格开启 `PRAGMA foreign_keys=ON` 与 WAL 模式，升级前自动执行 `VACUUM INTO` 备份、SHA-256 校验和核验与高版本数据库拒开保护。
- **主密钥分离密钥库**：一次性 `setup.token` 单管理员初始化、Argon2id 会话 + CSRF 校验；每条密钥采用独立随机 DEK 的 **AES-256-GCM 信封加密（绑定 AAD）**，支持独立受限密钥文件 / Docker Secret 自动解锁、手动口令解锁与主密钥轮换。
- **灾备暂停重建**：支持 `duobei server --paused` 从控制面一致性自备（`sbk_*.sqlite`）安全重建，核验密钥、历史与在线 Agent 对账后再恢复调度。

### 2. 已有仓库保护、应用采集与扩展引擎
- **已有 Restic 仓库只读导入**：与「新建仓库」入口严格分离，默认只读且采用 `--no-lock` + 外部缓存，导入/列举/恢复/软解绑全程零写入；写入与维护权限独立开启。
- **SQLite 在线一致导出 & Docker 维护窗口**：SQLite 通过 `VACUUM INTO` + `PRAGMA integrity_check` 在线导出并自动排除活动 WAL/SHM；需要目录与数据库同时静止时支持维护窗口停写 + 独立 `watchdog` 超时自动复服。
- **结构化数据库模板（MySQL / MariaDB / PostgreSQL）**：纯参数数组执行（禁用 Shell 拼接，口令仅经隔离环境变量传递），导出失败自动删除残余并中止采集，内置隔离导入与健康查询断言。
- **Docker 命名卷与原文件同步（Rclone / Rsync）**：命名卷仅允许重建到全新卷名，禁止覆盖生产卷；原文件同步默认 `copy` 不删除，`mirror` 模式强制生成并复核实时差异删除摘要，且硬拦截任何已注册快照仓库路径。
- **受限无 Agent SSH 采集**：基于 `golang.org/x/crypto/ssh` 固定主机公钥 SHA-256 指纹与允许源目录，仅执行固定只读 `tar` 采集模板，主机指纹变化立即暂停，离线独立失败不影响其他流程。

### 3. 跨机调度、多目标复制与离线可恢复归档
- **无公网 IP 节点主动接入**：一次性注册码、Ed25519 挑战签名与防重放、出站 WSS（可选 mTLS）、15s 心跳、90s 租约续期、节点吊销与断线对账。
- **任务脚本**：在「备份任务 → 新建/编辑 → 自定义脚本」选择备份前、成功后、结束后执行的脚本，任务固定使用所选版本。仅支持本机单步在线备份。正文由 Vault 加密，脚本以服务账号权限运行，默认禁用，仅可在本机开启 `DUOBEI_ENABLE_SCRIPTS`。详见[执行与失败处理](docs/03-scheduler.md#capture-hooks)。
- **分支独立时钟与物理仓库锁**：本机定时采集可立即复制，也可为各硬盘或网盘目标单独设置间隔、跨月日历或 Cron。支持全部版本、每个时段最后一份、已结束自然日每天最后一份；错过多个时点仍逐窗选版（`merge`）。例如每 6 小时备份，第二块硬盘每天复制全部，第三块硬盘每周只收一份。仅复制定时采集的完整批次，按物理仓库加锁并限制节点并发。
- **复制失败处理**：可为本机自动复制设置最多 3 次退避重试，仅针对临时仓库锁冲突和工具超时。在「备份任务 → 失败复制」查看各版本的失败批次，核对仓库后手动补传，不重新读取源目录或重跑其他分支。
- **流程模板与只读回放**：支持多级流程编排、自动剥离密钥的模板导入导出，以及固定到历史 `flow_rev` 的只读运行回放。后台自动派发限本机直接分支。
- **在线精确复制、三种离线签名归档与增量归档链**：
  - 按精确快照 ID 执行 `restic copy`（禁止盲目使用 `latest`）。
  - 离线归档支持 `tar_zst`（须显式确认明文）、`tar_zst_age`（X25519 age 公钥加密）与 `restic_tar`（独立加密仓库包），自动拆分有序 SHA-256 分卷并以 Ed25519 签署 `manifest.sig`，支持缺卷断点补传与预算降级（加密分支永不自动降级明文）。
  - 增量归档链支持 `native_delta`（及可选 Duplicity 探测）、周期全量与最大增量轮转、无缓存中间版本恢复、缺卷影响范围定位（重建新基线不伪造旧历史）与递归前序清理保护。

### 4. 日常运维、桌面 Agent 与可选加密中继
- **网页恢复与托管接收端**：浏览快照文件树，单文件下载到浏览器，整份 Restic 快照可恢复到面板本机或已授权的在线 Agent。另支持离线归档空间预估与安全解包；受控接收端支持凭据轮换与失挂哨兵保护。
- **仓库巡检、多通道告警与可选自动清理**：支持结构检查与数据回读巡检、Webhook / Telegram / Email 去重告警与恢复通知；**自动清理默认关闭**，需逐仓逐任务显式开启，且受暂停状态、撤权、活跃恢复、过期校验、外部导入与增量链前序依赖多重阻断保护。
- **独立口令加密 Recovery Kit**：按目的地导出限时单次下载的 `.duobei-kit.enc`，用 `duobei kit decrypt --help` 查看离线解密方法。提前保存二进制、独立口令与相应的外部解密密钥，参见[独立恢复手册](docs/RECOVERY_GUIDE.md)。恢复包只含访问资料和索引，不含业务数据。
- **跨平台桌面 Agent（Linux / Windows / macOS）**：统一平台抽象与差异矩阵，支持 Windows 中文与 `\\?\` 超长路径映射、macOS 目录撤权诊断、休眠/唤醒与换网后先对账再恢复（拒绝复用旧租约继续写，已完成副本不重复，未确认操作不释锁）。
- **中继协议原型**：已有控制面 TCP 诊断、短期会话、配额、加密帧和吊销测试，尚不提供节点间数据转发。

---

## 开发进度总览

| 阶段 | 目标范围 | 状态 |
| --- | --- | --- |
| P0 · 技术验证 | 测试夹具、遗留仓库脚本、离线归档与增量验证（外部实盘 R2/OneDrive/OpenList 实测待用户按实际账号执行） | 本地夹具与自动验证完成 |
| P1 · 本机原型 | 单二进制、迁移、Vault、只读导入、SQLite、停服看护、部署模板 | 已完成 |
| P2 · 跨机内测 | 出站 WSS、对账、脚本隔离、分支调度、仓库锁、React Flow 双视图、SSE | 本机定时采集、直接复制和独立分支选版已接通；支持远端单步手动备份，远端定时与多级调度待接通 |
| P3 · v0.1 | 多目标复制、三种离线签名归档、Recovery Kit、自备、手动维护、百节点控制面压测 | 持续验证中 |
| P4 · v0.2 | 网页文件树与流式下载、归档重组、定时自备、托管接收端、巡检告警、可选自动清理 | 后台触发与接收端进程管理待接通 |
| P5 · v0.3 | 增量归档链与清理保护、MySQL/MariaDB/PG 模板、Docker 卷与裸文件同步预览、多跳回放、受限 SSH | 已完成 |
| P6 · v0.4+ | 跨平台抽象与差异表、Windows/macOS 桌面 Agent 休眠对账、直连诊断与端到端加密中继、故障组合回归 | 桌面事件与真实转发待接通 |

---

## 快速开始

### 方式一：Docker / Docker Compose（推荐）

每次发版自动构建 `linux/amd64` 与 `linux/arm64` 多架构镜像并推送至 GHCR：

```bash
docker pull ghcr.io/acnoway/duobei:latest
# 仅其他设备需要独立节点镜像
docker pull ghcr.io/acnoway/duobei-agent:latest
```

**优先下载 [GitHub Releases](https://github.com/ACnoway/duobei/releases) 的 `duobei-compose_版本.tar.gz`，无需克隆源码。** 接入其他机器时，在「设备 → 添加设备」选择 Docker、Linux、Windows 或 macOS，确认面板地址后复制 `curl -fsSL … | bash` 短命令（可选先校验[安装脚本](deploy/get-agent.sh)），或下载 Windows 图形 EXE。Docker 还可选「Compose 自行部署」，复制或下载已填好地址和版本的 `compose.yml`。等安装窗口或终端提示再生成并粘贴一次性接入码。手动安装与升级见[安装指南](docs/AGENT_INSTALL.md)。

新安装也可从仓库根目录使用 [Compose 模板](deploy/docker-compose.yml)。服务仅发布到宿主机 `127.0.0.1:8090`，自动模式首次初始化时生成主密钥，保存在独立的 `duobei_keys` 卷中。请单独备份密钥，不要执行会删除数据卷的 `down -v`。

```bash
docker compose -f deploy/docker-compose.yml up -d
# 仅从本地源码构建时改用：
# docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.build.yml up -d --build
```

**从旧 Compose 升级**：已有 `deploy/master.key` 时，必须继续挂载原密钥。使用 [Secret 覆盖模板](deploy/docker-compose.secret.yml)，不可用随机新密钥替换已有数据库的主密钥。Linux 常规 Docker 可设置文件属主 `10001:10001`、权限 `0600`；使用用户命名空间或 rootless Docker 时按容器 UID 10001 的实际映射授权。只读 Secret 不支持在线轮换。

```bash
docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.secret.yml up -d
```

镜像默认启动 `server`，配置由 `DUOBEI_*` 环境变量提供。健康检查默认访问容器回环地址的 `/api/v1/healthz`，绑定非回环单一地址时请设置 `DUOBEI_HEALTH_URL`。

### 方式二：下载预编译单二进制包

前往 GitHub Releases 下载对应平台压缩包（支持 `linux` / `darwin` / `windows` 的 `amd64` 与 `arm64`），先核验校验值再运行：

```bash
VERSION=0.4.0  # 示例；改为实际发布版本（不带 v）
sha256sum --check --ignore-missing SHA256SUMS.txt
tar -xzf "duobei_${VERSION}_linux_amd64.tar.gz"
cd "duobei_${VERSION}_linux_amd64"
./duobei version
```

### 方式三：从源码构建

要求：Go 1.27.5 或更高版本、Node.js 24 LTS（兼容 20.19 和 22.12 以上版本）、npm、`restic`、`sqlite3`。`make all` 使用 `npm ci` 按锁文件安装依赖。干净检出时可直接运行 Go 测试，但只编译后端不会生成控制台资源。

```bash
# 1. 构建前端控制台并编译单二进制
make all

# 2. 运行文档与模型校验 + Go 测试套件
python3 docs/reference/check.py
go test ./...

# 3. 启动控制面服务端（默认仅监听 127.0.0.1:8090）
./bin/duobei server \
  --listen=127.0.0.1:8090 \
  --data-dir=./var/server \
  --key-file=./var/keys/master.key \
  --allowed-sources=/srv/site \
  --allowed-repos=/var/lib/duobei/repos \
  --allowed-restores=/var/lib/duobei/restores

# 4. 远端节点一次性注册并建立出站 WSS 连接
./bin/duobei agent \
  --server=https://panel.example.com \
  --enroll-stdin \
  --state-dir=/var/lib/duobei/agent
```

---

第一次打开面板，按提示验证服务器、创建管理员账号、选择解锁方式。使用默认 Compose 时，在模板所在目录运行 `docker compose exec duobei cat /var/lib/duobei/server/setup.token`，将输出粘贴到「一次性初始化口令」。直接运行程序时从服务端数据目录读取 `setup.token`。请勿分享或提交此口令。账号创建后若网络中断，点「重新读取状态」，不必重复初始化。

升级前请查看[发布前整改记录](docs/audit-progress.md)，核对路径、数据库格式、卷助手镜像与同步策略的变化。请勿将对其他用户可写的临时目录作为允许根。

### 添加备份位置：硬盘或网盘

在「存储仓库 → 添加仓库」先选存储位置，再选择新建或导入。**一个位置可以存多个仓库**，例如同一块硬盘的 `site` 和 `photos` 目录。每个仓库有自己的加密密码，不是设备或网盘登录密码。

- **设备硬盘**：直接浏览或填写最终路径。新建时按仓库名建议路径，选定文件夹后不会再拼一层。面板本机可以使用本地磁盘、USB 硬盘或已挂载的 NAS；独立 Agent 的手动备份目标不是面板通用仓库。
- **新硬盘或备份源只需授权一次**：在「添加其他硬盘或目录」或「选择备份目录 → 添加其他备份源」复制命令，用面板服务账号在面板主机执行，再点「刷新目录」。例如 `duobei allow --agent-dir /var/lib/duobei/local-agent --repo /mnt/usb/backups --source /opt/compose`，只传需要的选项。先确认已挂载且目录真实存在。无需改环境变量或重启；Docker 仍需挂载并使用容器内路径。[权限与撤销](docs/06-console.md#local-grants)。
- **远端网盘（推荐面板连接）**：选「远端网盘」，Docker 镜像已含 Rclone；如果未检测到程序，点「一键安装 Rclone」。选择 WebDAV（自填 HTTPS 接入点）、Cloudflare R2 或 Amazon S3，填入专用目录和凭据，点「验证并保存连接」。成功后自动选中这个位置，继续新建或只读导入仓库。**无需挂载网盘、挂载配置文件、设置环境变量或重启**。连接验证只列目录，不测试写入。请通过 HTTPS 或本机访问，另存网盘授权资料与仓库密码。详见[填写示例与更新凭据](docs/06-console.md#cloud-setup)。
- **已有 Rclone 连接（高级）**：OneDrive 等需 OAuth 的服务可使用服务账户的 `rclone config`。先准备好远端专用目录，再设置 `DUOBEI_RCLONE_ROOTS=drive:backups`（也可用 `--rclone-roots`，多个位置用英文逗号分隔），重启后选择该位置并填写 `site`，实际仓库为 `rclone:drive:backups/site`。Docker 的可选配置挂载见 [Compose 示例](deploy/docker-compose.yml)。不要将配置放入备份源，也不要和面板连接重名。
- **浏览目录**：选定存储位置后点「浏览目录」，可查看可用空间、搜索目录并回填路径。本机可逐层进入或使用当前目录，网盘只列第一层符合命名要求的目录。容量以文件系统或网盘返回的数据为准，未提供时不估算。要新建不存在的目录，硬盘请填写完整路径，网盘请填写文件夹名。
- 先用小规模数据验证写入、读回和恢复。网盘支持本机单步备份、只读导入和恢复，也可接收[本机硬盘仓库的定时复制](docs/03-scheduler.md#cloud-copy)。先登记独立可写网盘仓库，再在复制步骤手动选择；不会自动初始化目标。不支持网盘作为复制源或网盘清理。各厂商锁、限流和授权续期行为需要实测。「高级功能 → 远程地址诊断」只检查连接，不会创建仓库。

### 第一次本机备份

1. 在「概览」按提示点「启用本机」，然后点「添加仓库」，选硬盘或网盘，在空目录中「新建仓库」。已有 Restic 仓库请点「导入已有仓库」（只读），不要重新初始化。
2. 在可写仓库旁点「新建备份 → 选择备份目录」，进入要保护的目录后点「添加当前目录」，也可每行手填一个路径。这里是面板所在设备的路径，Docker 用户需先将源目录只读映射到容器内，例如 `/mnt/sources/my-site`。核对时区和频率，点「保存并发布」。发布时会自动校验，但自动备份默认保持暂停。
3. 先点「立即备份」查看日志。确认没问题后，去「备份任务」里单独点「开启定时」。
4. 在「存储仓库 → 查看快照」点「恢复此版本」，或在「恢复数据」选仓库和版本。核对时间与编号，点「浏览文件」通过浏览器下载单个文件做抽查。再做一次[整份恢复演练](docs/06-console.md#whole-restore)，验证文件和数据库。

**整份 Restic 快照写到哪里？** 在「整份恢复 → 目标设备」按名称选择面板本机（运行面板的服务器或容器），也可选已[授权接收恢复](docs/AGENT_INSTALL.md#agent-restore)且在线的原设备或其他 Agent。点「浏览目录」选空目录或指定新目录，也可手填允许范围内的绝对路径。默认面板 Compose 可用 `/var/lib/duobei/restores/test-01`（容器内路径，卷 `duobei_restores`）。确认前和查看作业状态时都要核对设备与路径，不要覆盖生产数据。

日常可以在「概览」点「立即备份」，或者点上次结果查看日志。排查问题时，到「运行记录」按任务名或编号搜索最近 100 次运行，选「失败 → 查看日志 → 只看警告和错误」。切换到「当时配置」可以核对该次备份使用的版本和目录，不会重新执行。详见[控制台操作](docs/06-console.md)和[定时采集限制](docs/03-scheduler.md#local-clock)。

## 部署模板索引

- Linux：从源码构建目录或解压后的发布包根目录执行 `bash deploy/install.sh check`，确认文件后执行 `sudo bash deploy/install.sh install`。检查 `/etc/duobei/server.env` 后自行启用 `duobei-server`。主密钥默认在 `/etc/duobei/keys/master.key`，控制面本地节点使用 `/var/lib/duobei/local-agent`；独立 `duobei-agent` 使用 `/var/lib/duobei/agent`。旧安装须先停服并备份，核对旧密钥、节点身份归属和 `/etc/systemd/system` 中的旧单元再迁移。Nginx 模板适用 1.25.1+，请先替换域名和证书路径。
- 独立 Agent：使用 HTTPS 控制面基址（不加 `/agent/v1/connect`）。优先交互式注册；若用 `DUOBEI_ENROLL_TOKEN`，首次注册后立即移除。Linux 独立包或一键安装使用 `/etc/duobei-standalone/agent.env`，统一包使用 `/etc/duobei/agent.env`。接收恢复默认关闭，详见[各安装方式的配置](docs/AGENT_INSTALL.md#agent-restore)。
- Windows：推荐在「设备 → 添加设备」下载对应架构的 EXE 双击安装，无需 PowerShell。手动使用统一包时，将二进制放入受管理员保护的本地目录，使用管理员 PowerShell 运行 `deploy\install-agent.ps1 -ServerUrl https://panel.example.com -BinaryPath 'C:\Program Files\Duobei\duobei.exe'`（发布包内路径）。安装脚本先注册设备，再建立 `DuobeiAgent` 服务；启用系统长路径需显式传 `-EnableLongPaths`。
- macOS：将二进制放入 `/usr/local/bin/`，编辑 plist 内的 `DUOBEI_SERVER_URL`，用相同基址执行 `duobei agent --probe --server https://panel.example.com --state-dir "$HOME/Library/Application Support/Duobei"` 完成注册，再把 plist 安装至 `~/Library/LaunchAgents/`。日志位于 `~/Library/Logs/Duobei/agent.log`。

| 场景 | 路径 |
| --- | --- |
| 原生 Linux 安装与 systemd 服务 | [deploy/install.sh](deploy/install.sh)、`deploy/systemd/` |
| 控制面多架构镜像与 Compose | [deploy/Dockerfile](deploy/Dockerfile)、[deploy/docker-compose.yml](deploy/docker-compose.yml) |
| 大盘机 B 只追加 `rest-server` | [deploy/rest-server/docker-compose.yml](deploy/rest-server/docker-compose.yml) |
| Nginx WSS / SSE 反向代理 | [deploy/nginx/duobei-wss.conf](deploy/nginx/duobei-wss.conf) |
| Windows 桌面 Agent（Service + 长路径） | [EXE 安装器](deploy/windows/agent-setup.nsi)、[可选 PowerShell 脚本](deploy/windows/install-agent.ps1) |
| macOS 桌面 Agent（LaunchAgent） | [deploy/macos/com.duobei.agent.plist](deploy/macos/com.duobei.agent.plist) |

---

## CI 与自动化发版

- **持续集成**（[.github/workflows/ci.yml](.github/workflows/ci.yml)）：每次推送 `master`/`main` 或发起 PR 时自动校验设计文档与参考模型、构建前端并运行 `go test -race ./...`。
- **发布预演**（[Release](.github/workflows/release.yml)）：在 Actions 中手动选择分支并留空标签。仅验证和构建，不推送镜像或创建 Release。输入标签时，其指向必须与所选提交一致。
- **正式发版**：推送 `vX.Y.Z` 或 `vX.Y.Z-rc.1` 等版本标签会触发发布，普通分支推送和手动预演不会发布。不要包含 `+build` 后缀。Release 包含 6 份通用包、6 份独立 Agent 包、2 份 Windows Agent 图形安装程序、1 份 Compose 包和 SHA256SUMS.txt。镜像只推送 `ghcr.io/acnoway/duobei` 和 `ghcr.io/acnoway/duobei-agent`，使用 GitHub 自带令牌，不需 Docker Hub 账号。GHCR 精确版本不带 `v`，预发布不更新 `latest` 等稳定别名。
