# Native Data API Driver v1

## 1. Delivery boundary

The Go control API, durable Worker, PostgreSQL metadata model, React Console,
branch authentication gateway and pinned PostgREST runtime implement a native
Data API lifecycle. This increment does not implement Managed Auth, dynamic
provider discovery, RPC, views, partitioned tables, HA or production TLS.

The Driver is disabled by default. To enable it with authenticated TLS, set
`dataAPI.enabled=true`, `dataAPI.labHTTP=false`, and configure the branch
certificates below. Existing development installations can explicitly select
`dataAPI.labHTTP=true`. Each branch uses one two-container Deployment.

Set `dataAPI.verifyWriterTLS=true` to verify the PostgREST connection to the
branch Writer. Set `api.pgTLSMode=verify-full`, `api.proxyHost` to the SQL
Proxy's certificate name, and `api.pgCASecret` to the site-managed root CA
Secret with a `ca.crt` key in the release namespace. Each PostgREST container
reads only that public certificate. The branch credential generation retains
its own password, endpoint selector and delegated role. A site using a fixed
Proxy address can preserve the certificate name with the operator-provided
`NEON_PG_HOSTADDR`. Trust changes on an existing active branch require a
normal disable and re-enable to issue and verify a new immutable generation.
The public Console listener, control relay to the branch gateway, and in-Pod
loopback to PostgREST each have their own transport configuration.

### Control relay to the branch service

Set `api.cookieSecure=true` and use the site's trusted public HTTPS origin.
For Managed Auth, set `managedAuth.enabled=true`, `managedAuth.labHTTP=false`,
`managedAuth.publicOrigin` to the exact original HTTPS origin, and supply the
existing SQL CA/name inputs. Data API requires `dataAPI.verifyWriterTLS=true`
in this profile. Both services require their digest-pinned images.

The site certificate administrator provisions these Secrets in the namespace
where the release runs. Supply public trust anchors and leaf keys only.

| Holder | Secret and projected keys | Certificate identity |
| --- | --- | --- |
| Control API | `branchRelayClientSecret` containing `ca.crt` (branch service CA), `tls.crt`, `tls.key` | ClientAuth, one exact DNS SAN `<control-name>-api.<namespace>.svc.cluster.local` |
| Managed Auth | `neon-auth-<branch-suffix>-relay-tls` containing `tls.crt`, `tls.key`, `client-ca.crt` (relay client CA) | ServerAuth, one exact DNS SAN `neon-auth-<branch-suffix>.<namespace>.svc.cluster.local` |
| Data API gateway | `neon-da-<branch-suffix>-relay-tls` with the same key names and a distinct leaf/key | ServerAuth, one exact DNS SAN `neon-da-<branch-suffix>.<namespace>.svc.cluster.local` |

The branch suffix is the original branch ID without `br_`. The release name
helper supplies `<control-name>`. Each workload sees its own leaf key. The relay
uses TLS 1.3 on the existing ClusterIP ports (9082 for Auth and 9080 for
Data API). A missing certificate, foreign name or untrusted CA closes that
connection. Applications still need the original branch session or JWT.
Rotate trust with overlapping CA bundles, issue new leaf certificates with
the same assigned identities, and roll the branch workloads to reload their
listener certificates. A branch moving from HTTP to TLS needs its normal
disable/enable lifecycle and new immutable generation. The public browser
certificate, relay client certificate and SQL Proxy CA have separate owners
and uses. Verify each hop against the original branch on the product site.

## 2. Architecture

```mermaid
flowchart LR
  UI[React Console] --> API[Go control API]
  API --> Metadata[(PostgreSQL metadata)]
  Worker[Go durable Worker] --> Metadata
  Worker --> Kube[Kubernetes namespaced API]
  Worker --> Proxy[Neon Proxy]
  App[Application JWT] --> Web[Console Nginx or future HTTPS ingress]
  Web --> Relay[Go data relay and suspend admission]
  Relay --> Gateway[Branch JWT gateway]
  Gateway -->|loopback HTTP; short delegation| REST[PostgREST]
  REST -->|restricted login over encrypted Proxy connection| Proxy
  Proxy --> Compute[Branch Neon Compute]
  Compute --> RLS[RLS and trusted-hop guard]
```

```mermaid
sequenceDiagram
  participant U as Console user
  participant A as Control API
  participant M as Metadata
  participant W as Worker
  participant K as Kubernetes
  participant D as Neon PostgreSQL via Proxy
  U->>A: POST data-api, If-Match, Idempotency-Key
  A->>M: lock branch; validate generation, audience and pending Operations
  A->>M: commit service intent, durable Operation, steps, idempotency record
  A-->>U: 202 stable Operation
  W->>M: claim and renew Operation lease
  W->>K: reserve immutable generation-specific Secret
  W->>D: transaction: owned restricted roles, RLS checks, grants, request guard
  W->>K: CAS publish only writer's service verifier
  W->>K: reconcile owned Service and Deployment
  W->>D: verify actual login, SET ROLE and privileges
  W->>M: locked lease + generation check; commit active observation
  U->>A: GET status (runtime observation, no SQL wake)
```

## 3. Models and APIs

Migration **010** adds `data_api_instances`. It references the project, branch
and Writer; stores a generation, typed public spec, state and Secret reference.
Passwords, delegation seeds, tokens and verifiers never enter metadata.

| Field | Contract |
|---|---|
| `generation` | Increases for every admitted enable/disable Operation |
| `state` | `provisioning`, `active`, `disabling`, `disabled`, `degraded` |
| `spec.database/schema` | One database and one dedicated application schema |
| `spec.issuer/audience` | Exact provider identity; tuple remains unique after disable |
| `spec.jwks` | Static public RS256/EdDSA keys; private key parameters rejected |
| `spec.allowed_origins` | Exact HTTPS origins; no wildcard or credentialed CORS |
| `secret_ref` | Immutable Secret named for branch and credential generation |

`GET /api/v1/projects/{project}/branches/{branch}/data-api` is authorized for a
project Viewer. It returns configuration, generation ETag, relative entry URL,
request role and observed runtime; it never connects to SQL.

`POST` and `DELETE` on that path require Editor/Admin, CSRF for Console sessions,
`Idempotency-Key` (8–128 characters), and `If-Match: "<generation>"`. Initial
generation is zero. Return `202` with a durable Operation and branch ID.
Repeated identical requests return the original Operation; changing input with
the same key returns `409`. Stale generation returns `412`; missing version
returns `428`. A branch with another active Operation returns `409`.

POST body:

```json
{
  "database": "postgres",
  "schema": "app_data",
  "issuer": "https://identity.example.test",
  "audience": "a-unique-branch-audience",
  "jwks": {"keys": []},
  "allowed_origins": []
}
```

Replace the empty key array with the identity provider's **public** JWKS. Empty
JWKS is invalid. Do not reuse audience across branches. Provider Tokens require
`iss`, exactly one `aud`, nonempty `sub`, valid `exp`; omit `role` to use the
managed request role. Console API keys are not application JWTs.

Application entry: `/data/v1/{branch}/{table}` supports GET/HEAD/POST/PATCH/DELETE
and OPTIONS, PostgREST filters and bounded request bodies. It ignores Console
cookies. RPC and unsafe relations are outside this increment's acceptance.

### Original branch order acceptance

The existing Managed Auth Playwright entry also accepts an original organization,
project, branch, SQL timeline, writer and application identity. It can inspect a
retained site before those services are enabled. Run from the Linux `web`
directory using the site's trusted HTTPS origin and normal Playwright installation.

```sh
export NEON_E2E_BASE_URL=https://console.example.internal
export NEON_C3_ORDER_FIXTURE=/private/original-order.json
NEON_C3_ORDER_MODE=observe ./node_modules/.bin/playwright test e2e/managed-auth.spec.ts -g 'C3 retained order'
```

Use the site's original values for the following private fixture. The two state
files are Playwright storage states from an authorized Console reader and a
separate ordinary Managed Auth application session, respectively. The state
files and fixture belong outside the source and evidence directories.

```json
{
  "origin":"https://console.example.internal",
  "org_id":"ORIGINAL_ORGANIZATION","project_id":"ORIGINAL_PROJECT",
  "branch_id":"ORIGINAL_BRANCH","timeline_id":"ORIGINAL_TIMELINE",
  "writer_id":"ORIGINAL_WRITER","subject":"ORIGINAL_APPLICATION_USER",
  "order_id":"ORIGINAL_ORDER_ID","sku":"book","quantity":2,"schema":"c3_orders",
  "console_state":"/private/console-reader.json","app_state":"/private/application-user.json"
}
```

`observe` reads the current project, branch, writer, Auth, Data API, Storage/S3,
Functions and Realtime configuration. Only the origin, original organization,
project, branch, timeline, writer and Console reader state are required for this mode.
`create` needs the original Managed Auth and Data API active on the same writer,
with the Managed Auth issuer and branch audience. The database owner prepares
an application schema with a table named `orders` before enabling the Data API.
Follow the ordinary grants in section 4 for this schema and table. The following
table example assumes the approved dedicated schema is `c3_orders`.

```sql
CREATE TABLE c3_orders.orders (
  id text PRIMARY KEY, owner_id text NOT NULL, sku text NOT NULL,
  quantity integer NOT NULL CHECK (quantity > 0), payload_sha256 text NOT NULL
);
ALTER TABLE c3_orders.orders ENABLE ROW LEVEL SECURITY;
ALTER TABLE c3_orders.orders FORCE ROW LEVEL SECURITY;
CREATE POLICY own_orders ON c3_orders.orders
  USING (owner_id = current_setting('request.jwt.claims', true)::jsonb->>'sub')
  WITH CHECK (owner_id = current_setting('request.jwt.claims', true)::jsonb->>'sub');
```

With those prerequisites met, run the same command with `NEON_C3_ORDER_MODE=create`.
The ordinary user's branch token writes one original order and reads its recorded
fields back. The primary key and a fresh filtered GET let an interrupted caller
reconcile the same order. `NEON_C3_ORDER_MODE=readback` performs only reads.
Both modes match the original subject, organization, timeline, order contents
and checksum. Keep the same fixture and specify separate `NEON_E2E_ARTIFACTS`
directories when retaining multiple attempts.

Before a new POST following an empty result, the client rechecks the original
project, branch timeline, writer, Auth and Data API. It also rechecks them
after the final GET, including when the order was already present. The receipt
binds the order checksum to the HTTPS origin, registered PostgreSQL version,
issuer and both service generations. These observations cannot exclude a
switch and reversal between reads. The database row checksum is unchanged.

If a POST may already have reached the server, keep its receipt and use
`readback` with the original fixture. Set the optional `expected_binding_sha256`
to the earlier `binding.binding_sha256` when available. A different binding
stops the attempt before any order request. An absent order, interrupted
read or changed scope leaves the outcome unresolved. Preserve the original
events and reconcile the attempt before considering a new write.

A fixture with a prior binding always uses readback for an order request,
even if the caller selected create. An empty GET leaves that attempt unresolved.
A Playwright retry or repeat of create without a prior binding stops before
accessing the order. The receipt records the requested mode, the effective
mode when selected, the retry count and the repeat index. A separate new run
cannot infer a prior submission if its fixture omits the previous binding.
Keep the original receipt and choose readback after an uncertain submission.

`retained-order.json` records the scope, the subject hash and observed service
configuration. Each application read and submission gets its own UTC interval,
HTTP status and client request ID. A confirmed request ID appears only when
returned by the service. The order checksum links attempts without retaining
its SKU, quantity, application token or connection string. Worker probe samples
are tracked separately. The order readback covers the Auth/Data API segment. Storage
needs a scoped capability or S3 application credentials, Functions needs an
approved deployed handler and Realtime needs a registered source, query and
subscription credential. Their business effects, user-level authorization,
quota, reconnect and revocation need their own correlated evidence.

### Correlate an existing order with Storage, Functions and Realtime

After the original write, keep its binding and the original application fixture.
Use `NEON_C3_ORDER_MODE=readback` and set `expected_binding_sha256` in that fixture.
Set `NEON_C3_ORDER_DELIVERY` to a separate private Linux file, readable only by
its owner, outside the source and artifact directories. Never put its contents
in a command, trace, receipt or build log. Use this check only on the authorized
site, with the original HTTPS trust chain and identity. It opens a real Realtime
subscription, which may wake the Writer and consumes subscription capacity.

The private JSON file supplies these fields from the same application run.

| Fields | Source |
| --- | --- |
| `binding_sha256` | Original order receipt, including site, issuer and generations |
| `storage_generation`, `bucket`, `object_key`, `download_token` | Original active Storage instance and a scoped GET capability for this exact receipt |
| `trigger_id`, `trigger_version`, `function_slug`, `event_id` | Original enabled object trigger, its string version token, handler and admitted object event |
| `source_id`, `query_id`, `query_name`, `subscription_token` | Original ready source and registered single-parameter query on the same Writer, plus a separate scoped subscription credential |

#### Prepare an application for its first delivery

Choose the active Writer and its application database on the target branch.
Use that database for Auth, Data API, Storage and the Function. The Console
suggests the Writer's connection default on first enablement. Review any
override before submitting. The service keeps its database binding after a
failed installation or disablement. Retrying an operation keeps the same input.

Before the migration, the database owner should review grants inherited by
the Function role. PostgreSQL normally grants TEMPORARY to PUBLIC. On a new
database dedicated to this application, preserve access for the owner and
explicitly authorized roles and remove PUBLIC TEMPORARY and CREATE privileges
before deploying. On a shared database, provision an isolated database instead
of changing grants for other users. Use the real database name with psql.

```sql
SELECT current_database() AS app_database \gset
REVOKE TEMPORARY, CREATE ON DATABASE :"app_database" FROM PUBLIC;
```

Use the application-owned [order receipt migration](../examples/functions/order-receipts/schema.sql)
once, after creating the orders table above and before enabling services or writing
any order. Use the approved application schema as `orders_schema` and the actual
service provisioning role as `provisioner`. The SQL files use psql identifier
and literal quoting. They are application migrations, never control-plane startup
actions. Keep deployment inputs out of the bundle. Do not retrofit missing rows or
change an existing order to make historical evidence pass.

1. Use a dedicated schema and the ordinary Data API grants. Bundle the
   [handler](../examples/functions/order-receipts/index.mjs) using
   `tools/rebundle-function-example.mjs` with the reviewed archive built from
   the locked `examples/functions/postgres` package. Provision a dedicated
   Function for that same database and schema. Verify the login search path
   selects this schema. Require an explicit private HTTP policy with public
   access off. An absent policy readback cannot prove this prerequisite.
2. Register a disabled object-created trigger for `/uploaded`. Bind the
   returned `function_id`, `function_role`, Data API request role `data_role`,
   `trigger_id`, private `bucket` and directory `prefix` in
   [the application policies](../examples/functions/order-receipts/policies.sql).
   Use the same schema and provisioner. Check role separation and the absence
   of wider policies before enabling either writer. A prefix is empty or ends
   in a slash. Only the authorized application producer may upload here.
3. Register the receipt table on the original Writer with Realtime. Use a
   single text parameter in a schema-qualified query of this form, substituting
   the actual application schema for the quoted identifier.

   ```sql
   SELECT order_id AS id, payload_sha256, event_id, invocation_id
   FROM :"orders_schema".order_receipts WHERE order_id = $1
   ```

   Bind the returned `query_id` and `query_role` with the identical trigger,
   schema, bucket and prefix in [the subscription policy](../examples/functions/order-receipts/subscription.sql).
   Realtime uses a trusted Backend credential with access to its application
   scope. Keep it server-side. Authorize the user's order through Data API
   before subscribing. Never expose this credential as an end-user token.
4. Confirm the site uses [private object delivery](FUNCTION-OBJECT-EVENTS.md).
   Require the listing to return `private_object_events=true` and
   `object_events_enabled=true`. Enable the trigger with the original active
   `private_deployment_id` and explicit at-least-once acknowledgement.
   Verify the receipt carries that deployment before the only upload.
   Encode the actual order
   as UTF-8 `JSON.stringify({ id, payload_sha256 })` in that field order and
   without a newline. The key consists of the directory prefix followed by
   `<id>/<payload_sha256>.json`. Preserve the event ID and enabled trigger
   version. A missing upload, uncertain outcome or expired capability requires
   reconciliation of that original operation. Never replace the object or
   submit the order or trigger again to obtain missing evidence.

#### Trace the first invocation from the upload

For a new upload, the authorized application producer uses the authenticated
single-object PUT on the original project, branch and bucket with
`If-None-Match: *`. In the Console use **上传对象**. Retain the object's
key, size and SHA-256 with the optional `object_event_id` from the successful
response. Only the native single-object response exposes this field. A matching
event is returned after the object and its outbox record commit together. An
unmatched key retains the previous response shape. An absent field, failed
response or directory refresh does not authorize another upload.

Open the matching object trigger in Functions. Paste the event ID in **对象事件号**
and choose **查询原调用**. The authenticated API uses the same operation.

```http
GET /api/v1/projects/{project}/branches/{branch}/functions-triggers/{trigger}/invocations?original_object_event_id={object_event_id}
```

The response echoes `original_object_event_id` with zero or one original
invocation and a null cursor. This filter cannot be combined with a cursor.
An empty result can mean that export has yet to complete. Recheck only that
original ID. An event can target several triggers. A later upload to the
same key or a manual retry has a distinct identity. Keep the selected trigger
and its enabled version with the original upload receipt. Acknowledgement of
the outbox entry does not establish execution or a business result.

The Function verifies the admitted size and checksum, then inserts one receipt
bound by a foreign key to the submitted order and checksum. Only a byte-for-byte
match of all nine stored fields can acknowledge an existing receipt. An
ambiguous commit requires reconciliation. No automated error path resubmits.
The readback compares the downloaded bytes and original successful dispatch
with the single row visible to the original user's JWT. The initial SSE
snapshot must also match the order, checksum, event and logical invocation.

`object_dispatch_effect_and_snapshot_matched` records these observations.
Both trigger detail reads must confirm object dispatch, private mode and the
current authorization. Match the trigger and occurrence deployment IDs to the
active handler. Verify the final attempt against its completed request event,
including the actual deployment, instance, application status and response
length. The original request reference can point to an earlier failed attempt.
Missing evidence leaves delivery unconfirmed. Retain the historical Guest
supply chain and deployment receipts separately. Reconnect, revocation,
cross-tenant denials and full C3 acceptance remain independent.

Console Explorer uses POST `.../data-api/request`, a session/CSRF-protected
Editor action. Its body contains method, table, application_token and optional
JSON body; the server forwards only the application JWT to the actual relay,
without Console cookies or browser Origin. It accepts a table name, never a URL
or arbitrary target. The control action returns `{status,body,truncated}` with
the actual upstream status and a 64KiB result bound. This allows the laboratory
Console to test writes without weakening the public gateway's strict HTTPS CORS
allowlist. Neither request JWT nor response body is persisted or logged.

## 4. Database preparation through the UI

In SQL Workbench, connect as the application's schema owner. Run each statement
separately. This example scopes rows by the verified provider subject:

```sql
GRANT CREATE, CONNECT ON DATABASE postgres TO control_probe WITH GRANT OPTION;
CREATE SCHEMA app_data;
CREATE TABLE app_data.notes (
  id text PRIMARY KEY,
  owner_id text NOT NULL,
  body text NOT NULL
);
ALTER TABLE app_data.notes ENABLE ROW LEVEL SECURITY;
ALTER TABLE app_data.notes FORCE ROW LEVEL SECURITY;
CREATE POLICY owner_rows ON app_data.notes
  USING (owner_id = current_setting('request.jwt.claims', true)::jsonb->>'sub')
  WITH CHECK (owner_id = current_setting('request.jwt.claims', true)::jsonb->>'sub');
GRANT USAGE ON SCHEMA app_data TO control_probe WITH GRANT OPTION;
GRANT SELECT, INSERT, UPDATE, DELETE ON app_data.notes
  TO control_probe WITH GRANT OPTION;
```

The database owner delegates CREATE for the private guard schema and CONNECT
with GRANT OPTION for the service login. CREATEDB alone does not provide those
privileges on an existing database; the native Neon acceptance found this
distinction. Missing grants produce an actionable prerequisite error.
The application's schema owner explicitly delegates the ability to grant these
privileges. For sequence-backed columns, also grant sequence USAGE/SELECT with
GRANT OPTION. Do not grant PUBLIC access. A nonowner restricted role receives
the final application grants; the managed login has NOINHERIT and can SET only
that role. Both identities are NOSUPERUSER, NOBYPASSRLS, NOCREATEDB,
NOCREATEROLE, NOREPLICATION. Ordinary Compute-role provisioning is deliberately
not used because it grants administrative/BYPASSRLS permissions.

Every exposed table must ENABLE and FORCE RLS; at least one base table is
required. Views, foreign/partitioned tables and exposed functions fail closed.
The transaction verifies role attributes, membership and ownership comments.
The pre-request guard checks delegated issuer, branch, audience, subject and
RLS/role drift. New tables need owner-supplied RLS and grants; the Driver does not
guess their policies or automatically add privileges.

## 5. Deployment and recovery

Set digest-pinned `dataAPI.gatewayImage` and `dataAPI.postgrestImage` in Helm
values. `Dockerfile.postgrest` packages the official 16.4 static binary only after
verifying the archive SHA from `containers/services.lock.json`. Linux CI builds
and publishes both components with provenance and SBOMs. The API/Worker Role
gains namespace Deployment create/update only when the Driver is enabled.

Each branch runtime reserves 100m CPU and 96Mi total requested memory, bounded
at 1 CPU and 384Mi across its two containers. It runs nonroot with read-only
roots, no Kubernetes token and projected Secret files. The gateway sees only
provider configuration and its signing seed. PostgREST sees only its DB config
and delegation public key; it cannot read the signing seed. PostgREST listens
on Pod loopback, never the ClusterIP. The public Service exposes the gateway.

PostgREST limits its pool to one connection and requests a one-second idle
pool lifetime. **That setting alone did not close physical connections in the
real Neon acceptance attempt.** The static profile sets
`db-channel-enabled=false` to remove the persistent LISTEN connection. It also
sets PostgreSQL `idle_session_timeout=5s` on the **owned service login only**;
ordinary users and database defaults are unchanged. Active queries and open
transactions retain their sessions. This follows the [PostgREST configuration
reference](https://docs.postgrest.org/en/stable/references/configuration.html)
and [PostgreSQL 16 timeout semantics](https://www.postgresql.org/docs/16/runtime-config-client.html#GUC-IDLE-SESSION-TIMEOUT).
PostgreSQL cautions that poolers may mishandle closed sessions, so the pinned
runtime must pass physical-session observation plus the first HTTP write after
each idle window, without retrying writes. A configuration file alone is not
acceptance evidence.

Without LISTEN, NOTIFY-based schema reload is unavailable in this profile.
After DDL changes, supply RLS/grants and explicitly disable/re-enable Data API
to refresh its schema cache. Existing immutable generation Secrets are not
modified by an image upgrade; re-enable to receive this configuration. Manual
suspend waits up to ten seconds for ordinary connection closure, rechecks all
four SQL activity guards and retains UID-preconditioned VM deletion. Continued
client sessions, replication, subscriptions or autovacuum produce
`compute_in_use`; no service login is excluded or forcibly terminated.
Readiness probes observe gateway configuration without SQL, so UI polling does
not continuously wake Compute. The last successful provisioning observation is
distinct from continuous end-to-end availability.

Worker replay reuses the immutable Secret, verifies ownership before touching
SQL or Kubernetes resources, updates the route registry by resourceVersion CAS,
and verifies its lease/generation before committing metadata. Unexpected failure
marks `degraded`; it never silently becomes active. Inspect Operation steps,
repair the cause and retry the same Operation. Generation supersession blocks
stale retries. External distributed fencing remains a separate production gate.

Disable withdraws the Writer's service verifier, scales only the owned Deployment
to zero, waits for observation and commits disabled. It preserves application
rows, SQL roles, Secrets and evidence. Re-enable reserves a new signing key and
password generation. Disable does not revoke an identity provider's tokens;
they are accepted again after re-enable if the configured trust remains valid.

## 6. Linux verification

Use `tools/ci-go.sh` with a disposable **control_ci** database and the verified
PostgREST executable; never use the production metadata DSN. The native SQL
integration tests check unprotected-table refusal, SQL replay, real RLS access,
forged writes, missing issuer, post-provisioning RLS drift and unowned roles.
The actual pinned PostgREST/PG test also checks three physical idle closures,
first-write reconnection, a query longer than the idle timeout and a transaction
held idle beyond that timeout. These are prerequisites for the live Neon test,
not a claim of cross-instance external admission fencing.

Run `npm run test:e2e -- data-api.spec.ts` in the Linux browser image with the
documented private credential/evidence mounts. It starts from Console login and
project creation, prepares SQL through Workbench, enables via UI, tests
idempotency, two-subject reads, invalid JWTs, forged/valid inserts, disable and
re-enable, Compute suspend and real Data API cold wake. It separately observes automatic idle suspension with Data API
still enabled and then a successful first Data API request after that idle.
Polling during the idle window reads Kubernetes runtime, not application SQL.
It stops the tested
runtime and Compute after success; database and records remain available.

Keep each attempt's JSON, logs, screenshot and source/image hashes. Passing
ordinary PostgreSQL tests is not a substitute for passing this real Neon UI test.
The deployment-specific evidence report determines acceptance, not this manual.

## 7. Official product alignment

Neon's [Data API description](https://neon.com/blog/a-postgrest-compatible-data-api-now-on-neon)
defines per-branch REST, application JWT/RLS, and a REST service that remains
available while database Compute sleeps. Its hosted implementation is Rust
inside the Proxy fleet. Our first Driver implements those accepted semantics
using a separate, pinned PostgREST service; it does **not** claim identical
implementation, all protocol features, footprint or hosted latency. Moving to
a shared Rust runtime requires its own parity, isolation, capacity and recovery
tests. Our current schema-cache reload, transport and supported-relation limits
must remain visible to operators and application developers.
