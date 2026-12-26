export interface VaultStatus {
  initialized: boolean;
  mode: 'auto' | 'manual';
  locked: boolean;
  keyId?: string;
  activeKeyVersion: number;
  reason?: string;
}

export interface SystemInfo {
  version: { version: string; commit: string; goVersion: string; os: string; arch: string };
  initialized: boolean;
  schemaVersion: number;
  paused?: boolean;
  pauseReason?: string;
  vault: VaultStatus;
  features: Record<string, boolean>;
}

export interface CaptureConfig {
  source: string;
  repo: string;
  nativeId: string;
}

export interface RemoteCaptureItem extends CaptureConfig {
  id: string;
  state: 'offered' | 'running' | 'unknown' | 'succeeded' | 'failed';
  createdAt: number;
  finishedAt?: number;
  snapshotId?: string;
}

export interface NodeItem {
  id: string;
  name: string;
  generation: number;
  address?: string;
  seenAt?: number;
  revokedAt?: number;
  isLocal: boolean;
  online?: boolean;
  capabilities: {
    roles: string[];
    os: string;
    arch: string;
    tools: Record<string, { available: boolean; version?: string; path?: string }>;
    capture?: CaptureConfig;
    allowedSources: string[];
    allowedRepos: string[];
    allowedRestores: string[];
    restoreReceive?: boolean;
    dockerEnabled: boolean;
    dockerAvailable: boolean;
    scriptsEnabled: boolean;
    watchdogReady: boolean;
  };
}

export interface EndpointItem {
  id: string;
  name: string;
  kind: string;
  nodeId?: string;
  config: Record<string, any>;
  probe?: {
    reachable: boolean;
    recommendedMode: string;
    hopDiagnosis: string;
    latencyMs: number;
    safeError?: string;
  };
}

export type HookPhase = 'pre' | 'post_success' | 'finally';
export type HookBindings = Partial<Record<HookPhase, { id: string; rev: number }>>;

export interface HookItem {
  id: string;
  name: string;
  nodeId: string;
  phase: 'pre' | 'post_success' | 'finally';
  activeRev: number;
  digest: string;
  interpreter: string;
  timeoutSeconds: number;
  createdAt: number;
}

export interface RepoItem {
  id: string;
  endpointId: string;
  name: string;
  locator: string;
  /** Server root allowlist only; not a check of Rclone credentials or availability. */
  rcloneRootAllowed?: boolean;
  physicalKey: string;
  nativeId?: string;
  origin: 'managed' | 'imported';
  canWrite: boolean;
  canMaintain: boolean;
  grantRev: number;
  createdAt: number;
}

export interface SnapshotReplica {
  id: string;
  batchId: string;
  repoId: string;
  format: string;
  locator: string;
  state: string;
  capturedAt: number;
  complete: boolean;
  provenance: string;
  meta?: {
    shortId?: string;
    hostname?: string;
    paths?: string[];
    tags?: string[];
    filesNew?: number;
    dataAddedBytes?: number;
  };
}

export interface FailedCopy {
  flowRev: number;
  stepId: string;
  batchId: string;
  sourceRepoId: string;
  targetRepoId: string;
  capturedAt: number;
  retryCount: number;
  retryAt?: number;
}

export interface FlowItem {
  id: string;
  name: string;
  enabled: boolean;
  activeRev: number;
  defaults?: { timezone?: string; missed?: 'merge' | 'replay' | 'skip'; retries?: number; copyRetries?: number };
  steps: Array<{
    id: string;
    op: 'capture' | 'replicate' | 'verify' | 'evict';
    runnerId: string;
    sourceId?: string;
    targetId?: string;
    requires: string[];
    schedule: {
      trigger: 'manual' | 'on_success' | 'interval' | 'calendar' | 'cron';
      seconds?: number; expr?: string; anchor?: string; selectionWindow?: string; select?: string;
    };
    nextAt?: number;
    dispatchError?: string;
    waitingCopies?: number;
    pendingCopies?: number;
    failedCopies?: number;
    config: {
      paths?: string[];
      hooks?: HookBindings;
      excludes?: string[];
      sqlite?: string[];
      consistency?: 'online' | 'maintenance';
      mode?: string;
      obligation?: 'every' | 'selected' | 'extra';
    };
  }>;
}

export interface RunItem {
  id: string;
  flowId: string;
  flowName: string;
  flowRev: number;
  triggerKey: string;
  state: string;
  startedAt: number;
  finishedAt?: number;
}

export interface RunDetail {
  run: Omit<RunItem, 'flowName'>;
  flowName: string;
  stepRuns: { id: string; stepId: string }[];
  attempts: {
    id: string;
    stepRunId: string;
    attemptNo: number;
    state: string;
    result?: {
      safeMessage?: string;
      batchId?: string;
      sourceRepoId?: string;
      targetRepoId?: string;
      snapshotId?: string;
      complete?: boolean;
      filesNew?: number;
      filesChanged?: number;
      dataAddedBytes?: number;
    };
  }[];
  logs: { id: number; attemptId: string; seq: number; level: string; message: string; createdAt: number }[];
}

export interface RunReplay {
  runId: string;
  flowName: string;
  pinnedFlowRev: number;
  currentActiveRev: number;
  configDrifted: boolean;
  digest: string;
  historicalSteps: FlowItem['steps'] | null;
  attempts: unknown[] | null;
}

export interface JobItem {
  id: string;
  kind: string;
  state: string;
  refId?: string;
  result?: any;
  error?: { code?: string; message?: string };
}

export interface AuditItem {
  seq: number;
  actor: string;
  action: string;
  resource: string;
  decision: string;
  requestId: string;
  at: number;
}

let csrfToken = '';

export function setCsrfToken(token: string) {
  csrfToken = token || '';
}

export function getCsrfToken(): string {
  return csrfToken;
}

export function newIdempotencyKey(): string {
  return 'idem_' + Math.random().toString(36).slice(2) + '_' + Date.now();
}

export async function apiFetch<T = any>(
  path: string,
  options: { method?: string; body?: any; idempotencyKey?: string; ifMatch?: string; signal?: AbortSignal } = {}
): Promise<T> {
  const method = options.method || 'GET';
  const headers: Record<string, string> = {};
  if (options.ifMatch) headers['If-Match'] = options.ifMatch;
  if (options.body !== undefined) {
    headers['Content-Type'] = 'application/json';
  }
  if (method !== 'GET' && method !== 'HEAD' && csrfToken) {
    headers['X-CSRF-Token'] = csrfToken;
  }
  if (options.idempotencyKey) {
    headers['Idempotency-Key'] = options.idempotencyKey;
  }

  const res = await fetch('/api/v1' + path, {
    method,
    headers,
    credentials: 'same-origin',
    signal: options.signal,
    body: options.body !== undefined ? JSON.stringify(options.body) : undefined,
  });

  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const msg = data?.message || `HTTP ${res.status}`;
    const err = new Error(msg) as Error & { code?: string; status?: number; field?: string };
    err.code = data?.code;
    err.status = res.status;
    err.field = data?.field;
    throw err;
  }
  return data as T;
}
