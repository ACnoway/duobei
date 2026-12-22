# 部署面板与独立 Agent

使用同一版本的服务端和 Agent。控制面自带本机节点，不需要再装一个 Agent。独立 Agent 用于其他机器主动连回面板；当前支持接入、心跳、重连与对账，尚不执行远程备份。不要把「在线」当作已经备份。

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

**独立节点**：在目标机器解压同一 Compose 包。面板「设备」中生成接入码。以下命令使用 Bash，替换面板地址，首次注册时粘贴接入码，看到非空 `deviceId` 再启动。不要把接入码写进 `.env` 或服务参数。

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

## 原生安装

独立包命名 `duobei-agent_版本_系统_架构`，系统选 `linux`、`windows`、`darwin`，架构选 `amd64`、`arm64`。需要文件备份能力的节点另装 Restic 等工具。新装前请检查系统中没有同名服务；升级先停服务并保留现有身份与配置，换入已校验的可执行文件后重启。

- **Linux / systemd**：在独立包根目录运行 `bash install-agent.sh check`，然后 `sudo bash install-agent.sh https://panel.example.com`。按提示粘贴接入码。仅安装独立节点，不改面板。服务名 `duobei-agent`，可用 `systemctl status duobei-agent` 检查。若初次注册未成功，修正 `/etc/duobei-standalone/agent.env`，获取新码再运行 `sudo bash install-agent.sh enroll`。身份在 `/var/lib/duobei-standalone/agent`。已用统一包安装的节点继续用原 `deploy/install.sh` 和 `/etc/duobei/agent.env` 管理，不混装。
- **Windows / 管理员 PowerShell**：把 `duobei-agent.exe` 放入受管理员保护的 `C:\Program Files\Duobei`，在包目录执行 `$env:DUOBEI_ENROLL_TOKEN = Read-Host '接入码' -MaskInput`（PowerShell 7.1+），再执行 `.\install-agent.ps1 -ServerUrl https://panel.example.com`。注册后检查 `Get-Service DuobeiAgent`。不要设置系统级接入码。
- **macOS / 当前用户**：安装 `duobei-agent` 到 `/usr/local/bin`。将包内 plist 的 `DUOBEI_SERVER_URL` 修改为 HTTPS 面板基址，用 Bash 运行下面的注册命令，成功后再加载 LaunchAgent。

```bash
read -rsp '接入码: ' code; echo
printf '%s\n' "$code" | /usr/local/bin/duobei-agent --server https://panel.example.com --state-dir "$HOME/Library/Application Support/Duobei" --enroll-stdin --probe
unset code
mkdir -p "$HOME/Library/LaunchAgents"
cp com.duobei.agent.plist "$HOME/Library/LaunchAgents/"
launchctl bootstrap "gui/$(id -u)" "$HOME/Library/LaunchAgents/com.duobei.agent.plist"
```
