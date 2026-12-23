# Seko 图片模型全表（stories/settings `imageModels`）— 逆向记录

> 站点：`https://seko.sensetime.com`　取证时间：**2026-12-23**（抓取方式：`GET /guodong-api/guodong-studio/v1/stories/settings`，wasm 解密后读 `data.imageModels`，32 条）
> 本文档只记录**接口事实**；本服务的模型注册表在 `image_models.go`，产品契约见根目录 README §2.1 / §2.2 / §2.3。

---

## 1. 来源与字段对应

`GET /guodong-api/guodong-studio/v1/stories/settings` → `data` 下与图片模型相关的键：

| settings 键 | 内容 |
|---|---|
| `imageModels[]` | **32 个图片模型**（含 `auto` 智能选择），每个是一整套能力 + 价格元数据（见 §2） |
| `imageResolutions[]` | `2=1K`, `3=2K`, `4=3K`, `5=4K`（NB3 等只用 2/3/5；3K 仅个别模型出现） |
| `imageBackgroundTypes[]` | `1=auto 自动`, `2=opaque 保留背景`, `3=transparent 透明背景` |
| `imageQualities[]` | `1=low 低画质`, `2=medium 标准画质`, `3=high 高画质`, `4=xhigh 超高画质`, `5=max 极致画质` |
| `visionRatios[]` | `9:16=2, 16:9=1, 3:4=4, 4:3=3, 21:9=5, 1:1=6` |
| `promotions.imageModelPromotion[]` | 5 条图片模型促销，**取证时全部已过期**（最晚 `endTime=1797955199999` = 2026-12-22 23:59:59 +08） |
| `globalImageModels` | 场景化子集（`homePage` / `character` / `plan.{UNIVERSAL,DRAMA,NARRATION,MV,KNOWLEDGE}`），只挑 `supportStandardImage` / `supportConsistency` / `supportEditImage` 列表，`code` 均落在 `imageModels` 内 |

`imageModels[]` 单条字段 → 本服务 `ModelDef`（`image_models.go`）：

| settings 字段 | 含义 | `ModelDef` |
|---|---|---|
| `code` | 站点模型 code，`gen-image` 的 `imageModel` 取值 | `Upstream`（也是 `/v1/models` 的主名，除 NB3 / auto 外） |
| `modelName` / `desc` | 中文展示名 / 一句话卖点 | `DisplayName` / `Desc`（`modelName` 同时登记为别名） |
| `supportStandardImage` | 是否进「标准生图」下拉（false = 短剧/多格专用模式） | `Standard` |
| `aspectRatioList` | 支持的 `visionRatioId` | `RatioIDs` |
| `supportResolutionType` / `defaultResolutionType` | 支持的档位 / 默认档位 | `ResTypes` / `DefaultResType` |
| `supportGenerationLimits` | 一次生成张数（`n`）；极致美学系列只有 `[4]` | `Counts` |
| `minTextCount` / `maxTextCount` | prompt 长度 | `PromptMin` / `PromptMax` |
| `maxReferenceCount` | 参考图上限（0 = 不接受 `image`） | `MaxRefs` |
| `maxReferenceImageSizeBytes` | 单张参考图字节上限（仅 NB3 显式给了 7340032 = 7 MiB，其余 null → 默认 7 MiB） | `MaxRefBytes` |
| `supportImageBackgroundType` / `defaultImageBackgroundType` | 是否接受 `backgroundType` 及可选值；null = 不接受 | `Backgrounds` / `DefaultBg` |
| `supportImageQuality` / `defaultImageQuality` | 是否接受 `imageQuality` 及可选值；null = 不接受 | `Qualities` / `DefaultQuality` |
| `pointConsumption[]` | `{imageQuality, resolutionType, points}` 价格表：`imageQuality:null` → 不分画质档模型的价（`Points`）；带画质 → 质量模型二级表（`QualityPoints`） | `Points` / `QualityPoints` |
| `deductPoints` | 模型级兜底单价（估价器 `Wi(...) ?? deductPoints` 用；`auto` 的 2K 价即走此兜底 = 1） | 并入 `Points` |

---

## 2. 模型全表（32 个，按站点 sort 排序；NB3 提前）

档位：`1K/2K/4K`；比例：`visionRatios` 名；张数：`n` 可选值；参考图：`maxReferenceCount`；
背景 / 画质列：`默认/可选值`（`—` = 该模型不接受对应参数）；价格单位：单张积分（`pointConsumption` 原价；`q1..q5` = 画质 1..5）。

| # | 对外 id | 上游 code | 中文名 | 说明 | 档位 | 标准生图 | 比例 | 张数 | Prompt | 参考图 | 背景 | 画质 | 价格（分/张） |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | `seko-nb3` | `sky-nano-banana-3` | 全能图片 NB 3 | 支持多图参考 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 14 | 1/1/2/3 | — | 1K=4 / 2K=5 / 4K=10 |
| 2 | `seko-auto` | `auto` | 智能选择 | 智能选择最合适模型 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 1:1 | 1/2/4 | 3–800 | 3 | — | — | 1K=1 / 2K=1 |
| 3 | `q2-pro-square-grid` | `q2-pro-square-grid` | 一致性短剧模型 | 极高主体一致性，适合短剧漫剧 | 2K | 否 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 3 | — | — | 2K=2 |
| 4 | `fal-gpt-image-2-medium-quality-square-grid` | `fal-gpt-image-2-medium-quality-square-grid` | 一致性短剧模型 G2 | 一致性更强，适合短剧漫剧 | 1K/2K/4K | 否 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 4 | — | — | 1K=2 / 2K=2 / 4K=5 |
| 5 | `volc_seedream_v50_pro-square-grid` | `volc_seedream_v50_pro-square-grid` | 即梦5.0 多宫格 | 多宫格模式出图，分镜画面更连贯 | 2K | 否 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–2000 | 10 | — | — | 2K=2 |
| 6 | `fal-gpt-image-2-medium-quality` | `fal-gpt-image-2-medium-quality` | 全能图片 G2 | 顶级响应能力，卓越的真实感 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 10 | — | 2/1/2/3 | 1K q1=2/q2=4/q3=13; 2K q1=2/q2=5/q3=16; 4K q1=3/q2=10/q3=32 |
| 7 | `sensenova-u1.6-lite` | `sensenova-u1.6-lite` | SenseNova U1.6 Lite | 强化美学质感，精准生成与编辑 | 2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 5 | — | — | 2K=2 / 4K=4 |
| 8 | `kling-image-4-0` | `kling-image-4-0` | 可灵 Image 4.0 | 强化美学质感，精准生成与编辑 | 2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–21000 | 10 | — | — | 2K=6 / 4K=8 |
| 9 | `volc_seedream_v55` | `volc_seedream_v55` | 即梦 5.5 | 真实感升级，复杂图文响应强 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–2000 | 10 | 1/1/2/3 | — | 1K=5 / 2K=8 |
| 10 | `sky-gpt-image-2.6-flare` | `sky-gpt-image-2.6-flare` | 全能图片 G2.6 Fast | 快速生成，效果与效率兼具 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 10 | 1/1/2/3 | 2/1/2/3/4/5 | 1K q1=2/q2=4/q3=13/q4=16/q5=22; 2K q1=2/q2=5/q3=16/q4=20/q5=25; 4K q1=3/q2=10/q3=32/q4=36/q5=45 |
| 11 | `sky-gpt-image-2.6-sunburst` | `sky-gpt-image-2.6-sunburst` | 全能图片 G2.6 Pro | 超强响应力，卓越表现 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 10 | 1/1/2/3 | 2/1/2/3/4/5 | 1K q1=2/q2=4/q3=13/q4=16/q5=22; 2K q1=2/q2=5/q3=16/q4=20/q5=25; 4K q1=3/q2=10/q3=32/q4=36/q5=45 |
| 12 | `MiniMax-H3-image` | `MiniMax-H3-image` | MiniMax H3 Image | 精准响应创意生图场景 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–32000 | 16 | — | — | 1K=4 / 2K=5 / 4K=8 |
| 13 | `MiniMax-H3-image-highspeed` | `MiniMax-H3-image-highspeed` | MiniMax H3 Image Highspeed | 极速生成，高效呈现创意 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–32000 | 16 | — | — | 1K=7 / 2K=8 / 4K=12 |
| 14 | `sky-gpt-image-2.5-flare` | `sky-gpt-image-2.5-flare` | 全能图片 G2.5 Fast | 极速生成，效果与效率兼具 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 10 | 1/1/2/3 | 2/1/2/3/4/5 | 1K q1=2/q2=4/q3=13/q4=16/q5=22; 2K q1=2/q2=5/q3=16/q4=20/q5=25; 4K q1=3/q2=10/q3=32/q4=36/q5=45 |
| 15 | `sky-gpt-image-2.5-sunburst` | `sky-gpt-image-2.5-sunburst` | 全能图片 G2.5 Pro | 精准响应，卓越质感 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 10 | 1/1/2/3 | 2/1/2/3/4/5 | 1K q1=2/q2=4/q3=13/q4=16/q5=22; 2K q1=2/q2=5/q3=16/q4=20/q5=25; 4K q1=3/q2=10/q3=32/q4=36/q5=45 |
| 16 | `sensenova-u1-pro` | `sensenova-u1-pro` | SenseNova U1 Pro | 超高精度，专业级响应 | 2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 5 | — | — | 2K=6 / 4K=12 |
| 17 | `sky-nano-banana-2.1` | `sky-nano-banana-2.1` | 全能图片 NB 2.1 | 质感升级，多图参考更精准 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 14 | — | — | 1K=4 / 2K=5 / 4K=10 |
| 18 | `qwen-image-3.0-pro` | `qwen-image-3.0-pro` | Qwen Image 3.0 Pro | 卓越细节质量，超高性价比 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–4500 | 3 | — | — | 1K=3 / 2K=6 |
| 19 | `qwen-image-3.0` | `qwen-image-3.0` | Qwen Image 3.0 | 细节真实，生产级出图 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–4500 | 3 | — | — | 1K=2 / 2K=2 |
| 20 | `ali-youchuan-v82` | `ali-youchuan-v82` | 极致美学 V8.2 | 极致的美学与个性化表现 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 4 | 3–1024 | 0 | — | — | 1K=6 / 2K=9 |
| 21 | `ali-youchuan-v81` | `ali-youchuan-v81` | 极致美学 V8.1 | 顶级美学质感，更快生成 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 4 | 3–1024 | 0 | — | — | 1K=6 / 2K=9 |
| 22 | `ali-youchuan-v7` | `ali-youchuan-v7` | 极致美学 V7 | 超强响应，无与伦比的效果 | 1K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 4 | 3–1024 | 0 | — | — | 1K=6 |
| 23 | `ali-youchuan-niji7` | `ali-youchuan-niji7` | 极致美学 Niji7 | 专为动漫美学设计，效果卓越 | 1K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 4 | 3–1024 | 0 | — | — | 1K=6 |
| 24 | `q3-fast` | `q3-fast` | 全能图片 NB 2 | 一致性更好，性价比更高 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 7 | — | — | 1K=6 / 2K=8 / 4K=12 |
| 25 | `q2-pro` | `q2-pro` | 全能图片 NB Pro | 电影级画面控制，一致性更强 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 7 | — | — | 1K=10 / 2K=10 / 4K=18 |
| 26 | `volc_seedream_v50_pro` | `volc_seedream_v50_pro` | 即梦 5.0 Pro | 更精准可控，效果全面提升 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–2000 | 10 | — | — | 1K=4 / 2K=7 |
| 27 | `wan2.7-image-pro` | `wan2.7-image-pro` | Wan 2.7 Pro | 超高画质，专业质感 | 1K/2K/4K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 9 | — | — | 1K=5 / 2K=5 / 4K=5 |
| 28 | `wan2.7-image` | `wan2.7-image` | Wan 2.7 | 卓越品质，极速生成 | 1K/2K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 9 | — | — | 1K=2 / 2K=2 |
| 29 | `z-image` | `z-image` | Z-Image | 人物真实感强，适合写实画风 | 1K | 是 | 16:9 9:16 4:3 3:4 1:1 | 1/2/4 | 3–800 | 0 | — | — | 1K=1 |
| 30 | `sensetime` | `sensetime` | Seko Image | 细节丰富，画面生动 | 1K | 是 | 16:9 9:16 4:3 3:4 1:1 | 1/2/4 | 3–800 | 0 | — | — | 1K=1 |
| 31 | `q2-fast` | `q2-fast` | 全能图片 NB | 极高主体一致性，保真度高 | 1K | 是 | 16:9 9:16 4:3 3:4 21:9 1:1 | 1/2/4 | 3–5000 | 9 | — | — | 1K=2 |
| 32 | `seko_idx` | `seko_idx` | Seko IDX | 性价比高，适合2张参考图 | 1K | 是 | 16:9 9:16 4:3 3:4 1:1 | 1/2/4 | 3–800 | 3 | — | — | 1K=1 |

补充：

- `auto`（对外 `seko-auto`，别名 `auto` / `智能选择`）：`pointConsumption` 只给了 `1K=1`，2K 由站点估价器回退到 `deductPoints=1`；
  实测（2026-12-23）请求 `imageModel:auto`、1K → 出图 **2048×2048**（上游自选模型）、`deductPoints=1`。
- 3 个 `*-square-grid` 模型（`q2-pro-square-grid` / `fal-gpt-image-2-medium-quality-square-grid` / `volc_seedream_v50_pro-square-grid`）：
  `supportStandardImage=false`、`supportConsistency=true` —— 只出现在「一致性短剧 / 多宫格」模式；`gen-image` 仍接受其 code。
- **5 个质量模型**：`fal-gpt-image-2-medium-quality`（画质 1/2/3）+ `sky-gpt-image-2.5-flare` / `sky-gpt-image-2.5-sunburst` / `sky-gpt-image-2.6-flare` / `sky-gpt-image-2.6-sunburst`（画质 1..5）；
  `defaultImageQuality=2`；它们的 `pointConsumption` **全部是带画质的条目（没有 imageQuality:null 兜底）**。
- **6 个支持背景档的模型**（`supportImageBackgroundType=[1,2,3]`，默认 1）：`sky-nano-banana-3`、`volc_seedream_v55`、`sky-gpt-image-2.5-flare`、`sky-gpt-image-2.5-sunburst`、`sky-gpt-image-2.6-flare`、`sky-gpt-image-2.6-sunburst`；其余 26 个 null = 不接受 `backgroundType`。
- **4 个 `ali-youchuan-*`（极致美学 V8.2 / V8.1 / V7 / Niji7）**：`supportGenerationLimits=[4]`（**只支持一次 4 张**，`n` 必填 4）；`maxReferenceCount=0`；`supportEditImage=false`。V7 / Niji7 只有 1K。
- **6 个 `maxReferenceCount=0`（不接受 `image`）**：`ali-youchuan-v82 / v81 / v7 / niji7`、`z-image`、`sensetime`。
- **4 个没有 `21:9`（id=5）的模型**：`auto`、`z-image`、`sensetime`、`seko_idx`（只支持 5 个比例）。
- **没有模型支持 `3K`（id=4）**：`imageResolutions` 里虽有 `4=3K`，但全部 32 个模型的 `supportResolutionType` 只出现 2/3/5。

---

## 3. `gen-image` 请求字段（画布前端 `InfiniteCanvas-*.js` 实录）

画布提交生图的 payload（解密/反混淆后）：

```js
a2({
  prompt, storyId?, canvasId, visionRatioId,
  imageModel: U || "auto",
  refNodeIds: [...],
  resolutionType: V, count: k,
  ...(Gt && R ? { imageQuality: R } : {}),       // Gt = 模型 supportImageQuality.length > 0；R = 选中画质（默认 defaultImageQuality）
  ...(Bt && $ ? { backgroundType: $ } : {}),     // Bt = 模型 supportImageBackgroundType.length > 0；$ = 默认 defaultImageBackgroundType
})
```

要点：

1. `imageQuality` **只在模型 `supportImageQuality` 非空时下发**；缺省 = `defaultImageQuality`（质量模型都是 `2` = medium）。
2. `backgroundType` 同理只在模型支持时下发；缺省 = `defaultImageBackgroundType`（=`1` auto）。
3. 站点估价器（`useGuideTourStore` 的 `on()`）：`p = Wi(pointConsumption, resolutionType, qualityId) ?? deductPoints`，
   其中 `Wi` 先找 `(resolutionType, imageQuality==qualityId)`，找不到再找 `imageQuality==null` 的同档位条目；
   `selectedQualityId` 默认 `2`。促销期内改用 `promotions.imageModelPromotion[].pointConsumption` 同规则计价。
4. `genExtraParams` 回显包含 `count / imageQuality / backgroundType`（即使请求没显式带 `imageQuality`，默认值也会被补成 2）。

---

## 4. 促销（`promotions.imageModelPromotion`，2026-12-23 全部已过期）

| code | 说明 | 窗口（+08） | 价格 |
|---|---|---|---|
| `sky-nano-banana-3` | 限时25折 | 2026-12-14 20:00:00 ~ 2026-12-22 23:59:59 | 1K=1 / 2K=2 / 4K=4 |
| `kling-image-4-0` | 2K限时免费 | 2026-12-07 … ~ 2026-12-13 23:59:59 | 2K=0 / 4K=8 |
| `volc_seedream_v55` | 限时6折 | 2026-12-10 ~ 2026-12-16 | 1K=3 / 2K=5 |
| `volc_seedream_v50_lite` / `volc_seedream_v45` | 限时5折 | 2026-06 月 | 全档 1 |

⇒ 2026-12-23 起现价 = `pointConsumption` 原价。本服务只在 `seko-nb3` 上保留了历史促销字段（`PromoPoints`，已过期不生效）。

---

## 5. 本服务实测（2026-12-23，真实扣分）

| 请求 | 结果 |
|---|---|
| `model=z-image`，无 size（→ 1:1·1K），n=1 | 200 · **1 分** · 1024×1024 · 8.8s（PNG，`deductPoints=1`） |
| `model=sky-gpt-image-2.6-flare`，`size=1K`，`quality=low`，n=1 | 200 · **2 分**（= 1K×low 价）· 1024×1024 · 25.8s |
| `model=auto`（→ `seko-auto`），`size=1K`，n=1 | 200 · **1 分** · 2048×2048 · 34.1s |

零计费校验（fakeSeko）覆盖在 `image_models_test.go`。

---

## 6. 坑

1. **价格表没有统一兜底**：质量模型的 `pointConsumption` 没有 `imageQuality:null` 条目，若用 `(res, 0)` 直接查会得 0 —— 必须先把 0 解析成 `defaultImageQuality`。
2. **`supportGenerationLimits=[4]`**：`n` 省略不能默认为 1（上游会拒 / 或按 4 张扣 4 倍），本服务对这类模型要求显式 `n=4`。
3. **档位集合因模型而异**：有的只有 `[2]`（z-image 等只能 1K）、有的 `[3,5]`（只有 2K/4K）、有的 `[2,3,5]`；`size` 省略时按模型 `defaultResolutionType` 而不是固定 1K。
4. **比例集合因模型而异**：`auto` / `z-image` / `sensetime` / `seko_idx` 没有 `21:9`。
5. **`3K`（id=4）没有模型用**：`imageResolutions` 里有它，但没有任何模型 `supportResolutionType` 包含 4 ⇒ 本服务只认 `1K/2K/4K` 三档 token，`3K` 报 `unsupported size token`。
6. **alpha 不在 settings 里**：`imageModels` 无 `minMembershipLevel` 字段；视频的会员限制在 `resolutionVideoModels[]`（见 `seko-video-api.md`）。
7. 模型列表会随站点发版变化：`imageModels` 是解密后的 settings 字段，更新时重抓 `stories/settings` 对照本表即可（`image_models.go` 的注释写明来源日期）。
