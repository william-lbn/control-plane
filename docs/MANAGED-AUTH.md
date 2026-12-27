# 分支 Managed Auth v1

## 1. 范围与状态

独立 TypeScript 运行时使用 **[锁定版本的 Better Auth](../services/auth/package.json)、node-postgres 8.23.1、Node 24**。Go 和 PostgreSQL 负责控制 API、Worker、权限和生命周期调和。依赖版本、完整性和许可证锁定，运行时不使用 Console 账号数据库。

分支服务的 `driver_version` 记录控制面在上次成功启用或停用调和时维护的依赖版本，格式为 `better-auth-<版本>`。更新控制面不会批量改写旧记录。确认实际安装版本时，需将运行中 Pod 的镜像摘要追溯到构建来源及对应的 [npm 锁文件](../services/auth/package-lock.json)。

对齐 [Neon 分支身份语义](https://neon.com/docs/auth/overview)、[Better Auth 会话](https://better-auth.com/docs/concepts/session-management)和 [JWT/JWKS](https://better-auth.com/docs/plugins/jwt)。不宣称与全部 Neon SaaS SDK 或商业特性兼容。

已实现：邮箱/密码注册登录、HttpOnly 签名 cookie、数据库会话、检查/列举/撤销会话、退出、修改密码、基础用户更新、五分钟 Ed25519 JWT、公开 JWKS、管理员读取最近 100 个用户、启停与重新启用、分支身份复制、保留删除恢复和 Data API 配置联动。

`2dcd7d2` 的 Linux 开发验收包括 354 个 Go 测试（race/vet、零跳过）、13 个前端测试、5 个 Auth 测试和 1 个原生 TLS 测试，以及真实 PostgreSQL 的 Auth 库集成和 Helm 渲染/拒绝测试。真实 Neon 的 React UI 已通过 23 个检查，覆盖注册登录、分支身份、JWT/RLS、自动缩零和冷唤醒；见 [本次交付](DELIVERY-2026-10-08-MANAGED-AUTH.md)。这些结果不等于完整生产准入。

当前增量已验收的邮件、OAuth、MFA、Admin/组织和手机/事件见 [高级身份交付](DELIVERY-2026-10-24-AUTH-INTEGRATIONS.md)，删除/恢复与身份代次见 [生命周期交付](DELIVERY-2026-10-25-AUTH-LIFECYCLE.md)。商业接入、定制 Auth 域名、KMS 根轮换、动态 Data API JWKS 刷新、可信 TLS、HA/DR 和外部缩零栅栏仍有独立门槛。注册成功不代表邮箱已验证。

## 2. 架构与数据边界

```mermaid
flowchart LR
  UI[React Console 管理员] --> API[Go API: RBAC / CSRF / CAS / 幂等]
  API --> Meta[(控制元数据与 Operations)]
  Meta --> Worker[独立 Go Worker]
  Worker --> Kube[分支 Secret / Deployment / Service]
  App[应用客户端] --> Relay[Go 分支入口]
  Relay --> Auth[Better Auth TypeScript 运行时]
  Auth --> Proxy[Neon Proxy / writer selector]
  Proxy --> SQL[(用户分支 neon_auth schema)]
  Auth --> JWT[分支 JWT / 公开 JWKS]
  JWT --> DataAPI[受限 Data API / PostgREST]
  DataAPI --> RLS[PostgreSQL FORCE RLS]
```

控制库的 `managed_auth_instances` 保存项目、分支、writer、递增 generation、状态、公开配置和不可变 `secret_ref`。密码、密码哈希、签名私钥、应用 cookie、会话和 JWT 不进入控制元数据、Operation、审计或公开测试记录。

身份数据位于用户数据库的 `neon_auth.user/session/account/verification/jwks/rateLimit`；`control_installations` 是仅供 provisioner 使用的幂等标记。SQL 来自锁定库的迁移生成器，保存在 `api/internal/control/assets/auth-schema.sql`。schema 所有权注释不匹配时拒绝接管。

`control_auth_<branch suffix>` 仅有身份表 CRUD、schema USAGE 和数据库 CONNECT；没有 schema/table CREATE、SUPERUSER、BYPASSRLS、角色/数据库管理、复制、继承成员权限或安装标记访问。运行时最多一个连接，一秒池空闲回收，专用角色五秒服务端空闲断开；健康检查不访问 SQL。

## 3. 管理 API

准确合同为 `contracts/openapi-v1.json` 0.9.0。四个路由均需项目管理员；Console 写请求需 CSRF。组织范围 API key 沿用既有租户规则。

| 路由 | 输入/返回 | 语义 |
|---|---|---|
| `GET /api/v1/projects/{project}/branches/{branch}/auth` | 实例、数字 ETag、issuer/audience、可选运行状态 | 仅观察，不读用户 SQL、不唤醒 Compute |
| `POST .../auth` | `{database, allowed_origins: []}`；`If-Match`、`Idempotency-Key` → 202 Operation | 仅从 disabled 启用；需要 ready writer；域名/镜像由部署锁控制 |
| `DELETE .../auth` | 相同版本/幂等头 → 202 Operation | 关闭入口、移除 Proxy 身份、停止运行时，保留数据与 Secret |
| `POST .../auth/users` | 空请求 → 最近 100 个安全用户记录 | 明确 SQL 操作，可冷唤醒；不返回账户密码、会话、token、私钥 |

主要错误：缺版本 428、版本变更 412、操作/幂等冲突 409、配置非法 422、实例/权限不可见 404、前置条件或运行时不可用 503。观察失败不能重新发一个创建请求；修复后重试原 Operation。

应用入口为 **`/auth/v1/{branch}`**。只允许 GET/POST/OPTIONS 和 `sign-up/email`、`sign-in/email`、`sign-out`、`get-session`、`token`、`jwks`、`list-sessions`、`revoke-session`、`revoke-sessions`、`revoke-other-sessions`、`change-password`、`update-user`。请求体/会话合同遵循锁定的 Better Auth 版本；没有任意 URL 转发或任意插件接口。它与 Console 的 `/api/v1/session` 独立。

Go 入口剔除 Console cookie、Authorization/CSRF 和调用方伪造的转发头；只转发此分支的应用 session cookie。仅固定且处于 active 的 live 分支运行时可达。返回 cookie 限于此分支名称、路径、HttpOnly 和无跨域 Domain。

CORS 只接受部署 publicOrigin 或当前分支的精确 allowed_origins，绝不反射任意来源或使用通配符。预检只读控制元数据，不连接分支 SQL，也不唤醒 Compute；只接受 GET/POST 与 Content-Type。HTTPS cookie 使用 Secure/HttpOnly/SameSite=None，HTTP 实验室 cookie 使用 SameSite=Lax，只能按同站点/同源方式复测。第三方 cookie 被浏览器禁用时，应用需在自己来源下部署受控反向代理；CORS 不是绕过浏览器 cookie 政策的手段。

## 4. 分支复制、密钥与生命周期

```mermaid
sequenceDiagram
  participant U as Console
  participant W as Go Worker
  participant N as Neon Timeline
  participant M as 控制元数据
  participant A as 子分支 Auth
  U->>M: 创建分支/writer Operation
  W->>N: 创建独立 Timeline
  W->>M: writer ready + 原子排队 Auth companion Operation
  W->>A: 新分支 Secret / issuer / cookie 域
  W->>N: 保留 users/accounts；仅清除子分支 sessions/JWKS
  W->>A: 受限 SQL 身份、Proxy route、Deployment
  W->>M: 原租约下提交 Auth active
```

Neon Timeline 复制用户/账户记录。父 Auth 为 active 时，子分支的首个 writer 就绪事务原子排队独立 Auth Operation；无 Compute 的分支等待 writer；Reader 不承担 Auth writer。PostgreSQL 分支就绪与 Auth 服务就绪独立呈现。

每个分支具有独立 URL/issuer、分支 ID audience、cookie 名称/路径及随机 Secret。首次安装或重新启用仅清理本分支的 sessions/JWKS，保留用户与密码账户。同 generation 重试不清除已签发密钥；新 generation 旋转身份域。父 cookie 不成为子会话，父 JWT 不授权子 Data API，子身份修改不影响父数据库。

JWT 有效期五分钟。登出撤销数据库会话并阻止继续发 JWT，**已有 JWT 在静态 JWKS 的 Data API 中可一直使用到到期**；不要声称立即撤销 bearer token。禁用/重新配置 Auth 前须禁用依赖它的 Data API；重新启用后，通过 UI 刷新公钥再启用 Data API。更换 Auth 数据库需要独立迁移，不允许简单 re-enable 搬迁身份。

项目/分支删除先关闭入口，再按所有权和 resourceVersion 退役运行时；保留 SQL、Timeline、WAL、对象、Secret 与证据。保留恢复使 PostgreSQL 可再次使用，但 Auth 保持 disabled，显式重启时使用新 generation。物理 GC 仍为 held。

## 5. Linux/Helm 与人工部署

canonical chart 参数：`managedAuth.enabled/labHTTP/runtimeImage/publicOrigin`。v1 要求显式实验室 HTTP 例外；不是生产 TLS 认证。镜像必须取发行版已验证 digest，不可使用 latest。publicOrigin 必须为精确 scheme/host/port，无路径、尾斜杠、通配符或凭据。

SQL 连接独立要求 `managedAuth.pgCASecret/pgCAKey/pgServerName`：只投影公开 CA 证书，保持证书链与名称验证开启。Node 驱动不依赖含糊的 sslmode=require 兼容解释，也不会通过 HTTP 例外关闭 SQL TLS 校验。现有实验室 Proxy 证书名称是 lab.neon.local；连接地址仍可为内部 Service DNS，TLS 校验使用显式证书身份。`pg` 会把 `ssl.servername` 覆盖为 TCP DNS 主机名，因此适配器通过 `checkServerIdentity` 调用 Node 标准名称检查，证书链仍由 `rejectUnauthorized: true` 验证。`test/database-tls.test.ts` 使用实际 pg、真实 STARTTLS 与 PostgreSQL startup 验证这个不同名称的路径，并拒绝错误名称和错误 CA。原生 SSLRequest 工具仅验证传输层，不能替代驱动或产品端到端验收。此项不证明浏览器、控制库、管理入口或所有内部链路已具备可信 TLS。

```yaml
managedAuth:
  enabled: true
  labHTTP: true
  runtimeImage: docker.io/williamluckyli/control-auth@sha256:<发行版验证的 digest>
  publicOrigin: http://192.168.146.100:30788
  pgCASecret: neon-proxy-tls
  pgCAKey: tls.crt
  pgServerName: lab.neon.local
```

API/Worker 接收一致参数。Auth Pod 无 ServiceAccount token、特权和 hostNetwork，根文件系统只读，只挂载自己分支的配置文件；请求 50m CPU/64Mi 内存，限制 500m/256Mi。数据库触发器在多个 API 之间限制最多八个非 disabled 实例；有限环境中及时停用无用服务。

1. UI 创建项目，在 SQL 工作台由数据库所有者委托选定数据库权限：

   ```sql
   GRANT CREATE, CONNECT ON DATABASE postgres TO control_probe WITH GRANT OPTION;
   ```

2. 打开 **Auth**，选择分支/数据库/可信来源，启用并观察原 Operation。
3. 在应用体验面板注册、登录、检查会话、签发 JWT 和退出。密码执行后清空，仅临时存在页面/HTTPS 请求；不写控制库或测试报告。
4. 按 [Data API Driver](DATA-API-NATIVE-DRIVER.md) 准备业务 schema、ENABLE/FORCE RLS 和授权。不自动猜测业务策略。
5. Data API 点击 **使用当前分支 Auth**，加载 issuer/audience/公开 JWKS；应用从 `/token` 获取 JWT 调用 Data API。不要把数据库 owner 用作 RLS runtime 角色。Better Auth 的 Ed25519 公钥省略可选 `use`，符合 [RFC 7517 §4.2](https://www.rfc-editor.org/rfc/rfc7517#section-4.2)。Data API 允许省略此字段；存在时必须为 `sig`，算法/曲线必须符合允许列表，`key_ops` 只能为 `verify`，未知字段和私钥仍被拒绝。

## 6. Linux 复测与发布

```sh
cd services/auth
npm ci --ignore-scripts --no-audit --fund=false
npm audit --audit-level=high
npm run typecheck
AUTH_TEST_DATABASE_URL='postgres://auth_ci:ci-disposable-password@127.0.0.1:5432/auth_ci' npm test
```

上述命令只能指向专用临时 PostgreSQL。测试创建/删除随机隔离 schema，不能使用用户库或控制库。Go 测试只在专用 CI 数据库服务器创建/移除其随机 Auth database/role；CI 不允许悄悄跳过集成测试。

TLS 人工检查可在 Linux 从仓库根目录执行下列命令，只发送 PostgreSQL SSLRequest，不发送登录、密码或 SQL，不唤醒 Compute。公开 CA 证书由操作员保存为只读文件。错误名称或缺失信任根必须被拒绝；不是通过 --insecure 掩盖错误。

```sh
node tools/verify-postgres-tls.mjs --host 192.168.146.100 --port 30432 \
  --server-name lab.neon.local --ca-file /secure/operator/proxy-ca.crt \
  --verify-negative-cases
node --test tools/tests/*.test.mjs
```

升级早期 Auth 候选版时，先停用依赖的 Data API 和 Auth，配置 CA 后显式重新启用，产生新 generation 的不可变配置。不要修改旧 Secret 或清除账户表。重新启用后在 Data API UI 刷新 JWKS。

公开 `web/e2e/managed-auth.spec.ts` 从 React Console 开始，真实创建 Neon 项目，启用 Auth、注册用户、验证 Data API/RLS、创建独立子 Timeline、验证继承与隔离、自动缩零/冷唤醒、重新启用保留用户。最后仅停用自有服务和 Compute，保留数据与重放凭据。Linux 受保护测试输入见 [TESTING.md](TESTING.md)。交付报告单独记录每次失败和最终通过的版本/证据；本地产品验收不等于全官网或生产准入。
