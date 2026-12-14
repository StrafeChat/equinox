package db

import (
	"strings"
	"time"

	"github.com/StrafeChat/equinox/internal/config"
	"github.com/redis/go-redis/v9"
)

func NewRedis(conf config.RedisConfig) *redis.Client {
	addr := conf.Addr
	if addr != "" && !strings.Contains(addr, ":") {
		addr += ":6379"
	}
	poolSize := conf.PoolSize
	if poolSize < 64 {
		poolSize = 100
	}
	opts := &redis.Options{
		Addr:         addr,
		DB:           conf.DB,
		PoolSize:     poolSize,
		MinIdleConns: 16,
		DialTimeout:  3 * time.Second,
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 3 * time.Second,
		PoolTimeout:  3 * time.Second,
	}
	return redis.NewClient(opts)
}
