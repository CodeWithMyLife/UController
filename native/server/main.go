// Command ucontroller-web is a standalone proxy-core controller panel.
//
// It talks to a mihomo (Clash API compatible) external controller, keeps the
// same data model as the UController app (active / closed connections, grouping
// by process with path sub-groups, large ring buffers, per-second disk
// persistence) and serves a web UI on 127.0.0.1:8099.
//
// It is a pure-Go static binary: run it directly from a shell, or let the
// bundled Magisk module start it at boot.
//
//	go run . -backend http://127.0.0.1:9090 -secret "" \
//	    -listen 127.0.0.1:8099 -data ./data
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	var (
		backend = flag.String("backend", envOr("UCONTROLLER_BACKEND", "http://127.0.0.1:9090"),
			"mihomo external-controller base URL")
		secret = flag.String("secret", envOr("UCONTROLLER_SECRET", ""),
			"external-controller secret")
		listen = flag.String("listen", envOr("UCONTROLLER_LISTEN", "127.0.0.1:8099"),
			"web panel listen address")
		dataDir = flag.String("data", envOr("UCONTROLLER_DATA", "./data"),
			"data directory (journal + snapshot)")
		interval = flag.Int("interval", 1000, "poll interval in milliseconds")
	)
	flag.Parse()

	if err := os.MkdirAll(*dataDir, 0o755); err != nil {
		log.Fatalf("data dir: %v", err)
	}
	absData, _ := filepath.Abs(*dataDir)

	st := NewStore(StoreOptions{
		Backend:  *backend,
		Secret:   *secret,
		DataDir:  absData,
		Interval: time.Duration(*interval) * time.Millisecond,
	})
	if err := st.Load(); err != nil {
		log.Printf("restore state: %v (starting fresh)", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go st.PollLoop(ctx)
	go st.LogLoop(ctx)
	go st.SnapshotLoop(ctx)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           NewRouter(st),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Println("shutting down, flushing state…")
		st.Flush()
		_ = srv.Shutdown(context.Background())
		cancel()
	}()

	fmt.Printf("ucontroller-web listening on http://%s  (backend %s, data %s)\n",
		*listen, *backend, absData)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
