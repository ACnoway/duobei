# 脱离面板独立恢复手册 · Independent Recovery Guide

本手册用于极端故障场景：当 Duobei 控制面、业务源机 A 和大盘机 B 均不可用，如何使用异地仓库或归档与对应的恢复包找回指定历史版本。恢复包包含访问资料和索引，不包含业务数据本身。

## 准备材料
1. 对应目的地的加密恢复包（`<kitId>.duobei-kit.enc`）及其独立口令。
2. 若目的地使用 `tar_zst_age` 加密归档，还需另行保管的 `age` 私钥身份文件（`age-identity.txt`）。
3. 预先离线保存经校验、支持 `kit decrypt` 的 Duobei 发布包，以及按场景需要的 `restic`、`age`、`zstd`、`tar`、`sha256sum`、`jq`。若需访问云存储，还须保留对应授权材料；`restic_tar` 另需打包时的目标仓库密码。

## 第一步：离线解密 Recovery Kit

`.duobei-kit.enc` 是 Duobei 自有的 `DUOBEI-KIT-V1` 格式，不是 age 文件。解密只使用本地二进制和恢复包的独立口令，不需要启动服务、连接网络、打开面板数据库或读取 Vault 主密钥。支持之前导出的 V1 包；旧版二进制若没有此子命令，请换用已校验的新版二进制。

以下命令从解压后的发布目录 `duobei_<版本>_<系统>_<架构>/` 执行，其中 `duobei` 和 `RECOVERY_GUIDE.md` 同级。源码构建时将 `./duobei` 换成 `./bin/duobei`；已安装可用 `duobei`。先在可信的离线机器上准备私有工作目录，不要使用共享目录。示例中的路径请替换为实际值。

```bash
set -euo pipefail
umask 077
work=$(mktemp -d "$HOME/duobei-recovery.XXXXXXXX")
./duobei kit decrypt --in /media/backup/example.duobei-kit.enc \
  --passphrase-file /media/separate/kit.pass --out "$work/kit.tar.gz"
tar -tzf "$work/kit.tar.gz"
mkdir "$work/kit"
tar -xzf "$work/kit.tar.gz" -C "$work/kit"
```

口令文件必须是普通文件，Unix 权限为 `0400` 或 `0600`。省略 `--passphrase-file` 时从标准输入读取至 EOF，拒绝直接在可回显的终端输入。可让密码管理器通过管道提供口令；Windows 可在 `cmd.exe` 下使用 `duobei.exe kit decrypt --in example.duobei-kit.enc --out kit.tar.gz < kit.pass`，并用 NTFS ACL 限制口令和输出目录为仅当前用户可读。不要把口令值放在命令行、环境变量或日志中。输入按原始字节读取，仅去除末尾一个 LF 或 CRLF，保留空格。

程序先认证密文再验证归档成员，只将识别出的普通文件重新封装为一个新的 `tar.gz`，不自动解包。输出文件以 `0600` 排他创建，已有文件（包括符号链接）一律拒绝。V1 的 Argon2id 参数固定为 64 MiB、3 轮、4 线程；加密 JSON 限 32 MiB，解压后的 tar 限 64 MiB，口令限 2 MiB。口令错误、密文损坏或超限时不会生成可用恢复包。发生写入错误时请核查是否残留明文。

`kit/` 中的 `endpoint.json` 描述端点，`repo_credentials.json` 含仓库凭据，`batches_index.json` 记录快照和分卷索引，`manifest_verify_pubkeys.json` 保存验签公钥，`README_RECOVERY.md` 提供参考步骤。先检查仓库位置和快照身份，不要把文件内容作为 shell 脚本执行。**解密后的 tar.gz 和展开文件都含明文凭据**，仅在隔离环境中保留，恢复完成后按组织策略清理。

## 场景一：仅剩在线 Restic 仓库（例如 C / R2）

如果 `resticRepository` 是 `rclone:drive:backups/site` 这样的网盘位置，先在恢复机安装 Rclone，并用单独保管的配置或重新授权恢复同名连接，确认它仍指向原来的网盘和目录。恢复包不含服务账户的 Rclone 配置、OAuth 令牌或网盘密码。不要为找不到的仓库执行 `restic init`。
1. 按上节解密并展开，核对 `batches_index.json` 中的快照 ID 与捕获时间。
2. 校验仓库并按明确快照 ID（禁止盲目使用 `latest`）恢复至空目录：

```bash
RESTIC_REPOSITORY=$(jq -er '.resticRepository' "$work/kit/repo_credentials.json")
export RESTIC_REPOSITORY
jq -er '.resticPassword' "$work/kit/repo_credentials.json" > "$work/restic.pass"
export RESTIC_PASSWORD_FILE="$work/restic.pass"
restic snapshots
restic check --read-data
mkdir "$work/restore-v1"
restic restore --target "$work/restore-v1" -- "<EXACT_SNAPSHOT_ID>"
```

## 场景二：仅剩离线签名分卷归档（例如 D / OpenList WebDAV）
1. 从 Recovery Kit 的 `manifest_verify_pubkeys.json` 取出可信 Ed25519 公钥（禁止使用归档目录内自带的未知公钥），验证 `manifest.sig` 对 `manifest.json` 原始字节的签名。
2. 按 `manifest.json` 中的 `parts` 核对每个分卷的文件大小与 SHA-256：

```bash
sha256sum part-*
```

3. 确保目录内 `part-*` 与已验证清单完全一致，无额外分卷且按编号排序。使用空目录，按格式选择下列一种方案：
- **加密归档 (`tar_zst_age`)**：
```bash
mkdir "$work/restore-v1"
cat part-* | age -d -i /path/to/age-identity.txt | zstd -d | tar -xf - -C "$work/restore-v1"
```
- **Restic 仓库包 (`restic_tar`)**：
```bash
mkdir "$work/restored-repo" "$work/restore-v1"
cat part-* | tar -xf - -C "$work/restored-repo"
export RESTIC_REPOSITORY="$work/restored-repo" RESTIC_PASSWORD_FILE=/media/separate/target-repo.pass
restic check --read-data
restic restore --target "$work/restore-v1" -- "<targetSnapshotId>"
```
- **普通归档 (`tar_zst`)**：
```bash
mkdir "$work/restore-v1"
cat part-* | zstd -d | tar -xf - -C "$work/restore-v1"
```

## 场景三：重建面板控制面
1. 取回面板一致性自备文件（`sbk_*.sqlite`）与 `sbk_*.manifest.json`，核对 `sha256` 与 `schemaVersion`。
2. 将 SQLite 文件与独立保管的主密钥文件（或手动模式口令）放置到新控制面主机，以暂停模式启动后对账在线 Agent，确认无冲突后再在控制台点击恢复调度（或调用 `POST /api/v1/system/resume`）：

```bash
duobei server \
  --paused \
  --listen=127.0.0.1:8090 \
  --data-dir=/var/lib/duobei/server \
  --key-file=/etc/duobei/keys/master.key
```

## 场景四：无缓存恢复增量归档链（`native_delta`）
1. 取得同一目的地下的增量归档链目录（含各版本 `vNNNN-<setId>/manifest.json`、`manifest.sig` 与分卷 `part-*`），以及 Recovery Kit 中的可信 Ed25519 公钥和（如加密）`age` 私钥。
2. 定位目标版本 `manifest.json` 中的 `baseVersionNo`，先对 `baseVersionNo` 至目标版本逐个验证 `manifest.sig` 与全部分卷 SHA-256。
3. 从 `baseVersionNo` 全量基线起按版本号顺序逐层解密/解压覆盖到空目录，并在每层按 `deletedPaths` 删除已移除文件，最后逐文件核对目标版本 `manifest.json` 中的 `files[].sha256`。
