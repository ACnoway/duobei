# 多备一份 · Duobei

开源自托管多节点备份面板（Go 单二进制控制面 + Agent + 内嵌 React/React Flow 控制台）。

> 设计基线与演进路线：[ROADMAP.md](ROADMAP.md) · [技术设计目录](docs/README.md) · [分阶段任务清单](docs/TASKS.md) · [独立恢复手册](docs/RECOVERY_GUIDE.md)

## v0.1（P1 + P2 + P3）已实现能力

### P1 · 本机原型与安全地基
- **单二进制多入口**：`duobei server`（控制面 + 内嵌 React 控制台）、`duobei agent`（设备身份/能力探测/主动出站 WSS）、`duobei watchdog`（脱离进程组的独立停服复服看护）、`duobei version`。
- **SQLite 版本化迁移**：严格开启外键与 WAL，升级前自动 `VACUUM INTO` 备份、校验和核验与高版本拒开保护。
- **单管理员与主密钥分离凭据库**：一次性 `setup.token`、Argon2id 会话与 CSRF 校验、AES-256-GCM 信封加密，支持自动解锁（受限密钥文件 / Docker Secret）、手动口令解锁与主密钥轮换。
- **已有 Restic 仓库只读导入与 SQLite 在线导出**：分离导入/新建入口，只读导入全程 `--no-lock` + 外部缓存零写入；SQLite 使用 `VACUUM INTO` + `PRAGMA integrity_check` 在线导出并自动排除活动 WAL/SHM。

### P2 · 跨机调度与双视图编辑
- **无公网 IP 节点主动接入**：一次性注册码、Ed25519 挑战签名、出站 WSS（可选 mTLS）、15s 心跳、90s 租约续期、节点吊销与本地尝试日志断线对账。
- **版本化脚本与隔离**：脚本正文 Vault 加密，节点本机独立授权开关（服务端无法开启），剥离工具/主密钥环境变量与进程组超时强杀。
- **分支独立时钟与物理仓库锁**：支持 `manual` / `on_success` / `interval` / 跨月 `calendar` / 五字段 `cron`、IANA 时区与夏令时、`all` / `last_per_day` / `latest_in_window` 选版、`merge` / `replay` / `skip` 补跑；按规范化 `physical_key` 排序加锁、写者优先与节点并发槽位限额。
- **React Flow 双视图控制台 + SSE**：画布与表单共享单一草稿，拖拽仅更新独立 `layoutRev` 不改变执行 `rev`，支持未来 5 次触发预览、多后端探测（`rest-server` / S3 R2 / Rclone OneDrive / WebDAV OpenList）、Rclone `/dev/shm` 令牌续期与 Webhook 告警。

### P3 · v0.1 多目标复制与独立灾难恢复
- **在线跨仓精确复制与三种离线签名归档**：按精确快照 ID 执行 `restic copy`；支持 `tar_zst`（须显式确认明文）、`tar_zst_age`（标准 X25519 age 公钥加密）与 `restic_tar`（独立加密仓库包），自动拆分有序 SHA-256 分卷并用 Ed25519 签署 `manifest.sig`，支持同集合缺卷断点补传。
- **模式降级与预算保护**：认证失败先重授权、限流退避、持续锁不兼容按授权与空间/流量预算切换隔离归档前缀，加密分支永不自动降级明文。
- **独立口令加密 Recovery Kit 与面板自备**：按目的地导出限时单次下载的 `.duobei-kit.enc`（含原生恢复命令、凭证、验签公钥与批次索引），支持脱离面板/A/B 独立还原；提供控制面 SQLite 一致性自备导出。
- **安全手动维护**：预览精确快照与受保护排除原因（外部导入、活跃保护引用、未达标异地副本），执行前再次鉴权并在独占锁内复算防漂移（v0.1 自动清理保持关闭）。

## 快速构建与启动

```bash
# 1. 构建前端并编译单二进制
make all

# 2. 启动控制面服务端（默认监听 :8090）
./bin/duobei server \
  --listen=127.0.0.1:8090 \
  --data-dir=./var/server \
  --key-file=./var/keys/master.key \
  --allowed-sources=/srv,/tmp \
  --allowed-repos=/tmp/duobei-repos \
  --allowed-restores=/tmp/duobei-restores

# 3. 远端节点一次性注册并建立出站 WSS 连接
./bin/duobei agent \
  --server=https://panel.example.com \
  --enroll-token=enr_xxxxxxxx \
  --state-dir=/var/lib/duobei/agent
```

## 部署模板
- 原生 Linux + systemd：`deploy/install.sh`、`deploy/systemd/`
- Docker Compose：`deploy/Dockerfile`、`deploy/docker-compose.yml`
- 大盘机 B 只追加接收端：`deploy/rest-server/docker-compose.yml`
- Nginx WSS/SSE 反代：`deploy/nginx/duobei-wss.conf`
