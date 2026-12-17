# 脱离面板独立恢复手册 · Independent Recovery Guide

本手册用于极端故障场景：当 Duobei 控制面、业务源机 A 和大盘机 B 均不可用，仅剩单个异地目的地（在线仓库 C 或离线归档 D）与对应的加密恢复包（`.duobei-kit.enc`）及独立口令时，如何完全依赖原生开源工具找回指定历史版本。

## 准备材料
1. 对应目的地的加密恢复包（`<kitId>.duobei-kit.enc`）及其独立口令。
2. 若目的地使用 `tar_zst_age` 加密归档，还需另行保管的 `age` 私钥身份文件（`age-identity.txt`）。
3. 干净环境所需原生工具：`restic`、`age`、`zstd`、`tar`、`sha256sum`。

## 场景一：仅剩在线 Restic 仓库（例如 C / R2）
1. 解密 Recovery Kit 获取 `repo_credentials.json` 与 `batches_index.json`。
2. 校验仓库并按明确快照 ID（禁止盲目使用 `latest`）恢复至空目录：

```bash
export RESTIC_REPOSITORY="<从 repo_credentials.json 获取>"
export RESTIC_PASSWORD="<从 repo_credentials.json 获取>"
restic snapshots
restic check --read-data
mkdir -p /tmp/restore-v1
restic restore <EXACT_SNAPSHOT_ID> --target /tmp/restore-v1
```

## 场景二：仅剩离线签名分卷归档（例如 D / OpenList WebDAV）
1. 从 Recovery Kit 的 `manifest_verify_pubkeys.json` 取出可信 Ed25519 公钥（禁止使用归档目录内自带的未知公钥），验证 `manifest.sig` 对 `manifest.json` 原始字节的签名。
2. 按 `manifest.json` 中的 `parts` 核对每个分卷的文件大小与 SHA-256：

```bash
sha256sum part-*
```

3. 按格式重组并解压到空目录：
- **加密归档 (`tar_zst_age`)**：
```bash
cat part-* | age -d -i /path/to/age-identity.txt | zstd -d | tar -xf - -C /tmp/restore-v1
```
- **Restic 仓库包 (`restic_tar`)**：
```bash
mkdir -p /tmp/restored-repo /tmp/restore-v1
cat part-* | tar -xf - -C /tmp/restored-repo
RESTIC_REPOSITORY=/tmp/restored-repo RESTIC_PASSWORD="<仓库密码>" restic check --read-data
RESTIC_REPOSITORY=/tmp/restored-repo RESTIC_PASSWORD="<仓库密码>" restic restore <targetSnapshotId> --target /tmp/restore-v1
```
- **普通归档 (`tar_zst`)**：
```bash
cat part-* | zstd -d | tar -xf - -C /tmp/restore-v1
```

## 场景三：重建面板控制面
1. 取回面板一致性自备文件（`sbk_*.sqlite`）与 `sbk_*.manifest.json`，核对 `sha256` 与 `schemaVersion`。
2. 将 SQLite 文件与独立保管的主密钥文件（或手动模式口令）放置到新控制面主机，以暂停模式启动后对账在线 Agent，确认无冲突后再在控制台点击恢复调度（或调用 `POST /api/v1/system/resume`）：

```bash
duobei server \
  --paused \
  --listen=127.0.0.1:8090 \
  --data-dir=/var/lib/duobei/server \
  --key-file=/etc/duobei/master.key
```

## 场景四：无缓存恢复增量归档链（`native_delta`）
1. 取得同一目的地下的增量归档链目录（含各版本 `vNNNN-<setId>/manifest.json`、`manifest.sig` 与分卷 `part-*`），以及 Recovery Kit 中的可信 Ed25519 公钥和（如加密）`age` 私钥。
2. 定位目标版本 `manifest.json` 中的 `baseVersionNo`，先对 `baseVersionNo` 至目标版本逐个验证 `manifest.sig` 与全部分卷 SHA-256。
3. 从 `baseVersionNo` 全量基线起按版本号顺序逐层解密/解压覆盖到空目录，并在每层按 `deletedPaths` 删除已移除文件，最后逐文件核对目标版本 `manifest.json` 中的 `files[].sha256`。
