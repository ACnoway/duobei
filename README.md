# 多备一份 · Duobei

开源自托管多节点备份面板（Go 单二进制控制面 + Agent + 内嵌 React 控制台）。

> 详细路线图与技术规范见 [ROADMAP.md](ROADMAP.md)、[docs/README.md](docs/README.md) 与 [docs/TASKS.md](docs/TASKS.md)。

## 当前阶段（P1 · 本机原型）

已实现能力：
- **单二进制双入口**：`duobei server`（控制面 + 内嵌 React 控制台）、`duobei agent`（本机身份与能力探测）、`duobei watchdog`（独立于 Agent 的停服复服看护进程）、`duobei version`。
- **SQLite 版本化迁移**：严格开启外键与 WAL，升级前自动执行一致性备份（`VACUUM INTO`），拒绝打开高于当前程序版本的数据库。
- **单管理员认证与主密钥分离凭据库**：首次一次性初始化令牌、Argon2id 密码哈希、会话 Cookie + CSRF 保护、AES-256-GCM 信封加密，支持自动解锁（独立受限密钥文件 / Docker Secret）、手动口令解锁与主密钥轮换。
- **一键启用本机节点**：持久化 Ed25519 设备身份，重复启用幂等，自动探测工具版本与目录白名单，禁止仓库/源目录递归重叠。
- **已有 Restic 仓库只读导入与新建托管仓库**：分离入口；导入默认只读（`--no-lock` + 外部缓存，零写入），写入与维护权限独立授权，软解绑不删原仓库数据。
- **SQLite 在线一致导出与独立复服保护**：使用 SQLite `VACUUM INTO` + `PRAGMA integrity_check` 在线导出并自动排除活动 `.db/-wal/-shm/-journal`；维护窗口模式下启用脱离进程组的独立看护进程保障超时或 Agent 退出后自动复服。
- **网页闭环与安全恢复**：表单创建流程、手动触发与脱敏日志查看、明确快照 ID 还原至空目录（拒绝覆盖非空目录，禁止 `latest`）。

## 节点外部工具依赖

| 角色 | 依赖工具 | 说明 |
| --- | --- | --- |
| 控制面主机（纯控制面） | 无 | 内置纯 Go SQLite 驱动与 React 静态产物 |
| 本机 / 采集节点 | `restic` >= 0.16 | 必选，用于快照采集、只读列举与恢复 |
| 扩展存储节点（P2+） | `rclone`、`rest-server` | 按实际存储后端安装 |

## 快速构建与启动

```bash
# 1. 构建前端并编译单二进制
make all

# 2. 启动服务端（默认监听 :8090）
./bin/duobei server \
  --listen=127.0.0.1:8090 \
  --data-dir=./var/server \
  --key-file=./var/keys/master.key \
  --allowed-sources=/srv,/tmp \
  --allowed-repos=/tmp/duobei-repos \
  --allowed-restores=/tmp/duobei-restores

# 3. 探测本机 Agent 能力
./bin/duobei agent --probe
```

首次启动会在控制台日志及 `<data-dir>/setup.token` 输出一次性初始化令牌，浏览器访问 `http://127.0.0.1:8090` 即可完成初始化。

## 原生与 Docker 部署

- **原生 systemd**：执行 `sudo ./deploy/install.sh install ./bin/duobei`（卸载 `sudo ./deploy/install.sh uninstall` 默认保留 `/var/lib/duobei` 备份数据）。
- **Docker Compose**：在 `deploy/` 目录生成 `master.key`（`openssl rand -hex 32 > deploy/master.key && chmod 600 deploy/master.key`）后执行 `docker compose -f deploy/docker-compose.yml up -d`。
