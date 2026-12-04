package server_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"gitslice.io/gitslice/server"
)

func ExampleConfigFromEnv() {
	// ConfigFromEnv reads GITSLICE_* environment variables and fills defaults
	// for any unset fields.
	prev, hadPrev := os.LookupEnv("GITSLICE_GRPC_ADDR")
	_ = os.Unsetenv("GITSLICE_GRPC_ADDR")
	defer func() {
		if hadPrev {
			_ = os.Setenv("GITSLICE_GRPC_ADDR", prev)
		}
	}()

	cfg := server.ConfigFromEnv()
	fmt.Println(cfg.Network.GRPCAddr)
	// Output:
	// 127.0.0.1:50051
}

func ExampleRun() {
	cfg := server.ConfigFromEnv()
	if err := cfg.Validate(); err != nil {
		log.Fatal(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := server.Run(ctx, cfg); err != nil {
		log.Fatal(err)
	}
}
