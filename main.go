package main

// seko2api — 把商汤 Seko（seko.sensetime.com）网页端的「无限画布」生图接口反代成 OpenAI Images 风格 API。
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
	svc := NewService(cfg, sk)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           svc.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Printf("seko2api %s listening on %s (accounts=%d models=%d)", serviceVersion, cfg.Listen, len(cfg.Accounts), len(Models))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()
	<-ctx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	log.Printf("bye")
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
