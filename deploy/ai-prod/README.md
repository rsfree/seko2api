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
├── data/                  # ark_tasks.json + artifacts/（700，属主 65532）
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
sed -i 's/^SEKO2API_IMAGE_TAG=.*/SEKO2API_IMAGE_TAG=0.5.2/' .env
docker compose pull && docker compose up -d
curl -s --noproxy '*' http://127.0.0.1:39087/healthz
```

## 证书

```bash
bash /opt/seko2api/nginx/apply-https.sh    # 幂等：DNS 预检 → ACME 签发 → 投 :443 → 矩阵断言
```

## 配置要点

- `SEKO2API_LISTEN=0.0.0.0:8790` 由 compose 注入（覆盖 config 里的 `127.0.0.1`），宿主只暴露 `127.0.0.1:39087`。
- `artifact_base_url: "https://seko.1task.cn"` —— 转存产物的 capability URL 基址。
- 账号池 `accounts[]`：每个账号需要至少一条画布（`canvas_id` 留空时服务启动后首次用到会取列表第一条；
  零画布的账号会导致该账号的生图/视频请求失败，先在网页端用该账号建一个画布或调 `POST /seko-api/seko-canvas/v1/canvas`）。
- `api_keys` 约定 `sk-` + 二级域名：本服务为 `sk-seko`。
