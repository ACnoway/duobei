import React from 'react';

export function fmtTime(ms?: number): string {
  if (!ms) return '—';
  return new Date(ms).toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  });
}

export function fmtBytes(bytes?: number): string {
  if (bytes === undefined || bytes === null || Number.isNaN(bytes)) return '—';
  if (bytes < 1024) return `${bytes} B`;
  const units = ['KB', 'MB', 'GB', 'TB'];
  let val = bytes / 1024;
  let i = 0;
  while (val >= 1024 && i < units.length - 1) {
    val /= 1024;
    i++;
  }
  return `${val >= 100 ? val.toFixed(0) : val.toFixed(1)} ${units[i]}`;
}

export function fmtAgo(seconds?: number): string {
  if (seconds === undefined || seconds === null || seconds < 0) return '—';
  if (seconds < 60) return '刚刚';
  if (seconds < 3600) return `${Math.round(seconds / 60)} 分钟前`;
  if (seconds < 86400) {
    const h = Math.floor(seconds / 3600);
    const m = Math.round((seconds % 3600) / 60);
    return m > 0 ? `${h} 小时 ${m} 分钟前` : `${h} 小时前`;
  }
  const d = Math.floor(seconds / 86400);
  const h = Math.round((seconds % 86400) / 3600);
  return h > 0 ? `${d} 天 ${h} 小时前` : `${d} 天前`;
}

const stateLabels: Record<string, string> = {
  success: '成功',
  succeeded: '成功',
  verified: '已校验',
  verified_upload: '已上传校验',
  imported_readonly: '只读导入',
  healthy: '正常',
  active: '正常',
  ready: '就绪',
  enabled: '已启用',
  idle: '空闲',
  running: '运行中',
  queued: '排队中',
  offered: '等待开始',
  pending: '等待中',
  unverified: '待校验',
  incomplete: '不完整',
  forgotten: '已清理',
  paused: '已暂停',
  disabled: '已禁用',
  reconciling: '核对中',
  failed: '失败',
  partial_failed: '部分失败',
  cancelled: '已取消',
  revoked: '已停用',
  expired: '已过期',
  error: '出错',
  unknown: '状态待确认',
};

const okStates = new Set(['success', 'succeeded', 'verified', 'verified_upload', 'imported_readonly', 'healthy', 'active', 'ready', 'enabled']);
const warnStates = new Set(['running', 'queued', 'offered', 'pending', 'unverified', 'incomplete', 'paused', 'reconciling', 'unknown']);
const neutralStates = new Set(['idle', 'disabled', 'forgotten', 'cancelled']);

export function stateLabel(state?: string): string {
  const key = state || '';
  return stateLabels[key] ?? (key || '未知');
}

export function StateBadge({ state }: { state?: string }) {
  const key = state || '';
  const cls = okStates.has(key) ? 'ok' : warnStates.has(key) ? 'warn' : neutralStates.has(key) ? '' : 'danger';
  return <span className={`badge ${cls}`.trim()}>{stateLabel(key)}</span>;
}

export function stepOpLabel(op: string): string {
  switch (op) {
    case 'capture': return '备份目录';
    case 'replicate': return '复制到其他仓库';
    case 'verify': return '校验副本';
    case 'evict': return '清理旧副本';
    default: return op;
  }
}

export function vaultModeLabel(mode?: string): string {
  return mode === 'manual' ? '手动口令' : '自动解锁';
}

export function hookPhaseLabel(phase: string): string {
  switch (phase) {
    case 'pre': return '备份前';
    case 'post_success': return '成功后';
    case 'finally': return '结束后';
    default: return phase;
  }
}

export function storageLabel(locator: string) {
  return locator?.startsWith('rclone:') ? `网盘 · ${locator.slice(7).split(':')[0]}` : '设备硬盘';
}

export function endpointKindLabel(kind: string): string {
  switch (kind) {
    case 'rest_server': return 'rest-server';
    case 's3': return 'S3 / 对象存储';
    case 'rclone': return 'Rclone 网盘';
    case 'webdav': return 'WebDAV';
    case 'node_local': return '本机目录';
    default: return kind;
  }
}

export function recommendedModeLabel(mode?: string): string {
  switch (mode) {
    case 'online':
    case 'restic':
    case 'rest_server':
      return '在线仓库';
    case 'archive':
      return '离线归档';
    case 'direct':
      return '直连';
    case 'relay':
      return '加密中继';
    case 'local':
    case 'node_local':
      return '本机直写';
    default:
      return mode || '未知';
  }
}

export function probeDiagnosisLabel(raw?: string): string {
  if (!raw) return '';
  if (raw === 'local filesystem accessible') return '本机目录可访问';
  if (raw === 'config_incomplete') return '地址信息不完整';
  if (raw === 'invalid_url') return '地址格式不对';
  if (raw === 'request_build_failed') return '无法构造检测请求';
  if (raw === 'unreachable_host') return '连不上目标地址';
  if (raw === 'outbound_policy_denied') return '被出站安全策略拦截';
  if (raw === 'missing_tool:rclone') return '未安装 rclone';
  if (raw === 'rclone_binary_ready') return 'rclone 已就绪';
  if (raw === 'unsupported_kind') return '暂不支持检测这种类型';
  if (raw.startsWith('tcp_http_ok:')) {
    return raw.replace('tcp_http_ok:', '已连通 ');
  }
  return raw;
}

export function formatLabel(fmt?: string): string {
  switch (fmt) {
    case 'restic': return 'Restic 快照';
    case 'tar_zst': return '普通压缩包';
    case 'tar_zst_age': return '加密压缩包';
    case 'restic_tar': return '仓库打包';
    case 'native_delta': return '增量归档链';
    default: return fmt || '未知格式';
  }
}

export function provenanceLabel(p?: string): string {
  switch (p) {
    case 'imported': return '外部导入';
    case 'managed': return '面板创建';
    case 'captured': return '备份生成';
    case 'replicated': return '复制生成';
    case 'local': return '本机备份';
    default: return p || '';
  }
}

export function syncModeLabel(mode?: string): string {
  if (mode === 'copy') return '仅复制';
  if (mode === 'mirror') return '镜像（含删除）';
  return mode || '-';
}

export function serviceManagerLabel(sm?: string): string {
  switch (sm) {
    case 'systemd': return 'systemd 服务';
    case 'windows_service': return 'Windows 服务';
    case 'macos_launch_agent': return 'macOS 启动项';
    default: return sm || '—';
  }
}

export function unsupportedItemLabel(item: string): string {
  if (item.startsWith('desktop_tray_ui')) return '无系统托盘（服务器版）';
  if (item === 'macos_tcc_full_disk_access') return 'macOS 完全磁盘访问权限';
  if (item === 'linux_docker_stop_start_maintenance_window') return 'Docker 停机维护窗口';
  if (item.startsWith('dev_shm_ephemeral_rclone_mount')) return '内存临时挂载（改用用户隔离目录）';
  if (item.startsWith('posix_setpgid_watchdog')) return 'POSIX 进程组看护（改用 Job Object）';
  if (item.startsWith('ungranted_tcc_protected_dirs')) return '未授权的受保护目录（需在系统设置中放行）';
  return item;
}

export function auditDecisionLabel(decision: string): string {
  if (decision.startsWith('allow')) return '允许';
  if (decision.startsWith('deny')) return '拒绝';
  return decision;
}

export type IconName =
  | 'overview'
  | 'flows'
  | 'runs'
  | 'restore'
  | 'repos'
  | 'nodes'
  | 'hooks'
  | 'engines'
  | 'settings'
  | 'logo';

export function Icon({ name, size = 16 }: { name: IconName; size?: number }) {
  const props = {
    width: size,
    height: size,
    viewBox: '0 0 24 24',
    fill: 'none',
    stroke: 'currentColor',
    strokeWidth: 1.8,
    strokeLinecap: 'round' as const,
    strokeLinejoin: 'round' as const,
    'aria-hidden': true,
    style: { flexShrink: 0 },
  };

  switch (name) {
    case 'logo':
      return (
        <svg {...props} strokeWidth={2}>
          <rect x="4" y="4" width="12" height="12" rx="3" />
          <path d="M9 20h9a2 2 0 0 0 2-2V9" />
          <path d="M8 10h4" />
        </svg>
      );
    case 'overview':
      return (
        <svg {...props}>
          <rect x="3" y="3" width="7" height="7" rx="1.5" />
          <rect x="14" y="3" width="7" height="7" rx="1.5" />
          <rect x="3" y="14" width="7" height="7" rx="1.5" />
          <rect x="14" y="14" width="7" height="7" rx="1.5" />
        </svg>
      );
    case 'flows':
      return (
        <svg {...props}>
          <circle cx="6" cy="6" r="3" />
          <circle cx="18" cy="18" r="3" />
          <path d="M9 6h5a4 4 0 0 1 4 4v5" />
        </svg>
      );
    case 'runs':
      return (
        <svg {...props}>
          <circle cx="12" cy="12" r="9" />
          <path d="M12 7v5l3 2" />
        </svg>
      );
    case 'restore':
      return (
        <svg {...props}>
          <path d="M3 12a9 9 0 1 0 3-6.7L3 8" />
          <path d="M3 3v5h5" />
        </svg>
      );
    case 'repos':
      return (
        <svg {...props}>
          <ellipse cx="12" cy="5.5" rx="8" ry="3" />
          <path d="M4 5.5v6c0 1.66 3.58 3 8 3s8-1.34 8-3v-6" />
          <path d="M4 11.5v6c0 1.66 3.58 3 8 3s8-1.34 8-3v-6" />
        </svg>
      );
    case 'nodes':
      return (
        <svg {...props}>
          <rect x="3" y="4" width="18" height="6" rx="1.5" />
          <rect x="3" y="14" width="18" height="6" rx="1.5" />
          <path d="M7 7h.01M7 17h.01" />
        </svg>
      );
    case 'hooks':
      return (
        <svg {...props}>
          <path d="m8 9-4 3 4 3" />
          <path d="m16 9 4 3-4 3" />
          <path d="m13.5 6-3 12" />
        </svg>
      );
    case 'engines':
      return (
        <svg {...props}>
          <path d="M12 3 4 7.5v9L12 21l8-4.5v-9L12 3Z" />
          <path d="M12 12 20 7.5M12 12v9M12 12 4 7.5" />
        </svg>
      );
    case 'settings':
      return (
        <svg {...props}>
          <circle cx="12" cy="12" r="3" />
          <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9c.26.6.85 1 1.51 1H21a2 2 0 1 1 0 4h-.09c-.66 0-1.25.4-1.51 1Z" />
        </svg>
      );
  }
}
