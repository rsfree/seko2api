# seko2api

把商汤 **Seko**（`seko.sensetime.com`）网页端「无限画布」的生图 / 生视频能力反代成 OpenAI 风格 API。

- **图片**：`POST /v1/images/generations` — NB 3（`sky-nano-banana-3`），文生图，同步出结果
- **视频**：`POST /v1/videos` → `GET /v1/videos/{id}` → `GET /v1/videos/{id}/content` — SekoVideo 2.0（`Seko-2-0-r2v`，全能参考），异步任务
- 单二进制、无浏览器运行时：请求/响应的混合加密直接用 [wazero](https://wazero.io) 跑站点自己的 wasm（见 `crypto.go`）
- 纯 HTTP 调上游：提交（`gen-image` / `multi-ref-video`）→ 轮询节点 `detail` → 取 `genFileUrl`
- 一个账号一条登录态（Bearer + userId + clientid），可配多个账号轮询
- 未支持的能力（图生图 `image`/`mask`、水印、视频参考图、付费分辨率…）**显式 400**，不静默丢参数

> 本项目与商汤科技无关，非官方、未获授权，仅用于本人授权账号的协议互操作与个人学习。
> 仓库不含任何账号凭据；`config.json` 已被 `.gitignore` 忽略。

接口逆向细节、加密层、全端点表、踩坑：
[`docs/upstream/seko-nb3-api.md`](docs/upstream/seko-nb3-api.md)（图片）、
[`docs/upstream/seko-video-api.md`](docs/upstream/seko-video-api.md)（视频）。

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

---

## 2. 接口

### 2.1 `POST /v1/images/generations`

鉴权：`Authorization: Bearer <api_keys 之一>`。

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `model` | string | `seko-nb3` | 主名 `seko-nb3`；别名 `nb3` / `nano-banana-3` / `sky-nano-banana-3`。响应里**原样回显客户端给的名字** |
| `prompt` | string | — | 必填；NB3：3 ~ 5000 字 |
| `size` | string | `1:1 · 1K` | 见 §2.2 |
| `n` | int | 1 | 只收 `1 / 2 / 4`（NB3 的 `supportGenerationLimits`），其它 → 400。**返回 `n` 张、扣 `n` 份积分**（v0.2 修复：此前只返回先完成的那一张） |
| `response_format` | string | `url` | `url` 或 `b64_json`；其它值按 `url` 处理 |
| `image` / `mask` | any | — | **v0.1 不支持**：非空即 400（文生图专用） |
| `watermark` | bool | false | `true` → 400（NB3 产物本身无水印） |
| `sequential_image_generation` | string | — | 不支持，非空即 400 |
| `aspect_ratio` / `ratio` | string | — | vendor extra：比例（同 `size` 的比例 token，覆盖 `size` 里的比例） |
| `resolution` | string | — | vendor extra：`1K` / `2K` / `4K`（覆盖 `size` 里的档位） |
| `background` | string | `auto` | `auto` / `opaque`(保留背景) / `transparent`(透明背景) → 站点的 `backgroundType=1/2/3`。⚠️ 实测 `transparent` 会被上游判 `TIMEOUT`（约 5 分钟，扣 1 分不退，见 §6） |

未知字段忽略（不转发）。`mask` 三档处理里本渠道落在第三档：**拒绝**（明确 400，不假装支持）。

响应字段：

| 字段 | 含义 |
|---|---|
| `created` | 完成时刻（unix 秒） |
| `data[]` | `{"url": 直链}` 或 `{"b64_json": ...}`（互斥） |
| `model` | 客户端请求名回显（不泄上游 code） |
| `usage.generated_images` | 实际张数 |
| `usage.points` | 上游实际扣的积分（`generations[].deductPoints` 求和；促销期 1K=1 / 2K=2 / 4K=4） |
| `size` | **产物真实像素**（解析文件头得到，如 `1344x756`） |
| `size_requested` | 客户端原话（没传则省略） |
| `size_applied` | `exact`（要求像素=实际像素）· `ratio_only`（按比例/档位吸附）· `native`（没指定，默认档） |

### 2.2 `size` 语法

`size` / `aspect_ratio` / `ratio` / `resolution` 最终会拼成 token 串，用 `|`、空格、`@`、`,` 分隔均可，**后面的覆盖前面的**：

| 写法 | 结果（比例 · 档位） | `size_applied` |
|---|---|---|
| 不传 | 1:1 · 1K（实测 1024×1024） | `native` |
| `1K` / `2K` / `4K` | 1:1 · 对应档位 | `ratio_only` |
| `16:9` / `9:16` / `3:4` / `4:3` / `21:9` / `1:1` | 对应比例 · 1K | `ratio_only` |
| `2K\|16:9`、`16:9 4K` | 组合 | `ratio_only` |
| `1024x1024` / `1024*1024` / `1024×1024` | 按最近比例 + 面积吸附档位（≤2.4MP→1K，≤12MP→2K，否则 4K） | `ratio_only`（像素恰等于实际时 `exact`） |
| `3K` / `bogus` | 400 `InvalidParameter`（NB3 没有 3K） | — |

实测像素锚点（2026-12-22，多形态实测）：1K·16:9 = **1344×756**，1K·1:1 = **1024×1024**，1K·9:16 = **756×1344**，1K·21:9 = **1493×640**，2K·16:9 = **2720×1530**，4K·16:9 = **5440×3060**。`1600x900` 这类像素写法按最近比例 + 面积吸附（→ 16:9·1K，实际 1344×756，`size_applied=ratio_only`）。

### 2.3 `GET /v1/models`

`{"object":"list","data":[{"id":"seko-nb3","object":"model",...},{"id":"seko-video-2.0","object":"model",...}]}`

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
| 429 | `AccountRateLimitExceeded` | 上游积分不足 / 上游限流（带 `Retry-After`） |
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
  "max_concurrent_per_account": 4
}
```

| 字段 | 说明 |
|---|---|
| `api_keys` | 客户端 Bearer 列表。约定：`sk-` + 二级域名，本服务用 `sk-seko` |
| `accounts[].canvas_id` | 留空 → 启动后首次用到时 `GET /v1/canvas` 取第一条画布并缓存。**不会新建画布** |
| `max_concurrent_per_account` | 每账号同时在跑的请求数（信号量） |

环境变量覆盖（适合只把密钥放环境里）：`SEKO2API_LISTEN`、`SEKO2API_API_KEYS`（逗号分隔）、
`SEKO2API_TOKEN` + `SEKO2API_USER_ID` + `SEKO2API_CLIENTID`（+ 可选 `SEKO2API_CANVAS_ID`）、`SEKO2API_CONFIG`。

多账号：`accounts[]` 里加多项即可，按轮询选号（每账号独立并发闸）。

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
go test ./...     # <1s：size/别名/积分表/多图终态判定/视频模型与解析 + 真实加密响应解密向量 + Encrypt 结构断言
```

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
| 图生图（`image` / `mask`） | ❌ 未取证：`refNodeIds` 需先把图片变成画布节点（OSS 上传 / 建节点链路未逆向）；现在显式 400 |
| `background=transparent` | ⚠️ 上游不稳定：实测 3:4·1K 透明背景被上游判 `TIMEOUT` 且扣 1 分；`opaque` / `auto` 正常 |
| 视频任务表 | ⚠️ 内存态（重启丢列表）；`id` 即上游 `nodeId`，记录本身在上游保留 |
| 多账号 / 积分轮换 / 管理面板 | 多账号轮询已支持；面板、签到、积分对账未做 |
| 促销到期 | `promoEndAt = 2026-12-22 23:59:59 (+08)`，过期后 `PointsFor` 自动回原价（1K=4/2K=5/4K=10），`usage.points` 以上游 `deductPoints` 为准 |
| 部署 | 仅本地 `127.0.0.1:8790`；上 `ai-prod`（nginx + `seko.1task.cn`）待用户点头 |

---

## 7. 文件

```
main.go        入口：-config、wasm 自检、HTTP 服务
config.go      配置 + 环境变量
crypto.go      wazero 跑官方 wasm：wasm-bindgen wbg 宿主胶水（对象堆/Uint8Array/getRandomValues/location）
seko.go        上游客户端：加密请求/解密响应、积分、画布列表、gen-image、multi-ref-video、节点 detail
models.go      图片模型注册表 + size 语法纯函数（比例/档位/像素吸附、n、background、积分表）
video.go       视频模型注册表 + /v1/videos 三个 handler + 任务表（内存态）
api.go         HTTP handler：/v1/images/generations、/v1/models、/healthz、错误映射、图片尺寸探测
errors.go      方舟错误信封
assets/seko_wasm_20260909123627_bg.wasm   站点 wasm（sha256 3392ea1d…76cfb，137,513 B）
docs/upstream/seko-nb3-api.md             图片接口逆向记录
docs/upstream/seko-video-api.md           视频接口逆向记录
```
