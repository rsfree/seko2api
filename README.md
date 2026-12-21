# seko2api

把商汤 **Seko**（`seko.sensetime.com`）网页端「无限画布」的生图能力反代成 OpenAI Images 风格 API。
**第一版只做图片模型 NB 3（`sky-nano-banana-3`）**；视频模型（Seedance / 可灵 / HappyHorse…）留作下一阶段。

- 单二进制、无浏览器运行时：请求/响应的混合加密直接用 [wazero](https://wazero.io) 跑站点自己的 wasm（见 `crypto.go`）
- 纯 HTTP 调上游：提交 `gen-image` → 轮询节点 `detail` → 取 `generations[].genFileUrl`
- 一个账号一条登录态（Bearer + userId + clientid），可配多个账号轮询
- 只做文生图；图生图（`image` / `mask`）、水印、组图等**显式 400**，不静默丢参数

> 本项目与商汤科技无关，非官方、未获授权，仅用于本人授权账号的协议互操作与个人学习。
> 仓库不含任何账号凭据；`config.json` 已被 `.gitignore` 忽略。

接口逆向细节、加密层、全端点表、踩坑见 [`docs/upstream/seko-nb3-api.md`](docs/upstream/seko-nb3-api.md)。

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

---

## 2. 接口

### 2.1 `POST /v1/images/generations`

鉴权：`Authorization: Bearer <api_keys 之一>`。

| 字段 | 类型 | 缺省 | 说明 |
|---|---|---|---|
| `model` | string | `seko-nb3` | 主名 `seko-nb3`；别名 `nb3` / `nano-banana-3` / `sky-nano-banana-3`。响应里**原样回显客户端给的名字** |
| `prompt` | string | — | 必填；NB3：3 ~ 5000 字 |
| `size` | string | `1:1 · 1K` | 见 §2.2 |
| `n` | int | 1 | 只收 `1 / 2 / 4`（NB3 的 `supportGenerationLimits`），其它 → 400 |
| `response_format` | string | `url` | `url` 或 `b64_json`；其它值按 `url` 处理 |
| `image` / `mask` | any | — | **v0.1 不支持**：非空即 400（文生图专用） |
| `watermark` | bool | false | `true` → 400（NB3 产物本身无水印） |
| `sequential_image_generation` | string | — | 不支持，非空即 400 |
| `aspect_ratio` / `ratio` | string | — | vendor extra：比例（同 `size` 的比例 token，覆盖 `size` 里的比例） |
| `resolution` | string | — | vendor extra：`1K` / `2K` / `4K`（覆盖 `size` 里的档位） |
| `background` | string | `auto` | `auto` / `opaque`(保留背景) / `transparent`(透明背景) → 站点的 `backgroundType=1/2/3` |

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

实测像素锚点：1K·16:9 = **1344×756**，1K·1:1 = **1024×1024**（2K/4K 未逐档实测）。

### 2.3 `GET /v1/models`

`{"object":"list","data":[{"id":"seko-nb3","object":"model",...}]}`

### 2.4 `GET /healthz`

不碰上游的存活检查：`{"status":"ok","version":"v0.1.0","models":["seko-nb3"],"accounts":[{"name":"main","canvas_configured":false}]}`

### 2.5 错误信封（方舟形状，只有两个键）

```json
{"error": {"code": "InvalidParameter", "message": "n=3 is not supported by seko-nb3 (allowed: 1, 2, 4)"}}
```

| HTTP | code | 触发 |
|---|---|---|
| 400 | `InvalidParameter` | 参数不合法 / 不支持的能力 |
| 401 | `AuthenticationError` | API Key 错 |
| 404 | `NotFound` | `model` 不存在 |
| 429 | `AccountRateLimitExceeded` | 上游积分不足 / 上游限流（带 `Retry-After`） |
| 502 | `InternalServiceError` | 上游账号失效 / 权限不足 / 上游错误 / 空结果 |
| 504 | `RequestTimeout` | 轮询超时（默认 120s） |

**不回显上游**：错误 `message` 全由本服务拼写，不带上游域名、路径、原始报文、request_id。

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
  "generation_timeout_s": 120,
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
go test ./...     # 0.5s：size 语法/模型别名/积分表 + 真实加密响应解密向量 + Encrypt 结构/随机性/堆不泄漏
```

- `TestDecryptRealResponse` 用的是 2026-12-22 抓到的真实 `encrypt-key` + 密文（gen-check 响应），
  是 wasm 胶水层最硬的回归；站点换 wasm 版本时它先红。
- 端到端（真扣积分）手工验过：16:9·1K 21.9s / `size=1344x756`；默认 + `b64_json` 53.7s / `1024x1024`；
  8 条错误路径（错 key / 3K / image / n=3 / 未知模型 / 短 prompt / watermark / 非 JSON）逐个核对状态码与信封。

---

## 6. 已知边界 / 下一阶段

| 项 | 现状 |
|---|---|
| 图生图（`image` / `mask`） | ❌ 未取证：`refNodeIds` 需先把图片变成画布节点（OSS 上传 / 建节点链路未逆向）；现在显式 400 |
| 异步端点 `/async/v1/images/generations` | ❌ 未做（同步最长 ~60s；需要时再加任务表 + 轮询） |
| 视频模型（Seedance 2.x / 可灵 / HappyHorse / SekoVideo…） | 下一阶段：`/seko-api/seko-canvas/v1/canvas-node/gen-video` + 画布详情 `generations[].genFileUrl`（视频），待抓包 |
| 多账号 / 积分轮换 / 管理面板 | 多账号轮询已支持；面板、签到、积分对账未做 |
| 促销到期 | `promoEndAt = 2026-12-22 23:59:59 (+08)`，过期后 `PointsFor` 自动回原价（1K=4/2K=5/4K=10），`usage.points` 以上游 `deductPoints` 为准 |
| 部署 | 仅本地 `127.0.0.1:8790`；上 `ai-prod`（nginx + `seko.1task.cn`）待用户点头 |

---

## 7. 文件

```
main.go        入口：-config、wasm 自检、HTTP 服务
config.go      配置 + 环境变量
crypto.go      wazero 跑官方 wasm：wasm-bindgen wbg 宿主胶水（对象堆/Uint8Array/getRandomValues/location）
seko.go        上游客户端：加密请求/解密响应、积分、画布列表、gen-image、节点 detail
models.go      模型注册表 + size 语法纯函数（比例/档位/像素吸附、n、background、积分表）
api.go         HTTP handler：/v1/images/generations、/v1/models、/healthz、错误映射、图片尺寸探测
errors.go      方舟错误信封
assets/seko_wasm_20260909123627_bg.wasm   站点 wasm（sha256 3392ea1d…76cfb，137,513 B）
docs/upstream/seko-nb3-api.md             逆向记录
```
