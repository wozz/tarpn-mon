package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"tarpn-threads/internal/api"
	"tarpn-threads/internal/config"
	"tarpn-threads/internal/store"
	"tarpn-threads/internal/syncer"
	"tarpn-threads/internal/transport"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "bridge":
			os.Exit(runBridge(os.Args[2:]))
		case "version", "--version", "-version":
			fmt.Printf("tarpn-threads %s\n", version)
			return
		}
	}

	cfgPath := flag.String("config", "/etc/tarpn-threads/config.json", "path to JSON config file")
	debug := flag.Bool("debug", false, "enable debug logging")
	flag.Parse()

	level := slog.LevelInfo
	if *debug || os.Getenv("TARPN_THREADS_DEBUG") == "1" {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.DBPath, cfg.NodeCall)
	if err != nil {
		log.Error("failed to open sqlite store", "path", cfg.DBPath, "err", err)
		os.Exit(1)
	}
	defer st.Close()

	tr := transport.NewLinBPQTransport(cfg.LinBPQ, log)
	sy := syncer.New(st, tr, cfg.Peers, cfg.SyncerOptions(), log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := sy.Start(ctx); err != nil {
		log.Error("failed to start syncer", "err", err)
		os.Exit(1)
	}
	defer sy.Stop()

	srv := api.New(st, sy, cfg.DefaultAuthor, log)
	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Info("tarpn-threads started",
			"version", version,
			"node", st.LocalNode(),
			"epoch", st.Epoch(),
			"http", cfg.HTTPAddr,
			"cmdport_tcp", cfg.LinBPQ.ListenAddr,
			"cmdport_unix", cfg.LinBPQ.ListenUnix,
			"discovery_mode", sy.DiscoveryMode(),
			"configured_peers", len(cfg.Peers),
		)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server error", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down tarpn-threads")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutCtx)
}

// runBridge relays xinetd stdin/stdout to the running tarpn-threads daemon's Unix socket
// (or loopback TCP address). Installed as /usr/tarpn/sbin/tchat on stock TARPN nodes so
// /etc/inetd.conf and bpq32.cfg never need to be edited and tarpn update cannot overwrite it.
func runBridge(args []string) int {
	fs := flag.NewFlagSet("bridge", flag.ExitOnError)
	sock := fs.String("socket", "/run/tarpn-threads/tchat.sock", "path to daemon Unix socket (or host:port)")
	_ = fs.Parse(args)

	network := "unix"
	target := strings.TrimSpace(*sock)
	if strings.Contains(target, ":") && !strings.HasPrefix(target, "/") {
		network = "tcp"
	}

	conn, err := net.DialTimeout(network, target, 5*time.Second)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "tarpn-threads bridge: daemon unavailable (%v)\r\n", err)
		return 1
	}
	defer conn.Close()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(conn, os.Stdin)
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()

	_, _ = io.Copy(os.Stdout, conn)
	_ = conn.Close()
	wg.Wait()
	return 0
}
