# Seko 网页端生图接口（NB 3）— 逆向记录

> 站点：`https://seko.sensetime.com`（商汤 Seko，无限画布 `/infinite-canvas`）
> 取证时间：2026-12-22，方法：已登录 Chrome（CDP 抓包）+ 官方 wasm 解密 + 纯 HTTP 复现
> 本文档只记录**接口事实**；产品契约见根目录 README。

---

## 1. 结论速览

| 项 | 值 |
|---|---|
| 鉴权 | `Authorization: Bearer <token>` + `x-user-id` + `clientid` + `timestamp`（毫秒） |
| token 来源 | `localStorage["$_Seko_AI_Token"]`（JWT，HS256，payload 无 `exp` 字段） |
| user id 来源 | `localStorage["$_Seko_AI_User_Id"]`（如 `2135071855894355970`） |
| clientid 来源 | 登录会话产生、随请求头 `clientid` 发送（32 位 hex） |
| 请求加密 | 有 body 的请求（POST/PUT）必须加密：`encrypt-key` 请求头 + 密文 body |
| 响应加密 | **所有** `/guodong-api/*`、`/seko-api/seko-canvas/*` 响应都带 `encrypt-key` 响应头，body 为密文 |
| 加密实现 | 站点 wasm：`/wasm/version.json` → `/wasm/seko_wasm_20260909123627.js` + `seko_wasm_20260909123627_bg.wasm`（137,513 字节，sha256 `3392ea1d…76cfb`） |
| 生图主链路 | `POST /seko-api/seko-canvas/v1/canvas-node/gen-image` → 轮询 `GET /seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail` |
| 图片产物 | `https://seko-resource.sensetime.com/STS/seko/prod/guodong-transformer/output/<uuid>/0.jpg`（公网直链，无鉴权、无签名参数） |
| 默认画布 | 生图必须带 `canvasId`；`GET /seko-api/seko-canvas/v1/canvas?pageNum=1&pageSize=20` 可取列表（**无信封**，见 §6） |

---

## 2. 鉴权头

浏览器里实际发出的头（按出现频率）：

```
authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9...   # 385 字符
x-user-id:     2135071855894355970
clientid:      e5cd7e4891bf95d1d19206ce24a7b32e
timestamp:     1797879191074                                      # 毫秒时间戳
accept:        application/json
accept-language: zh
user-agent:    Mozilla/5.0 (...) Chrome/159.0.0.0 Safari/537.36
referer:       https://seko.sensetime.com/infinite-canvas
```

- JWT payload 键：`loginType / loginId / rnStr / clientid / tenantId / userId / userName`，**无 `exp`**。
  ⇒ 会话不会因为 token 过期而失效；失效场景是登出 / 改密 / 站点主动吊销（届时业务码 401）。
- 纯 HTTP 复用同一组头即可 200（已实测：积分、画布列表、gen-image、detail）。
- 用 `fetch` 不带 `Authorization` 会得到 `{"code":401,"msg":"未能读取到有效 token"}`。

---

## 3. 加密层

### 3.1 现象

- 带 body 的请求头里有 `encrypt-key: <base64 88 字符>`，body 是 base64 字符串（不是 JSON）。
- 响应头里有 `encrypt-key: <base64 172 字符>`，响应 body 是 base64 字符串。
- 明文 JSON 直接 POST 会得到明文业务错误（服务端不强制加密，但没有 `encrypt-key` 就无法解密响应；
  且 `/seko-canvas` 的写接口在无加密上下文时回 `{"code":403,"msg":"没有访问权限，请联系管理员授权"}`）。

### 3.2 实现（站点 wasm）

前端在 `LoginContext-*.js` 的 fetch 包装里调用 wasm：

```js
const m = await import(`/wasm/${filename}.js`); await m.default();
const { encrypted_body, encrypted_key } = m.encrypt_req(JSON.stringify(json));
// 加密请求：headers.set("encrypt-key", encrypted_key); body = encrypted_body
const plain = m.decrypt_resp(await resp.text(), resp.headers.get("encrypt-key"));
// 例外路径不加密：/seko-agent-script/、guodong-agent、seko-agent-editor、seko-agent-canvas、animo-support、resource/oss/upload、animo-monitor
```

wasm 内部（Rust 编译，`aes-0.8.4` + `rsa-0.9.9` + `base64-0.22.1` + `num-bigint-dig`）：

- `encrypt_req(body)` → `{encrypted_body, encrypted_key}`；`encrypted_key` 恒 **64 字节**；
  `encrypted_body` 是 16 字节对齐的 PKCS7 填充密文（7 字节明文 → 16 字节；16 字节 → 32 字节）。
- `decrypt_resp(encrypted_body, encrypted_key)` → 明文字符串；响应 `encrypt-key` 恒 **128 字节**（RSA-1024 量级）。
  拿 `encrypt_req` 产出的 key 喂给 `decrypt_resp` 会报 `ERR_RSA_DEC` ⇒ 请求方向与响应方向**不是同一把密钥**，
  请求体密文无法用该 wasm 解回明文。
- 入口先做域名校验：`location.hostname` / `location.origin` 不在白名单 → `ERR_DOMAIN_FORBIDDEN`。
  （用 wazero 跑时只需让 `window.location` 返回 `seko.sensetime.com` / `https://seko.sensetime.com`。）
- 随机数走 `crypto.getRandomValues(Uint8Array)` → 经 `Uint8Array.prototype.set.call(wasmMemSlice, view)` 拷回 wasm 内存。

### 3.3 Go 侧做法（crypto.go）

不重写算法：**wazero 直接跑官方 wasm**，用 Go 实现 wasm-bindgen 的 33 个 `wbg` 宿主导入
（对象堆、Uint8Array/subarray/length/set、`crypto.getRandomValues`、window/location、类型判断）。

踩过的坑（改 wasm 版本时先看这条）：

| 坑 | 现象 | 说明 |
|---|---|---|
| `__wbg_prototypesetcall` 方向 | 随机数永远读成 0，`encrypt_req` 死循环 | 语义是 `set.call(wasmMemDst, jsSrc)`：**src 是 JS 数组，dst 是 wasm 内存** |
| `__wbg_require_*` 签名 | 实例化报 `signature mismatch` | `() -> i32`（无参），不是 `(i32)->i32` |
| Node 探测路径 | getrandom 卡在 Node 分支 | `process/versions/node/require/msCrypto` 一律返回 `undefined`，让它走 WebCrypto |
| 对象堆 | 长跑内存涨 | `drop` 后进 freelist 复用；`TestEncryptRepeatedCallsDoNotLeakHeap` 守着 |

替换 wasm 的步骤：`curl https://seko.sensetime.com/wasm/version.json` 看新文件名 →
下载 `_bg.wasm` 覆盖 `assets/`（同时改 `main.go` 的 `go:embed` 行）→ `go test -run TestDecryptRealResponse` 之前先确认端口与导入表没变
（`wabt` 的 `readWasm().toText()` 或 `strings` 检查 `__wbg_` 前缀）。

---

## 4. 端点全表（NB3 生图相关）

| # | 方法 | 路径 | 鉴权 | 加密 | 作用 |
|---|---|---|---|---|---|
| 1 | GET | `/guodong-api/guodong-point-fusion/v1/points/view/current` | ✅ | 响应 | 积分余额：`data.total` |
| 2 | GET | `/guodong-api/guodong-point-fusion/v1/points/view/check?amount=N` | ✅ | 响应 | 积分是否够扣 N：`data: true/false` |
| 3 | GET | `/seko-api/seko-canvas/v1/canvas?pageNum=1&pageSize=20` | ✅ | 响应 | 画布列表（**无信封**：`{total, rows:[{id,…}]}`，最新在前） |
| 4 | GET | `/seko-api/seko-canvas/v1/canvas/{canvasId}` | ✅ | 响应 | 画布详情（`storyId / canvasTitle / canvasNodeCtx`…） |
| 5 | GET | `/seko-api/seko-canvas/v1/canvas-node/list?canvasId=` | ✅ | 响应 | 画布下节点列表 |
| 6 | **POST** | `/seko-api/seko-canvas/v1/canvas-node/gen-image` | ✅ | 请求+响应 | **提交生图** → `data.{nodeId, nodeGenId}` |
| 7 | **GET** | `/seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail` | ✅ | 响应 | **轮询**：`data.node.genStatus` + `data.generations[]` |
| 8 | PUT | `/seko-api/seko-canvas/v1/canvas-node/{nodeId}/modify-name` | ✅ | 请求 | 重命名节点（前端行为，本服务不需要） |
| 9 | POST | `/seko-api/seko-canvas/v1/canvas/{canvasId}` | ✅ | 请求 | 保存画布快照（前端行为，本服务不需要） |
| 10 | GET | `/guodong-api/guodong-studio/v1/stories/settings` | ✅ | 响应 | **全量站点配置**（620KB）：比例/分辨率/背景/画质/模型表/促销表 |
| 11 | GET | `/guodong-api/guodong-studio/v1/stories/gen-check?imageModel=sky-nano-banana-3` | ✅ | 响应 | 模型配额检查，`{modelQuota:null,quotaLimitEnabled:false}` |
| 12 | POST | `/guodong-api/guodong-studio/v1/common-api/generation/point/calculator` | ✅ | 请求+响应 | 积分试算（返回 `{points:100,…}`，与图片无关，前端混用） |
| 13 | **POST** | `/guodong-api/resource/oss/upload` | ✅ | **不加密**（multipart） | **上传参考图**：`multipart/form-data` 字段 `file` → `data.{path,url,ossId}`（见 §4.4） |
| 14 | **POST** | `/seko-api/seko-canvas/v1/canvas-node` | ✅ | 请求+响应 | **建画布节点**（上传的图片 → `IMAGE` 节点，`genType=IMAGE_UPLOAD`）→ `data.nodeId`（见 §4.4） |

未取证：`POST /seko-api/seko-canvas/v1/canvas`（用户主动建画布，body 形状见 §4.4 附注——**本服务不新建画布**，只用已有画布）。

> 每日登录积分（`POST .../guodong-point-fusion/v1/points/tasks/complete`，`taskType=login`）不在本表范围，单独记录在 [`seko-daily-login.md`](./seko-daily-login.md)。

### 4.1 提交生图 `POST /seko-api/seko-canvas/v1/canvas-node/gen-image`

请求体（前端 `InfiniteCanvas` chunk 里 `a2(...)` 同名调用；纯 HTTP 复现验证）：

```json
{
  "prompt": "一只戴着红色针织帽的橘猫坐在雪夜木屋窗台上，窗外飘雪暖黄灯光，C4D卡通渲染，8K",
  "canvasId": "2135072510725181441",
  "visionRatioId": 1,
  "imageModel": "sky-nano-banana-3",
  "refNodeIds": [],
  "resolutionType": 2,
  "count": 1,
  "backgroundType": 1
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `prompt` | string | NB3：3 ~ 5000 字 |
| `canvasId` | string | 必填，画布 id（`GET /v1/canvas` 取） |
| `visionRatioId` | int | 比例 id：`9:16`=2 · `16:9`=1 · `3:4`=4 · `4:3`=3 · `21:9`=5 · `1:1`=6 |
| `imageModel` | string | `sky-nano-banana-3`（NB 3 的站内 code） |
| `resolutionType` | int | 分辨率 id：`2`=1K · `3`=2K · `4`=3K · `5`=4K；NB3 支持 `[2,3,5]`，默认 `2` |
| `count` | int | 一次出几张：`1` / `2` / `4`（NB3 `supportGenerationLimits=[1,2,4]`） |
| `refNodeIds` | string[] | 参考图节点 id（画布上已存在的 `IMAGE` 节点，含上传节点与生成结果节点）；文生图传 `[]`。单张 = 图生图，多张 = 多图参考（顺序即参考顺序，实测 2026-12-22，见 §4.4） |
| `backgroundType` | int? | 可选：`1` auto(自动) · `2` opaque(保留背景，出 JPEG RGB) · `3` transparent(透明背景，出 **PNG RGBA**，URL 后缀 `.png`)；NB3 默认 1。见 §4.5 |

响应（信封 `{code,msg,data}`）：

```json
{"code":200,"msg":"操作成功","data":{"nodeId":"2135089391849213953","nodeGenId":"2135089391865991169","nodeGenIds":null}}
```

- `nodeId` 是轮询主键；`count=2` 时 `nodeGenIds` 仍为 `null`（多图在 detail 的 `generations[]` 里展开）。
- `genExtraParams` 回显：`{"count":2,"imageQuality":2,"backgroundType":1}`（`imageQuality:2` 是站点默认补的）。

### 4.2 轮询 `GET /seko-api/seko-canvas/v1/canvas-node/{nodeId}/detail`

`data` 有两个键：`node` 与 `generations[]`。

```json
{
  "node": {
    "id": "2135089677867192322",
    "genStatus": "GENERATING_COMPLETED",
    "genId": "2135089677883969539",
    "genFileUrl": "https://seko-resource.sensetime.com/STS/seko/prod/guodong-transformer/output/57a88af2-.../0.jpg",
    "completedGenCount": 2
  },
  "generations": [
    {"id":"2135089677883969538","genStatus":"GENERATING_COMPLETED","genFileUrl":".../21e967d9-.../0.jpg","resolutionType":2,"visionRatioId":1,"deductPoints":1,"genModel":"sky-nano-banana-3"},
    {"id":"2135089677883969539","genStatus":"GENERATING_COMPLETED","genFileUrl":".../57a88af2-.../0.jpg","resolutionType":2,"visionRatioId":1,"deductPoints":1,"genModel":"sky-nano-banana-3"}
  ]
}
```

- `node.genStatus`：`GENERATING` → `GENERATING_COMPLETED`（实测 12 ~ 55 秒；`count=2` 约 13 秒，1:1 那次 53 秒）。
- **多图在 `generations[]`**：`count=2` → 2 条，各自有自己的 `genFileUrl`（文件名都是各自 uuid 目录下的 `0.jpg`，**不是** `0.jpg/1.jpg`）。
- `generations[].deductPoints` = 该张实际扣的积分（促销期 1K = 1）。
- 失败终态词未实测（`genFailed` 按 `FAIL/ERROR/CANCEL/REJECT` 包含匹配兜底）。

### 4.3 产物

- `genFileUrl` 为公网直链：`https://seko-resource.sensetime.com/STS/seko/prod/guodong-transformer/output/<uuid>/0.jpg`
  （带上 `?x-oss-process=image%2Fresize%2Cw_600%2Ch_600` 则是 600px 缩略图；**去掉 query 才是原图**）。
- 实测原图像素：1K·16:9 → **1344×756**（`1344/756 = 16:9`）；1K·1:1 → **1024×1024**；2K/4K 未逐一实测（2K 约 4.1MP、4K 约 16MP）。
- 文件带 **C2PA 清单**（Google C2PA Core Generator Library / `c2pa.created` / `trainedAlgorithmicMedia`），JPEG APP11 段。

### 4.4 参考图：上传 → 建节点 → `refNodeIds`（图生图 / 多图生图，2026-12-22 实测）

前端「把图片拖进画布作为参考」的三步链路（本服务 `image` 字段已按此实现）：

1. **上传图片**（`POST /guodong-api/resource/oss/upload`，`multipart/form-data`，字段名 `file`，**不加密**，走 `/guodong-api` 前缀）：

   ```bash
   curl -X POST https://seko.sensetime.com/guodong-api/resource/oss/upload \
     -H "authorization: Bearer <token>" -H "x-user-id: <uid>" -H "clientid: <cid>" -H "timestamp: <ms>" \
     -F "file=@ref.jpg;type=image/jpeg"
   # → {"code":200,"data":{"fileName":null,"ossId":"…","path":"STS/seko/prod/2026/12/22/<hash>.jpg","url":"https://seko-prod.oss-cn-shenzhen.aliyuncs.com/…?X-Amz-…"},"msg":"操作成功"}
   ```

2. **建画布节点**（`POST /seko-api/seko-canvas/v1/canvas-node`，加密）：

   ```json
   {"bizId":"","canvasId":"<c>","filePath":"<上一步 data.path>","fileSource":"USER_UPLOAD","nodeType":"IMAGE",
    "storyId":"","refNodeIds":[],"prompt":"","visionRatioId":1}
   # → {"code":200,"data":{"nodeId":"2135353949762809857","nodeGenId":"…","nodeGenIds":null}}
   ```

   节点类型枚举：`nodeType` ∈ `AUDIO | IMAGE | VIDEO | TEXT | PREVIS_3D`；`fileSource` ∈ `USER_UPLOAD | ALGO_GENERATION | NODE_COPY | …`。
   该节点 `genType=IMAGE_UPLOAD`、`genStatus=GENERATING_COMPLETED`，**不扣积分**。

3. **生图带参考**：正常 `gen-image` 请求，`refNodeIds` 填上一步的 `nodeId` 列表。

实测结论：

| 用例 | 请求 | 结果 |
|---|---|---|
| 单图参考（图生图） | `refNodeIds=[<柴犬海滩图节点>]`，prompt 要求「把柴犬换成戴墨镜的橘猫，保留草帽/冲浪板/海滩/构图」 | 15.7s，`deductPoints=1`，产物完全保留构图，柴犬→戴墨镜+草帽的橘猫 ✓ |
| 多图参考（2 张） | `refNodeIds=[<柴犬节点>,<抹茶拿铁节点>]`，prompt 要求「参考图1的猫与图2的抹茶拿铁，生成猫坐在木桌前、桌上有抹茶拿铁」 | 24.6s，`deductPoints=1`，两个参考元素都进入新场景 ✓ |
| 计费 | 单图 / 双图参考 1K·16:9 | 均为 **1 分**（与文生图同价，`genExtraParams` 无额外计费字段） |

- 站点模型元数据：`supportEditImage=true`、`editImageDesc="支持多图参考"`、`maxReferenceCount=14`、`maxReferenceImageSizeBytes=7340032`（7 MiB）。
- 参考图节点与生成节点都留在账号画布上（`canvas-node/list?canvasId=` 可查）；服务端不做清理。
- `gen-image` body 里没有 mask / 重绘字段；蒙版重绘属于 `canvas-node/edit-tool/inpainting`（模型 `q2-fast` 等，与 NB3 无关）。

附注：`POST /seko-api/seko-canvas/v1/canvas`（用户主动建画布）body 形状实测为
`{bizId:"",filePath:"",imageModel:"",nodeType:"IMAGE",prompt:"",storyId:"",visionRatioId:1}`（加密）→ `data.canvasId`；
本服务仍只用已有画布（`canvasFor`）。

### 4.5 背景三档：`backgroundType` 1/2/3（2026-12-22 实测）

站点 `imageBackgroundTypes`：`1=auto(自动) · 2=opaque(保留背景) · 3=transparent(透明背景)`；NB3 `supportImageBackgroundType=[1,2,3]`。

同一 prompt（`a cute cartoon shiba inu sitting and smiling, die-cut sticker style, bold clean outlines, flat colors`），`1:1 · 1K · n=1`：

| `backgroundType` | 产物 | 实测 | 说明 |
|---|---|---|---|
| `3` transparent | **PNG RGBA**（1024×1024，alpha=0 约 60%，四角全透明） | 15.0s / 扣 1 分 | `genFileUrl` 后缀 `.png`；主体被抠出，贴纸白边保留 |
| `2` opaque | **JPEG RGB**（1024×1024，纯色不透明背景） | 13.4s / 扣 1 分 | `genFileUrl` 后缀 `.jpg` |
| `1` auto | 模型决定：本次贴纸 prompt 也出了 **PNG RGBA**（透明）；普通 prompt（如风景）出 JPEG | 15.2s / 扣 1 分 | 想强制透明必须显式传 `3` |

注意：
- 输出后缀随背景变化（`.png` / `.jpg`），客户端不要假定 `0.jpg`；本服务 `size` 探测同时支持 JPEG/PNG/WebP 文件头。
- 透明背景曾出现不稳定样本：03:16 那次 `3:4·1K·transparent`（+`b64_json`）上游约 300s 判 `TIMEOUT`、扣 1 分不退；同日 20:59 `1:1·1K·transparent` 15s 成功。建议透明图用 `1:1`、`response_format=url`。
- 参考图 + `backgroundType` 组合（`transparent` / `opaque` / 不传）在 21:03~21:07 连续 5 次实测均 `GENERATING_FAILED`（约 26~30s，未实际扣分；同一批请求在两个账号、URL 与 data URL 参考图、以及不传 background 的对照上都失败），而同时刻纯文生图正常、20:37~20:52 参考图路径也正常 ⇒ 判定为上游参考图/编辑通道的瞬时故障，不是 `backgroundType` 与参考图不兼容的结论。语义（参考图下「保留背景」是否锁原背景）待上游恢复后补测。

---

## 5. 模型与计费（stories/settings 解密值）

> 2026-12-23 补充：`settings.imageModels` 里共有 **32 个图片模型**（含 `auto`），全表 / 画质档 / 价格表见 [`seko-image-models.md`](./seko-image-models.md)。
> 本节只保留最初的 `sky-nano-banana-3`（NB3）元数据与促销记录。

`sky-nano-banana-3`（全能图片 NB 3）元数据：

| 字段 | 值 |
|---|---|
| `defaultResolutionType` / `supportResolutionType` | `2` / `[2,3,5]` → 默认 1K，支持 1K/2K/4K |
| `defaultImageBackgroundType` / `supportImageBackgroundType` | `1` / `[1,2,3]` |
| `supportGenerationLimits` | `[1,2,4]` |
| `maxReferenceCount` / `maxReferenceImageSizeBytes` | `14` / 7 MiB |
| `aspectRatioList` | `[1..6]`（6 个比例全支持） |
| `minTextCount` / `maxTextCount` | `3` / `5000` |
| `supportImageQuality` | `null`（不走 imageQuality 字段） |
| 目录原价 `pointConsumption` | 1K=4 · 2K=5 · 4K=10 |
| **促销** `promotions.imageModelPromotion` | `code=sky-nano-banana-3`, `desc=限时25折`, 1K=1 · 2K=2 · 4K=4；`startTime=1797249600000`（2026-12-14 20:00:00）→ `endTime=1797955199999`（**2026-12-22 23:59:59**，UTC+8） |

实测对账：1K 出图后积分 110 → 108 → 106（每次 -1）；`detail.generations[].deductPoints=1`；`count=2` 扣 2。
促销过期后价格自动回到 `4 / 5 / 10`（`models.go` 的 `promoEndAt` 用时间判断）。

其它（同期仍在架的）促销：`kling-image-4-0` 2K 限时免费（已过期）、`volc_seedream_v55` 6折（已过期）等，与 NB3 无关。

---

## 6. 踩坑清单

1. **画布列表没有 `{code,msg,data}` 信封**：直接 `{total, rows}`（`skills` 列表接口也一样）。
2. **响应一律加密**：`/guodong-api/*` 与 `/seko-api/seko-canvas/*` 的每个 200 响应都带 `encrypt-key` 头，必须解密后才能读 JSON。
3. **`encrypt-key` 请求头只在有 body 时有**；GET 不带也能通。
4. **明文 body 会被拒**：无 `encrypt-key` 的 `gen-image` POST 得到 `{"code":403,"msg":"没有访问权限，请联系管理员授权"}`（不是 401）。
5. **多图不在 `nodeGenIds`**：`nodeGenIds:null`，结果在 `detail.generations[]`；每张 `genFileUrl` 各自的 uuid 目录。
6. **缩略图 vs 原图**：`genFileUrl` 无 query 是原图；带 `x-oss-process=image/resize,w_600,h_600` 是缩略图。
7. **生成耗时波动大**：16:9·1K 约 12~22s；1:1·1K 一次 53s ⇒ 轮询超时别设太短（本服务默认 120s）。
8. **参考图不是直接传字节**：`refNodeIds` 只认画布上已有的 `IMAGE` 节点——必须先 `resource/oss/upload`（multipart，不加密）上传拿 `path`，再 `POST /v1/canvas-node` 建节点拿 `nodeId`（见 §4.4）。上传接口的响应是**明文** JSON（不在加密信封例外清单外，它本身就不带 `encrypt-key`）。
9. **站点 wasm 更新**：`/wasm/version.json` 的 `filename` 带日期；换版本后必须重新核对 `wbg` 导入表与解密向量。
10. **多图（count=2/4）节点级状态会「抢跑」**（2026-12-22 实测）：`node.genStatus` 已 `GENERATING_COMPLETED` 时，`generations[]` 里可能只有第 1 张完成（其余仍 `GENERATING`）。
    判终态必须看 `generations` 全部完成（且条数达到 count），只看 `node.genStatus` 会提前返回 1 张、少报扣分。
11. **`TIMEOUT` 是终态**（实测 3:4·1K·`backgroundType=3` 透明背景）：上游约 5 分钟后给 `node.genStatus=TIMEOUT`、`generations[0].genStatus=TIMEOUT`，
    **`deductPoints` 仍为 1（照扣不退）**。轮询要认 `TIMEOUT` 为失败，别一直等到客户端超时。
12. **`count` 单位是「张」**：`genExtraParams: {"count": 2, "imageQuality": 2}`；`count=2` 生成 2 条 `generations`，各自 `deductPoints=1`、各自 uuid 目录。
13. **实际出图像素不是像素级吸附**：比例/档位只决定档位，真实像素由上游给（16:9·1K=1344×756、9:16=756×1344、21:9=1493×640、1:1=1024×1024、2K·16:9=2720×1530、4K·16:9=5440×3060）。

---

## 7. 实测时间线

| 时间（UTC+8） | 动作 | 结果 |
|---|---|---|
| 12-22 01:56 | 手机号登录（短信验证码过阿里云滑块，wasm 域内） | 登录成功，积分 110 |
| 02:40 | 画布节点 NB3 1K 生图 | 18s，-1 分，1344×756，带 C2PA |
| 02:42 | 画布节点 NB3 1K 重跑 | -1 分（108→107） |
| 02:5x | 抓包 → 发现加密层 → wazero 跑官方 wasm 成功解密响应 | 21/28 条解密成功（其余为 20k 截断） |
| 03:0x | 纯 HTTP（Go wasm 加密）提交 `gen-image`（16:9·1K·n=1） | 200，12.2s 出图，扣 1 分 |
| 03:0x | 纯 HTTP `count=2`（+`backgroundType:1`） | 200，`generations[]` 2 条，扣 2 分 |
| 03:10 | seko2api 端到端：`POST /v1/images/generations` size=16:9 | 21.9s，`size=1344x756` |
| 03:11 | seko2api：默认 size + `response_format=b64_json` | 53.7s，`1024x1024`，b64 解码 JPEG 正常 |
| 03:16~03:24 | 多形态实测 8 组（9:16 / 21:9 / 透明背景 / 2K / 4K / n=2 / n=4 / 像素写法） | 暴露两处缺陷：n>1 提前返回 1 张；透明背景上游 TIMEOUT 未识别 |
| 03:17 | 画布 UI 下单 SekoVideo 2.0 720P·5s | CDP 抓到 `multi-ref-video`（非 `gen-video`）；约数分钟后出片 1344×768·h264+aac·5.167s·扣 10 分 |
| 03:25 | 修复：`detailTerminal` 等齐 generations + `TIMEOUT` 归失败；复测 n=2 → 2 张/2 分、n=4 → 4 张/4 分 | 通过 |
| 03:26 | seko2api v0.2 `/v1/videos` 480P·5s | 46s 完成，864×480，`/content` 860KB mp4 |
| 20:38 | 参考图链路取证：`/guodong-api/resource/oss/upload`（multipart）→ `POST /seko-api/seko-canvas/v1/canvas-node` → `refNodeIds` | 上传/建节点均成功，上传节点 `genType=IMAGE_UPLOAD` 不扣分 |
| 20:40 | 单图参考（图生图）：柴犬海滩图 → 橘猫戴墨镜 | 15.7s，-1 分，构图保留 ✓ |
| 20:43 | 多图参考（2 张）：柴犬图 + 抹茶拿铁图 → 同一场景 | 24.6s，-1 分，两元素均进入 ✓ |
| 20:59 | `size` 4 连：1K / 4K / 21:9 / 1344×756 | 1024²(1分) / 4096²(4分) / 1493×640(1分) / 1344×756 exact(1分) |
| 21:02 | 背景三档（柴犬贴纸 prompt，1:1·1K）：transparent / opaque / auto | PNG RGBA 15.0s / JPEG 13.4s / auto 也出透明 PNG 15.2s，各 1 分 |
