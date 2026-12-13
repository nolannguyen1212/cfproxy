package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nolannguyen1212/cfproxy/internal/config"
	"github.com/nolannguyen1212/cfproxy/internal/fetch"
	"github.com/nolannguyen1212/cfproxy/internal/proxy"
	"github.com/nolannguyen1212/cfproxy/internal/ratelimit"
	"github.com/nolannguyen1212/cfproxy/internal/solver"
	"github.com/nolannguyen1212/cfproxy/internal/store"
)

func main() {
	configFile := flag.String("config", "configs/config.yaml", "config yaml file")
	flag.Parse()

	log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stderr})

	cfg, err := config.Load(*configFile)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to load config")
	}

	rdb := redis.NewClient(&redis.Options{
		Addr:     cfg.Redis.Address,
		Password: cfg.Redis.Password,
		DB:       cfg.Redis.DB,
	})
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		log.Fatal().Err(err).Msg("failed to connect redis")
	}
	defer rdb.Close()

	var slv *solver.Solver
	if cfg.Solver.Enabled {
		slv = solver.New(rdb, cfg.Solver.Timeout)
	}

	limiter, err := ratelimit.NewFromConfig(rdb, ratelimit.Config{
		Strategy:    cfg.RateLimit.Strategy,
		MaxRequests: cfg.RateLimit.MaxRequests,
		Window:      cfg.RateLimit.Window,
		BucketSize:  cfg.RateLimit.BucketSize,
		RefillRate:  cfg.RateLimit.RefillRate,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("failed to create rate limiter")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	srv := proxy.NewServer(&proxy.ServerConfig{
		Addr:           fmt.Sprintf(":%d", cfg.Port),
		Manager:        proxy.NewManager(cfg.Proxies, cfg.Circuit.FailureThreshold, cfg.Circuit.ResetTimeout),
		FetchClient:    fetch.NewClient(cfg.Fetch.Timeout),
		Store:          store.New(rdb, cfg.Cache.TTL),
		Solver:         slv,
		Limiter:        limiter,
		CacheEnabled:   cfg.Cache.Enabled,
		MaxRetries:     cfg.Fetch.MaxRetries,
		RetryBaseDelay: cfg.Fetch.RetryBaseDelay,
		RetryMaxDelay:  cfg.Fetch.RetryMaxDelay,
	})

	if err := srv.ListenAndServe(ctx); err != nil && ctx.Err() == nil {
		log.Error().Err(err).Msg("server error")
	}

	stop()
	log.Info().Msg("shutdown complete")
}
