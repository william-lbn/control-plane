# 项目计算默认值

对于已就绪的托管 DSGA 项目，项目查看者可读，管理员可保存或恢复。API Key 的作用域和角色上限同样有效，浏览器写入仍需 CSRF 令牌。旧 PG16 项目继续使用原创建流程。

## 查看与保存

向 `/api/v1/projects/{project}/compute-defaults` 发送 GET。返回项目标识、PostgreSQL 主版本、地区、`flavor_id`、`autoscaling`、`revision`、`catalog_version`、`inherited` 和 `stale`。第一次读取的修订号为 0，默认跟随发行目录。版本标记绑定当前主版本和地区。展示规格前，核对能力目录中对应 `compute_flavors` 的 `catalog_version` 与本次 GET 一致。若有变化，重新读取两者并保留用户输入。

PATCH 使用同一路径。在一次请求中发送 GET 返回的 `revision` 和 `catalog_version`，另带所选 `flavor_id` 与完整的 `autoscaling`。从当前项目对应的能力目录选择规格，旧版无命名规格传空字符串。CPU 的 `min_cpu_milli` 与 `max_cpu_milli` 使用毫核，按 250 毫核递增。内存的 `min_memory_mib` 与 `max_memory_mib` 使用 MiB。固定大小时两组上下限各自相等，自动伸缩时按该规格允许的范围、内存槽和合格组合设置。服务端不会自动取整或换档。

恢复发行默认值时，只发送这两个版本字段及 `inherited: true`。每次成功写入都会递增修订号，响应直接给出新的生效值。随后 GET 应读到相同修订号和值。保存只写项目设置和审计记录，保留现有计算、已冻结的创建请求与空闲策略。

## 创建时继承或覆盖

继续使用 `POST /api/v1/projects/{project}/endpoints` 和新的 `Idempotency-Key`。传入目标 `branch_id`。DSGA 存储分支先单独创建，待就绪后再用本接口创建分支计算。读写实例按原规则传入分支密码，只读副本使用 `type: "read_only"` 并省略密码。

- 继承时省略 `flavor_id`、`autoscaling`，将预览的 `revision` 作为 `compute_defaults_revision` 发送，同时发送 `catalog_version`。旧调用可省略两个版本字段，按首次预留时的有效默认值执行。
- 覆盖时传入所选规格、完整上下限以及 `catalog_version`，省略 `compute_defaults_revision`。覆盖只作用于本次创建。旧调用只传规格时使用该规格的发行初值，只传上下限时使用发行默认规格。两种方式均不与已保存的项目值拼接。
- 新建项目本身仍由项目创建接口决定首个实例的规格。已有实例须通过实例自己的编辑流程变更。

## 冲突和回读

目录发生变化时，GET 可返回 `stale: true`、原保存值和当前目录标记。继承被拒绝，用户可以明确覆盖，管理员可重新确认并保存或恢复发行默认值。409 `compute_defaults_changed` 要求保留输入并重新 GET，比较后让用户确认。422 表示当前发行、规格或上下限不支持该请求。写入结果不明时先读回修订号和数值，创建结果不明时用原键和原请求查询或重试。

保存成功仅证明项目配置已持久化。计算创建返回 202 后，仍须核对 Operation、实例实际资源和 SQL。空闲缩零、唤醒及负载伸缩需独立验收。
