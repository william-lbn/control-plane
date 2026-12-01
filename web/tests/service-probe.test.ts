import assert from 'node:assert/strict';
import test from 'node:test';
import type { MetricHistory } from '../src/api.ts';
import {
  serviceProbeObservation,
  serviceProbeThreshold,
} from '../src/features/monitoring/serviceProbe.ts';

const sample: NonNullable<MetricHistory['service_probe']> = {
  source: 'dsga_worker_proxy_statistics_v1',
  query_cutoff: '2026-12-01T12:00:00Z',
  latest_sample_at: '2026-12-01T11:59:40Z',
  last_bound_sql_at: null,
  sample_count: 1,
  bound_sql_count: 0,
  freshness: 'fresh',
  latest_stage: 'connect_unconfirmed',
  tls_state: 'unknown',
  sql_state: 'unknown',
  public_client_state: 'not_collected',
};
test('A qualified sample with unknown stages remains visible separately from an empty window', () => {
  assert.match(
    serviceProbeObservation(sample, (v) => v),
    /11:59:40Z.*在采集时限内.*TLS 状态为未知.*SQL 状态为未知.*未确认连接建立/,
  );
  assert.match(
    serviceProbeObservation({ ...sample, freshness: 'stale' }, (v) => v),
    /已过期/,
  );
  const empty = {
    ...sample,
    latest_sample_at: null,
    sample_count: 0,
    freshness: 'no_sample' as const,
  };
  assert.equal(
    serviceProbeObservation(empty, (v) => v),
    '所选窗口没有合格的端点探测样本。',
  );
});
test('The Console displays the reported seconds and source, including an explicit site value equal to the default', () => {
  assert.equal(serviceProbeThreshold(sample), '');
  assert.match(
    serviceProbeThreshold({
      ...sample,
      stale_after_seconds: 90,
      threshold_source: 'worker_interval_default',
    }),
    /90 秒.*默认三个 Worker/,
  );
  assert.match(
    serviceProbeThreshold({
      ...sample,
      stale_after_seconds: 90,
      threshold_source: 'site_configuration',
    }),
    /90 秒.*站点配置/,
  );
});
