import { useEffect, useState } from 'react';
import { fmtAgo, fmtTime, Icon } from './ui';

export type Destination = {
  repoId: string;
  name: string;
  verifiedReplicas: number;
  unverifiedReplicas: number;
  latestRestorableCapturedAt: number;
  rpoGapSeconds: number;
};

export default function RecoveryOverview({ destinations, onRestore, onRepositories }: {
  destinations: Destination[];
  onRestore: (repoId: string) => void;
  onRepositories: () => void;
}) {
  // Age server-reported gaps without relying on the workstation's clock.
  const [elapsed, setElapsed] = useState(0);
  useEffect(() => {
    setElapsed(0);
    const start = performance.now();
    const timer = window.setInterval(() => setElapsed(Math.floor((performance.now() - start) / 1000)), 30000);
    return () => window.clearInterval(timer);
  }, [destinations]);

  const available = destinations.filter(d => d.latestRestorableCapturedAt > 0).length;
  const missing = destinations.length - available;
  const pending = destinations.reduce((n, d) => n + d.unverifiedReplicas, 0);
  return (
    <section className="card recovery-overview">
      <div className="recovery-head">
        <div className="recovery-head-info">
          <h3><Icon name="restore" size={18} /> 可恢复数据</h3>
          <span className={`badge ${missing ? 'warn' : 'ok'}`}>{available} / {destinations.length} 个仓库有可用版本</span>
          {pending > 0 && <span className="badge warn">{pending} 份待校验</span>}
        </div>
        <button className="btn secondary sm" onClick={onRepositories}>管理仓库</button>
      </div>
      {destinations.map(d => (
        <div className="recovery-destination" key={d.repoId}>
          <strong>{d.name}</strong>
          {d.latestRestorableCapturedAt > 0 ? (
            <div className="recovery-time">
              <span>{fmtAgo(d.rpoGapSeconds + elapsed)}</span>
              <span className="muted">{fmtTime(d.latestRestorableCapturedAt)}</span>
            </div>
          ) : <span className="muted">暂无可用版本</span>}
          <div className="row">
            <span className="muted">可用 {d.verifiedReplicas} 份</span>
            {d.unverifiedReplicas > 0 && <span className="badge warn">待校验 {d.unverifiedReplicas}</span>}
          </div>
          <button className="btn secondary sm" disabled={!d.latestRestorableCapturedAt} onClick={() => onRestore(d.repoId)}>选版本恢复</button>
        </div>
      ))}
      <p className="muted mb-0">按原始备份时间计算，包含只读导入的版本。可用数量不代表已经做过恢复演练。</p>
    </section>
  );
}
