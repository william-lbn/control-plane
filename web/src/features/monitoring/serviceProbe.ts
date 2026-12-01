import type { MetricHistory } from '../../api.ts';

type Probe = NonNullable<MetricHistory['service_probe']>;
const labels: Record<string, string> = {
  verified: '已核验证书与名称',
  established: '已建立加密连接',
  verification_failed: '证书验证失败',
  bound_query_succeeded: '原租户与时间线统计查询成功',
  authentication_rejected: '探针角色认证被拒绝',
  not_reached: '未到达 SQL 阶段',
  not_attempted: '本次未发起 SQL',
  unknown: '未知（该阶段未获确证）',
};
const reasons: Record<string, string> = {
  source_unavailable: '采集来源或身份核验未就绪',
  connect_unconfirmed: '未确认连接建立',
  query_unconfirmed: '未确认统计查询完成',
};

export function serviceProbeThreshold(probe: Probe) {
  if (probe.stale_after_seconds == null) return '';
  const sources: Record<string, string> = {
    site_configuration: '站点配置',
    worker_interval_default: '默认三个 Worker 采集周期',
  };
  const source = sources[probe.threshold_source ?? ''] ?? '配置来源未知';
  return `来源记录过期阈值 ${probe.stale_after_seconds} 秒（${source}）。`;
}

export function serviceProbeObservation(probe: Probe, formatTime: (value: string) => string) {
  if (probe.freshness === 'no_sample') return '所选窗口没有合格的端点探测样本。';
  const latest = probe.latest_sample_at ? formatTime(probe.latest_sample_at) : '未知';
  const age = probe.freshness === 'stale' ? '已过期' : '在采集时限内';
  const tls = labels[probe.tls_state] || labels.unknown;
  const sql = labels[probe.sql_state] || labels.unknown;
  const reason = reasons[probe.latest_stage];
  const bound = probe.last_bound_sql_at;
  return (
    `最近来源记录 ${latest}（${age}）。该次 TLS 状态为${tls}，SQL 状态为${sql}。` +
    (reason ? `${reason}。` : '') +
    (bound ? `窗口内最后一次确认 SQL 返回于 ${formatTime(bound)}。` : '')
  );
}
