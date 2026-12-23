package main

// seko2api — 把商汤 Seko（seko.sensetime.com）网页端「无限画布」的生图 / 生视频接口反代成标准协议。
//
//	/images   POST /v1/images/generations（OpenAI Images 风格，NB3 文生图）
//	视频      POST /v1/videos + GET /v1/videos/{id}[/content]（自定义异步任务面，v0.2）
//	视频      POST/GET/DELETE /api/v3/contents/generations/tasks（火山方舟 Seedance 原生协议面，v0.3；v0.4 起带产物转存 + usage.points）
//
// 单体二进制，零 JS/浏览器运行时：请求加密层直接用 wazero 跑站点自己的 wasm（见 crypto.go）。
//
//	seko2api -config ./config.json

import (
	"context"
	_ "embed"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed assets/seko_wasm_20260909123627_bg.wasm
var sekoWasm []byte

func main() {
	cfgPath := flag.String("config", envOr("SEKO2API_CONFIG", "./config.json"), "path to config.json")
	flag.Parse()

	log.SetFlags(log.LstdFlags)
	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	wc, err := NewWasmCrypto(ctx, sekoWasm, "seko.sensetime.com", "https://seko.sensetime.com")
	if err != nil {
		log.Fatalf("init crypto wasm: %v", err)
	}
	// 自检：加密一次确认 wasm 宿主胶水工作正常（不碰网络）
	if _, _, err := wc.Encrypt(`{"ping":1}`); err != nil {
		log.Fatalf("crypto self-test failed: %v", err)
	}

	sk := NewSeko(wc)
	svc, err := NewService(cfg, sk)
	if err != nil {
		log.Fatalf("init service: %v", err)
	}
	cancelCallbacks := svc.startBackground(ctx)
	defer cancelCallbacks()

	srv := newHTTPServer(cfg, svc)
	go func() {
		log.Printf("seko2api %s listening on %s (accounts=%d models=%d)", serviceVersion, cfg.Listen, len(cfg.Accounts), len(Models))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()
	<-ctx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Printf("http shutdown: %v", err)
		_ = srv.Close()
	}
	cancel()
	// 三次 5 秒投递加两次 200ms 退避，独立于 HTTP 排空期限。
	drainCtx, stopDrain := context.WithTimeout(context.Background(), 16*time.Second)
	defer stopDrain()
	done := make(chan struct{})
	go func() {
		svc.jobs.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-drainCtx.Done():
		log.Printf("background shutdown: %v", drainCtx.Err())
	}
	log.Printf("bye")
}

// newHTTPServer 组装 HTTP 服务（独立函数便于测试超时配置）。
//
// 超时（P1）：ReadHeaderTimeout 10s / ReadTimeout 30s（慢速 body 不能长占连接）/ IdleTimeout 90s；
// WriteTimeout 故意为 0——同步生图最长可到 generation_timeout_s（默认 420s）。
func newHTTPServer(cfg *Config, svc *Service) *http.Server {
	routes := svc.Routes()
	return &http.Server{
		Addr: cfg.Listen,
		// HTTP 排空超时时，在途请求仍可能启动回调，等待期间不能让 jobs 提前归零。
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			svc.jobs.Add(1)
			defer svc.jobs.Done()
			routes.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
}

// 停止轮询和刷新时，在途 HTTP 请求仍可能产生终态回调，留到排空结束再取消。
func (svc *Service) startBackground(ctx context.Context) context.CancelFunc {
	if err := svc.ark.recoverCallbackClaims(); err != nil {
		log.Printf("ark callback recovery failed: %v", err)
	}
	svc.background = ctx
	callbackCtx, cancel := context.WithCancel(context.Background())
	svc.callbackCtx = callbackCtx
	svc.startArkWorker(ctx)
	// 保留期清理：与 worker 是否开启无关；随 ctx 退出（不纳入 jobs.Wait，避免拖住排空）。
	go svc.retentionLoop(ctx)
	// 每日登录积分自动领取（daily.go）：默认开启（daily_login_auto=false 关闭）；同样不纳入 jobs.Wait。
	if svc.cfg.DailyLoginAutoEnabled() && svc.sk != nil && svc.sk.WC != nil {
		go svc.dailyLoginLoop(ctx)
	}
	return cancel
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
