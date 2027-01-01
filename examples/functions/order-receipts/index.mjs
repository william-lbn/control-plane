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

// The manager binds the selector to this branch's Writer before launch.
// pg merges URI parameters with the client configuration, so pass only the
// validated startup selector and configure certificate verification ourselves.
export function receiptDatabase(input) {
  let url;
  try {
    url = new URL(input);
  } catch {
    throw new Error('Invalid receipt connection');
  }
  const params = url.searchParams;
  const options = params.get('options');
  const ca = params.get('sslrootcert');
  if (
    url.protocol !== 'postgresql:' ||
    !url.hostname ||
    !url.port ||
    !url.username ||
    !url.password ||
    url.pathname.length <= 1 ||
    url.hash ||
    params.size !== 3 ||
    params.get('sslmode') !== 'verify-full' ||
    !ca ||
    !options ||
    !/^endpoint=ep-[a-f0-9]{16}$/.test(options)
  ) {
    throw new Error('Invalid receipt connection');
  }
  url.search = '';
  return { connectionString: url.toString(), options, ca, servername: url.hostname };
}

export function receiptFailure(error) {
  const code = error?.code;
  if (typeof code !== 'string') return 'receipt:unclassified';
  if (/^(08|28)[A-Z0-9]{3}$/.test(code)) return 'receipt:connection';
  if (/^[0-9A-Z]{5}$/.test(code) && /^\d/.test(code)) return 'receipt:statement';
  if (/^E(CONN|HOST|NET|PIPE|TIMEDOUT|NOTFOUND|AI_)/.test(code)) return 'receipt:connection';
  if (/^(ERR_TLS_|CERT_|UNABLE_TO_|DEPTH_ZERO_)/.test(code)) return 'receipt:trust';
  return 'receipt:unclassified';
}

let pool;
async function database() {
  if (pool) return pool;
  const { default: pg } = await import('pg');
  const { connectionString, options, ca, servername } = receiptDatabase(process.env.DATABASE_URL);
  pool = new pg.Pool({
    connectionString,
    options,
    max: 1,
    connectionTimeoutMillis: 20000,
    idleTimeoutMillis: 5000,
    ssl: {
      ca: readFileSync(ca, 'utf8'),
      servername,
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
    } catch (error) {
      // Log only a bounded category. Never expose the URL, trigger or driver message.
      console.error(receiptFailure(error));
      // A connection loss after commit is ambiguous. Never enqueue a second
      // write or turn it into a positive acknowledgement without a readback.
      return new Response('Reconcile original receipt', { status: 409 });
    }
    if (status === 409) return new Response('Conflicting receipt', { status });
    return Response.json({ recorded: true }, { status });
  },
};
