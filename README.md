# seko2api

把商汤 **Seko**（`seko.sensetime.com`）网页端「无限画布」的生图 / 生视频能力反代成 OpenAI 风格 API。

- **图片**：`POST /v1/images/generations` — **32 个图片模型全量**（`seko-nb3` 全能图片 NB 3 为默认；其余用站点 code 直呼：`sky-gpt-image-2.6-flare`、`fal-gpt-image-2-medium-quality`、`seko-auto`、`kling-image-4-0`、`qwen-image-3.0`、`z-image`…，见 §2.1 / [`docs/upstream/seko-image-models.md`](docs/upstream/seko-image-models.md)），文生图 + 参考图，同步出结果
- **视频（方舟协议面，推荐）**：`POST /api/v3/contents/generations/tasks` → `GET /api/v3/contents/generations/tasks/{id}`（+ 列表 / DELETE / 回调 / dry-run）— 逐字对齐火山方舟 Seedance 视频生成契约：创建只回 `{id}`、六态任务对象、`usage.points` 实扣积分、方舟错误信封（见 §2.7 与 [`docs/ark-protocol.md`](docs/ark-protocol.md)）
- **产物转存（v0.4）**：方舟面任务成功后自动把上游 mp4 抓回本地，`content.video_url` 换成带签名的自有 URL（`/files/{id}/{sig}/video.mp4`，不暴露上游域名、不依赖上游链接寿命）
- **视频（`/v1/videos` 自定义面，v0.2）**：`POST /v1/videos` → `GET /v1/videos/{id}` → `GET /v1/videos/{id}/content` — 同一上游、同一模型的简化异步任务面
- 单二进制、无浏览器运行时：请求/响应的混合加密直接用 [wazero](https://wazero.io) 跑站点自己的 wasm（见 `crypto.go`）
- 纯 HTTP 调上游：提交（`gen-image` / `multi-ref-video`）→ 轮询节点 `detail` → 取 `genFileUrl`
- 一个账号一条登录态（Bearer + userId + clientid），可配多个账号轮询
- **管理面板（v0.5.3）**：`GET /panel` 单文件控制台（账号池 / 生成调试 / 任务与产物 / 总览 / 用量与成本 / 错误与日志 / 模型与档位 / 运行配置），数据来自 `/v1/stats`、`/admin/config`、`/admin/logs`、`/admin/errors`（凭据脱敏；配置 `panel_auth` 后整面走 Basic Auth，见 §9）
- **保留期清理（v0.5.7）**：终态任务与转存产物默认保留 7 天 / 上限 2000 条，过期自动清理（含孤儿产物与 `/v1/videos` 内存任务）；按 API Key 令牌桶限流（默认 600 次/分钟）；等待账号槽位超过 32 个直接 429（见 §3、§6）
- **每日登录积分自动领取（v0.5.9）**：每天北京时间 0 点后自动为所有账号领取当日登录积分（10 分/账号，当日有效）；启动即补领、失败指数退避重试，面板可看状态/手动领取（见 §2.8）
- **管理面板对齐 miora2api（v0.5.10）**：账号池搜索 / 筛选 / 排序 / 告警条、一键对账、行内启停 / 删除、手动添加账号（先向上游探活，落 `data/panel_state.json`）；模型重定向（from → to，`*` 通配，热生效，见 §2.9）；用量页新增余额流水（观测留痕）与积分流水（上游官方积分明细）
- **图片模型全表（v0.5.13）**：站点 `stories/settings` 的 32 个图片模型全部接入（每模型独立的能力/价格元数据：档位 · 比例 · 张数 · Prompt 长度 · 参考图上限 · 背景档 · 画质档 · 积分价）；`quality`（画质档）参数、按模型校验（不支持的能力显式 400，不静默丢）；面板「模型与档位」改为可搜索/筛选的模型表 + 详情价格矩阵
- 未支持的能力（图生图 `image`/`mask`、水印、视频参考图、付费分辨率…）**显式 400**，不静默丢参数

> 本项目与商汤科技无关，非官方、未获授权，仅用于本人授权账号的协议互操作与个人学习。
> 仓库不含任何账号凭据；`config.json` 已被 `.gitignore` 忽略。

接口逆向细节、加密层、全端点表、踩坑：
[`docs/upstream/seko-nb3-api.md`](docs/upstream/seko-nb3-api.md)（图片 · NB3 链路）、
[`docs/upstream/seko-image-models.md`](docs/upstream/seko-image-models.md)（图片 · 32 个模型全表 / 画质档 / 价格表）、
[`docs/upstream/seko-video-api.md`](docs/upstream/seko-video-api.md)（视频）、
[`docs/upstream/seko-daily-login.md`](docs/upstream/seko-daily-login.md)（每日登录积分）。
方舟协议面的映射 / 降级矩阵 / 状态机 / 错误码 / 未做清单：[`docs/ark-protocol.md`](docs/ark-protocol.md)。

---

## 1. 快速开始

```bash
go build -o seko2api .

cp config.example.json config.json && chmod 600 config.json
# 填 accounts[0] 的 token / user_id / clientid（取法见 §4）
# 或者只走环境变量：
#   SEKO2API_API_KEYS=sk-seko SEKO2API_TOKEN=... SEKO2API_USER_ID=... SEKO2API_CLIENTID=... ./seko2api

./seko2api -config ./config.json
```

```bash
curl http://127.0.0.1:8790/healthz

curl -X POST http://127.0.0.1:8790/v1/images/generations \
  -H "Authorization: Bearer sk-seko" -H "Content-Type: application/json" \
  -d '{"model":"seko-nb3","prompt":"一只戴着红色针织帽的橘猫坐在雪夜木屋窗台上","size":"16:9"}'
```

```json
{
  "created": 1797880230,
  "data": [{"url": "https://seko-resource.sensetime.com/STS/seko/prod/guodong-transformer/output/817a40c8-.../0.jpg"}],
  "model": "seko-nb3",
  "usage": {"generated_images": 1, "points": 1},
  "size": "1344x756",
  "size_requested": "16:9",
  "size_applied": "ratio_only"
}
```

一次同步请求 ≈ 12 ~ 55 秒（上游出图时间），请求结束即拿到结果。

视频是异步任务（实测 480P·5s 约 46s、720P·5s 数分钟）：

```bash
# 1) 提交 → 拿 id
curl -X POST http://127.0.0.1:8790/v1/videos \
  -H "Authorization: Bearer sk-seko" -H "Content-Type: application/json" \
  -d '{"model":"seko-video-2.0","prompt":"一只橘猫在雪夜木屋窗台上伸懒腰，暖黄灯光，镜头缓慢推近","resolution":"480p","seconds":5,"size":"16:9"}'
# → {"id":"2135094571975692289","object":"video","status":"queued","created_at":1797881188,...}

# 2) 轮询 → completed 后给 video_url / audio_url / duration
curl http://127.0.0.1:8790/v1/videos/2135094571975692289 -H "Authorization: Bearer sk-seko"
# → {"status":"completed","video_url":"https://…/6656e97a….mp4","audio_url":"https://…/audio.mp3","duration":5.167,...}

# 3) 下载成片（代理上游 mp4 字节）
curl -o out.mp4 http://127.0.0.1:8790/v1/videos/2135094571975692289/content -H "Authorization: Bearer sk-seko"
```

方舟协议面（推荐；先 dry-run，零计费看计划）：

```bash
# dry-run：完整校验 + 翻译，回显将要发给上游的 payload，不调用上游、不落任务、不扣积分
curl -X POST http://127.0.0.1:8790/api/v3/contents/generations/tasks \
  -H "Authorization: Bearer sk-seko" -H "X-Avm-Dry-Run: 1" -H "Content-Type: application/json" \
  -d '{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上伸懒腰 --rs 480p --rt 16:9 --dur 5"}]}'

# 真提交（计费！480p = 1 分/秒，5s = 5 分）→ 200 {"id":"cgt-20261222080000-abcde"}
curl -X POST http://127.0.0.1:8790/api/v3/contents/generations/tasks \
  -H "Authorization: Bearer sk-seko" -H "Content-Type: application/json" \
  -d '{"model":"seko-video-2.0","content":[{"type":"text","text":"一只橘猫在雪夜木屋窗台上伸懒腰，镜头缓慢推近"}],"resolution":"480p","duration":5}'

# 轮询：running → succeeded（content.video_url）/ failed（error）
curl http://127.0.0.1:8790/api/v3/contents/generations/tasks/cgt-20261222080000-abcde -H "Authorization: Bearer sk-seko"
```

---

## 2. 接口

### 2.1 `POST /v1/images/generations`

鉴权：`Authorization: Bearer <api_keys 之一>`。

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `model` | string | `seko-nb3` | **32 个图片模型**（见 §2.3 / [`docs/upstream/seko-image-models.md`](docs/upstream/seko-image-models.md)）。`seko-nb3`（别名 `nb3` / `nano-banana-3` / `sky-nano-banana-3` / `nb3-1k` / `全能图片 NB 3`）为默认；`seko-auto`（别名 `auto` / `智能选择`）；其余 30 个直接用站点 code（如 `sky-gpt-image-2.6-flare`、`gpt-image-2.6-flare`、`g2.6-pro`、`fal-gpt-image-2-medium-quality`、`kling-image-4-0`、`volc_seedream_v55`、`qwen-image-3.0`、`z-image`、`ali-youchuan-v82`、`MiniMax-H3-image`、`seko_idx`…），大小写不敏感，中文展示名也是别名。响应里**原样回显客户端给的名字** |
| `prompt` | string | — | 必填；长度按模型（`minTextCount ~ maxTextCount`，如 NB3 3 ~ 5000、z-image 3 ~ 800、kling-image-4-0 3 ~ 21000、MiniMax-H3 3 ~ 32000） |
| `size` | string | `1:1 · 模型默认档位` | 见 §2.2。档位/比例超出该模型支持范围 → 400（message 列出支持的档位/比例） |
| `n` | int | 1（模型支持单张时） | 只收该模型 `supportGenerationLimits` 内的值（多数为 `1 / 2 / 4`；**极致美学 `ali-youchuan-*` 只有 `4`**，此时 `n` 必填 4，省略 → 400）。**返回 `n` 张、扣 `n` 份积分** |
| `response_format` | string | `url` | `url` 或 `b64_json`；其它值按 `url` 处理 |
| `image` | string \| string[] | — | **参考图（v0.5.4）**：图生图 / 多图生图。1 ~ 模型 `maxReferenceCount` 项（NB3 = 14，`qwen-image-3.0` = 3，`MiniMax-H3-*` = 16…），每项为 `data:image/<jpeg\|png\|webp>;base64,...`、`http(s)://` URL 或裸 base64；JPEG / PNG / WebP，单张 ≤ 7 MiB。单张 = 图生图，数组多张 = 多图参考（顺序即参考顺序）。**`maxReferenceCount=0` 的模型（`ali-youchuan-*` / `z-image` / `sensetime`）传 `image` → 400** |
| `mask` | any | — | **不支持**：非空即 400（`gen-image` 没有 mask 参数） |
| `watermark` | bool | false | `true` → 400（产物本身无水印） |
| `sequential_image_generation` | string | — | 不支持，非空即 400 |
| `aspect_ratio` / `ratio` | string | — | vendor extra：比例（同 `size` 的比例 token，覆盖 `size` 里的比例） |
| `resolution` | string | — | vendor extra：`1K` / `2K` / `4K`（覆盖 `size` 里的档位） |
| `background` | string | 不传（模型默认） | `auto`(自动) / `opaque`(保留背景) / `transparent`(透明背景) → 站点的 `backgroundType=1/2/3`。**仅 6 个模型支持**（`seko-nb3` / `volc_seedream_v55` / `sky-gpt-image-2.5\|2.6-flare\|sunburst`）；其余模型传了 → 400。`transparent` 返回 **PNG RGBA（带 alpha）**，`opaque` 返回 JPEG RGB，`auto` 由模型决定。见下方「背景三档」 |
| `quality` | string | 模型默认画质（`medium`） | **画质档（v0.5.13）**：`low` / `medium` / `high` / `xhigh` / `max` 或 `1`~`5`（也认中文 `低画质`/`标准画质`/`高画质`/`超高画质`/`极致画质`）→ 站点的 `imageQuality=1..5`。**仅 5 个模型支持**（`fal-gpt-image-2-medium-quality` 只有 low/medium/high；`sky-gpt-image-2.5-flare` / `sky-gpt-image-2.5-sunburst` / `sky-gpt-image-2.6-flare` / `sky-gpt-image-2.6-sunburst` 有 1..5）；其余模型传了 → 400；超出该模型可选画质 → 400（列出可选）。价格随档位 × 画质变化（如 G2.6 Fast 1K：low=2 / medium=4 / high=13 / xhigh=16 / max=22） |

未知字段忽略（不转发）。`mask` 三档处理里本渠道落在第三档：**拒绝**（明确 400，不假装支持）。

**背景三档（`background` → `backgroundType`，2026-12-22 实测，同 prompt「柴犬贴纸」1:1·1K）**：

| 取值 | `backgroundType` | 产物 | 实测 |
|---|---|---|---|
| `transparent`（透明背景） | 3 | **PNG RGBA**（URL 后缀 `.png`，alpha=0 约占 60%） | 15.0s / 1 分 / 1024×1024 |
| `opaque`（保留背景） | 2 | **JPEG RGB**（纯色不透明背景） | 13.4s / 1 分 / 1024×1024 |
| `auto`（自动） | 1 | 模型自定：普通 prompt → JPEG；贴纸类 prompt → 透明 PNG | 15.2s / 1 分 / 1024×1024（透明） |

> 透明背景曾出现上游不稳定样本（3:4·1K·`transparent` + `b64_json` → 上游 `TIMEOUT` 约 300s、扣 1 分不退，见 §6）。1:1 常规路径已多次成功；
> 需要透明底时建议 `size=1:1`、`response_format=url`（直接拿 `.png` 直链），并把 `transparent` 的 TIMEOUT 当已知风险。

**参考图（`image`）链路**（v0.5.4，2026-12-22 实测）：

- 站点 NB3 的 `gen-image` 不接收图片字节，只认画布上的 `refNodeIds`。服务端对每张参考图依次做：
  `POST /guodong-api/resource/oss/upload`（multipart 字段 `file`）→ `POST /seko-api/seko-canvas/v1/canvas-node`（`fileSource=USER_UPLOAD`、`nodeType=IMAGE`，节点 `genType=IMAGE_UPLOAD`，不扣积分）→ 把返回的 `nodeId` 填进 `refNodeIds`。
- 与文生图**同价**：实测 1K·16:9 单图参考、双图参考均扣 1 分（`generations[].deductPoints=1`）。
- 请求体上限 24 MiB（`data URL` 内联时受此限制；nginx 侧 `client_max_body_size 32m`）。
- 外链 URL 走 SSRF 守卫（DNS 解析后只允许公网 IP 直连）；非 200、非图片、超 7 MiB 均 400。
- 每次请求会在账号画布上留下「参考图节点 + 生成节点」（`IMAGE_UPLOAD` 节点不扣积分，画布会累积，属预期）。

响应字段：

| 字段 | 含义 |
|---|---|
| `created` | 完成时刻（unix 秒） |
| `data[]` | `{"url": 直链}` 或 `{"b64_json": ...}`（互斥） |
| `model` | 客户端请求名回显（不泄上游 code） |
| `usage.generated_images` | 实际张数 |
| `usage.points` | 上游实际扣的积分（`generations[].deductPoints` 求和）。促销已结束（2026-12-22 23:59:59），现价：NB3 原价 1K=4 / 2K=5 / 4K=10；其余模型见 [`docs/upstream/seko-image-models.md`](docs/upstream/seko-image-models.md) |
| `size` | **产物真实像素**（解析文件头得到，如 `1344x756`） |
| `size_requested` | 客户端原话（没传则省略） |
| `size_applied` | `exact`（要求像素=实际像素）· `ratio_only`（按比例/档位吸附）· `native`（没指定，默认档） |

### 2.2 `size` 语法

`size` / `aspect_ratio` / `ratio` / `resolution` 最终会拼成 token 串，用 `|`、空格、`@`、`,` 分隔均可，**后面的覆盖前面的**：

| 写法 | 结果（比例 · 档位） | `size_applied` |
|---|---|---|
| 不传 | 1:1 · **模型默认档位**（NB3 = 1K，实测 1024×1024；`fal-gpt-image-2-medium-quality` / `sky-gpt-image-2.6-*` 等默认 2K） | `native` |
| `1K` / `2K` / `4K` | 1:1 · 对应档位（该模型不支持该档位 → 400） | `ratio_only` |
| `16:9` / `9:16` / `3:4` / `4:3` / `21:9` / `1:1` | 对应比例 · 模型默认档位（无 `21:9` 的模型：`auto` / `z-image` / `sensetime` / `seko_idx` → 400） | `ratio_only` |
| `2K\|16:9`、`16:9 4K` | 组合 | `ratio_only` |
| `1024x1024` / `1024*1024` / `1024×1024` | 按最近比例 + 面积吸附档位（≤2.4MP→1K，≤12MP→2K，否则 4K） | `ratio_only`（像素恰等于实际时 `exact`） |
| `3K` / `bogus` | 400 `InvalidParameter`（NB3 没有 3K） | — |

实测像素锚点（2026-12-22，多形态实测）：1K·16:9 = **1344×756**，1K·1:1 = **1024×1024**，1K·9:16 = **756×1344**，1K·21:9 = **1493×640**，2K·16:9 = **2720×1530**，4K·16:9 = **5440×3060**。`1600x900` 这类像素写法按最近比例 + 面积吸附（→ 16:9·1K，实际 1344×756，`size_applied=ratio_only`）。

### 2.3 `GET /v1/models`

`{"object":"list","data":[{"id":"seko-nb3","object":"model",...}, …32 个图片模型…, {"id":"seko-video-2.0","object":"model",...}]}`

顺序：`seko-nb3` 在最前，其后按站点 `sort` 字段排列的 31 个图片模型（`seko-auto`、`q2-pro-square-grid`、`fal-gpt-image-2-medium-quality-square-grid`、`volc_seedream_v50_pro-square-grid`、`fal-gpt-image-2-medium-quality`、`sensenova-u1.6-lite`、`kling-image-4-0`、`volc_seedream_v55`、`sky-gpt-image-2.6-flare`、`sky-gpt-image-2.6-sunburst`、`MiniMax-H3-image`、`MiniMax-H3-image-highspeed`、`sky-gpt-image-2.5-flare`、`sky-gpt-image-2.5-sunburst`、`sensenova-u1-pro`、`sky-nano-banana-2.1`、`qwen-image-3.0-pro`、`qwen-image-3.0`、`ali-youchuan-v82`、`ali-youchuan-v81`、`ali-youchuan-v7`、`ali-youchuan-niji7`、`q3-fast`、`q2-pro`、`volc_seedream_v50_pro`、`wan2.7-image-pro`、`wan2.7-image`、`z-image`、`sensetime`、`q2-fast`、`seko_idx`），最后是视频模型 `seko-video-2.0`。

各模型的能力/价格（档位、比例、张数、参考图上限、背景、画质、积分）在面板「模型与档位」或 `/v1/stats` → `models.image` 里看（`panelImageModel`：`resolutions / default_resolution / backgrounds / qualities / default_quality / prices`），逐模型说明见 [`docs/upstream/seko-image-models.md`](docs/upstream/seko-image-models.md)。

### 2.4 `GET /healthz`

不碰上游的存活检查：`{"status":"ok","version":"v0.2.0","models":["seko-nb3","seko-video-2.0"],"accounts":[{"name":"main","canvas_configured":false}]}`

### 2.5 错误信封（方舟形状，只有两个键）

```json
{"error": {"code": "InvalidParameter", "message": "n=3 is not supported by seko-nb3 (allowed: 1, 2, 4)"}}
```

| HTTP | code | 触发 |
|---|---|---|
| 400 | `InvalidParameter` | 参数不合法 / 不支持的能力 |
| 401 | `AuthenticationError` | API Key 错 |
| 404 | `NotFound` | `model` / 视频任务 `id` 不存在 |
| 409 | `InvalidParameter` | `/v1/videos/{id}/content` 任务还没完成（`status=queued|in_progress|failed`） |
| 429 | `AccountRateLimitExceeded` | 上游积分不足 / 上游限流 / 按 API Key 令牌桶超限 / 等待账号槽位的请求超过 `max_waiting_requests`（均带 `Retry-After`） |
| 502 | `InternalServiceError` | 上游账号失效 / 权限不足 / 上游错误 / 空结果 / 上游 `TIMEOUT`（生成失败） |
| 504 | `RequestTimeout` | 轮询超时（`generation_timeout_s`，默认 120s；本机 config 420s） |

**不回显上游**：错误 `message` 全由本服务拼写，不带上游域名、路径、原始报文、request_id。

### 2.6 视频接口（`/v1/videos`）

**`POST /v1/videos`**（JSON，同步返回任务 id，不等待出片）

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `model` | string | `seko-video-2.0` | 主名 `seko-video-2.0`；别名 `seko-video` / `seko-video-2` / `SekoVideo 2.0` / `Seko-2-0-r2v` |
| `prompt` | string | — | 必填；3 ~ 7000 字 |
| `seconds` | int | `5` | 4 ~ 15 的整数（别名 `duration`） |
| `resolution` | string | `720p` | `480p` / `720p`（FREE 可用）· `1080p` / `2k`（需付费会员 → 400） |
| `size` | string | `16:9` | 比例：`16:9` `9:16` `1:1` `4:3` `3:4` `21:9`，或 `WxH` 就近吸附（别名 `aspect_ratio`） |
| `image` / `input_reference` / `first_frame_image` / `last_frame_image` | any | — | 不支持（参考图 / 首尾帧，未逆向）→ 400 |

响应（创建）：`{"id":"<上游nodeId>","object":"video","status":"queued","progress":0,"created_at":…,"model":…,"prompt":…,"seconds":5,"resolution":"480p","size":"16:9"}`

**`GET /v1/videos/{id}`**：每次实查上游节点 `detail`。

| 字段 | 含义 |
|---|---|
| `status` | `queued`（刚提交）· `in_progress` · `completed` · `failed` |
| `progress` | 0 / 50（收尾）/ 100 |
| `video_url` | 成片 mp4 直链（`completed` 时） |
| `audio_url` | 单独音轨 mp3（`completed` 时；mp4 内本身也带 aac 音轨） |
| `duration` | 实际时长（秒，如 5.167） |
| `completed_at` | 首次观察到完成的时刻（unix 秒） |
| `error` | `failed` 时：`{"code":"InternalServiceError","message":"upstream generation failed (status=TIMEOUT)"}` |

**`GET /v1/videos/{id}/content`**：`completed` 时返回 `video/mp4` 字节流（上限 256MB）；未完成 → 409。

视频计费（SekoVideo 2.0 · 全能参考，`settings.resolutionVideoModels` 实测）：

| resolution | 每秒积分 | 5s | 说明 |
|---|---|---|---|
| `480p` | 1 | 5 分 | 实测产出 **864×480** · 24fps · h264+aac · 5.167s · 46s 出片 |
| `720p` | 2 | 10 分 | 实测产出 **1344×768** · 24fps · h264+aac · 5.167s（UI 下单约 1–3 分钟） |
| `1080p` / `2k` | 3 / 4 | 15 / 20 分 | 需 BASIC 会员，本服务 400 |

任务表为**内存态**（`id` 即上游节点 id）：进程重启后 `GET /v1/videos/{id}` 会 404（上游记录仍在，可重新提交或按 nodeId 手动查）。

### 2.7 方舟协议面（`/api/v3/contents/generations/tasks`，v0.3）

逐字对齐火山方舟 Seedance 视频生成协议（`video-adapter` canonical 契约）。完整映射/降级/错误表见 [`docs/ark-protocol.md`](docs/ark-protocol.md)。

| 方法 | 路径 | 响应 |
|---|---|---|
| `POST` | `/api/v3/contents/generations/tasks` | `200 {"id":"cgt-YYYYMMDDHHMMSS-xxxxx"}`（**只有 id**，没有 status / content） |
| `GET` | `/api/v3/contents/generations/tasks/{id}` | canonical 任务对象（见下） |
| `GET` | `/api/v3/contents/generations/tasks` | `{items:[…],total}`；`filter.status` / `filter.model` / `filter.service_tier` / `filter.task_ids`（重复）/ `page_num` / `page_size` |
| `DELETE` | `/api/v3/contents/generations/tasks/{id}` | 终态记录 → `200 {}`；`running` → `400`（上游无取消端点，不假装取消） |

**请求**（`content[]` 多模态序列；本渠道只打通纯文本）：

| 字段 | 取值 | 说明 |
|---|---|---|
| `model` | `seko-video-2.0`（别名 `seko-video` / `SekoVideo 2.0` / `Seko-2-0-r2v`） | 响应回显客户端原名 |
| `content` | `[{"type":"text","text":"..."}]`；多个 text 换行拼接；空 text / null 归一化删掉 | 任何 `image_url` / `video_url` / `audio_url` / `draft_task` → **400** `InvalidParameter.UnsupportedParameter`（不静默降级） |
| `resolution` | `480p` / `720p`（默认 `720p`） | `1080p` / `2k` / `4k` → 400（需付费会员） |
| `ratio` | `16:9`(默认) `9:16` `4:3` `3:4` `21:9` `1:1` | `adaptive` → 400 |
| `duration` | 4–15 整数秒（默认 5）；`-1` 不支持 | `frames` → 400 |
| `generate_audio` | 恒为 `true`（成片固定带 aac 音轨） | 传 `false` → 400 |
| 其它 | `watermark=true` / `camera_fixed=true` / `seed≠-1` / `service_tier=flex` / `output_format=mov` / `draft=true` / `return_last_frame=true` / `tools` / `priority≠0` / `omni_reference_task_type≠auto` → **400 UnsupportedParameter** | `watermark=false`、`seed=-1`、`generate_audio=true` 等默认值放行 |
| `execution_expires_after` | `[3600,259200]`，默认 172800 | 本地看门狗：超时 → `expired` |
| `safety_identifier` | ≤64 字符 | 原样回显 |
| `callback_url` | http(s) 绝对 URL | 状态迁移时推送（同查询响应体）；5s 超时、最多 3 次；出站过 SSRF 守卫（只允许公网地址） |
| 弱校验后缀 | 提示词尾部 `--rs/--rt/--dur/--seed/--cf/--wm`（及全称） | 解析并剥离后走同一套校验；body 字段优先，冲突记 warning；非法值 400 |

**任务对象**（`GET` / 回调同一份）：六态 `queued`·`running`·`succeeded`·`failed`·`expired`·`cancelled`
（本渠道只产生 `running` → `succeeded` / `failed` / `expired`；上游无取消端点）。

```json
{"id":"cgt-…","model":"seko-video-2.0","status":"succeeded",
 "content":{"video_url":"https://seko.1task.cn/files/cgt-…/<sig>/video.mp4"},
 "usage":{"points":10,"completion_tokens":120960,"total_tokens":120960,"estimated":true},
 "created_at":1797881188,"updated_at":1797881234,
 "resolution":"720p","ratio":"16:9","duration":5,"framespersecond":24,
 "service_tier":"default","execution_expires_after":172800,
 "generate_audio":true,"draft":false,"priority":0,"output_format":"mp4"}
```

- 非终态**没有** `content` / `error` / `duration` 等键（键缺失，不是 `null`）；`error{code,message}` 仅 `failed` / `expired`；`succeeded` 没有 `error` 键。
- `duration` 是实际时长 `floor(秒)`（5.167 → 5），JSON 整数。**不编造** `seed` / `frames` / `completion_tokens`。
- **`usage`（v0.4 + v0.5）**：`points` = 上游 `generations[].deductPoints` 的**实测观测**（成功/失败都给——上游对 `TIMEOUT` 也照扣）；`completion_tokens` = `total_tokens` = 按**方舟官方估算公式** `宽×高×24×duration/1024` 用**实测像素**（转存 mp4 解析 tkhd：480p=864×480、720p=1344×768）算的 **token 估算值**，带 `"estimated": true`。两者都没观测到则整块不出现，**绝不拿预估顶替**：
  `{"points": 10, "completion_tokens": 120960, "total_tokens": 120960, "estimated": true}`（720p·5s 实测值）。没转存/解析不出宽高 → 只有 `points`；`usage.tool_usage` 不给。
- **产物转存（v0.4）**：`succeeded` 时把上游 mp4 抓回 `artifact_dir/<id>.mp4`（校验 HTTP 200 / 非空 / ≤ `artifact_max_mb` / ISO-BMFF 头），`content.video_url` 切换为 `{artifact_base_url}/files/{id}/{sig}/video.mp4`（签名即凭证，不收 API Key；支持 Range/ETag）。抓取失败**不改任务状态**，`video_url` 兜底上游直链，后续 GET / 协调器最多补抓 5 次；`artifact_dir: "-"` 关闭转存。`DELETE` 任务时文件一并删除。
- **token 估算（v0.5）**：方舟口径 `tokens ≈ (0+输出时长秒) × 宽 × 高 × 帧率 / 1024`，宽高取成片实测（mp4 tkhd），帧率 24，时长取回显 `duration`。参考值：480p·5s = **48,600**、720p·5s = **120,960**（每多 1 秒 +9,720 / +24,192）。积分与 token 无固定汇率（480p 1 分/秒、720p 2 分/秒），所以按像素公式估算而不是拿积分换算。
- **产物闸门**：上游报 `GENERATING_COMPLETED` 但没 `genFileUrl` → 继续 `running`，超 `artifact_wait_s`（默认 120s）判 `failed` + `ArtifactMissing`；反过来「非终态但已有 `genFileUrl`」→ 直接 `succeeded`；未知状态词 → 收敛 `running`。
- **错误信封** `{"error":{"code","message","type","param?"}}`：400 `InvalidParameter(.UnsupportedParameter)` / `MissingParameter`；401 `AuthenticationError`；404 `InvalidEndpointOrModel.NotFound`（模型）/ `InvalidEndpoint.NotFound`（任务或跨 API Key）；429 `QuotaExceeded`（积分不足，带 `Retry-After: 60`）/ `RateLimitExceeded.EndpointRPMExceeded`；502 `upstream_authentication_failed`（自造码，上游凭证失效）；500 `InternalServiceError`；504 `RequestTimeout`。
- **dry-run**：`X-Avm-Dry-Run: 1`（或 `X-Dry-Run: 1`）→ 回 `{dry_run:true,billed:false,canonical{…},upstream{method,path,payload},estimated_points,warnings[]}`，**不调上游、不落任务、不扣积分**。
- **持久化**：任务存文件 `task_store_path`（默认 `data/ark_tasks.json`，0600，原子写）；重启后终态任务直接可查、非终态继续回查上游。任务绑定创建它的 API Key 指纹（HMAC），换 key 查 → 404 且不发上游请求。
- **后台协调器**：`ark_worker_interval_s > 0` 时启用（周期性过期判定 + 带 `callback_url` 任务的上游回查与推送）。

### 2.8 每日登录积分自动领取（v0.5.9）

Seko 网页端每天登录赠送 **10 积分**（免费会员 `dailyGiftPoints=10`），**当日 23:59:59（北京时间）清零**，且**必须调领取接口才发**（只读余额不触发）。上游接口见 [`docs/upstream/seko-daily-login.md`](docs/upstream/seko-daily-login.md)：

```
POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete   {"taskType":"login"}
  → {"code":200,"msg":"领取成功"}                    本次领取成功
  → {"code":1008000001,"msg":"任务已完成，无法重复领取"}  今天已领（幂等）
GET  /guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login → data:true/false
```

本服务内置后台调度（`daily.go`，`daily_login_auto` 默认开启）：

- **时机**：启动立即扫一遍（重启/首次部署当天补领），之后每 **30s** 扫一次；北京时间（固定 UTC+8，不依赖容器时区/tzdata）自然日已确认领取的账号直接跳过（零上游请求），所以 **0 点后最迟 ~30s** 完成当日全部账号领取。
- **幂等**：只调 `complete`（与前端一致）；`200` 记「本次领取」，`1008000001` 记「此前已领」，两者都算今天已领。
- **失败退避**：其他错误（网络/上游业务码）按 `1m → 2m → 4m …` 封顶 30m 重试，成功后清空错误；重启后状态为空，首次扫描用一次 `complete` 幂等恢复。
- **领取成功后**：立即 `GET /points/view/current?forceRefresh=true` 回查余额，刷新面板积分缓存。
- **面板**：账号池每行显示「每日签到 今日已领 / 待领取 / 领取失败」；`POST /admin/accounts/claim-daily`（全部）与 `POST /admin/accounts/{name}/claim-daily`（单个）可手动触发（已领跳过、失败不等退避）。`/v1/stats` 的账号对象带 `daily_login_today / daily_login_date / daily_login_at / daily_login_result / daily_login_error`。
- **关闭**：`"daily_login_auto": false` 或 `SEKO2API_DAILY_LOGIN_AUTO=0`。

### 2.9 模型重定向（v0.5.10）

对齐 miora2api `model_redirect`：请求里的 `model` 先按有序规则表改写，再走原有模型解析 / 别名匹配。

- 规则 `[{from, to}]`，**有序、首条命中**；`from` 精确或通配（`*` 匹配任意长度，`*` 兜底放最后）；`to` 必须是具体模型名（`seko-nb3` / `seko-video-2.0` 或其别名），不能含 `*`。
- 归一化：去空白、丢弃空值 / `to` 含 `*` / `from==to`（大小写不敏感）的无操作规则；同 `from` 先到先得；上限 500 条。
- 生效面：`POST /v1/images/generations`、`POST /v1/videos`、`POST /api/v3/contents/generations/tasks`（方舟面在 `parseArkCreate` 之前改写请求体 `model`，方舟错误仍为原生信封）。
- 存放：`data/panel_state.json` 的 `model_redirect`；**每次请求现读，修改即时生效**（无需重启）。
- 管理：面板「模型与档位 → 模型重定向」卡片，或 `GET / PUT /admin/model-redirect`（PUT 整表替换，校验不过 400 且不生效）。

```json
{"redirect":[{"from":"my-banana","to":"seko-nb3"},{"from":"my-video-*","to":"seko-video-2.0"},{"from":"*","to":"seko-nb3"}]}
```

---

## 3. 配置

`config.json`（0600，不进版本库）：

```json
{
  "listen": "127.0.0.1:8790",
  "api_keys": ["sk-seko"],
  "default_model": "seko-nb3",
  "accounts": [
    {"name": "main", "token": "<Bearer>", "user_id": "<x-user-id>", "clientid": "<clientid>", "canvas_id": ""}
  ],
  "poll_interval_ms": 1500,
  "generation_timeout_s": 420,
  "max_concurrent_per_account": 4,
  "task_store_path": "data/ark_tasks.json",
  "ark_worker_interval_s": 15,
  "artifact_wait_s": 120,
  "artifact_dir": "data/artifacts",
  "artifact_base_url": "",
  "artifact_fetch_timeout_s": 120,
  "artifact_max_mb": 512,
  "task_retention_days": 7,
  "task_max_count": 2000,
  "panel_auth": "seko:<password>",
  "api_key_rate_limit_rpm": 600,
  "max_waiting_requests": 32,
  "daily_login_auto": true
}
```

| 字段 | 说明 |
|---|---|
| `api_keys` | 客户端 Bearer 列表。约定：`sk-` + 二级域名，本服务用 `sk-seko` |
| `accounts[].canvas_id` | 留空 → 启动后首次用到时 `GET /v1/canvas` 取第一条画布并缓存。**不会新建画布** |
| `max_concurrent_per_account` | 每账号同时在跑的请求数（信号量） |
| `task_store_path` | 方舟面任务库文件（默认 `data/ark_tasks.json`；0600；含随机 `secret` 用于 API Key 指纹） |
| `ark_worker_interval_s` | 后台协调器周期（秒）。`0` = 关闭（默认）；建议 15，用于回调推送与过期看门狗 |
| `artifact_wait_s` | 产物闸门等待（秒，默认 120）：上游报成功但无产物超过此值 → `failed` + `ArtifactMissing` |
| `artifact_dir` | 产物转存目录（默认 `data/artifacts`；`"-"` = 关闭转存，`video_url` 恒为上游直链） |
| `artifact_base_url` | 对外下载基址（如 `https://seko.1task.cn`）；空 = 按创建请求的 scheme+host（认 `X-Forwarded-Proto`） |
| `artifact_fetch_timeout_s` | 单个产物抓取超时（秒，默认 120） |
| `artifact_max_mb` | 单个产物大小上限（MB，默认 512） |
| `task_retention_days` | 任务/产物保留天数（默认 7；`<0` 关闭自动清理）。超期的**终态**任务（succeeded/failed/expired/cancelled）从任务库删除并删其产物；同一期限淘汰 `/v1/videos` 内存任务、清理早于保留期的孤儿 `.mp4` 与 >1h 的 `.ark-artifact-*.tmp`。非终态与 `created_at<=0` 的脏记录不参与 |
| `task_max_count` | 任务库条数上限（默认 2000；`<0` 关闭）。超出时从最旧的终态任务开始删（一次落盘） |
| `panel_auth` | 管理面板 Basic Auth `"user:pass"`；**空 = 不鉴权**（可选开关）。设置后 `/panel`、`/`、`/v1/stats`、`/admin/*` 全部要求 Basic Auth（401 + `WWW-Authenticate`，浏览器原生弹框）；API 面（Bearer API Key）、`/healthz`、`/files/...` 不受影响。线上 ai-prod 当前为空（公网直开，与 miora2api 面板一致）；需要收紧时设回 |
| `api_key_rate_limit_rpm` | 每把 API Key 每分钟请求数（令牌桶，默认 600；`<0` 关闭）。速率 rpm/60 每秒，突发 `min(60, max(10, rpm/10))`；`/v1/*` 与 `/api/v3/*` 共用同一桶、按 key 下标隔离；超限 429 + `Retry-After` |
| `max_waiting_requests` | 同时等待账号并发槽位的请求上限（默认 32；`<0` 不限）。槽位空闲不占名额；需要排队且已满 → 立即 429 + `Retry-After: 5`（`/v1/images/generations`、`/v1/videos`、`/api/v3/.../tasks` 三个创建入口一致） |
| `daily_login_auto` | 每日登录积分自动领取（默认 `true`）。后台每 30s 扫描：北京时间今天未确认领取的账号调一次上游 `points/tasks/complete`（`taskType=login`），成功/已领都记为今天已领，失败按 1m→30m 指数退避；领取成功后 `forceRefresh` 回查余额。`false` 关闭（面板「领今日积分」按钮仍可手动触发） |

环境变量覆盖（适合只把密钥放环境里）：`SEKO2API_LISTEN`、`SEKO2API_API_KEYS`（逗号分隔）、
`SEKO2API_TOKEN` + `SEKO2API_USER_ID` + `SEKO2API_CLIENTID`（+ 可选 `SEKO2API_CANVAS_ID`）、`SEKO2API_CONFIG`、
`SEKO2API_TASK_STORE_PATH`、`SEKO2API_ARK_WORKER_INTERVAL_S`、`SEKO2API_ARTIFACT_DIR`、`SEKO2API_ARTIFACT_BASE_URL`、
`SEKO2API_TASK_RETENTION_DAYS`、`SEKO2API_TASK_MAX_COUNT`、`SEKO2API_PANEL_AUTH`、`SEKO2API_API_KEY_RATE_LIMIT_RPM`、`SEKO2API_MAX_WAITING_REQUESTS`、
`SEKO2API_DAILY_LOGIN_AUTO`（`1`/`0`，默认 `1`）。

多账号：`accounts[]` 里加多项即可，按轮询选号（每账号独立并发闸；被面板禁用的账号跳过）。
面板运行期产生的可写状态（面板添加的账号、禁用名单、模型重定向规则）落在 `data/panel_state.json`（与 `task_store_path` 同目录，0600，原子写），不修改本文件（容器内 `conf/` 是只读挂载）。

---

## 4. 凭据怎么取（登录后，浏览器已登录 Seko）

DevTools Console（`seko.sensetime.com` 页面上）：

```js
localStorage.getItem('$_Seko_AI_Token')     // → token
localStorage.getItem('$_Seko_AI_User_Id')   // → user_id
// clientid：看任意一条 /seko-api 请求的请求头 clientid（Network 面板），或 localStorage 里搜 clientid
```

- token 无 `exp`，登出/改密/被吊销才失效 → 服务返回 502「credentials no longer valid」时换新 token。
- token 等同登录态，**不要**提交进版本库（`.gitignore` 已含 `config.json`）。

---

## 5. 测试

```bash
go test ./...     # ~4s：图片 size/别名/积分表/多图终态 + 真实加密响应解密向量 + 视频模型与解析
                  #      + 方舟协议面（校验 50+ 用例 / 后缀剥离 / 状态归一 / 白名单 / 假上游全链路 / 持久化 / 回调 / SSRF）
                  #      + 产物转存（签名 URL / 落盘校验 / Range / 失败重试上限 / 删除清理）+ usage.points
                  #      + 管理面板（/panel 路由与重定向 / 响应脱敏 / 统计聚合 / 请求日志中间件 / 余额刷新节流）
                  #      + 参考图（image 字段解析 / 单图与多图参考全链路 / 外链 SSRF 守卫 / 上游失败映射 / 请求体超限）
```

方舟协议面测试**全部零计费**（假 Seko 上游 + 合成时间，见 `docs/ark-protocol.md` §7）；响应样本已过 `video-adapter` 的 JSON Schema。

- `TestDecryptRealResponse` 用的是 2026-12-22 抓到的真实 `encrypt-key` + 密文（gen-check 响应），
  是 wasm 胶水层最硬的回归；站点换 wasm 版本时它先红。
- `TestDetailTerminalMultiImage` 钉住多图轮询语义：节点级 `GENERATING_COMPLETED` 但 `generations` 仍有未完成项时**不得**提前返回。
- 端到端（真扣积分，2026-12-22）实测汇总见工作区 `seko-tests/results.jsonl`：
  - 图片：9:16·1K 25.9s / 756×1344；21:9·1K 16.5s / 1493×640；2K·16:9 22.8s / 2720×1530（2 分）；
    4K·16:9 36.9s / 5440×3060（4 分）；`1600x900` → 1344×756；n=2 16.6s / 2 张 / 2 分；n=4 43.9s / 4 张 / 4 分；
    默认 + `b64_json` 1024×1024。
  - 视频：UI 下单 720P·5s（10 分）产 1344×768 mp4+mp3；`/v1/videos` 480P·5s（5 分）46s 完成、`/content` 下载 860KB mp4。
  - 失败样本：3:4·1K·`background=transparent`（+b64）被上游判 `TIMEOUT`（约 300s，扣 1 分不退）。

---

## 6. 已知边界 / 下一阶段

| 项 | 现状 |
|---|---|
| 视频（SekoVideo 2.0 · 全能参考 · 文生视频） | ✅ `POST /v1/videos` 等三个端点，480p/720p，4–15s（v0.2） |
| 视频 · 首帧 / 首尾帧 / 视频编辑 / 视频延长 | ❌ 未实现：`gen-video` 请求体仅静态还原（见 `docs/upstream/seko-video-api.md` §5），需先打通「图片→画布节点」 |
| 视频 · 参考图（图生视频 / 多参） | ❌ 未取证：`referenceNodes[]` 需要先上传素材并拿到 `nodeId`；现在显式 400 |
| 视频 · 1080p / 2k | ❌ 需付费会员（`minMembershipLevel=BASIC`），当前账号 FREE，接口 400 |
| 图生图 / 多图生图（`image`） | ✅ v0.5.4：上传 OSS → 建画布节点 → `refNodeIds`；张数上限按模型 `maxReferenceCount`（NB3 14 张，`qwen-image-3.0` 3 张，`MiniMax-H3-*` 16 张…），JPEG / PNG / WebP，单张 ≤ 7 MiB，支持 data URL / http(s) URL / 裸 base64 |
| 图片模型全表（32 个） | ✅ v0.5.13：`image_models.go` 收录 `stories/settings.imageModels` 全部 32 个（含 `auto` → `seko-auto`）；按模型校验档位 / 比例 / 张数 / Prompt 长度 / 参考图 / 背景 / 画质，能力缺失 → 显式 400 |
| 画质档（`quality`） | ✅ v0.5.13：`imageQuality` 1..5（low/medium/high/xhigh/max），仅 5 个质量模型支持（G2 三档；G2.5/G2.6 flare/sunburst 五档）；定价按 档位×画质；其余模型传 `quality` → 400 |
| `mask`（蒙版重绘） | ❌ NB3 `gen-image` 没有 mask 参数（重绘是另一个 edit-tool 模型）；显式 400 |
| `background=transparent`（透明背景） | ✅/⚠️ 出 PNG RGBA（带 alpha）；实测 1:1·1K 成功（15s / 1 分 / 1024×1024）；曾有一次 3:4·1K + `b64_json` 被上游判 `TIMEOUT`（扣 1 分不退）。`opaque` 出 JPEG RGB（保留不透明背景）。详细对照见 §2.1「背景三档」 |
| 视频任务表（`/v1/videos`） | ⚠️ 内存态（重启丢列表）；`id` 即上游 `nodeId`，记录本身在上游保留 |
| 方舟协议面（`/api/v3/…`） | ✅ 创建/查询/列表/DELETE/回调/dry-run；任务持久化（文件）、凭证绑定、六态归一、错误信封 |
| 方舟面 · 参考素材（image/video/audio/draft_task） | ❌ 400 UnsupportedParameter（`referenceNodes` 需画布素材节点，未打通） |
| 方舟面 · 产物转存 | ✅ v0.4：成功即抓回本地，`video_url` 为自带签名 URL（`/files/{id}/{sig}/video.mp4`）；失败兜底上游直链、最多重试 5 次 |
| 方舟面 · `usage` | ✅ v0.4 `points`（上游实扣）＋ v0.5 `completion_tokens`/`total_tokens`（方舟公式估算，`estimated:true`）；❌ 不做积分↔token 汇率换算 |
| 方舟面 · 产物文件清理 | ✅ v0.5.7：保留期到期随任务清理；孤儿 `.mp4` 与残留临时文件由清扫兜底；`DELETE` 任务立即删文件 |
| 方舟面 · 记录清理 | ✅ v0.5.7：`task_retention_days`（默认 7）/ `task_max_count`（默认 2000）后台清扫（启动一次 + 每 10 分钟）；只删终态任务，不删仍需查询的进行中任务 |
| 限流 / 排队上限 | ✅ v0.5.7：按 API Key 令牌桶（默认 600 次/分钟）+ 等待账号槽位上限（默认 32）→ 429 + `Retry-After`；nginx 另有按 IP 的 600r/m |
| 面板鉴权 | ✅ v0.5.7 能力保留：`panel_auth`（Basic Auth）可保护 `/panel`、`/`、`/v1/stats`、`/admin/*`；**线上当前关闭（公网开放，对齐 miora2api 面板，2026-12-23）**，设回即启用 |
| 多账号 / 积分轮换 / 管理面板 | 多账号轮询已支持；管理面板 `https://seko.1task.cn/panel`（v0.5.3，凭据脱敏，8 个视图；v0.5.7 起线上走 Basic Auth 登录；v0.5.10 对齐 miora2api：搜索/筛选/排序、对账、添加/禁用/启用/删除账号、模型重定向、余额流水、积分流水） |
| 模型重定向 | ✅ v0.5.10：`from → to` 有序规则（`*` 通配），落 `data/panel_state.json`，三个协议面热生效（见 §2.9） |
| 积分流水 | ✅ v0.5.10：上游官方积分明细 `GET /points/view/logs`（面板「用量与成本」按账号查看）+ 本地余额流水（每次观测到余额变化留痕，内存环 300 条） |
| 每日登录积分 | ✅ v0.5.9：每天北京时间 0 点后自动领（`daily.go`；启动即扫 + 每 30s；失败 1m→30m 退避；面板显示状态并可手动领取）；积分自动对账（余额与消耗流水核对）仍未做 |
| 促销到期 | `promoEndAt = 2026-12-22 23:59:59 (+08)`，过期后 `PointsFor` 自动回原价（1K=4/2K=5/4K=10），`usage.points` 以上游 `deductPoints` 为准 |
| 部署 | 已上线 `ai-prod`（`154.40.45.22`，容器回环 `127.0.0.1:39087`）：**https://seko.1task.cn** · 面板 **https://seko.1task.cn/panel**（宝塔 nginx + Let's Encrypt，部署声明见 `deploy/ai-prod/`） |

---

## 7. 文件

```
main.go        入口：-config、wasm 自检、HTTP 服务
config.go      配置 + 环境变量
crypto.go      wazero 跑官方 wasm：wasm-bindgen wbg 宿主胶水（对象堆/Uint8Array/getRandomValues/location）
seko.go        上游客户端：加密请求/解密响应、积分、画布列表、gen-image、multi-ref-video、节点 detail
models.go      模型注册表类型（ModelDef）+ size / quality / background 语义纯函数（比例/档位/像素吸附、n、积分表）
image_models.go 图片模型全表（32 个，来自站点 stories/settings imageModels：能力 + 价格 + 别名）
image_models_test.go 图片模型全表零计费测试（注册表完整性 / 模型默认档位 / n / quality / 价格 / HTTP 校验）
video.go       视频模型注册表 + /v1/videos 三个 handler + 任务表（内存态）
ark_protocol.go  方舟协议纯转换层：请求校验 / 弱校验后缀剥离 / 上游映射 / 六态归一 / 白名单渲染
ark_store.go     方舟任务文件库（原子写、跨实例可读）+ API Key 指纹（HMAC）
ark_api.go       方舟面 HTTP handler + dry-run + 回调推送（SSRF 守卫）+ 后台协调器
artifact.go      产物转存：抓上游 mp4、校验、原子落盘、签名 capability URL 下载端点
panel.go       管理面板后端：/panel 页面 + /v1/stats、/admin/* 数据端点 + 请求日志中间件 + 积分缓存 + 余额流水
panel.html     管理面板前端（单文件，go:embed；零外部依赖）
accounts.go    账号注册表：config 账号 + 面板账号 + 禁用名单（写时复制、可并发读写），轮询选号跳过禁用
panel_state.go 面板可写状态 data/panel_state.json（面板账号 / 禁用名单 / 模型重定向；0600 原子写）+ 模型重定向归一化/匹配
panel_accounts.go 账号运维 / 对账 / 积分流水 / 模型重定向的 /admin/* handler（添加/删除/禁用/启用/对账/流水/重定向）
panel_accounts_test.go 上述能力的零计费测试（注册表 / 重定向 / 增删启停 / 对账 / 流水 / 持久化 / 鉴权）
daily.go       每日登录积分自动领取：北京时间自然日状态机 + 后台扫描/退避 + /admin/accounts/*/claim-daily
daily_test.go  每日登录积分零计费测试（领取/幂等/退避/跨零点/循环/管理端点/鉴权/配置开关）
panel_test.go  面板零计费测试（路由 / 脱敏 / 聚合 / 日志中间件 / 刷新节流）
ref.go         参考图（图生图 / 多图生图）：image 字段解析、外链下载（SSRF 守卫）、上传 OSS + 建画布节点
ref_test.go    参考图零计费测试（解析 / 单图多图全链路 / 坏输入 / 上游失败 / 超限）
ratelimit.go   按 API Key 的令牌桶限流（P1）
retention.go   保留期清理：终态任务/产物/孤儿文件/内存视频任务（P1，启动+每 10 分钟）
p1_test.go     P1 加固测试（保留期 / 面板 Basic Auth / 限流 / 等待上限 / HTTP 超时）
api.go         HTTP handler：/v1/images/generations、/v1/models、/healthz、错误映射、图片尺寸探测
errors.go      方舟错误信封
assets/seko_wasm_20260909123627_bg.wasm   站点 wasm（sha256 3392ea1d…76cfb，137,513 B）
docs/upstream/seko-nb3-api.md             图片接口逆向记录（NB3 链路）
docs/upstream/seko-image-models.md        图片模型全表逆向记录（32 个模型 / 画质档 / 价格表 / 促销）
docs/upstream/seko-video-api.md           视频接口逆向记录
docs/upstream/seko-daily-login.md         每日登录积分接口逆向记录（taskType=login）
docs/ark-protocol.md                      方舟协议面：映射 / 降级矩阵 / 状态机 / 错误表 / 未做清单
```

---

## 8. 发版（GitHub Release 自动化）

`.github/workflows/release.yml` 负责测试、多平台二进制、ghcr 镜像与 GitHub Release。

| 触发 | 行为 |
|---|---|
| push `main` | 自动 patch 自增（`vX.Y.Z` → `vX.Y.(Z+1)`）：先把新版本写回 `api.go` 的 `serviceVersion` 并提交 `chore(release)` → `go vet`/`go test` → 构建 5 平台二进制 → 构建镜像并本地冒烟 → 推 ghcr → 打 annotated tag → 建 Release |
| 人工 push tag `vX.Y.Z` | 不递增：按该 tag 发布；若源码 `serviceVersion` 还没同步到该版本，workflow 会补一次 `chore(release)` 提交并把 tag 前移到该提交 |
| Actions → Release → Run workflow | `tag` 填已存在的 tag = 补发/重跑该版本（幂等，已存在 Release 只补传附件）；留空 = 按 `main` 最新提交走自动 patch 自增 |

- commit message 含 `[skip release]` 的 push 只跑 resolve + 测试，不发版。
- Release 附件：`dist/` 里 5 平台二进制（`seko2api_<版本>_<os>_<arch>.tar.gz` / `.zip`）+ `SHA256SUMS`。
- 容器镜像：`ghcr.io/rsfree/seko2api:<版本>`、`:sha-<7位>`（git tag 带 `v` 前缀，镜像 tag 不带）；当前最大版本才另推 `:latest`，补发旧 tag 不会把 `latest` 倒回去。
- 冒烟在推镜像之前：起容器 → `/healthz` 版本 == 发布版本 → 无 key `401` → 带 key `/v1/models` 200 且模型齐全 → 伪造签名的 `/files/...` 404。
- 版本号只存 git tag；源码里的 `serviceVersion` 由 bump 提交写回（`GITHUB_TOKEN` 推送的提交不会触发新 workflow）。

---

## 9. 管理面板（/panel）

**https://seko.1task.cn/panel**（本地：`http://127.0.0.1:8790/panel`；`/` 与 `/panel/` 307 到 `/panel`）。
参照 miora2api 控制台的结构与视觉：左侧 8 个视图，冷石墨深色 / 可切浅色，30s 轮询（页面不可见时跳过）。
v0.5.10 起对齐 miora2api 面板的账号运维 / 积分流水 / 模型重定向能力（见下表与端点）。

| 分组 | 视图 | 内容 |
|---|---|---|
| 运营 | 账号池 `#accounts` | 7 张统计卡（账号总数 / 可用 / 已禁用 / 可用积分 / 已用积分 / 今日签到 已领·启用中 / 并发）；告警条 pills（签到失败 / 余额查询失败 / 未配置画布 / 今日待领取 / 已禁用）；工具栏：搜索（名称·uid·昵称·画布·错误）+ 筛选 chips（全部/可用/今日已领/待领取/异常/已禁用）+ 排序（异常优先/积分高低/今日未领在前/账号名）；表格：账号（uid·JWT 昵称·token 长度·cid 掩码、面板账号带「面板」标签）、状态、积分余额+同步标签+每日签到、画布、并发、行内操作（查余额 / 领积分 / 禁用·启用 / 删除仅面板账号）；表头「对账」（= 领今日积分 + 刷新全部余额）、「刷新余额」；顶栏「添加账号」弹窗（手动导入，先向上游探活） |
| 运营 | 生成调试 `#generate` | 浏览器**直接带 API Key** 调 `/v1/images/generations`（同步；模型下拉 = 32 个图片模型；档位/张数/画质/背景按所选模型动态给出可选值与分价；可选参考图：文件多选 → data URL 或粘贴 URL，走图生图 / 多图生图）或 `/v1/videos`（异步：提交 → 查询 → 下载），展示请求与响应；密钥只存本浏览器（可选 localStorage），不经过面板接口 |
| 运营 | 任务与产物 `#tasks` | 方舟协议面（持久化）+ `/v1/videos`（内存）最近 100 条任务、积分（实扣/预估）、详情弹窗；转存视频与本次进程内生图产物画廊 |
| 观测 | 总览 `#overview` | 积分合计、任务状态、按模型用量、系统状态（版本、运行时长、配置摘要、促销窗口） |
| 观测 | 用量与成本 `#usage` | 实扣/预估积分、图片生成次数、估算 token；成本矩阵（来源 × 模型 × 档位）、同步生图记录、**余额流水**（每次观测到余额变化留痕：init/refresh/claim + 入账/消耗汇总）、**积分流水**（上游官方积分明细，按账号选择、按需查询，不进 30s 轮询）、计费口径说明 |
| 观测 | 错误与日志 `#errors` | 成功率、按业务码 / HTTP 状态 / 端点聚合、请求日志（最近 200 条展示，内存环 500 条，可过滤） |
| 配置 | 模型与档位 `#models` | **模型重定向**（from → to 规则表：添加 / 删除，即改即生效）、**图片模型（32 个）**：搜索 + 能力筛选 chips（标准生图 / 支持参考图 / 画质分档 / 背景可选 / 仅多张）+ 紧凑表格（档位·比例·张数·能力·现价），行内「详情」弹窗展示全部能力与价格矩阵（档位 × 画质）；`seko-video-2.0` 档位单价与会员要求、促销窗口 |
| 配置 | 运行配置 `#config` | 只读运行配置快照（`/admin/config`）、**环境变量**（`SEKO2API_*`，疑似凭据的值隐藏）、面板数据端点、接口端点速查、运行备忘 |

数据端点（只读，不要求 API Key；配置 `panel_auth` 后与 `/panel` 一样需要 Basic Auth 登录）：

| 端点 | 说明 |
|---|---|
| `GET /v1/stats` | 主数据源：accounts / tasks / artifacts / images / models / promo / usage |
| `GET /admin/config` | 运行配置快照：凭据只给数量（`api_keys_count`），不给值 |
| `GET /admin/logs?limit=200` | 请求日志：方法、路由模式（如 `GET /api/v3/contents/generations/tasks/{id}`）、状态、业务码、耗时、账号、备注 |
| `GET /admin/errors?days=7` | 错误聚合：按业务码 / HTTP 状态 / 端点（基于内存环留存） |
| `POST /admin/accounts/refresh` | 刷新全部账号积分余额（上游只读查询；服务端 3s 节流，60s 后台自动过期刷新） |
| `POST /admin/accounts/{name}/refresh` | 刷新单个账号余额 |
| `POST /admin/accounts/claim-daily` | 立即领取全部账号的今日登录积分（v0.5.9；已领跳过、失败不等退避；返回最新账号视图） |
| `POST /admin/accounts/{name}/claim-daily` | 立即领取单个账号的今日登录积分（返回该账号视图） |
| `POST /admin/accounts` | 添加账号（v0.5.10）：`{name?, token, user_id, clientid, canvas_id?}`；先向上游读一次余额探活（失败 400 不落盘），JWT `userId` 与 `user_id` 不一致拒绝，`canvas_id` 留空自动发现第一条画布；入池 + 落 `data/panel_state.json` |
| `DELETE /admin/accounts/{name}` | 删除面板添加的账号（config 账号返回 400「只能禁用」） |
| `POST /admin/accounts/{name}/disable` · `/enable` | 禁用 / 启用账号：禁用 = 不参与轮询选号、不自动领登录积分（全部禁用时三个创建入口 503 `no enabled account available`）；余额查询/面板展示仍可看 |
| `POST /admin/accounts/reconcile` | 对账：对启用账号「领今日积分 + 刷新全部余额」，返回 `summary{claimed, already, failed}` 与最新账号视图 |
| `GET /admin/points/history` | 余额流水：`{events, summary{gained, spent, events, changes}}`（新→旧；内存环 300 条，重启清空） |
| `GET /admin/points/logs?account=&limit=` | 积分流水：上游 `GET /points/view/logs`（默认第一账号、50 条，上限 100）；上游错误 502 不回显地址 |
| `GET /admin/model-redirect` | 模型重定向规则 `{redirect, targets}` |
| `PUT /admin/model-redirect` | 整表替换 `{redirect:[{from,to}]}`（归一化 + `to` 必须是已知模型，校验失败 400 不生效；即时生效） |

`models.image[]`（`/v1/stats`）在 v0.5.13 新增：`desc / standard / resolutions / default_resolution / backgrounds / qualities / default_quality`，`prices[]` 增加 `quality / quality_id`（质量模型为 档位 × 画质 多行）。`accounts[]` 视图（`/v1/stats`）在 v0.5.9 的每日签到字段之外新增：`source`（`config` | `panel`）、`disabled`、`usable`（启用且无余额/签到错误）；`/healthz` 账号项新增 `disabled`；`/admin/config` 新增 `daily_login_auto` 与 `env`（`SEKO2API_*` 环境变量，疑似凭据的值显示「已设置（隐藏）」）。

设计约束（对抗审查要点）：

- **不回传凭据原文**：账号 token 只给长度与 JWT `userName` 昵称；`user_id` / `clientid` 掩码；API Key 只给数量。
- **面板鉴权（v0.5.7，可选开关）**：设置 `panel_auth: "user:pass"`（或 `SEKO2API_PANEL_AUTH`）后，`/panel`、`/`、`/v1/stats`、`/admin/*` 全部要求 HTTP Basic Auth
  （401 + `WWW-Authenticate: Basic`；用户名/密码常数时间比较）。未设置则不鉴权。
  **线上 ai-prod 当前为空 = 公网直开**（2026-12-23 按用户要求与 `https://miora2api.1task.cn/panel` 对齐——miora 面板同样无鉴权开放）；
  面板含任务 Prompt、产物签名 URL、请求日志，且 v0.5.10 起写操作（添加/删除/禁用账号、模型重定向）公网可达，需要收紧时在 `.env` 设回 `SEKO2API_PANEL_AUTH=user:pass` 并 `docker compose up -d`。
- **面板可写面（v0.5.10）**：添加/删除/禁用/启用账号、对账、模型重定向只写 `data/panel_state.json`（0600、临时文件 + fsync + rename 原子写；文件损坏时启动报 `open panel state` 明确失败，不静默丢账号）；**不修改 config.json**（容器内是只读挂载）。面板添加的账号与 config 账号同名时 config 优先。
- **匿名访问者无法借面板扣积分**：服务端不提供生成写端点；生成调试由浏览器带 API Key 直连 `/v1/*`。
  面板侧唯一会调上游写接口的是「领取今日登录积分」（`claim-daily`，固定 `taskType=login`，幂等、只领不花），
  且与其余 `/admin/*` 一样可被 `panel_auth` 保护（未配置时——含当前线上——open 面板可被刷该请求，但只会重复得到「已领」，无消耗）；
  余额刷新是只读查询且服务端节流（≤1 次 / 3s / 账号）。
- **日志不落 capability 签名**：中间件用 Go 1.22 路由模式（`r.Pattern`）作为端点名，`/files/{id}/{sig}/{name}` 的真实签名不会进日志；
  面板自身、`/admin/*`、`/v1/stats`、`/healthz` 不记录。
- **XSS**：前端所有动态文本（Prompt、错误、账号名、日志备注）经 `esc()` 转义后写入；URL 只允许 `http(s)://` 或站内 `/` 路径；
  页面带严格 CSP（`default-src 'none'; script-src 'unsafe-inline'; connect-src 'self'; img-src 'self' https: data:; media-src 'self' https:`）。
- 请求日志（500 条）、同步生图记录（100 条）、余额流水（300 条）、`/v1/videos` 内存任务重启清空；方舟任务与积分缓存同进程生命周期；面板账号 / 禁用名单 / 模型重定向持久化在 `data/panel_state.json`（重启恢复）。
