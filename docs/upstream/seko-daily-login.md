# Seko 每日登录积分接口 — 逆向记录

> 站点：`https://seko.sensetime.com`
> 取证时间：2026-12-23，方法：前端 chunk 静态分析（`app-shell` / `LoginContext`）+ 已登录账号纯 HTTP 复现（wasm 加密）
> 本文档只记录**接口事实**；自动领取实现见根目录 `daily.go`，产品契约见根目录 README。

---

## 1. 结论速览

| 项 | 值 |
|---|---|
| 奖励 | 10 分（免费会员 `membership.functionSettings.dailyGiftPoints=10`）；`expireTime`=当日 **23:59:59（北京时间 UTC+8）**，当日 24:00 清零 |
| 领取 | `POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete`，body `{"taskType":"login"}` |
| 已领判定 | `GET /guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login` → `data: true`（已领）/ `false`（未领） |
| 重复领取 | `{"code":1008000001,"msg":"任务已完成，无法重复领取","data":null}`（幂等，不算错误） |
| 积分来源结构 | `GET /guodong-api/guodong-point-fusion/v1/points/view/current` → `data.gift.login`（`total / unread / points[]`） |
| 触发方式 | **必须调 `tasks/complete`**；只读 `view/current` 不会自动发放（实测：某账号 09:59 被面板刷新查到仍是 100 分、`gift.login.total=0`，调完 complete 才变 110） |
| 鉴权 / 加密 | 与其他 `/guodong-api/*` 相同：`Authorization: Bearer <token>` + `x-user-id` + `clientid` + `timestamp`；请求体走 `encrypt-key` 加密，响应带 `encrypt-key` 需 wasm 解密（见 `seko-nb3-api.md` §2~§3） |

`taskType` 已知取值：`login`（每日登录）、`register`（新人注册礼包）；未知值（如 `daily_login`）→ `{"code":500,"msg":"未知异常","data":null}`。

---

## 2. 端点全表

| # | 方法 | 路径 | 作用 |
|---|---|---|---|
| 1 | **POST** | `/guodong-api/guodong-point-fusion/v1/points/tasks/complete` | 领取任务奖励。body `{"taskType":"login"}`（加密）→ `code:200`「领取成功」/ `code:1008000001`「任务已完成，无法重复领取」 |
| 2 | GET | `/guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login` | 任务是否已完成：`data:true/false`（响应加密） |
| 3 | GET | `/guodong-api/guodong-point-fusion/v1/points/view/current` | 积分余额与来源明细；可带 `?forceRefresh=true` 绕过缓存（领取后前端即如此回查） |

---

## 3. 实测报文（2026-12-23，未领账号 → 领取 → 回查）

### 3.1 领取前余额（`/points/view/current`，节选）

```json
{"code":200,"msg":"操作成功","data":{
  "total":100,"usedTotal":0,
  "gift":{"register":{"total":100,"unread":null,"points":[{"points":100,"expireTime":1861027199000,"createTime":1797947671000,"expireDate":null}]},
          "invite":{"total":0,"unread":0,"points":[]},
          "login":{"total":0,"unread":0,"points":[]},
          "quota":{"total":0,"unread":0,"points":[]},"publishWorks":{"total":0,"unread":0,"points":[]}},
  "purchase":{"total":0,"unread":0,"points":[]},"member":{"total":0,"unread":0,"points":[]},"ent":{"total":0,"unread":0,"points":[]},
  "nearestExpirePoints":{"points":100,"expireTime":1861027199000,"createTime":1797947671000,"expireDate":null},
  "membership":{"name":"免费会员","level":"FREE","functionSettings":{"dailyGiftPoints":10,"maxConcurrentTaskCount":1,"maxShotsPerScript":30,"maxEpisodeCount":1,"speedChannelLevel":0,"enablePriorityNewFeatures":false}}
}}
```

### 3.2 任务状态与领取

```http
GET /guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login
→ {"code":200,"msg":"操作成功","data":false}

POST /guodong-api/guodong-point-fusion/v1/points/tasks/complete   {"taskType":"login"}
→ {"code":200,"msg":"领取成功","data":null}
```

### 3.3 领取后再查

```http
GET /guodong-api/guodong-point-fusion/v1/points/tasks/check?taskType=login
→ {"code":200,"msg":"操作成功","data":true}

GET /guodong-api/guodong-point-fusion/v1/points/view/current?forceRefresh=true
→ {"code":200,"msg":"操作成功","data":{"total":110,"usedTotal":0, ...,
    "gift":{...,"login":{"total":10,"unread":10,"points":[{"points":10,"expireTime":1798041599000,"createTime":1797991190000,"expireDate":null}]}, ...}}}
```

- `1797991190000` = 2026-12-23 10:00:00 (+08)（领取时刻）；`1798041599000` = 2026-12-23 23:59:59 (+08)（当日有效）。
- `data.total` 已含 `gift.login.total`（`100 → 110`）；`unread=10` 供前端弹「每日登录积分 · 当天有效」提示（`points-gift-login`）。

### 3.4 重复领取（当天已领）

```json
{"code":1008000001,"msg":"任务已完成，无法重复领取","data":null}
```

- 当天已领的另两个账号（网页端已打开过）：`check` 返回 `true`，`complete` 返回 `1008000001`，余额不变。
- 业务码枚举（`LoginContext` chunk）：`TASK_ALREADY_COMPLETED=1008000001`、`CAPTCHA_EXPIRED=1008000002`、`CAPTCHA_INVALID=1008000003`、`ENCRYPTION_FAILED=1008000004`、`DECRYPTION_FAILED=1008000005`。

---

## 4. 前端行为（`app-shell-*.js` 的 `PointsGift` 组件 + `LoginContext-*.js`）

`LoginContext` chunk 里的接口封装（变量名经 minify）：

```js
const ot = (e="") => `guodong-point-fusion/v1/points${e}`;
const df = async e => A.get(ot("/tasks/check"),  { searchParams: { taskType: e } }).json();  // 导出 aq
const ff = async e => A.post(ot("/tasks/complete"), { json: { taskType: e } }).json();      // 导出 ar
const uu = async e => A.get(ot("/view/current"), { searchParams: e ? { forceRefresh: true } : {} }).json();
```

`app-shell` 里页面可见（`logged && visibility === "visible"`）后：

1. 新人礼包：`if (!await ct("register")) await we("register")`（`ct`=check、`we`=complete）；
2. 每日登录：localStorage 里没有「今天的日期」→ 直接 `await we("login")`（**不先 check**，失败被 catch）；若捕获到 `TASK_ALREADY_COMPLETED` 也把日期写为今天；
3. 领取成功 → 弹提示（`functionSettings.dailyGiftPoints` / `points_dailyLoginPoints`="每日登录积分" / `text_validForTheDay`="当天有效"，即用户截图上的弹窗）→ `updatePointsStore(true)` → `GET /points/view/current?forceRefresh=true`。

前端 chunk 文件名带内容 hash，站点发版会变；需要重新定位时搜 `guodong-point-fusion/v1/points`、`tasks/complete`、`points_dailyLoginPoints` 这几个串。

---

## 5. 自动化要点（`daily.go` 的取值依据）

- **只能靠 `tasks/complete`**：不存在「登录即送」——不调接口就不发（见 §1 第 6 行实测）。
- **按北京时间自然日**：奖励当日 23:59:59（+08）到期、24:00 清零 ⇒ 每天 0 点之后都要重新领一次；容器时区可能是 UTC，必须按 UTC+8 算「今天」。
- **幂等**：`1008000001` 视为「今天已领」；重复调用无副作用，可直接单请求 `complete`（与前端一致），无需先 `check`。
- **奖励数额**：不硬编码 10，积分以 `view/current` 回查为准（不同会员档 `dailyGiftPoints` 可能不同）。

---

## 6. 相关：积分明细 `GET /points/view/logs`（2026-12-23 实测）

面板「用量与成本 → 积分流水」用的上游官方流水（页面前端「积分明细」弹窗同款）。与 `/points/view/current` 不同，**响应是平铺对象**（`total/rows/code/msg` 都在顶层，无 `data` 信封）：

```http
GET /guodong-api/guodong-point-fusion/v1/points/view/logs?pageNum=1&pageSize=20
→ {"total":54,"rows":[
    {"changeType":"add","points":10,"sourceType":"login","reversed":0,"createTime":1797955202000,"discountDesc":"","id":"2135405008667422721","userId":"2135071855894355970"},
    {"changeType":"deduct","points":1,"sourceType":"node2image","reversed":0,"createTime":1797944999000,"discountDesc":"","id":"2135362213352177665","userId":"2135071855894355970"},
    {"changeType":"add","points":1,"sourceType":"refund_points","reversed":1,"createTime":1797944777000,"discountDesc":"", ...}
  ],"code":200,"msg":"查询成功"}
```

| 字段 | 说明 |
|---|---|
| `changeType` | `add`（入账/退回）· `deduct`（消耗）· `purchase`（购买） |
| `points` | 变动积分数（正数；方向看 `changeType`） |
| `sourceType` | 来源：`login` 每日登录积分 · `register` 新人礼包 · `node2image` 图像生成 · `node2video` / `multi_ref_video` / `video_direct` 视频生成 · `refund_points` 生成失败退款 · `invite` / `invitee` 邀请 · `point_expiry_*` 积分过期 …（前端还有 i18n 映射表） |
| `reversed` | `1` = 该笔随后被冲正（如先扣 1 分、失败后退回：`deduct reversed=1` + `add reversed=1 sourceType=refund_points`） |
| `createTime` | 毫秒时间戳 |
| `discountDesc` | 折扣说明（通常为空串） |

- 分页：`pageNum` 从 1 起；`pageSize`（实测 20 可用，服务端上限未探，本服务夹在 1..100）。可选过滤 `changeType=deduct|add|purchase`、`sourceType=generation`（消耗）等。
- 按时间倒序（最新在前）；`total` 为该账号全部记录数。
- 业务错误时可能是普通信封 `{code,msg,data}`（无 `rows`）→ 本服务按 `code != 200` 归一为 `UpstreamError`。
- 本服务实现：`Seko.PointsLogs`（`seko.go`）→ `GET /admin/points/logs?account=&limit=`（`panel_accounts.go`）。
