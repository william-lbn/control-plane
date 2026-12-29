# Functions 对象事件

0.54.0 / migration 043 基础闭环已完成 Linux、真实 UI 与原生 SQL 验收，见[精确交付](DELIVERY-2026-10-18-FUNCTION-OBJECT-EVENTS.md)。性能、压力、故障注入和 HA/DR 专项按用户要求后置。

控制台 Functions 选择“对象上传”，填写桶名、可选且区分大小写的对象键前缀、已部署函数和无查询参数的相对路径。先保存暂停的触发器，再确认可能重复送达后启用。当前分支须已启用 Object Storage。原公开模式要求公开 HTTP 策略，私有模式须确认目标部署。桶按名称订阅，可先于桶创建；同名重建的桶仍匹配。触发器类型不可修改，编辑、删除需精确版本与持久 Idempotency-Key。列表、调用记录沿用项目/分支权限，写入仅限编辑者。

## 仅在私有模式投递

此功能需要元数据迁移 900000112、同版本 API、Worker、Storage 写入端和 Web。先确认上一个版本的进程已退出。独立 Storage Gateway 还需要按 `tools/storage-gateway/metadata-grants.sql` 补齐两项只读权限，只可读模式和合格的目标，不可读取策略表。使用原有事件密钥和版本。缺少匹配密钥时拒绝对应发布。不要混用新旧进程。

- 私有站点设置 `functions.objectEvents.privateOnly=true`。关闭公开 HTTP、Edge、定时任务并清空公开 origin。保留独立 Worker、Functions 和对象存储。公开站点保持 `privateOnly=false`。先在原模式暂停所有对象订阅，进入私有模式还须暂停定时计划。按原回执结清 pending、queued、dispatching，核对所有脏标记，再切换。Worker 取得领导权后在元数据库中检查并串行切换，未结清时拒绝变更。恢复原模式与原密钥并按原号查证，勿手改标记或清队列。
- 只暂停派发时，保持模式不变，仅将 `functions.objectEvents.enabled` 设为 false。已有有效订阅继续写入原生 outbox。重新打开时按原号导出，不需要重传对象。独立 Gateway 在捕获时读取元数据库中的模式。恢复出的异模式待导出或待派发记录保留原始快照，记为 `failed` 与 `object_delivery_mode_changed`。只有回到原模式、原身份和授权仍有效时才能按原规程显式重投递。已在派发中的过期租约只记 `outcome_unknown`。
- 设置 `functions.objectEvents.enabled=true` 后，应用管理员在 HTTP 入口设置中明确保存关闭公开访问和自动休眠。旧策略须明确重存一次。策略写入会清除过期的自动休眠标志，不会自动唤醒函数。确认目标就绪后，控制台在启用或编辑私有订阅时提交顶层 `private_deployment_id`。暂停时省略该字段。
- 每个启用动作绑定保存时的策略版本和部署 ID。策略重存、授权主体变更或重新部署后须重新确认。同一持久键的同参数回放保留原版本。原签名目标、队列和手动重投递保持原绑定。撤回触发器操作者或策略授权人的权限，或停用任一账号，都会阻止新私有投递。即使另一位管理员重新保存同样的策略，先前的事件也无法借用新授权。

私有请求使用 `https://object-trigger.invalid` 作为传给应用的 Fetch URL 来源。它不参与网络寻址。传输仍由 Worker 使用签名请求和原实例的 TLS 管理端口完成。私有模式不创建公开 Service。明细的 `private_policy_current` 仅指当前订阅、部署和授权仍匹配。调用记录的 `private_deployment_id` 是授权快照。`request_event_id` 保持首个关联请求。仅当最终尝试的成功请求与账本一致且有完成时间时，`successful_attempt` 才提供请求事件、实际部署和实例。字段缺失或为空时须保留待验状态。结合应用 SQL 回执、原用户可见的记录、事件号和订阅结果确认实际效果。

## 事件和回执

REST、签名上传、S3 PUT、COPY 和 multipart 完成在对象目录发布事务中记录事件。仅修改元数据、写入未完成分片、失败或回滚的发布不产生事件；完成请求的保留回执重放不再发布。对象内容不会进入控制面事件账本。每次成功覆盖是独立事件，不承诺不同对象或不同请求间的全局顺序。

原生分支数据库保存 HMAC 签名 outbox，绑定项目、分支、timeline、密钥版本、对象键、digest/大小和发布时的目标快照。控制面先写脏分支标记，原生目录锁覆盖发布及导出。只有脏分支会按需连接 SQL；无事件的休眠 Compute 不被周期唤醒。导出先提交确定性调用 ID，再确认原生事件，最后以 generation CAS 清标记。复制到子分支的父分支 outbox 不会被采用。无效签名保留为 rejected，不派发。

调用为 POST JSON，平台签名准入后由 Guest 注入 `X-Neon-Trigger-Invocation-Id`。普通调用者同名头会被移除。示例：

```json
{"version":1,"invocation_id":"fti_<64hex>","trigger":{"type":"storage_object_created","id":"ftr_<24hex>","name":"new uploads"},"data":{"bucket_name":"photos","object_key":"raw/photo.jpg","sha256":"<64hex>","size":123,"event_id":"soe_<32hex>"}}
```

`invocation_id` 是原始逻辑事件标识，自动尝试和手动重投递保持一致。应用必须在自己的 SQL 事务中用此 ID 去重副作用。平台最多自动尝试三次，完整 HTTP 429/5xx 响应可重试；网络结果未知或响应不完整保留为 outcome_unknown，不自动推断未执行。控制面保存每次派发的独立请求账本引用，原回执保留第一次请求引用。

失败或未知回执可明确确认重复副作用后手动重投递。POST `.../functions-triggers/{trigger}/invocations/{invocation}/retry`，`If-Match` 为带双引号的所选不可变回执 ID，JSON 为 `{"acknowledge_duplicate_side_effects":true}`。相同持久键/输入返回同一个 202 回执。重投递追加新 delivery ID 并指向原回执，原失败、对象、时间、目标快照、原操作者和逻辑 ID 不改写。原操作者仍须有授权，原 Function 必须可用或可自动冷醒；原触发器的后续编辑不会重新路由已接收事件。一个原事件最多三次手动重投递，有进行中或已成功的子回执时拒绝新增。每个操作者每小时最多 100 次手动准入。

暂停或删除触发器停止捕获新发布，既有事件和回执保留。运营开关 `functions.objectEvents.enabled` 默认 false；停派发期间已有启用订阅仍写入 outbox，避免静默丢失。每次发布最多 16 个匹配目标，每分支原生 pending 上限 512；导出时中央 queued/dispatching 达到 512 会保留原生待导出事件，手动重投递另受每个原事件和操作者额度约束。额度不足时明确拒绝对应发布或保留待导出事件。历史事件/对象不做物理清理。

首次升级必须分两步：先部署 migration 043 和新 API/Worker/Web，保持开关 false，确认旧 Worker 已退出；随后只开启对象事件开关。旧 Worker 不识别新事件类型，禁止混用旧派发器接收对象事件。私有模式另须核验适用的 Guest 成品、内核、制品链、能力和站点信任材料。完整商业 SDK、分支触发器继承、事件计费、自动保留清理与无限制事件总线不属于本片基础闭环。

真实去重示例见 `examples/functions/object-events/index.mjs`，Linux UI 验收见 `web/e2e/functions-object-events.spec.ts`。交付状态以对应不可变证据报告为准。
