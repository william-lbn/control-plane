# 项目计算默认值

已就绪的托管 DSGA 项目允许查看者读取，管理员保存或恢复默认值。API Key 仍受作用域和角色上限约束，浏览器写入需要 CSRF 令牌。旧 PG16 项目继续使用原创建流程。

## 读取项目设置和能力

向 `/api/v1/projects/{project}/compute-defaults` 发送 GET。返回项目标识、PostgreSQL 主版本、地区、`flavor_id`、`autoscaling`、`revision`、`catalog_version`、`inherited`、`stale`、`lifecycle`、`lifecycle_inherited` 和 `lifecycle_capability`。从未保存过设置的项目从修订号 0 开始，规格和空闲策略均跟随发行默认值。

目录标记绑定当前主版本和地区。展示规格前，核对能力目录中对应 `compute_flavors` 项的 `catalog_version` 与本次 GET 一致。目录变化时重新读取两者并保留用户输入。若 `stale` 为真，原规格仍可查看，继承该规格将被拒绝。此时可重新确认、明确覆盖或恢复发行规格。仅更改空闲策略会保留原规格及其失效状态。

项目默认值、各计算规格和已有实例分别提供 `lifecycle_capability`。按实际选用的规格核对该字段。仅当 `enabled` 为真时允许请求开启自动挂起。关闭或恢复时核对 `can_disable`。配置准入和用户权限需要分别满足。请按服务端的 `min_idle_timeout_seconds`、`max_idle_timeout_seconds`、`step_seconds` 限制精确整数秒数，从最小值开始递增。发行初值见 `default_scale_to_zero` 和 `default_idle_timeout_seconds`。已保存的设置应优先显示实存值。不要自动改成最接近的预设。

| reason | 处理方式 |
| --- | --- |
| available | 按当前权限编辑，运行状态仍需独立核对 |
| creation_disabled、dsga_resume_disabled、dsga_auto_suspend_disabled、legacy_auto_suspend_disabled | 等待对应站点功能就绪 |
| dsga_supply_required、runtime_unavailable | 核对当前实例供应凭据或发行目录，保留原选择 |
| endpoint_not_active、suspension_pending | 等待实例就绪或已有操作结束后重新读取 |
| metadata_unavailable | 重新读取最新实例和版本后再编辑 |

## 保存和恢复

PATCH 同一路径时必须发送最新的 `revision` 与 `catalog_version`。以下两组至少提供一组，省略的组保持原样。一次成功写入将修订号加一，响应给出新的完整设置。保存只写项目设置和审计记录，已有实例和已冻结的创建请求保持原样。

- 规格使用所选 `flavor_id` 和完整 `autoscaling`，旧版无命名规格传空字符串。恢复时只在这一组发送 `inherited: true`。CPU 的 `min_cpu_milli` 和 `max_cpu_milli` 使用毫核，按 250 毫核递增。内存的 `min_memory_mib` 和 `max_memory_mib` 使用 MiB。固定大小时上下限各自相等，自动伸缩时按该规格允许的范围、内存槽和合格组合设置。
- 空闲策略使用完整 `lifecycle` 对象，同时传入布尔值 `scale_to_zero` 和整数秒数 `idle_timeout_seconds`。关闭时仍保留明确超时值。恢复时只在这一组发送 `lifecycle_inherited: true`。恢复两组时同时传入两个继承标记。

## 创建时继承或覆盖

继续使用 `POST /api/v1/projects/{project}/endpoints`、新的 `Idempotency-Key` 和目标 `branch_id`。DSGA 存储分支先单独创建，待就绪后再用本接口创建分支计算。读写实例按原规则传入分支密码，只读副本使用 `type: "read_only"` 并省略密码。以下预览请求均带 `catalog_version`。两个修订字段的值都来自项目 GET 的 `revision`，每个请求最多使用其中一个。

| 本次创建的选择 | 另需发送的字段 |
| --- | --- |
| 继承两组 | compute_defaults_revision |
| 仅覆盖空闲策略 | compute_defaults_revision、lifecycle |
| 仅覆盖规格 | flavor_id、autoscaling、lifecycle_revision |
| 覆盖两组 | flavor_id、autoscaling、lifecycle |

旧调用可省略版本字段。首次预留时按保存的设置独立解析各组。只传规格时采用该规格发行初值，只传上下限时采用发行默认规格。新建项目仍由项目创建接口决定首个实例，初始写实例、旧 PG16 端点及分支创建接口均不接受本次新增字段。

若继承的空闲策略已开启而当前能力不可用，新建请求返回 409。用户可明确覆盖为关闭。已经冻结的开启策略在站点不可用期间无法继续接受，原请求保持冻结。能力恢复后应以原键及完全相同请求继续。旧草稿保持原有关闭策略与历史超时。

## 编辑已有实例

GET `/api/v1/projects/{project}/endpoints/{endpoint}` 直接返回实例，列表同样提供 `lifecycle_capability`。已有实例从平铺的 `scale_to_zero` 和 `idle_timeout_seconds` 读取实存设置。编辑者可向该路径的 `/lifecycle` 子资源发送 PATCH，请求体直接使用上述两个字段，`If-Match` 使用带双引号的实例版本。成功返回 200 和本次写入后的实例，版本加一。412 表示实例版本已变化，409 表示当前能力或进行中的操作阻止写入。重新读取后请用户确认。

## 显式恢复计算

读取实例的 `lifecycle_capability.resume_mode`，并与同一响应中的 `state`、`version` 一起使用。这个值按当前调用者计算，切换用户、项目或实例版本后需要重新读取。它与空闲策略的配置权限和 `enabled` 分开判断。关闭自动挂起后，显式恢复仍可能可用。

| resume_mode | 处理方式 |
| --- | --- |
| explicit | 当前项目写权限、显式恢复开关、同代实例来源与保留发行目录已核对。运行中只说明挂起后需要显式恢复。仅当状态为 `suspended` 且服务端核对该代挂起结算后显示恢复操作 |
| unavailable | 当前调用者、站点配置、实例来源或兼容发行目录未满足条件，或已有冲突操作。先核对权限、实例和操作状态 |
| unverified | 项目默认值、规格目录、旧版 VM 或读取证据不足。旧版本缺少该字段时同样处理 |

DSGA 计算的项目编辑者或管理员可向 `/api/v1/projects/{project}/endpoints/{endpoint}/resume` 发送 POST。带上双引号包裹的最新实例版本作为 `If-Match`，以及 8 至 128 字节的 `Idempotency-Key`。浏览器会话需携带 CSRF 令牌，API Key 仍需满足项目作用域和写入角色。服务端在接收时重新核对权限、版本和原代次。结果不明时保留原键与原版本查询或重试。412 时请重读实例，409 时先核对原操作及结算状态。

收到 202 后跟踪原 Operation，成功后再核对实例状态并验证原 SQL 地址。以上模式都不能证明 SQL 连接会自动唤醒实例。能力读取不会提交恢复请求。

## 回读和验收

409 `compute_defaults_changed` 要求保留输入并重新 GET，比较后确认。409 `dsga_lifecycle_not_available` 要求重读能力并检查原因。422 表示请求或当前规格不符合规则。写入结果不明时先读回修订号和值。创建结果不明时使用原键和原请求查询或重试。

项目配置、实例策略和实际执行有独立回执。计算创建返回 202 后，仍须核对 Operation、实例资源和 SQL。触发空闲缩零需要满足持续空闲、原实例身份和实时会话等保护条件。实际挂起、唤醒与负载伸缩需独立验收。
