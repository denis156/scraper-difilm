// Command server runs the scraper-difilm HTTP service.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/denis156/scraper-difilm/internal/config"
	"github.com/denis156/scraper-difilm/internal/httpx"
	"github.com/denis156/scraper-difilm/internal/provider"
	"github.com/denis156/scraper-difilm/internal/provider/vidlink"
	"github.com/denis156/scraper-difilm/internal/provider/vidrock"
	"github.com/denis156/scraper-difilm/internal/provider/vidsrc"
	"github.com/denis156/scraper-difilm/internal/server"
	"github.com/denis156/scraper-difilm/internal/stream"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(logger)

	client := httpx.NewClient()
	signer := stream.NewSigner(cfg.SigningKey)
	linker := stream.NewLinker(signer, cfg.PublicBaseURL, cfg.StreamURLTTL)

	vid, err := vidlink.New(vidlink.Config{
		BaseURL: cfg.VidlinkBaseURL,
		Client:  client,
		Linker:  linker,
	})
	if err != nil {
		return err
	}

	vidsrcProvider, err := vidsrc.New(vidsrc.Config{
		BaseURL: cfg.VidsrcBaseURL,
		Client:  client,
		Linker:  linker,
	})
	if err != nil {
		return err
	}

	vidrockProvider, err := vidrock.New(vidrock.Config{
		BaseURL: cfg.VidrockBaseURL,
		Client:  client,
		Linker:  linker,
	})
	if err != nil {
		return err
	}

	providers := []provider.Provider{vid, vidsrcProvider, vidrockProvider}
	providerNames := []string{vid.Name(), vidsrcProvider.Name(), vidrockProvider.Name()}
	srv, err := server.New(cfg, providers, vid.Name(), signer, linker, client, logger)
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      0, // streamed media responses may run for hours
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting scraper-difilm",
			"addr", cfg.Addr,
			"providers", providerNames,
			"default_provider", vid.Name(),
			"cache_ttl", cfg.CacheTTL.String(),
			"provider_timeout", cfg.ProviderTimeout.String(),
			"stream_url_ttl", cfg.StreamURLTTL.String(),
			"public_base_url_set", cfg.PublicBaseURL != "",
			"cors_origins", len(cfg.AllowedOrigins),
		)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
			return err
		}
		return nil
	}
}
