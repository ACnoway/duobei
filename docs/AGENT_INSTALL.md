# 部署面板与独立 Agent

使用同一版本的服务端和 Agent。控制面自带本机节点，不需要再装一个 Agent。独立 Agent 用于其他机器主动连回面板；默认只接入、心跳、重连与对账。[接收整份恢复](#agent-restore)与[手动备份](#agent-capture)需在设备上分别授权。不要把「在线」当作已经备份。

## 从面板添加设备（首次安装）

1. 在「设备」点击「添加设备」。只备份面板所在的机器请用「启用本机」。
2. 选择 Docker、Linux、Windows 或 macOS；Windows 需选择目标 CPU 架构，其他平台自动识别。确认地址是**目标机器可访问**的受信任 HTTPS 面板基址（域名或 IPv4，可带端口），反代需支持 `/agent/v1/` 及 WebSocket。通过 SSH 隧道进入面板时不要填 `127.0.0.1`。
3. Docker 选「一键安装」或「Compose 自行部署」。前者和 Linux、macOS 一样，点「下一步：获取部署命令」→「复制部署命令」，将整行粘贴到交互终端执行。后者复制或下载 `compose.yml`，再在该文件所在目录执行向导的首次启动命令。Windows 点「下一步：下载安装包」，核验 EXE 后双击并允许管理员安装，粘贴向导提供的面板地址。无需启用 PowerShell 脚本执行。
4. 终端显示 `Enrollment code` 或安装窗口提示接入码后，在面板选填设备名称，点击「生成接入码」和「复制接入码」，粘贴到提示处并回车或点击安装。面板填写的名称优先于设备主机名；留空时使用主机名。命令不含接入码，输入不回显。接入码仅可用一次，10 分钟内有效；关闭窗口或返回修改安装方式会清除页面显示，不会吊销未使用的码。
5. 保持向导打开可自动查看本次配对进度。未使用时可以点「撤销接入码」立即使其失效；注册成功后向导清除接入码并等待 Agent 上线，撤销接入码不会停用已注册的设备。已注册但未上线时，请检查 HTTPS 地址、证书、反代与目标机器的服务日志，不要反复创建身份。Docker 一键安装可用 `docker logs --tail 30 duobei-agent` 查看日志，Compose 方式在配置目录运行 `docker compose logs --tail 30 agent`。

正式版本面板使用同版本发布物（含预发布版本）；开发或预览面板默认选择最新稳定版，首次稳定版发布前无法直接下载安装。Docker 一键安装使用 `docker run`，容器名 `duobei-agent`，身份卷 `duobei-agent-data`。不要清空身份卷，也不要直接改用下面独立的 Compose 卷重新注册。已有设备升级应沿用原安装方式、配置和身份。

## 一键安装：Linux、macOS 或 Docker

面板的一行命令从 GitHub 仓库下载 [get-agent.sh](../deploy/get-agent.sh)，正式版固定 `v版本` 对应源码，预览版使用 `master`。默认短命令将 GitHub 响应直接交给 Bash，适合信任该来源的场景。若要先校验再执行，请勾选「执行前校验脚本 SHA256」：脚本下载到临时文件，必须与构建面板时的 SHA256 一致。若预览面板因落后于 master 校验失败，请先更新面板。两种方式都从交互终端读取接入码，命令行不接受接入码参数。

直接执行下列命令会询问安装方式（回车默认 `docker`，`auto` 表示原生安装）和 HTTPS 面板地址，使用最新稳定版：

```bash
curl -fsSL https://raw.githubusercontent.com/ACnoway/duobei/master/deploy/get-agent.sh | bash
```

面板生成的命令通过 `bash -s --` 预填方式、地址和可选版本，不用重复输入。例如：

```bash
curl -fsSL https://raw.githubusercontent.com/ACnoway/duobei/master/deploy/get-agent.sh | bash -s -- docker https://panel.example.com
```

也可从对应版本源码取得脚本，审阅后在目标主机运行（下面三种方式选一种，替换示例地址）：

```bash
bash get-agent.sh auto https://panel.example.com        # Linux 或 macOS，最新稳定版
bash get-agent.sh docker https://panel.example.com      # Docker，最新稳定版
bash get-agent.sh linux https://panel.example.com 1.2.3 # 固定版本，示例版本号
```

需要 Bash 和 curl；原生安装或开启脚本校验时还需要 SHA256 工具。原生方式自动识别 amd64 / arm64、按版本下载 GitHub Release 独立包并核对清单，再解压安装。Linux 使用 systemd，需要 root 或 sudo；macOS 在登录桌面的普通用户终端运行，安装二进制需要 sudo。Docker 使用 Docker Engine 从 GHCR 拉取镜像，私有包需先登录 `ghcr.io`。首次安装失败请检查安装日志；Linux 已创建服务但注册未成功时，请使用下文的 `enroll` 流程，不要删除身份目录。

## Windows 图形安装程序

在面板或对应的 [Release](https://github.com/ACnoway/duobei/releases) 下载 `duobei-agent-setup-windows-amd64.exe` 或 `duobei-agent-setup-windows-arm64.exe`，使用同一版本的 `SHA256SUMS.txt` 核对。两者为 NSIS 图形安装包，内含对应架构的原生 Agent。Windows 需要管理员批准；安装器未使用 Authenticode 签名，若组织策略要求签名请联系管理员，不要关闭安全策略。安装无需 PowerShell、终端或额外下载脚本。

仅首次安装使用。程序安装在系统的 `Program Files\Duobei Agent`，身份保存在其 `state` 子目录，访问仅限管理员、SYSTEM 和该服务。`DuobeiAgent` 以 LocalService 运行，自动启动，不开放脚本、Docker 控制或目录授权。接入码只在安装进程间临时传递，不写入服务参数、文件或系统环境变量。已有安装目录或同名服务时拒绝覆盖。若已经注册但未启动成功，在 Windows「服务」中查看 `DuobeiAgent`，不要重复注册。升级时先停止服务并保留身份，使用已校验的同架构 ZIP 替换二进制后重新启动。卸载时先在面板停用设备，再由管理员停止并删除 `DuobeiAgent` 服务；确认不需要原身份后再移除其专用目录。

## 下载与校验

从 [GitHub Releases](https://github.com/ACnoway/duobei/releases) 下载所选版本的 `SHA256SUMS.txt` 及相应压缩包。在同一个目录执行 `sha256sum --check --ignore-missing SHA256SUMS.txt`，确认所下载的每个文件均为 OK。macOS 可用 `shasum -a 256 文件名`，Windows 可用 `Get-FileHash 文件名 -Algorithm SHA256`，逐一对照。解压后进入包目录。

## Docker Compose（推荐）

下载 `duobei-compose_版本.tar.gz`，在解压目录内操作。包内 `.env` 已固定版本；使用源码版 Compose 时请另设 `DUOBEI_VERSION`（不带 v），默认 `latest`。首次 GHCR 发布后如需匿名拉取，仓库所有者须把两个 Package 的可见性分别设为 Public；私有包需先登录 `ghcr.io`。

**控制面主机**：新部署使用以下命令。升级旧实例时必须沿用原 Compose 项目名、主密钥和数据卷，不要另起空库。旧 Secret 使用 `-f docker-compose.yml -f docker-compose.secret.yml`，并保留原 `master.key`。

```bash
docker compose -p duobei -f docker-compose.yml pull
docker compose -p duobei -f docker-compose.yml up -d
docker compose -p duobei -f docker-compose.yml exec duobei cat /var/lib/duobei/server/setup.token
```

在宿主机访问 `http://127.0.0.1:8090` 初始化。将要备份的目录明确挂到 `/mnt/sources/子目录:ro`，容器使用 UID 10001。仓库与恢复目录使用独立卷。不要挂载 Docker 套接字，不要使用 `down -v`。跨机接入前用受信任的 HTTPS 反代面板和 `/agent/v1/`（含 WebSocket），不能把远程机器或容器自身的 localhost 当作控制面地址。

**独立节点（直接使用面板生成的 compose.yml）**：在「设备 → 添加设备 → Docker → Compose 自行部署」确认目标面板地址后，点「复制 compose.yml」或「下载文件」，保存到目标机器的独立目录。文件基于仓库的 `deploy/docker-compose.agent.yml`，已代入镜像版本、面板地址和项目名 `duobei-agent`，无需另建 `.env`。按需添加只读源目录挂载，不要把接入码写入文件。

首次在该目录的 Bash 终端执行向导中的「复制启动命令」，按提示输入接入码。临时注册容器用 `--enroll-stdin --probe` 将身份写入 `remote_agent_data` 卷，仅注册成功后才启动常驻容器。未注册前只执行 `docker compose up -d` 不能接入。后续重启用 `docker compose up -d`；升级时调整镜像标签并执行 `docker compose pull && docker compose up -d`，保持项目名和卷不变。不要与一键安装的身份卷混用。

**独立节点（使用 Release 中的 Compose 模板）**：在目标机器解压 Compose 包，使用下列命令代替向导中的启动命令。以下命令使用 Bash，替换面板地址，首次注册时粘贴接入码，看到非空 `deviceId` 再启动。不要把接入码写进 `.env` 或服务参数。

```bash
export DUOBEI_SERVER_URL=https://panel.example.com
agent() { docker compose -p duobei-agent -f docker-compose.agent.yml "$@"; }
agent pull
read -rsp '接入码: ' code; echo
printf '%s\n' "$code" | agent run --rm -T agent --enroll-stdin --probe && agent up -d
unset code
agent logs --tail=30
```

Agent 无入站端口，首次注册和常驻进程使用同一 `remote_agent_data` 卷。更换终端后重新设置地址并定义 `agent` 函数。重启或升级只执行 `agent pull && agent up -d`，不重新注册、不跨机器复制身份卷。控制面和 Agent 使用不同项目名和不同卷；不要让多台设备共享一个身份。

<a id="agent-restore"></a>

## 允许这台设备接收整份恢复

独立 Agent **默认不接收**。注册角色须含 `storage` 或 `runner`，在原启动命令加 `--enable-restore --allowed-restores=/mnt/duobei-restore`（替换为实际路径），或设置下列环境变量。仅设置允许根不会启用接收。无需在接收端配置仓库密码或启用手动备份。

- `DUOBEI_ALLOWED_RESTORES` 可填多个绝对路径，用英文逗号分隔。根必须已存在、专用、可写，根及祖先不能是符号链接。不要使用卷根，不能与状态目录、工作目录、备份源、仓库及其允许根、程序或 TLS 文件等受保护路径相互包含。先核对磁盘挂载。
- Unix 恢复根必须归 Agent 运行账号所有且权限为 `0700`，状态目录也应私有。Windows 恢复根及状态目录使用受限 ACL：属主和获准访问者仅限服务账号、SYSTEM 或本机管理员组，检查继承权限。无有效根时设备不会声明接收能力。

**Linux / systemd**：独立包或一键安装在 `/etc/duobei-standalone/agent.env` 中保留原配置，加入或更新：

```ini
DUOBEI_ENABLE_RESTORE=true
DUOBEI_ALLOWED_RESTORES=/var/lib/duobei-standalone/restores
```

该目录由安装器为 `duobei-standalone` 创建。若用统一包 `deploy/install.sh`，则改 `/etc/duobei/agent.env`，保留其 `DUOBEI_ALLOWED_RESTORES=/var/lib/duobei/agent-restores`（账号 `duobei-agent`），不要用面板的 `/var/lib/duobei/restores`。修改后执行 `sudo systemctl restart duobei-agent`。

**Docker Compose**：在原 `agent` 服务的 `environment` 下加入 `DUOBEI_ENABLE_RESTORE: "true"`，保留 `DUOBEI_ALLOWED_RESTORES: /var/lib/duobei/restores`。模板将 `remote_agent_restores` 卷挂到这个容器内路径；它与面板的 `duobei_restores` 不是同一个卷。先核对卷和属主（容器内 UID 10001），不要假设已有卷权限为 `0700`。以向导生成的 `compose.yml` 和正在运行的 Agent 为例：

```bash
docker compose exec agent chmod 0700 /var/lib/duobei/restores
docker compose up -d agent
```

Release 模板用上文的 `agent` 函数代替 `docker compose`。一键安装的 `docker run` 只挂了身份卷；重建时沿用原 `duobei-agent-data` 和安全选项，另挂可写私有目录（如 `-v /mnt/duobei-restore:/var/lib/duobei/restores`）并加 `-e DUOBEI_ENABLE_RESTORE=true`。不要重新注册。

重连后在「恢复数据 → 整份恢复」点「刷新设备」，先用小快照[测试恢复](06-console.md#whole-restore)。撤权前先核对在途作业，再移除启用参数或设 `DUOBEI_ENABLE_RESTORE=false` 并重启或重建容器。

<a id="agent-capture"></a>

## 让面板请求这台设备备份一次

这项设置只允许一对固定目录：**本设备的一个源目录 → 本设备已有的专用 Restic 仓库**。不需要开放入站端口，不经过面板中转文件。备份路径和仓库 ID 会显示给设备所有者。单纯注册、安装或设置允许根不会启用执行。暂不支持远端定时、脚本、网盘或跨设备复制。手动备份的记录不进入面板快照索引；启用接收恢复也不会改变这一点。

1. 在设备上装好 Restic，按上文注册，保留原 `--state-dir` 和设备身份。注册权限须含 `source`、`storage`、`runner`。不要同时运行服务和第二个同身份进程。以下为已配对的 Linux 示例，服务账户须能读源、写仓库及状态目录。
2. 单独准备并核实**已初始化**的仓库，不能与本机面板登记的仓库或其他写入者共用。将仓库密码安全写入状态目录的 `capture.password`（普通单行文件，最多 4096 字节，不允许链接，Unix 权限 `0400` 或 `0600`，Windows 仅允许当前账户、SYSTEM 和管理员组读取）。不要放进命令参数、服务日志或备份源，另行安全保存恢复所需的密码。用相同账户查看仓库配置，取 `id` 的完整 64 位小写十六进制值：

```sh
restic -r /mnt/backup/site --password-file /var/lib/duobei/agent/capture.password --no-lock cat config
```

3. 核对真实挂载、源目录与仓库内容。使用绝对路径，不经符号链接；源与仓库互不包含，也不能与 Agent 的状态、工作目录、程序或 TLS 私钥重叠。不要把其他仓库、私钥或系统目录包含在源内。停止旧实例，将以下参数应用到原启动命令或服务配置，替换示例地址和 ID 后重启：

```sh
duobei agent --server=https://panel.example.com --state-dir=/var/lib/duobei/agent \
  --allowed-sources=/srv/site --allowed-repos=/mnt/backup \
  --capture-source=/srv/site --capture-repo=/mnt/backup/site \
  --capture-native-id='替换为完整仓库ID'
```

4. 打开面板「设备 → 远端备份」，核对设备、源、目标和 ID，点「立即备份」并确认。点「刷新记录」查看最近十次。成功只表示 Agent 报告生成了对应快照；先在该设备用 Restic 读回样本验收，面板本机的「恢复」不会列出它。撤回授权时，先核对未完成记录，再去掉三个 `--capture-*` 参数重启；不要重置身份或删除 journal。

**断线时不要重复操作。** 保留原状态目录并让原设备重连。可用 `restic snapshots --tag duobei:rc_…`（用真实备份编号替代 `rc_…`，指定相同仓库和密码文件）核对工具侧结果。部分失败也可能留下不完整快照。若进程崩溃、设备被吊销、结果日志丢失或写后无法验证，设备和仓库可能持续被占用；本版没有自动解锁或面板强制放行。保留 `journal/`、可能残留的 `capture.busy` 和仓库现场，先核查进程与快照，勿以删除日志或更换设备身份绕过保护。详见[协议边界](04-agent.md#profile-capture)。

## 原生安装

独立包命名 `duobei-agent_版本_系统_架构`，系统选 `linux`、`windows`、`darwin`，架构选 `amd64`、`arm64`。需要文件备份能力的节点另装 Restic 等工具。新装前请检查系统中没有同名服务；升级先停服务并保留现有身份与配置，换入已校验的可执行文件后重启。

- **Linux / systemd**：在独立包根目录运行 `bash install-agent.sh check`，然后 `sudo bash install-agent.sh https://panel.example.com`。按提示粘贴接入码。仅安装独立节点，不改面板。服务名 `duobei-agent`，可用 `systemctl status duobei-agent` 检查。若初次注册未成功，修正 `/etc/duobei-standalone/agent.env`，获取新码再运行 `sudo bash install-agent.sh enroll`。身份在 `/var/lib/duobei-standalone/agent`。已用统一包安装的节点继续用原 `deploy/install.sh` 和 `/etc/duobei/agent.env` 管理，不混装。
- **Windows ZIP / 手动安装（可选，管理员 PowerShell）**：把 `duobei-agent.exe` 放入受管理员保护的 `C:\Program Files\Duobei`，在包目录执行 `$env:DUOBEI_ENROLL_TOKEN = Read-Host '接入码' -MaskInput`（PowerShell 7.1+），再执行 `.\install-agent.ps1 -ServerUrl https://panel.example.com`。注册后检查 `Get-Service DuobeiAgent`。不要设置系统级接入码。
- **macOS / 当前用户**：安装 `duobei-agent` 到 `/usr/local/bin`。将包内 plist 的 `DUOBEI_SERVER_URL` 修改为 HTTPS 面板基址，用 Bash 运行下面的注册命令，成功后再加载 LaunchAgent。

```bash
read -rsp '接入码: ' code; echo
printf '%s\n' "$code" | /usr/local/bin/duobei-agent --server https://panel.example.com --state-dir "$HOME/Library/Application Support/Duobei" --enroll-stdin --probe
unset code
mkdir -p "$HOME/Library/LaunchAgents"
cp com.duobei.agent.plist "$HOME/Library/LaunchAgents/"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.duobei.agent.plist"
```
