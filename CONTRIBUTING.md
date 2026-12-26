# 贡献指南 · Contributing to Duobei

感谢关注「多备一份（Duobei）」。

## 开发前约定
1. 任何涉及数据模型、调度规则、协议消息或 API 合同的变更，请先同步更新 `docs/` 下对应设计文档，并运行 `python3 docs/reference/check.py` 确保文档链接与参考 SQL 校验通过。
2. 禁止在代码、示例配置、测试夹具或日志中硬编码真实凭据、生产路径或带口令的 URL。
3. 涉及数据恢复、只读仓库导入、权限隔离与清理保护的改动，必须附带对应的自动化回归测试（含至少一个故障/负例）。

## 本地开发与验证
```bash
# 校验设计文档与参考 SQL
python3 docs/reference/check.py

# 构建前端与 Go 单二进制
make all

# 首次初始化、恢复页、任务脚本、添加设备、运行记录与仓库和源目录选择浏览器回归（模拟 API，不连接真实仓库、不执行脚本或安装 Agent）。需安装 Edge（Windows）或 Chromium。
# 可通过 BROWSER_PATH 指定浏览器可执行文件；首次运行先在 web 下 npm ci。
(cd web && npm run build && npm run test:setup && npm run test:restore && npm run test:hooks && npm run test:devices && npm run test:runs && npm run test:repos && npm run test:safety)
# test:safety 使用模拟接口核对密钥库操作与镜像删除确认，不会更换真实密钥或同步文件。

# 安装 restic 和 rclone 后，使用临时本地别名验证网盘新建、只读导入、备份、文件下载和恢复；不访问真实网盘。
go test ./internal/engine ./internal/api -run 'TestRclone|TestManagedCloud|TestBrowseLocalScope' -count=1

# 可选：只在临时目录下载并校验固定的 Rclone；有 Restic 时同时验证私有程序路径，不修改系统安装。
DUOBEI_TEST_RCLONE_INSTALL=1 go test ./internal/engine -run TestRcloneInstallLive -count=1

# Linux：一键安装脚本离线回归（模拟下载与 Docker，不安装服务）
bash tests/agent-bootstrap.sh

# 运行全量单元与集成测试（需要本机安装 restic）
go test -v ./...
```

Windows Release 在 Linux 上使用 NSIS 3（`makensis`）和 `zip` 打包。`deploy/get-agent.sh` 的 SHA256 在构建前端时固定，修改后需重建面板。
