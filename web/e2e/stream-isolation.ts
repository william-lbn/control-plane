import assert from 'node:assert/strict';

export function isolationScope(input: unknown, binding: string, current: string) {
  assert(input && typeof input === 'object');
  const i = input as Record<string, unknown>;
  assert(
    typeof binding === 'string' && /^[a-f0-9]{64}$/.test(binding) && i.binding_sha256 === binding,
  );
  assert(
    typeof i.other_branch_id === 'string' &&
      /^br_[a-f0-9]{16}$/.test(i.other_branch_id) &&
      i.other_branch_id !== current,
  );
  assert(typeof i.request_id === 'string' && /^[a-f0-9]{32}$/.test(i.request_id));
  assert(Object.keys(i).length === 3);
  return { other: i.other_branch_id, request: i.request_id };
}

export function issuedSubscriber(row: any, project: string, branch: string, name: string) {
  const c = row?.credential;
  assert(typeof c?.id === 'string' && /^bcr_[a-f0-9]{24}$/.test(c.id));
  assert(
    c.project_id === project &&
      c.branch_id === branch &&
      c.name === name &&
      c.state === 'active' &&
      c.generation === 1 &&
      c.branch_scope === 'self' &&
      Array.isArray(c.scopes) &&
      c.scopes.length === 1 &&
      c.scopes[0] === 'realtime:subscribe',
  );
  assert(
    row.secret_available === true &&
      typeof row.api_token === 'string' &&
      /^ncb_[0-9a-f]{24}\.[0-9a-f]{64}$/.test(row.api_token) &&
      c.id === 'bcr_' + row.api_token.slice(4, 28),
  );
  const expires = Date.parse(c.expires_at);
  assert(Number.isFinite(expires));
  return {
    id: c.id as string,
    generation: c.generation as number,
    token: row.api_token as string,
    expires,
  };
}

// Count only complete SSE comments. Data, partial events, transport errors,
// and cancellation by the client must never qualify as server-side EOF.
export function afterSnapshot(text: string, end = false) {
  const frames = text.replaceAll('\r\n', '\n').split('\n\n');
  const tail = frames.pop()!;
  assert(frames.every((f) => f.split('\n').every((l) => l.startsWith(':'))));
  assert(!end || tail === '');
  assert(Buffer.byteLength(tail) <= 65536);
  return tail;
}
