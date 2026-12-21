# Seko 视频生成接口（上游逆向笔记）

> 实测日期：2026-12-22（UTC+8）。账号：免费会员（FREE），积分 ~76 起。
> 全部走与图片相同的接入层：`Authorization: Bearer <token>` + `x-user-id` + `clientid` + `timestamp`，
> 带 body 的请求用 `encrypt-key` 头（WasmCrypto.Encrypt），所有响应经 `encrypt-key` 响应头解密。
> 细节见 [`seko-nb3-api.md`](seko-nb3-api.md) 的加密层章节。

---

## 1. 端点总表（画布节点 · 视频类）

前缀：`https://seko.sensetime.com/seko-api/seko-canvas/v1/canvas-node/`

| 端点 | 用途 | 前端调用处（chunk） | 状态 |
|---|---|---|---|
| `POST multi-ref-video` | **全能参考**（参考生视频 / 文生视频，r2v） | `useCharacterStore` 导出 `nr`（InfiniteCanvas 里叫 `jR`） | ✅ 抓包 + 纯 HTTP 复现 |
| `POST gen-video` | 首帧 / 首尾帧 / 文生视频（非参考模式） | `useCharacterStore` 导出 `er`（InfiniteCanvas 里叫 `ER`） | 📄 仅静态（见 §5） |
| `POST multi-ref-audio` | 多参音频 | `sr` | 未研究 |
| `POST video-retake/draft` | 重拍草稿 | `rr` | 未研究 |
| `POST gen-audio` | 音频生成 | `tr` | 未研究 |
| `GET  {nodeId}/detail` | 节点状态 + 成片（图片/视频通用） | 大量调用 | ✅ 实测 |

两种调用方式由前端「模块页签」决定：节点编辑器的 `全能参考` 页签 → `multi-ref-video`；
`首尾帧 / 视频编辑 / 视频延长` 等走别的函数（或直接改 `videoModel`）。

---

## 2. 提交：`POST multi-ref-video`

### 2.1 请求体（前端逐字还原）

InfiniteCanvas 里构造对象的代码（压缩后）：

```js
const wr = {
  referenceNodes: mn,            // [{name, nodeId, audioEnabled}]
  resolutionType: Z,             // visionResolutions.id（480P=6 / 720P=1 / 1080P=2 / 2K=3 / 4K=5）
  selectedVideoDuration: Q,      // 秒（数字，如 5）
  videoModel: z || "auto",       // settings.resolutionVideoModels[].code，如 "Seko-2-0-r2v"
  videoPrompt: he,               // 输入框原文
  processedPrompt: Ce,           // 处理后的提示词
  visionRatioId: O,              // 比例枚举（16:9=1 / 9:16=2 / 4:3=3 / 3:4=4 / 21:9=5 / 1:1=6）
  canvasId: Xa,                  // 画布 id（节点挂在哪个画布下）
  ...ta                          // ta = shotSubtitleSpeakers（分镜字幕说话人，通常没有）
};
await jR(wr);
```

字段来源：

- `processedPrompt` 的构造（同文件）：
  `Ce = [Lt.trim(), ...text 类型参考节点的 text].join(" ")`，即「输入框内容 + 文本参考节点内容，用空格拼接」。
  没有文本参考节点时 **`processedPrompt === videoPrompt`**。
- `referenceNodes` 来自文件列表里被选中的参考素材：`{name, nodeId, audioEnabled}`；纯文生视频时是 `[]`。
- `videoModel` 取自模型下拉列表选项的 `code`（settings 里 `resolutionVideoModels[].code`，同模型不同分辨率档共用同一个 code）。
- `visionRatioId` 只在模型 `aspectRatioList` 非空时带上。

### 2.2 实测请求（纯 HTTP 复现，2026-12-22）

```json
{
  "referenceNodes": [],
  "resolutionType": 6,
  "selectedVideoDuration": 5,
  "videoModel": "Seko-2-0-r2v",
  "videoPrompt": "一只橘猫在雪夜木屋窗台上伸懒腰，暖黄灯光，窗外飘雪，镜头缓慢推近",
  "processedPrompt": "一只橘猫在雪夜木屋窗台上伸懒腰，暖黄灯光，窗外飘雪，镜头缓慢推近",
  "visionRatioId": 1,
  "canvasId": "2135072510725181441"
}
```

实测（480P · 5s）→ 上游受理并出片。

### 2.3 响应

```json
{"code":200,"msg":"操作成功","data":{"nodeId":"2135092506841354241","nodeGenId":"2135092506866520066","nodeGenIds":null}}
```

- `data.nodeId`：节点 id，**轮询与成片都用它**。
- `data.nodeGenId`：本次生成记录 id（`generations[0].id`）。
- 提交前前端还会调 `GET /guodong-api/guodong-point-fusion/v1/points/view/check?amount=N` 确认积分够；
  提交后页面还会 POST `/guodong-api/guodong-studio/v1/common-api/generation/point/calculator`（预估器，返回 `{points, originalPoints, inputVideoDuration, outputVideoDuration}`）。

---

## 3. 轮询：`GET {nodeId}/detail`

```json
{
  "code": 200, "msg": "操作成功",
  "data": {
    "node": {
      "id": "2135092506841354241",
      "nodeType": "VIDEO",
      "genType": "MULTI_REF_VIDEO",
      "genStatus": "GENERATING",            // → GENERATING_COMPLETED | TIMEOUT | …
      "genPrompt": "…",
      "genId": "2135092506866520066",
      "genTransId": "2135092506993295362",
      "genFileUrl": "",                      // 完成后：mp4 直链
      "genFileUrlThumbnail": null,           // 完成后：mp4?x-oss-process=video%2Fsnapshot%2Ct_15%2Cf_jpg%2Cw_0%2Ch_0%2Cm_fast
      "genAudioFileUrl": "",                // 完成后：单独一路 mp3
      "duration": 0.0,                       // 完成后：实际时长（秒，如 5.167）
      "selectedVideoDuration": 5,
      "queueStatus": "RUNNING",
      "completedGenCount": 1,
      "genExtraParams": {}
    },
    "generations": [
      {
        "id": "2135092506866520066",
        "genType": "MULTI_REF_VIDEO",
        "genModel": "Seko-2-0-r2v",
        "selectedModel": "Seko-2-0-r2v",
        "genStatus": "GENERATING",
        "genFileUrl": "",
        "genAudioFileUrl": "",
        "duration": 0.0,
        "deductPoints": 10,                  // 下单即记账
        "resolutionType": 1,
        "visionRatioId": 1,
        "selectedVideoDuration": 5,
        "calculatedVideoDuration": 5,
        "genWatermarkFileStatus": -1,
        "useQuota": false
      }
    ]
  }
}
```

终态：

| `node.genStatus` | 含义 | 处理 |
|---|---|---|
| `GENERATING`（`queueStatus: RUNNING`） | 生成中 | 继续轮询 |
| `GENERATING_COMPLETED` | 成功 | 取 `node.genFileUrl` / `genAudioFileUrl` / `duration` |
| `TIMEOUT` | 上游超时失败（积分**已扣不退**） | 失败 |

生成成功的产物（720P · 16:9 · 5s 实测）：

- `genFileUrl`：`https://seko-resource.sensetime.com/seko/algo-gen/creations/<uuid>.mp4`
  - `ffprobe`：**h264 1344×768 24fps 5.167s** + **aac 立体声**（mp4 内含音轨）、约 1.98 MB
- `genAudioFileUrl`：`https://seko-resource.sensetime.com/STS/seko/prod/guodong-transformer/output/<uuid>/audio.mp3`（单独音轨）
- 缩略图：`<mp4>?x-oss-process=video%2Fsnapshot%2Ct_15%2Cf_jpg%2Cw_0%2Ch_0%2Cm_fast`

耗时：720P·5s 从提交到 `GENERATING_COMPLETED` 约数分钟（远慢于图片的 10–40 秒），所以对外接口做成异步任务。

---

## 4. 模型枚举与计费（来自 `GET /guodong-api/guodong-studio/v1/stories/settings` 解密结果）

`resolutionVideoModels[]` 共 200+ 条（同 code 按分辨率档拆多条）。`SekoVideo 2.0` 有四条 code：

| code | 模式（`videoMode`） | 说明 |
|---|---|---|
| `Seko-2-0-r2v` | 1 | 全能参考（参考生视频）——**全能参考页签用的就是它** |
| `Seko-2-0-i2v` | 0 | 图生视频 |
| `Seko-2-0-video-edit` | 2 | 视频编辑 |

`Seko-2-0-r2v` 的各档（`deductPointsWithVideoDuration`，单位：积分 / 秒）：

| resolutionType | 档位 | 积分/秒 | 4s | 5s | 10s | 15s | minMembershipLevel |
|---|---|---|---|---|---|---|---|
| 6 | 480P | 1 | 4 | 5 | 10 | 15 | FREE |
| 1 | 720P | 2 | 8 | 10 | 20 | 30 | FREE |
| 2 | 1080P | 3 | 12 | 15 | 30 | 45 | BASIC |
| 3 | 2K | 4 | 16 | 20 | 40 | 60 | BASIC |

- 时长合法区间 **4–15 秒**（`deductPointsWithVideoDuration` 的 key 为 4..15；下拉卡片写 `4-15s`）。
- `minTextCount=3`、`maxTextCount=7000`；`supportGenerateAudio=true`、`defaultGenerateAudio=true`、`fixGenerateAudio=false`。
- `videoAmountPoints`：`{"0": {…}}`（键 0/1 对应无音效/带音效，r2v 两档同价）。
- 免费账号在 UI 上只能选 480P / 720P；1080P / 2K 会弹订阅页（`minMembershipLevel: BASIC`）。

其他可选项（同一 `resolutionVideoModels` 列表，供排期）：`doubao-seedance-2-6/2-5/2-0`、`kling-video-o4`、
`pixverse_v7`、`happywan`、`happywan-prime`、`magi-2`、`viduq4-i2v`、`viduq3` 等 87 个 code。

---

## 5. `POST gen-video`（首帧 / 首尾帧，静态分析，未实测）

`useCharacterStore`：`er = e => POST /v1/canvas-node/gen-video`；InfiniteCanvas 里唯一调用点：

```js
await ER({
  firstFrameNodeId: ni,      // 首帧节点 id（无首帧为空串）
  lastFrameNodeId: La,       // 尾帧节点 id（无为空串）
  resolutionType: Z,
  selectedVideoDuration: Q,
  videoModel: z || "auto",
  videoPrompt: he,
  processedPrompt: Ce,
  canvasId: Xa,
  refNodeIds: wr.length ? wr : undefined,  // 文本/参考节点 id 列表（可空）
  ...(model.aspectRatioList.length ? {visionRatioId: O} : {})
});
```

- 返回结构按前端用法 `Li.nodeId || Li.canvasNodeId || Li.nodeGenId` 推断为同族 `{nodeId, …}`。
- 本服务 **未实现** 此路径（需要先有首帧节点，未做图生视频链路）。

---

## 6. 踩坑

1. **提交入口不是 `gen-video`**：在 `全能参考` 模型下点生成，前端发的是 `multi-ref-video`；`gen-video` 只在首帧/首尾帧模式走。
2. **`videoModel` 是 settings 的 `code`**，不是界面名（界面 `SekoVideo 2.0` → `Seko-2-0-r2v`）。
3. **`selectedVideoDuration` 是秒数数字**，不是 `"short"/"long"` 枚举（后者是分镜页的 `videoDurationTypes`）。
4. **积分下单即扣**（提交后 `generations[0].deductPoints` 立即有值）；上游 `TIMEOUT` 也照扣不退（图片侧透明背景实测扣 1 分后 TIMEOUT）。
5. **响应里 video 与 audio 是两条直链**；mp4 内有 aac 音轨，`genAudioFileUrl` 是单独导出的 mp3。
6. `genFileUrlThumbnail` 是在 mp4 链接后拼 OSS 处理参数，不是独立图片文件。
