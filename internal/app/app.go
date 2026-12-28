package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/redis/go-redis/v9"
	"github.com/scylladb/gocqlx/v3"

	"github.com/StrafeChat/equinox/internal/cluster"
	"github.com/StrafeChat/equinox/internal/config"
	"github.com/StrafeChat/equinox/internal/db"
	"github.com/StrafeChat/equinox/internal/federation"
	"github.com/StrafeChat/equinox/internal/logger"
	"github.com/StrafeChat/equinox/internal/mail"
	"github.com/StrafeChat/equinox/internal/middleware"
	"github.com/StrafeChat/equinox/internal/modules/auth"
	"github.com/StrafeChat/equinox/internal/modules/botstats"
	"github.com/StrafeChat/equinox/internal/modules/media"
	"github.com/StrafeChat/equinox/internal/routes"
)

type App struct {
	Config *config.Config
	Fiber  *fiber.App
	Scylla gocqlx.Session
	Redis  *redis.Client
	// releaseNode gives back the snowflake node id lease at shutdown.
	releaseNode func()
	botStats    *botstats.Recorder
}

func New(cfg *config.Config) (*App, error) {
	bodyLimit := cfg.HTTP.BodyLimitKB * 1024
	if bodyLimit <= 0 {
		bodyLimit = 1024 * 1024
	}
	fiberCfg := fiber.Config{
		BodyLimit: int(bodyLimit),
		// Without these a connection may hold a worker forever: a client that sends a
		// request header and then nothing, or never reads its response. The read timeout
		// covers the whole request including a full-size attachment body on a slow link.
		ReadTimeout:  2 * time.Minute,
		WriteTimeout: time.Minute,
		IdleTimeout:  45 * time.Second,
		// Room for the longest request line the API is sent: an image proxy address carries
		// its source URL (up to 2 KB) base64url-encoded, past fasthttp's 4 KB default once a
		// browser's headers are added.
		ReadBufferSize: 16 * 1024,
		// An error nothing handled must not reach the client as text: a gocql or Redis
		// message names tables and hosts. Fiber's own *fiber.Error values (404, 405, 413,
		// ...) are safe and kept as JSON; anything else - including a recovered panic -
		// becomes a generic 500 and is logged here with the real cause.
		ErrorHandler: func(c fiber.Ctx, err error) error {
			var fe *fiber.Error
			if errors.As(err, &fe) && fe.Code < http.StatusInternalServerError {
				return c.Status(fe.Code).JSON(fiber.Map{"error": fe.Message})
			}
			logger.Err("http", err, map[string]any{"method": c.Method(), "path": middleware.RedactPath(c.Path())})
			return c.Status(http.StatusInternalServerError).JSON(fiber.Map{"error": "internal error"})
		},
	}
	if len(cfg.HTTP.TrustedProxies) > 0 {
		// Behind Caddy/nginx the TCP peer is always the proxy; take the client address
		// from X-Forwarded-For, but only when the request really came from one of the
		// configured proxies (anyone else could set the header to dodge rate limits).
		fiberCfg.ProxyHeader = fiber.HeaderXForwardedFor
		fiberCfg.TrustProxy = true
		for _, p := range cfg.HTTP.TrustedProxies {
			switch strings.ToLower(p) {
			case "loopback":
				fiberCfg.TrustProxyConfig.Loopback = true
			case "linklocal":
				fiberCfg.TrustProxyConfig.LinkLocal = true
			case "private":
				fiberCfg.TrustProxyConfig.Private = true
			default:
				fiberCfg.TrustProxyConfig.Proxies = append(fiberCfg.TrustProxyConfig.Proxies, p)
			}
		}
	}
	fiber := fiber.New(fiberCfg)

	scylla, err := db.NewScylla(cfg.Database.Scylla)
	if err != nil {
		return nil, err
	}

	redis := db.NewRedis(cfg.Database.Redis)
	if cfg.App.ScyllaLeases {
		cluster.SetScyllaLeaseAuthority(scylla)
	}
	if cfg.App.ScyllaAuthState {
		cluster.SetScyllaAuthStateAuthority(scylla)
	}
	if cfg.App.ScyllaLimits {
		cluster.SetScyllaLimitsAuthority(scylla)
	}
	if cfg.App.ScyllaVoiceRouting {
		cluster.SetScyllaVoiceRoutingAuthority(scylla)
	}
	if cfg.App.ScyllaEventBus {
		cluster.SetScyllaEventBusAuthority(scylla)
		// Message recovery clears a message's marker once its event is durable, so it has to
		// wait for each one; nothing else does.
		if !cfg.Stargate.MessageRecovery {
			cluster.ScyllaEventBusAuthority().Start(context.Background())
		}
	}

	// Before anything makes an id: this process's snowflake node id, leased so no other API
	// replica makes ids with the same one (internal/cluster).
	nodes := cluster.SnowflakeNodes{Fixed: cfg.App.SnowflakeNode}
	if cfg.App.SnowflakeRange != "" {
		lo, hi, err := cluster.ParseSnowflakeRange(cfg.App.SnowflakeRange)
		if err != nil {
			return nil, err
		}
		nodes = cluster.SnowflakeNodes{Lo: lo, Hi: hi, Ranged: true}
	}
	leaseCtx, stopLease := context.WithCancel(context.Background())
	var releaseNode func()
	if cfg.App.ScyllaIDAuthority {
		releaseNode, err = cluster.InitSnowflakeScylla(leaseCtx, scylla, nodes)
	} else {
		releaseNode, err = cluster.InitSnowflake(leaseCtx, redis, cfg.Database.Redis.CachePrefix, nodes)
	}
	if err != nil {
		stopLease()
		return nil, err
	}

	app := &App{
		Config: cfg,
		Fiber:  fiber,
		Scylla: scylla,
		Redis:  redis,
		releaseNode: func() {
			stopLease()
			releaseNode()
		},
	}

	if err := app.register(); err != nil {
		return nil, err
	}

	return app, nil
}

func (a *App) register() error {
	a.Fiber.Use(recover.New(recover.Config{EnableStackTrace: a.Config.Log.Level == logger.LevelDebug}))
	a.Fiber.Use(middleware.SecurityHeaders())
	a.Fiber.Use(middleware.CORS(a.Config.HTTP.CORSOrigins))
	a.Fiber.Use(middleware.RequestLog())

	// The image proxy embeds' pictures are served through. Without it (switched off, or no
	// key to sign with) embeds carry no proxy URLs and clients ask before loading a picture.
	keyCtx, cancelKey := context.WithTimeout(context.Background(), 10*time.Second)
	mediaSvc, err := media.New(keyCtx, a.Config, a.Redis)
	cancelKey()
	if err != nil {
		logger.Warn("media", "image proxy disabled: %v", err)
		mediaSvc = nil
	}
	// A song's album art reaches clients only through the proxy; with it off they get none.
	if mediaSvc != nil {
		auth.ActivityArtURL = mediaSvc.ProxyURL
	}

	var fed *federation.Service
	if a.Config.Federation.Enabled {
		var err error
		fed, err = federation.New(a.Config, a.Scylla, a.Redis)
		if err != nil {
			return fmt.Errorf("federation: %w", err)
		}
		if mediaSvc != nil {
			fed.SetMediaSigner(mediaSvc)
		}
	}

	// A nil interface, not a nil *mail.SMTP in an interface - route setup tests the
	// interface against nil to decide whether email features exist.
	var mailer mail.Mailer
	if a.Config.Mail.Enabled {
		m, err := mail.NewSMTP(a.Config.Mail)
		if err != nil {
			return fmt.Errorf("mail: %w", err)
		}
		mailer = m
		policy := "verification optional"
		if a.Config.Mail.VerificationRequired {
			policy = "verification required to sign in"
		}
		logger.Info("mail", "sending through %s:%d (%s) as %s - %s", a.Config.Mail.Host, a.Config.Mail.Port, a.Config.Mail.TLS, a.Config.Mail.From, policy)
	}

	a.botStats = botstats.NewRecorder(botstats.NewStore(a.Scylla))
	a.botStats.Start(context.Background())
	routes.SetupRoutes(routes.Deps{
		App:        a.Fiber,
		Config:     a.Config,
		Scylla:     a.Scylla,
		Redis:      a.Redis,
		Federation: fed,
		Mailer:     mailer,
		Media:      mediaSvc,
		BotStats:   a.botStats,
	})
	// Resume the outbox only after route setup has wired the services it calls.
	// In particular, queued announcements need the current follower permissions.
	if fed != nil {
		fed.StartMaintenance(context.Background())
	}
	return nil
}

func (a *App) Start() error {
	addr := fmt.Sprintf(":%s", a.Config.HTTP.Port)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)
	errc := make(chan error, 1)
	go func() { errc <- a.Fiber.Listen(addr) }()
	select {
	case err := <-errc:
		if a.releaseNode != nil {
			a.releaseNode()
		}
		a.Scylla.Close()
		_ = a.Redis.Close()
		return err
	case <-stop:
	}

	logger.Info("server", "stopping...")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Drain in-flight HTTP requests before closing ScyllaDB and Redis so active
	// handlers don't fail mid-flight during deploys or restarts.
	err := a.Fiber.ShutdownWithContext(ctx)
	if bus := cluster.ScyllaEventBusAuthority(); bus != nil {
		bus.Flush(ctx)
	}
	a.botStats.Flush(ctx)
	if a.releaseNode != nil {
		a.releaseNode()
	}
	a.Scylla.Close()
	_ = a.Redis.Close()

	return err
}
