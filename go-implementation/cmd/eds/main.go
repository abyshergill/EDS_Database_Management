// Command eds runs the EDS Data Collection web application.
//
//	eds                         start the web server (seeds a fresh database)
//	eds import-legacy <eds.db>  import records from the desktop app's database
//
// Settings come from environment variables; see README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil && v > 0 {
		return v
	}
	return def
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	dbPath := env("EDS_DB_PATH", filepath.Join("data", "eds_web.db"))
	media := &store.Media{Dir: env("EDS_MEDIA_DIR", "media")}
	logDir := env("EDS_LOG_DIR", "logs")

	for _, dir := range []string{filepath.Dir(dbPath), media.Dir, logDir} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	logFile, err := os.OpenFile(filepath.Join(logDir, "eds_web.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer logFile.Close()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logFile), nil)))

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	if len(args) > 0 {
		switch args[0] {
		case "import-legacy":
			if len(args) != 2 {
				return errors.New("usage: eds import-legacy <path/to/eds.db>")
			}
			res, err := st.ImportLegacy(ctx, args[1], media)
			if err != nil {
				return err
			}
			fmt.Printf("Imported %d record(s).\n", res.Imported)
			if res.SkippedImages > 0 {
				fmt.Printf("Skipped %d unreadable image(s).\n", res.SkippedImages)
			}
			return nil
		case "serve":
		default:
			return fmt.Errorf("unknown command %q (use: serve, import-legacy)", args[0])
		}
	}

	if env("EDS_SEED", "1") != "0" {
		if err := st.Seed(ctx, media); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
	}

	cfg := web.DefaultConfig()
	cfg.SecureCookies = env("EDS_SECURE_COOKIES", "0") == "1"
	cfg.SessionTTL = time.Duration(envInt("EDS_SESSION_TIMEOUT_SECONDS", 3600)) * time.Second
	cfg.LoginMaxAttempts = envInt("EDS_LOGIN_MAX_ATTEMPTS", 5)
	cfg.LoginLockout = time.Duration(envInt("EDS_LOGIN_LOCKOUT_SECONDS", 900)) * time.Second

	handler, err := web.New(cfg, st, media)
	if err != nil {
		return err
	}
	addr := env("EDS_ADDR", "127.0.0.1:8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute, // image uploads
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}

	// Drop expired sessions every hour.
	go func() {
		for range time.Tick(time.Hour) {
			st.PurgeExpiredSessions(ctx)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("EDS web app listening", "url", "http://"+addr, "db", dbPath)

	select {
	case err := <-errc:
		return err
	case <-stop:
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}
