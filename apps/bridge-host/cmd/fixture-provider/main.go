// Command fixture-provider is the test fixture network's fake provider (internal/testconnector/
// provider), for check stacks only: the fixture bridge host's socket and HTTP requests go to it,
// and it records what crosses (ADR 0016 of the v2 repository, phase 3 slice 3c). Only images
// built with WITH_FIXTURE=1 have it.
//
//	PROVIDER_SOCKET_ADDR (default 0.0.0.0:8640)  the socket
//	PROVIDER_HTTP_ADDR   (default 0.0.0.0:8641)  uploads and login steps
//	PROVIDER_DIR         (default /fixture/provider) its record (state.json) and switches
package main

import (
	"context"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/rs/zerolog"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/testconnector/provider"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func main() {
	log := zerolog.New(os.Stderr).With().Timestamp().Str("component", "fixture-provider").Logger()
	dir := env("PROVIDER_DIR", "/fixture/provider")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Fatal().Err(err).Msg("Can't make the provider's folder")
	}
	socket, err := net.Listen("tcp", env("PROVIDER_SOCKET_ADDR", "0.0.0.0:8640"))
	if err != nil {
		log.Fatal().Err(err).Msg("Can't listen on the socket")
	}
	web, err := net.Listen("tcp", env("PROVIDER_HTTP_ADDR", "0.0.0.0:8641"))
	if err != nil {
		log.Fatal().Err(err).Msg("Can't listen for HTTP")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Info().Str("socket", socket.Addr().String()).Str("http", web.Addr().String()).Msg("Fixture provider running")
	provider.New(dir).Serve(ctx, socket, web)
}
