# seko2api · ai-prod 运维说明

公网入口：**https://seko.1task.cn**（管理面板 **/panel**） 　本机回环：`127.0.0.1:39087` → 容器 `8790`
源：github.com/rsfree/seko2api 　宿主：ai-prod = `154.40.45.22`（经 jump 跳板：`ssh jump 'ssh ai-prod ...'`）

## 目录

```
/opt/seko2api/
├── docker-compose.yml     # 镜像部署声明（端口只绑回环）
├── .env                   # SEKO2API_IMAGE_TAG=0.5.x（钉具体版本，回滚改这里）
├── conf/
│   └── config.json        # 生产配置（api_keys + 账号池 token；600，属主 65532）—— 目录挂载
├── data/                  # ark_tasks.json + artifacts/ + panel_state.json（面板账号/禁用名单/模型重定向；700，属主 65532）
└── nginx/                 # 站点配置与签发脚本（真源在仓库 deploy/ai-prod/nginx/）
```

## 日常操作

```bash
cd /opt/seko2api

docker compose ps                      # 状态（镜像为 distroless，无内置 healthcheck）
docker logs --tail 50 seko2api         # 日志
curl -s --noproxy '*' http://127.0.0.1:39087/healthz   # 存活（恒 200；含版本/账号/模型）
```

## 升级（CI 出镜像后）

镜像由仓库 `release` workflow 在 push main / 打 tag 时构建推送，tag 为
`<版本>`（无 v 前缀）/ `latest` / `sha-<7位>`。**回滚靠版本或 sha tag，不靠 latest**：

```bash
cd /opt/seko2api
sed -i 's/^SEKO2API_IMAGE_TAG=.*/SEKO2API_IMAGE_TAG=0.5.12/' .env
docker compose pull && docker compose up -d
curl -s --noproxy '*' http://127.0.0.1:39087/healthz
```

## 证书

```bash
bash /opt/seko2api/nginx/apply-https.sh    # 幂等：DNS 预检 → ACME 签发 → 投 :443 → 矩阵断言
```

## 面板鉴权（Basic Auth）

`SEKO2API_PANEL_AUTH=user:password`（compose 从 `.env` 注入）是可选的 Basic Auth 开关，保护 `/panel`、`/`、`/v1/stats`、`/admin/*`。

**当前线上状态：为空 = 不鉴权（公网直开，与 https://miora2api.1task.cn/panel 一致）**。2026-12-23 与 miora 面板对齐后清空；
此时面板内容（Prompt、产物/签名 URL、请求日志）与写操作（添加/删除/禁用账号、模型重定向、对账）均公网可见可达，需要收紧时设回密码即可：

```bash
# 开启 / 轮换：改 .env 这一行 → docker compose up -d（只重建容器，不重新 pull）
#   SEKO2API_PANEL_AUTH=seko:<password>
# 关闭（当前状态）：清空值
#   SEKO2API_PANEL_AUTH=
grep '^SEKO2API_PANEL_AUTH=' /opt/seko2api/.env | sed 's/=.*/=<hidden-or-empty>/'
```

开启后 `/panel` 走浏览器原生 Basic Auth 弹框（401 + `WWW-Authenticate`）；不能弹框的客户端/内嵌预览会直接显示 401 JSON。
API 面（Bearer `sk-seko`）、`/healthz`、`/files/...`（capability URL）不受 Basic Auth 影响。

## 保留期清理与限流（P1 默认值）

| 配置 | 默认 | 说明 |
|---|---|---|
| `SEKO2API_TASK_RETENTION_DAYS` | 7 | 终态任务 + 转存产物保留天数；过期自动删除（启动扫一次 + 每 10 分钟）；孤儿 `.mp4` 同期限清理 |
| `SEKO2API_TASK_MAX_COUNT` | 2000 | 任务库条数上限；超出从最旧终态任务开始删 |
| `SEKO2API_API_KEY_RATE_LIMIT_RPM` | 600 | 每把 API Key 令牌桶（突发 60）；超限 429 + `Retry-After` |
| `SEKO2API_MAX_WAITING_REQUESTS` | 32 | 等待账号槽位的请求上限；超出立即 429 + `Retry-After: 5` |

负数 = 关闭对应开关。日志里 `retention: purged ...` 为清扫记录。

## 每日登录积分自动领取（v0.5.9，默认开启）

- 每天北京时间（UTC+8）0 点后，后台最迟 ~30s 内为全部账号调上游 `points/tasks/complete`（`taskType=login`）领取当日 10 分（当日 23:59:59 清零）；启动即补领。
- 开关：`SEKO2API_DAILY_LOGIN_AUTO`（默认 `1`；`.env` 里设 `0` 关闭）。
- 日志关键字：`daily-login <账号>: claimed today's login points` / `already claimed today` / 失败与下次重试间隔。
- 面板账号池每行显示「每日签到」状态，`领取今日积分` 按钮 = `POST /admin/accounts/claim-daily`（已领跳过、失败立即重试）。
- 上游接口事实见 `docs/upstream/seko-daily-login.md`。

## 面板可写状态（panel_state.json，v0.5.10）

面板「添加账号 / 禁用 / 启用 / 删除」「模型重定向」只写 `/data/panel_state.json`（挂载卷内，0600，原子写；**不改 conf/config.json**）。
备份/迁移带上它；删掉它 = 回到「只有 config 账号 + 无重定向规则」的状态（config 账号不受影响）。

## 配置要点

- `SEKO2API_LISTEN=0.0.0.0:8790` 由 compose 注入（覆盖 config 里的 `127.0.0.1`），宿主只暴露 `127.0.0.1:39087`。
- `artifact_base_url: "https://seko.1task.cn"` —— 转存产物的 capability URL 基址。
- 账号池 `accounts[]`：每个账号需要至少一条画布（`canvas_id` 留空时服务启动后首次用到会取列表第一条；
  零画布的账号会导致该账号的生图/视频请求失败，先在网页端用该账号建一个画布或调 `POST /seko-api/seko-canvas/v1/canvas`）。
- `api_keys` 约定 `sk-` + 二级域名：本服务为 `sk-seko`。
