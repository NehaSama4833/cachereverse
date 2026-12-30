// Command cachereverse is a reverse proxy that sends LLM requests to the
// backend most likely to have their prompt cached.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/NehaSama4833/cachereverse/internal/policy"
	"github.com/NehaSama4833/cachereverse/internal/proxy"
)

func main() {
	var (
		listen      = flag.String("listen", "127.0.0.1:8080", "address to serve on")
		backends    = flag.String("backends", "", "comma separated host:port list")
		name        = flag.String("policy", "prefix-bounded", strings.Join(policy.Names, ", "))
		blockBytes  = flag.Int("block-bytes", 256, "prefix index block size")
		indexBlocks = flag.Int("index-blocks", 1024, "blocks remembered per backend; match this to its cache")
		loadFactor  = flag.Float64("load-factor", 1.25, "prefix-bounded: how far above mean load a backend may go")
		tokensPerS  = flag.Float64("tokens-per-second", 400, "prefix-load-aware: prefill speed of a backend")
		requestS    = flag.Float64("request-seconds", 0.5, "prefix-load-aware: cost of one request queued ahead")
		slots       = flag.Int("slots", 4, "prefix-load-aware: requests a backend serves at once")
		health      = flag.Duration("health-interval", time.Second, "0 turns health checks off")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, "cachereverse:", err)
		os.Exit(1)
	}
	if *backends == "" {
		fail(fmt.Errorf("-backends is required"))
	}
	p, err := policy.New(*name, policy.Config{LoadFactor: *loadFactor, TokensPerSecond: *tokensPerS,
		RequestSeconds: *requestS, Slots: *slots})
	if err != nil {
		fail(err)
	}
	s, err := proxy.New(proxy.Config{Backends: strings.Split(*backends, ","), Policy: p, PolicyName: *name,
		BlockBytes: *blockBytes, IndexBlocks: *indexBlocks, HealthInterval: *health, Logger: log})
	if err != nil {
		fail(err)
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		fail(err)
	}
	log.Info("listening", "addr", l.Addr().String(), "policy", *name, "backends", *backends)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := s.Shutdown(grace); err != nil {
			log.Warn("shutdown cut requests short", "err", err)
		}
	}()
	if err := s.Serve(l); err != nil {
		fail(err)
	}
	<-stopped
}
