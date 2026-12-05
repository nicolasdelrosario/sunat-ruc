package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sync/semaphore"
)

const staleTTL = 7 * 24 * time.Hour

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := http.Client{Timeout: 2 * time.Second}
		response, err := client.Get("http://127.0.0.1:" + env("PORT", "8080") + "/health/live")
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return fmt.Errorf("health HTTP %d", response.StatusCode)
		}
		return nil
	}
	dataDir, err := filepath.Abs(env("DATA_DIR", "./data"))
	if err != nil {
		return err
	}
	if len(os.Args) == 2 && os.Args[1] == "token" {
		token, err := loadAPIToken(dataDir, os.Getenv("API_TOKEN"), false)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, token)
		return err
	}
	ttl, err := time.ParseDuration(env("SUNAT_CACHE_TTL", "24h"))
	if err != nil || ttl < time.Minute || ttl > staleTTL {
		return errors.New("SUNAT_CACHE_TTL debe estar entre 1m y 168h")
	}
	timeout, err := time.ParseDuration(env("SUNAT_TIMEOUT", "30s"))
	if err != nil || timeout < time.Second || timeout > 30*time.Second {
		return errors.New("SUNAT_TIMEOUT debe estar entre 1s y 30s")
	}
	retries, err := strconv.Atoi(env("SUNAT_RETRIES", "1"))
	if err != nil || retries < 0 || retries > 1 {
		return errors.New("SUNAT_RETRIES debe ser 0 o 1")
	}
	online, err := strconv.ParseBool(env("SUNAT_ONLINE", "true"))
	if err != nil {
		return errors.New("SUNAT_ONLINE debe ser true o false")
	}
	gatewayURL, gatewayKey := os.Getenv("SUNAT_GATEWAY_URL"), os.Getenv("SUNAT_GATEWAY_API_KEY")
	if err := validateGatewayConfig(gatewayURL, gatewayKey); err != nil {
		return err
	}
	if err = os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	token, err := loadAPIToken(dataDir, os.Getenv("API_TOKEN"), true)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store := openPadron(ctx, dataDir)
	cache := redisCache{address: env("REDIS_ADDR", "127.0.0.1:6379")}
	service := api{token: token, padron: store, cache: cache, ttl: ttl, timeout: timeout, limiter: semaphore.NewWeighted(4)}
	if online {
		service.online = sunatOnline(publicSUNATURL, nil, retries)
		if gatewayURL != "" {
			service.gateway = gatewayOnline(gatewayURL, gatewayKey, nil)
		}
	}
	server := &http.Server{
		Addr:    net.JoinHostPort(env("LISTEN_HOST", "127.0.0.1"), env("PORT", "8080")),
		Handler: service.handler(), ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout: timeout + 5*time.Second, IdleTimeout: 30 * time.Second,
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	importDone := make(chan struct{})
	go func() {
		defer close(importDone)
		store.refresh(ctx, os.Getenv("PADRON_ARCHIVE_DIR"), publicPadronURL)
	}()
	defer func() {
		stop()
		<-importDone
		store.close()
	}()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			server.Close()
		}
	}()
	log.Printf("API escuchando en %s", listener.Addr())
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		<-shutdownDone
		return nil
	}
	return err
}

func loadAPIToken(dataDir, configured string, create bool) (string, error) {
	if configured != "" {
		if len(configured) < 24 {
			return "", errors.New("API_TOKEN debe tener al menos 24 caracteres")
		}
		return configured, nil
	}
	path := filepath.Join(dataDir, "api-token")
	stored, err := os.ReadFile(path)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := createAPIToken(path); err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("guardar token de API: %w", err)
		}
		stored, err = os.ReadFile(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("inicia la API para generar el token")
	}
	if err != nil {
		return "", fmt.Errorf("leer token de API: %w", err)
	}
	if decoded, err := hex.DecodeString(string(stored)); err != nil || len(decoded) != 32 {
		return "", errors.New("el token persistido es inválido")
	}
	return string(stored), nil
}

func createAPIToken(path string) error {
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".api-token-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(hex.EncodeToString(entropy[:]))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	// Publish the complete token without replacing a concurrent startup's token.
	return os.Link(file.Name(), path)
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
