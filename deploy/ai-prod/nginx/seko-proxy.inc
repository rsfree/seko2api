# seko2api 反代（回环；鉴权由服务侧 api_keys 承担，nginx 层不做认证）
proxy_pass http://127.0.0.1:39087;
proxy_http_version 1.1;
proxy_set_header Host              $host;
proxy_set_header X-Real-IP         $remote_addr;
proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
# 产物转存拼公开下载 URL（/files/{id}/{sig}/video.mp4）时认这个头
proxy_set_header X-Forwarded-Proto $scheme;

proxy_buffering off;
proxy_cache off;
# 同步生图最长 ~55s（4K ~37s）；generation_timeout_s=420 ⇒ 给 900s 覆盖轮询超时
proxy_read_timeout 900s;
proxy_send_timeout 900s;
# b64_json 响应会大一些；请求体只有 JSON
client_max_body_size 32m;
