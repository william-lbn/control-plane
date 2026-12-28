// Bundle with the pinned pg package from examples/functions/postgres.
// Only the platform supplies the trigger invocation header. Never trust a
// caller-supplied SQL name, URL, object body or database credential.
import { createHash } from 'node:crypto';
import { readFileSync } from 'node:fs';

const matches = (value, re) => typeof value === 'string' && re.test(value);

export function admitReceipt(input, invocation) {
  const { trigger, data } = input ?? {};
  if (
    !matches(invocation, /^fti_[a-f0-9]{64}$/) ||
    input?.version !== 1 ||
    input.invocation_id !== invocation ||
    trigger?.type !== 'storage_object_created' ||
    !matches(trigger.id, /^ftr_[a-f0-9]{24}$/) ||
    !matches(data?.event_id, /^soe_[a-f0-9]{32}$/) ||
    !matches(data.bucket_name, /^[a-z][a-z0-9-]{1,61}[a-z0-9]$/) ||
    !matches(data.object_key, /^[^\p{Cc}]+$/u) ||
    !data.object_key.isWellFormed() ||
    Buffer.byteLength(data.object_key) > 1024
  )
    return null;

  const parts = data.object_key.split('/');
  if (parts.some((part) => !part || part === '.' || part === '..')) return null;
  const id = parts.at(-2);
  const digest = /^([a-f0-9]{64})\.json$/.exec(parts.at(-1))?.[1];
  if (!matches(id, /^[A-Za-z0-9_-]{1,120}$/) || !digest) return null;

  // Reconstruct the producer's entire canonical UTF-8 payload. No download
  // capability or consumer session belongs in the trigger or the receipt.
  const bytes = Buffer.from(JSON.stringify({ id, payload_sha256: digest }));
  const hash = createHash('sha256').update(bytes).digest('hex');
  if (data.size !== bytes.length || data.sha256 !== hash) return null;
  return {
    order_id: id,
    payload_sha256: digest,
    invocation_id: invocation,
    event_id: data.event_id,
    trigger_id: trigger.id,
    bucket_name: data.bucket_name,
    object_key: data.object_key,
    object_sha256: hash,
    object_size: bytes.length,
  };
}

let pool;
async function database() {
  const { default: pg } = await import('pg');
  if (pool) return pool;
  const url = new URL(process.env.DATABASE_URL);
  const ca = url.searchParams.get('sslrootcert');
  if (!ca || !url.hostname || url.searchParams.get('sslmode') !== 'verify-full') {
    throw Error('Verified SQL trust required');
  }
  // The platform sets search_path on the branch-scoped role. Discard URI
  // options so the driver cannot override that role or TLS settings.
  url.search = '';
  pool = new pg.Pool({
    connectionString: url.toString(),
    max: 1,
    connectionTimeoutMillis: 20000,
    idleTimeoutMillis: 5000,
    ssl: {
      ca: readFileSync(ca, 'utf8'),
      servername: url.hostname,
      rejectUnauthorized: true,
      minVersion: 'TLSv1.3',
    },
  });
  pool.on('error', () => {
    /* pg evicts the idle client. Do not log credentials. */
  });
  return pool;
}

async function store(row) {
  const db = await database();
  const args = [
    row.order_id,
    row.payload_sha256,
    row.invocation_id,
    row.event_id,
    row.trigger_id,
    row.bucket_name,
    row.object_key,
    row.object_sha256,
    row.object_size,
  ];
  const inserted = await db.query(
    'INSERT INTO order_receipts (order_id,payload_sha256,invocation_id,event_id,' +
      'trigger_id,bucket_name,object_key,object_sha256,object_size) ' +
      'VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING',
    args,
  );
  if (inserted.rowCount === 1) return 201;
  // A concurrent winner may have committed after INSERT obtained its
  // snapshot. A separate statement observes it without rewriting the row.
  const existing = await db.query(
    'SELECT 1 FROM order_receipts WHERE order_id=$1 AND payload_sha256=$2 ' +
      'AND invocation_id=$3 AND event_id=$4 AND trigger_id=$5 AND bucket_name=$6 ' +
      'AND object_key=$7 AND object_sha256=$8 AND object_size=$9',
    args,
  );
  return existing.rowCount === 1 ? 200 : 409;
}

export default {
  async fetch(request) {
    if (request.method !== 'POST' || !new URL(request.url).pathname.endsWith('/uploaded')) {
      return new Response('Not found', { status: 404 });
    }
    const invocation = request.headers.get('x-neon-trigger-invocation-id');
    const row = admitReceipt(await request.json().catch(() => null), invocation);
    if (!row) return new Response('Original object trigger required', { status: 403 });
    let status;
    try {
      status = await store(row);
    } catch {
      // A connection loss after commit is ambiguous. Never enqueue a second
      // write or turn it into a positive acknowledgement without a readback.
      return new Response('Reconcile original receipt', { status: 409 });
    }
    if (status === 409) return new Response('Conflicting receipt', { status });
    return Response.json({ recorded: true }, { status });
  },
};
