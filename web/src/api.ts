import { decodeAPIResponse } from './shared/apiResponse.ts';
export { ApiError } from './shared/apiResponse.ts';

export type User = { id: string; username: string; role: string; sso_organization_id?: string };
export type Organization = {
  id: string;
  name: string;
  slug: string;
  role: string;
  state: string;
  console_sso_required?: boolean;
};
export type Page<T> = { items: T[]; next_cursor: string | null };
export type BranchComputeMode = 'inline_optional' | 'separate' | 'unavailable';
export type Project = {
  branch_compute_mode?: BranchComputeMode;
  effective_permission: 'admin' | 'editor' | 'viewer' | 'none';
  id: string;
  org_id: string;
  name: string;
  region_id: string;
  postgres_version: number;
  state: string;
  source: string;
  default_branch_id: string | null;
  created_at: string;
};
export type Branch = {
  id: string;
  project_id: string;
  name: string;
  parent_branch_id: string | null;
  parent_lsn: string | null;
  parent_timestamp: string | null;
  restore_source: 'current' | 'timestamp' | 'lsn';
  is_default: boolean;
  protected: boolean;
  state: string;
  expires_at?: string | null;
  expiration_status?: string;
  created_at: string;
};
export type BranchService = {
  driver_enabled?: boolean;
  registered_resources?: number;
  service_kind: string;
  desired_state: string;
  observed_state: string;
  driver_version?: string | null;
  public_endpoint?: string | null;
  enabled: boolean;
  reason: string;
};
export type Runtime = {
  reported_cpu_milli?: number;
  reported_memory_mib?: number;
  observed_state: string;
  observed_at: string;
  phase?: string;
  cpu_milli?: number;
  memory_mib?: number;
  pod_name?: string;
  node_name?: string;
  workload_uid?: string;
  workload_created_at?: string;
  error?: string;
};
export type IdlePolicy = {
  scale_to_zero: boolean;
  idle_timeout_seconds: number;
};
export type LifecycleCapability = {
  resume_mode?: 'explicit' | 'unavailable' | 'unverified';
  enabled: boolean;
  can_disable: boolean;
  reason: string;
  min_idle_timeout_seconds: number;
  max_idle_timeout_seconds: number;
  step_seconds: number;
  default_idle_timeout_seconds: number;
  default_scale_to_zero: boolean;
};
export type Endpoint = {
  lifecycle_capability?: LifecycleCapability;
  sql_admission?: { state: 'blocked' | 'no_recorded_closure' | 'unknown'; reason?: string };
  connection_defaults?: {
    mode: 'platform' | 'managed';
    role: string;
    database: string;
    version_token: string;
    platform_role?: string;
    platform_database?: string;
  };
  id: string;
  endpoint_type: 'read_write' | 'read_only';
  project_id: string;
  branch_id: string;
  selector: string;
  state: string;
  observed_state: string;
  workload_kind: string;
  role_name: string;
  database_name: string;
  version: number;
  scale_to_zero: boolean;
  idle_timeout_seconds: number;
  min_cpu_milli: number | null;
  max_cpu_milli: number | null;
  min_memory_mib: number | null;
  max_memory_mib: number | null;
  runtime: Runtime;
};
export type Feature = { enabled: boolean; reason: string };
export type MemoryBirthRange = { min_memory_mib: number; max_memory_mib: number };
type ComputeBounds = {
  min_cpu_milli: number;
  max_cpu_milli: number;
  min_memory_mib: number;
  max_memory_mib: number;
};
export type PostgresRuntime = {
  /** Exact VM combinations, separate from the initial selection in bounds. */
  vm_size_options?: ComputeBounds[];
  lifecycle_capability?: LifecycleCapability;
  catalog_version?: string;
  /** Only these servers accept catalog_version on a new project. */
  project_catalog_guard?: true;
  /** Allocatable CPU quantum in millicores. Not a preset or a reservation. */
  cpu_step_milli?: number;
  fixed_cpu_only?: boolean;
  memory_birth_ranges?: MemoryBirthRange[];
  min_selectable_max_cpu_milli?: number;
  flavor_id?: string;
  default_flavor?: boolean;
  postgres_version: number;
  region_id: string;
  create_enabled: boolean;
  memory_scaling: 'vm' | 'vm_and_postgres' | 'fixed';
  bounds: ComputeBounds;
  default_bounds?: ComputeBounds;
  memory_slot_mib: number;
};
export type Capabilities = {
  postgres_runtimes?: PostgresRuntime[];
  compute_flavors?: PostgresRuntime[];
  cluster_id: string;
  cluster_id_source?: 'site_name' | 'legacy_region' | 'unconfigured';
  observed_at: string;
  features: Record<string, Feature>;
  services: Record<string, Feature>;
  runtime?: RuntimeStatus;
};
export type RuntimeStatus = {
  process_role: 'all' | 'api' | 'worker';
  separated: boolean;
  controller_status: 'active' | 'stale' | 'unavailable';
  epoch?: number;
  last_heartbeat_at?: string;
};
export type OperationStep = {
  ordinal: number;
  name: string;
  state: string;
  attempts: number;
  detail: string | null;
  updated_at: string;
};
export type Operation = {
  id: string;
  action: string;
  state: string;
  resource_id: string;
  error_code: string | null;
  error_message: string | null;
  retryable: boolean;
  created_at: string;
  finished_at: string | null;
  steps: OperationStep[];
};
export type Metric = {
  sampled_at: string;
  observed_state: string;
  cpu_allocated_milli: number | null;
  cpu_used_milli: number | null;
  memory_allocated_mib: number | null;
  memory_used_mib: number | null;
  connections: number | null;
  active_connections: number | null;
  database_size_bytes: number | null;
  errors: Record<string, string>;
};
export type MetricHistory = {
  endpoint_id: string;
  period: string;
  sample_count: number;
  latest_age_seconds: number | null;
  fresh: boolean;
  sources: Record<string, string>;
  service_probe?: {
    source: string;
    query_cutoff: string;
    latest_sample_at: string | null;
    last_bound_sql_at: string | null;
    sample_count: number;
    bound_sql_count: number;
    freshness: 'fresh' | 'stale' | 'no_sample';
    stale_after_seconds?: number;
    threshold_source?: 'worker_interval_default' | 'site_configuration';
    latest_stage: string;
    tls_state: string;
    sql_state: string;
    public_client_state: 'not_collected';
  };
  items: Metric[];
};
export type ConnectionInfo = {
  host: string;
  port: number;
  role: string;
  database: string;
  ssl_mode: string;
  endpoint_selector: string;
  connection_uri_template: string;
  password_included: boolean;
};
export type QueryResult = {
  columns: string[];
  rows: unknown[][];
  command: string;
  truncated: boolean;
};

function csrf(): string {
  const part = document.cookie.split('; ').find((value) => value.startsWith('neon_v2_csrf='));
  return part ? decodeURIComponent(part.split('=')[1]) : '';
}

export async function api<T>(path: string, options: RequestInit = {}): Promise<T> {
  const method = options.method?.toUpperCase() || 'GET';
  const headers = new Headers(options.headers);
  if (options.body && !(options.body instanceof FormData) && !headers.has('Content-Type'))
    headers.set('Content-Type', 'application/json');
  if (method !== 'GET' && method !== 'HEAD') headers.set('X-CSRF-Token', csrf());
  const response = await fetch(path, { ...options, headers, credentials: 'same-origin' });
  return decodeAPIResponse<T>(response);
}

export const projectPath = (id: string) => `/api/v1/projects/${encodeURIComponent(id)}`;
export const endpointPath = (project: string, endpoint: string) =>
  `${projectPath(project)}/endpoints/${encodeURIComponent(endpoint)}`;
export const route = (project: string, page = '') =>
  `#/projects/${encodeURIComponent(project)}${page ? '/' + page : ''}`;
