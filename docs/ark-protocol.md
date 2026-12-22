# 方舟（Seedance 原生）视频生成协议面 — 映射、降级与边界

> 实现：`ark_protocol.go`（纯转换层）/ `ark_store.go`（任务持久化 + 凭证指纹）/ `ark_api.go`（HTTP 层 + 回调 + 协调器）/ `artifact.go`（产物转存 + 签名下载 URL）。
> 契约口径：`video-adapter` 技能（canonical = 火山方舟 `/api/v3/contents/generations/tasks` 协议）。
> 上游：Seko 网页端 `multi-ref-video`（SekoVideo 2.0 · 全能参考 · `Seko-2-0-r2v`，2026-12-22 实测，见 `seko-video-api.md`）。

## 1. Surface

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/v3/contents/generations/tasks` | 创建任务 → `200 {"id":"cgt-YYYYMMDDHHMMSS-xxxxx"}`（**只有这个键**） |
| `GET` | `/api/v3/contents/generations/tasks/{id}` | 查询任务 → canonical 任务对象（六态） |
| `GET` | `/api/v3/contents/generations/tasks` | 列表（可选端点）：`filter.model` / `filter.status` / `filter.service_tier` / `filter.task_ids`（重复参数）/ `page_num` / `page_size` → `{items,total}` |
| `DELETE` | `/api/v3/contents/generations/tasks/{id}` | 终态记录删除 → `200 {}`；`running` → `400`（上游无取消端点，不假装取消） |
| `POST` | 调用方 `callback_url` | 状态迁移时推送**与查询响应体同一份序列化**；5 秒超时、最多 3 次；`cancelled` 不推 |
| `GET` | `/files/{id}/{sig}/video.mp4` | 产物转存的**能力 URL**（不在 `/api/v3` 下、不收 API Key）：路径签名即凭证；支持 Range/ETag；签名错/未转存/已删除一律 404 |

- 路径逐字等于原生，不加前缀；鉴权 `Authorization: Bearer <api_keys 之一>`，失败也是方舟信封（`401 AuthenticationError` / `Unauthorized`）。
- 错误信封 `{"error":{"code","message","type","param?"}}`；`code` 取官方码（自造码见 §4）。

## 2. 请求：能力矩阵与降级（Seko 子集 → 方舟超集）

上游是**子集**：全能参考接口我们只打通了纯文本（`referenceNodes: []`）。降级纪律 = 不可映射的显式 400，
不静默丢、不假装支持；**不说**的才用默认值。

| 方舟字段 | 本渠道取值 | 级别 | 处置 |
|---|---|---|---|
| `model` | `seko-video-2.0`（别名 `seko-video` / `seko-video-2` / `SekoVideo 2.0` / `Seko-2-0-r2v`） | A | 响应 `model` 回显客户端原名（含别名） |
| `content[].type=text` | 多个 text 按 `\n` 拼接；空 text / `null` 元素归一化删掉；删完为空 → 400 | A | prompt 取拼接结果 |
| `content[].type=image_url/video_url/audio_url/draft_task` | 不支持（参考素材需画布节点） | **C** | `400 InvalidParameter.UnsupportedParameter`，`param=content[i]`，绝不降级成文生视频 |
| `resolution` | `480p`(=resolutionType 6) / `720p`(=1)；默认 `720p`。`1080p` / `2k` / `4k` 需付费会员 | C / A | `1080p`/`2k`/`4k` → 400 UnsupportedParameter；否则 400 InvalidParameter |
| `ratio` | `16:9`(1) `9:16`(2) `4:3`(3) `3:4`(4) `21:9`(5) `1:1`(6)；默认 `16:9` | A / C | `adaptive` → 400 UnsupportedParameter；未知值 400 |
| `duration` | 4–15 整数秒；默认 `5`；`-1`（模型自选）不支持 | A / C | `-1` → 400 UnsupportedParameter；越界/非整数 → 400 InvalidParameter |
| `frames` | 不支持 | C | 400 UnsupportedParameter |
| `generate_audio` | 上游固定出带 aac 音轨的 mp4 ⇒ 恒为 true；`true` 或缺省可，`false` 不支持 | C | `false` → 400 UnsupportedParameter |
| `watermark` | 成片无水印 ⇒ `false`/缺省可，`true` → 400 | C | 同上 |
| `camera_fixed` | 不支持 ⇒ `false`/缺省可，`true` → 400 | C | |
| `seed` | 不支持；只接受 `-1`（= 随机，缺省含义） | C | 其它值 → 400 UnsupportedParameter |
| `service_tier` | 只接受 `default`（`flex` 不支持） | C | |
| `output_format` | 只接受 `mp4`（`mov` 不支持） | C | |
| `draft` | 不支持（只有 `false`） | C | `true` → 400 |
| `return_last_frame` | 不支持 | C | `true` → 400 |
| `tools` | 不支持（空数组可） | C | 非空 → 400 |
| `omni_reference_task_type` | 只接受 `auto`（缺省） | C | 其它 → 400 |
| `priority` | 只接受 `0`（缺省） | C | 非 0 → 400 |
| `execution_expires_after` | `[3600, 259200]`，默认 `172800`；**本层自建看门狗**（上游无超时控制） | A | 越界 → 400 |
| `safety_identifier` | `≤64` 字符；原样回显 | A | 仅记录与回显，不下发上游 |
| `callback_url` | http(s) 绝对 URL；**本层留存**，不透传上游；出站过 SSRF 守卫（只允许公网地址） | A | 非绝对 http(s) → 400 |
| 其它未知键 | 忽略 | — | 方舟 `additionalProperties` 不收窄 |

**参数双载体（弱校验后缀）**：`--rs/--resolution`、`--rt/--ratio`、`--dur/--duration`、`--seed`、`--cf/--camerafixed`、
`--wm/--watermark` 只在提示词**末尾**逐组回退解析并**剥离**（`arkSuffixRe`），随后走同一套取值域校验：
- 结构化字段优先：body 已给同名字段时后缀值被忽略并写 `warnings`（dry-run 可见）；
- 后缀值非法（如 `--dur abc`）→ 400（不是静默忽略）；
- 无法识别的尾部 `--xxx` 不吞，保留在 prompt 里并记 warning；
- 剥离后 prompt 为空 → 400。

**判定顺序（报哪个 `param` 由它决定）**：body 对象 → `content` → `model` → 场景（本渠道只有文本）→ 取值域 → 双载体归一 → prompt 长度（3–7000 字）。

**上游请求映射**（`UpstreamRequest`，逐字对齐实测字段）：

| 方舟 → | `multi-ref-video` |
|---|---|
| `model` | `videoModel: "Seko-2-0-r2v"` |
| `resolution` | `resolutionType: 480p→6 / 720p→1` |
| `ratio` | `visionRatioId: 16:9→1 / 9:16→2 / 4:3→3 / 3:4→4 / 21:9→5 / 1:1→6` |
| `duration` | `selectedVideoDuration: <秒>` |
| prompt | `videoPrompt` 与 `processedPrompt` 同值（无文本参考节点时实测相等） |
| — | `referenceNodes: []`；`canvasId`: 账号首个画布（自动缓存） |

## 3. 响应：任务对象（白名单 ∧ 有真值）

| 键 | 何时出现 | 值 |
|---|---|---|
| `id` `model` `status` `created_at` `updated_at` | 恒有 | `model` 回显请求名；`updated_at` 只在状态/内容变化时前进（unix 秒） |
| `service_tier` `execution_expires_after` `generate_audio` `draft` `priority` `output_format` | 恒有（已确定的参数回显） | `default` / 请求值 / `true` / `false` / `0` / `mp4` |
| `safety_identifier` | 请求给了才有 | 原样 |
| `content.video_url` | **仅 `succeeded`** | 转存成功后是自有签名 URL `{base}/files/{id}/{sig}/video.mp4`（§5.1）；抓取失败/关闭转存时兜底上游 `genFileUrl` 直链 |
| `resolution` `ratio` `duration` `framespersecond` | **仅 `succeeded`** | 请求档位 / 实际时长 `floor(5.167)=5`（int）/ `24`（实测 480p/720p 均 24fps） |
| `error{code,message}` | **仅 `failed` / `expired`** | 见 §4；成功与非终态**没有这个键**（不是 `null`） |
| `usage` | `points`：观测到上游 `generations[].deductPoints` 才有；`completion_tokens`/`total_tokens`：成功且转存后解析出实测宽高才有（见 §5.2） | `points`（上游积分，可小数；成功 **和失败** 都可能出现——上游对 `TIMEOUT` 也照扣）＋ `completion_tokens` = `total_tokens`（方舟官方估算公式）＋ `estimated: true`。两样都没有则整块不出现，**绝不拿预估顶替** |

**永不出现**（不编造）：`seed`、`frames`、`content.last_frame_url`、`tools`、`draft_task_id`。内部字段（prompt、上游 nodeId、上游直链、回调簿记、产物元数据）不进响应体。
`usage.tool_usage` 也不出现（没开联网搜索，不是 0）。

**六态归一**（`observeArkDetail`）：

| 上游观测 | 方舟状态 |
|---|---|
| `genStatus` 为 `GENERATING` 或未知词 | `running`（未知词收敛为非终态，绝不落终态） |
| `genFileUrl` 非空（**不管状态词**） | `succeeded`（产物是硬证据，`artifact_strict=true`） |
| `GENERATING_COMPLETED` 但无 `genFileUrl` | 保持 `running` 并记 `pending_since`；超 `artifact_wait_s`（默认 120）→ `failed` + `ArtifactMissing` |
| `TIMEOUT` / `FAIL*` / `ERROR` / `CANCEL` / `REJECT` | `failed` + `error{code:"InternalServiceError", message:"upstream generation failed (status=TIMEOUT)"}`（原文保留在 message） |
| 非终态且 `now - created_at > execution_expires_after` | `expired` + `error{code:"RequestTimeout", ...}`（**本地判定**，不来自上游） |
| 已终态后迟到的观测 | 忽略（终态不可被非终态覆盖） |

**本渠道不产生的态**：`queued`（提交即进入上游 `GENERATING`，无独立排队）、`cancelled`（上游无取消端点，DELETE 只删终态记录）。
**DELETE 语义**：终态 → 删本地记录 `200 {}`；`running` → `400 InvalidParameter param=id`（写明"上游无取消端点，请轮询到终态后再删"）。

## 4. 错误映射（相位决定 HTTP，码表决定 code/type）

| 相位 / 上游信号 | HTTP | `code` | `type` |
|---|---|---|---|
| 提交期参数 / 校验失败 | 400 | `InvalidParameter` / `MissingParameter` | `BadRequest` |
| 不支持的能力（§2 的 C 级） | 400 | `InvalidParameter.UnsupportedParameter` | `BadRequest` |
| `model` 不认识 | 404 | `InvalidEndpointOrModel.NotFound` | `NotFound` |
| 任务不存在 / **跨 API Key 查任务** | 404 | `InvalidEndpoint.NotFound` | `NotFound` |
| 积分不足（上游 `points/view/check=false`） | 429 + `Retry-After: 60` | `QuotaExceeded` | `TooManyRequests` |
| 上游限流（HTTP 429 / body code 429） | 429 | `RateLimitExceeded.EndpointRPMExceeded` | `TooManyRequests` |
| 上游凭证失效 / 无权限（401 / 403） | **502** | `upstream_authentication_failed` ⚠️自造 | `InternalServerError` |
| 上游拒绝参数（HTTP 400 / body code 400/422） | 400 | `InvalidParameter` | `BadRequest` |
| 上游 5xx / 业务 500 | 500 | `InternalServiceError` | `InternalServerError` |
| 上游超时 / 请求取消 | 504 | `RequestTimeout` | `RequestTimeout` |
| 观测期 `detail` 失败（网络 / 5xx） | 5xx | `InternalServiceError` / `RequestTimeout` | 同左；**不改任务状态、不重 POST** |
| 运行期失败（task.error） | —（查询本身 200） | `InternalServiceError`（TIMEOUT 等） | — |
| 产物闸门超时（task.error） | — | `ArtifactMissing` ⚠️自造 | — |
| `expired`（task.error） | — | `RequestTimeout` | — |

⚠️ 两个自造码在文档里显式标注，客户端不应把它们当官方码；`upstream` 取证字段**不放进对外信封**（上游原始 msg 只写服务端日志）。
上游 `HTTP 200 + 业务 code != 200` 一律按失败处理（`do` 返回 `UpstreamError`，不会当成功）。

## 5. dry-run / 持久化 / 回调 / 协调器

- **dry-run**：请求头 `X-Avm-Dry-Run: 1`（或 `X-Dry-Run: 1`）→ 走完整校验 + 翻译，返回
  `{dry_run:true, billed:false, model, canonical{...}, upstream{method,path,payload}, estimated_points, warnings[]}`；
  **不调上游、不落任务、不扣积分**（测试断言假上游零调用）。
- **任务库**：文件 `task_store_path`（默认 `data/ark_tasks.json`，0600，原子 rename + fsync）。
  内容 `{version, secret, tasks:{id: ArkTask}}`；损坏 / 缺 secret 直接启动报错（不退回内存）。
  重启后：终态任务直接可查（不再打扰上游），非终态任务照常回查上游。
- **凭证绑定**：`secret` 首次随机生成，`key_fp = HMAC-SHA256(secret, api_key)[:16]` 记在任务上；
  查询 / 删除 / 列表都按 `key_fp` 过滤 —— 换一把 API Key 查不到（404 且**不发上游请求**）。轮换 api_keys 后旧任务仍属旧指纹。
- **回调**：状态迁移（→ succeeded / failed / expired）时 `go arkPushCallback(id)`；`CallbackPushedStatus` 占位保证同一状态只推一次；
  每次 5s 超时、最多 3 次；结果记 `callback_status`（delivered/failed）与 `callback_attempts`。
  出站 `DialContext` 只允许公网 IP（拒绝 loopback / private / link-local / CGNAT 等）。
- **后台协调器**：`ark_worker_interval_s > 0` 时启动（本地 config 设 15s，默认 0 关闭）。
  周期：非终态且过期 → `expired` + 推送；带 `callback_url` 的非终态 → 主动回查上游，迁移则推送。
  无 `callback_url` 的任务只在 `GET` 时惰性推进。单实例口径（进程内 Ticker）。
- **并发**：提交期间占账号并发闸（与 `/v1/...` 共用 `max_concurrent_per_account`）。

### 5.1 产物转存（v0.4）

`content.video_url` 在方舟契约里是**临时载体**（官方 24h 失效）；Seko 直链（`seko-resource.sensetime.com/...mp4`，
实测 `Cache-Control: max-age=7776000`、无签名参数、公开可读）寿命无承诺且域名属上游。因此成功时**顺手抓回本地**：

| 项 | 设计 |
|---|---|
| 触发 | `succeeded` 迁移时同步抓一次（GET 路径 / 协调器路径都走 `tryStoreArkArtifact`）；终态成功但未转存的记录，后续 GET 或协调器 tick 会补抓 |
| 去重 | 同一任务单飞（`artifactBusy` map）；已有 `archived_url` 不再抓 |
| 下载 | GET 上游直链，超时 `artifact_fetch_timeout_s`（默认 120s），上限 `artifact_max_mb`（默认 512MB） |
| 校验 | HTTP 200 + 非空 + 不超限 + ISO-BMFF 头（offset 4 ∈ `ftyp/moov/mdat/free/skip/wide`）——拒绝把 HTML 错误页当视频存 |
| 落盘 | `artifact_dir/<taskId>.mp4`，临时文件 → fsync → rename，0600，目录 0700；记录 `artifact_bytes` / `artifact_sha256` / `artifact_stored_at` |
| 交付 URL | `{base}/files/{id}/{sig}/video.mp4`；`{base}` = 配置 `artifact_base_url`，空则取**创建请求**的 scheme+host（认 `X-Forwarded-Proto`）；`sig = HMAC-SHA256(store.secret, "ark-file-v1:"+id)[:32]` |
| 失败处置 | **不改任务状态**（仍 `succeeded`，`video_url` 兜底上游直链）；`artifact_attempts++`、`artifact_last_error` 记原因（内部字段）；最多重试 `arkArtifactMaxAttempts=5` 次后放弃 |
| 下载端点 | `GET /files/{id}/{sig}/video.mp4`：只验路径签名 + 记录存在且已转存；`http.ServeContent` 天然支持 `Range`/`HEAD`/`ETag`（sha256）；`Cache-Control: private, max-age=86400`；错签名/未转存/已删 404 |
| 删除 | `DELETE` 任务 → 删记录（URL 立即 404）并删除本地 mp4 |
| 关闭 | `artifact_dir: "-"` → 不转存，`video_url` 恒为上游直链 |
| 运维注意 | 文件无自动清理（同任务记录保留策略）；`data/artifacts/` 已在 `.gitignore` |

### 5.2 token 估算（v0.5，`usage.completion_tokens` / `total_tokens`）

方舟按 token 计费、Seko 按积分计费，两者没有固定汇率（本渠道 480p = 1 分/秒 ↔ 9,720 tok/s，720p = 2 分/秒 ↔ 24,192 tok/s）。
所以不拿积分换 token，而是照**方舟官方 token 用量估算公式**、用**这条成片自己的实测规格**算：

```
tokens = (输入视频时长 + 输出视频时长) × 输出宽 × 输出高 × 帧率 / 1024      （官方口径：估算值，以 API 返回的 completion_tokens 为准）
本渠道纯文生视频：输入视频时长 = 0，帧率 = 24（实测 480p/720p 均 24fps），输出时长 = 对外回显的 duration（整数秒，floor 实际时长）
```

| 项 | 取值 / 来源 |
|---|---|
| 输出宽高 | **实测**：转存落盘后解析 mp4 的 `moov → trak → tkhd`（16.16 定点，取高 16 位；v0/v1 都支持，跳过宽高为 0 的音轨）；结果记在记录里 `artifact_width` / `artifact_height`（内部字段） |
| 帧率 | 24（`arkVideoFPS` 常量，实测 480p/720p 均为 24fps） |
| 输出时长 | `DurationOut()`（即任务对象里的 `duration`，5.167s → 5） |
| 何时出现 | 仅 `succeeded` 且 `artifact_width/height > 0`（= 转存成功且解析出尺寸）。没转存 / 解析失败 / 关闭转存（`artifact_dir: "-"`）→ **不给 token 字段**，只有 `points` |
| 标注 | 同块带 `"estimated": true` —— token 是**估算值**，不是上游计量；`points` 才是上游实扣 |
| 其他字段 | `total_tokens == completion_tokens`（视频不统计输入 token）；不给 `tool_usage`（无联网搜索） |

实测锚点（2026-12-22 两条真实成片，ffprobe 对拍）：

| 档位 | 实测像素 | 每秒 tokens | 5s tokens | 同档 Ark 16:9 参考（官方表） |
|---|---|---|---|---|
| 480p | 864×480 | 9,720 | **48,600** | 864×496 → 50,220 |
| 720p | 1344×768 | 24,192 | **120,960** | 1280×720 → 108,000 |

（Seko 的 720p 像素比 Ark 同档多 12%，480p 少 0.7%；数字对不上是正常的——公式一样，像素不同。）

## 6. 明确未做 / 未取证

| 项 | 现状 |
|---|---|
| 参考素材（`reference_image` / `reference_video` / `reference_audio` / 首尾帧 / 编辑 / 延长 / 样片） | ❌ 未打通：`referenceNodes` 需要画布素材节点（上传链路未逆向）→ 全部 400 UnsupportedParameter |
| 产物转存（rehost） | ✅ v0.4：成功即抓回本地，`video_url` 为带签名的自有 URL（§5.1）；上游直链寿命仍未取证（现状只是兜底） |
| `usage` | ✅ v0.4 `points`（上游实扣，成功/失败都给）＋ v0.5 `completion_tokens`/`total_tokens`（方舟官方公式、实测像素、`estimated:true` 标注）；❌ 不做积分↔token 汇率换算（无固定汇率）；`estimated_points` 只在 dry-run 与内部记录出现 |
| `cancelled` / `queued` | 不产生（见 §3）；`DELETE` 只删终态记录 |
| 记录自动清理 | ❌ 未做 prune（保留时间超过 7 天，满足"7 天内可查"） |
| 1080p / 2k / 4k | ❌ 需付费会员，当前 FREE 账号 400 |
| `generate_audio=false` / `watermark=true` / `output_format=mov` | ❌ 上游做不到，400 |
| 多账号 | 任务记录绑定 `account`；创建走轮询选号，查询用创建时账号 |

## 7. 测试（全部零成本：假上游 + 合成时间，无真实调用）

`ark_protocol_test.go` / `ark_store_test.go` / `ark_api_test.go`：

- 请求校验 50+ 用例（每条的 HTTP 码 / `code` / `param` / message 片段）；合法边界值放行；后缀解析 6 组 + 冲突 + 无法识别 + 剥空。
- 上游请求映射数值断言（`resolutionType` / `visionRatioId` / `selectedVideoDuration` / `videoModel` / prompt 双字段同值 / `referenceNodes:[]`）。
- 响应白名单：硬编码官方字段全集 → 渲染键集 ⊆ 它；running 无 `content`/`error`/`duration`；succeeded 无 `error` 键、`duration` 为 JSON 整数；`usage`/`seed`/`frames` 不出现；内部字段不泄漏。
- 状态归一：7 种上游观测 + 未知状态词 + 产物先于状态词 + 成功无产物（产物闸门 → `ArtifactMissing`）+ 终态保护。
- HTTP 全链路（假 Seko）：创建只回 `id`；running→succeeded；终态不再调上游；跨 key 404 且上游零新增调用；dry-run 零调用零落库；DELETE 规则；列表过滤/分页/凭证隔离；重启后（新 Service 同库）终态可读且非终态继续推进；上游错误 8 种 → 方舟信封且不泄上游原文；积分不足 429 + Retry-After 且不提交；观测期 5xx 不污染状态；过期 `expired`。
- 回调：回调体 == 查询响应体（reflect.DeepEqual）；同状态只推一次；500,500,200 → 3 次 delivered；一直 500 → 3 次 failed；`arkWorkerTick` 无人 GET 也能推进并推送；SSRF 守卫拒绝 loopback/private/CGNAT。
- 响应样本经 `video-adapter` 技能自带 JSON Schema（Draft 2020-12：`videoTask` / `createResponse` / `error` / `taskListResponse`）校验通过。
- token 估算（`artifact_test.go`）：`probeMP4Dims`（v0/v1 tkhd、跳过零尺寸音轨、截断/垃圾输入返回 0,0）；公式数值 1344×768→120,960、864×480→48,600、10s 翻倍；无像素/非成功态不出估算；`usage` 仅 points 时单键、带像素时 4 键且 `estimated:true`、JSON 为整数；480p 假 mp4 走完整 HTTP 链路得 `completion_tokens=48600`。
- 产物转存 / usage（`artifact_test.go`，假 mp4 服务 + 假 Seko）：签名 URL 形状与 `video_url` 切换、落盘字节与 sha256、`Range` 206 与 `ETag`、错签名/错文件名/未转存/已删 404；HTML 错误页 / 500 / 空体 / 超限 → 拒绝落盘并回退上游直链 + 计数重试 + 5 次封顶；`artifact_dir="-"` 关闭时恒上游直链且零下载；`DELETE` 删文件且 URL 即 404；`X-Forwarded-Proto` 基址派生与 `artifact_base_url` 覆盖；协调器补抓；`deductPoints` → `usage.points`（成功/失败/多代求和）；白名单含 `usage` 且无观测时杜绝伪造。
