package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"saver/internal/api"
	"saver/internal/download"
	"saver/internal/registry"
)

const (
	defaultAddress         = "127.0.0.1:8080"
	defaultMaxDownloads    = 2
	defaultDownloadTimeout = time.Hour
	defaultShutdownTimeout = 30 * time.Second
)

type config struct {
	Address         string
	MaxDownloads    int
	DownloadTimeout time.Duration
	ShutdownTimeout time.Duration
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	configuration, err := loadConfig(os.Getenv)
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := healthcheck(configuration.Address); err != nil {
			logger.Error("healthcheck failed", "error", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, configuration, logger); err != nil {
		logger.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

func loadConfig(getenv func(string) string) (config, error) {
	result := config{
		Address:         defaultAddress,
		MaxDownloads:    defaultMaxDownloads,
		DownloadTimeout: defaultDownloadTimeout,
		ShutdownTimeout: defaultShutdownTimeout,
	}
	if value := getenv("SAVER_ADDRESS"); value != "" {
		result.Address = value
	}
	if _, err := healthcheckURL(result.Address); err != nil {
		return config{}, fmt.Errorf("SAVER_ADDRESS: %w", err)
	}

	var err error
	if result.MaxDownloads, err = positiveInt(getenv("SAVER_MAX_DOWNLOADS"), defaultMaxDownloads); err != nil {
		return config{}, fmt.Errorf("SAVER_MAX_DOWNLOADS: %w", err)
	}
	if result.DownloadTimeout, err = positiveDuration(getenv("SAVER_DOWNLOAD_TIMEOUT"), defaultDownloadTimeout); err != nil {
		return config{}, fmt.Errorf("SAVER_DOWNLOAD_TIMEOUT: %w", err)
	}
	if result.ShutdownTimeout, err = positiveDuration(getenv("SAVER_SHUTDOWN_TIMEOUT"), defaultShutdownTimeout); err != nil {
		return config{}, fmt.Errorf("SAVER_SHUTDOWN_TIMEOUT: %w", err)
	}
	return result, nil
}

func positiveInt(value string, fallback int) (int, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < 1 {
		return 0, fmt.Errorf("must be a positive integer, got %q", value)
	}
	return parsed, nil
}

func positiveDuration(value string, fallback time.Duration) (time.Duration, error) {
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("must be a positive duration, got %q", value)
	}
	return parsed, nil
}

func healthcheckURL(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("must be a TCP host and port: %w", err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", fmt.Errorf("port must be between 1 and 65535, got %q", port)
	}
	ip := net.ParseIP(host)
	if host != "" && !strings.EqualFold(host, "localhost") && (ip == nil || (!ip.IsLoopback() && !ip.IsUnspecified())) {
		return "", fmt.Errorf("listen host must be localhost, loopback, or wildcard, got %q", host)
	}
	trimmedHost := host
	if host == "" || (ip != nil && ip.IsUnspecified()) {
		trimmedHost = "127.0.0.1"
	}
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(trimmedHost, port), Path: "/api/v1/health"}
	return target.String(), nil
}

func run(ctx context.Context, configuration config, logger *slog.Logger) error {
	handlerConfig := api.DefaultConfig()
	handlerConfig.DownloadTimeout = configuration.DownloadTimeout
	handler := api.New(
		registry.NewClient(),
		download.NewStore(60*time.Second, configuration.MaxDownloads),
		logger,
		handlerConfig,
	)
	server := &http.Server{
		Addr:              configuration.Address,
		Handler:           handler,
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		// Archive handlers set a precise per-download write deadline.
		WriteTimeout: 0,
	}
	listener, err := net.Listen("tcp", configuration.Address)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", configuration.Address, err)
	}
	logger.Info("container image saver listening", "address", listener.Addr().String())
	return serve(ctx, server, listener, configuration.ShutdownTimeout, logger)
}

func serve(ctx context.Context, server *http.Server, listener net.Listener, shutdownTimeout time.Duration, logger *slog.Logger) error {
	serveErrors := make(chan error, 1)
	go func() {
		serveErrors <- server.Serve(listener)
	}()

	select {
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		logger.Info("shutting down server")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = server.Close()
	}
	serveErr := <-serveErrors
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	if shutdownErr != nil {
		return fmt.Errorf("graceful shutdown: %w", shutdownErr)
	}
	return nil
}

func healthcheck(address string) error {
	target, err := healthcheckURL(address)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("health endpoint returned %s", response.Status)
	}
	return nil
}
