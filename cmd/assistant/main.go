// Command assistant is the A2A runtime for the Datum AI Agent Framework — the
// Go port of the TypeScript assistant service. It loads configuration from the
// environment (same variables as the TS service, except CAPABILITY_DOCS_FIXTURE
// which replaces AGENT_BINDINGS_FIXTURE), wires the HTTP app, and serves it with
// graceful shutdown.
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
	"syscall"
	"time"

	assistanta2a "github.com/milo-os/assistant/internal/a2a"
	"github.com/milo-os/assistant/internal/auth"
	"github.com/milo-os/assistant/internal/config"
	"github.com/milo-os/assistant/internal/logger"
	appmetrics "github.com/milo-os/assistant/internal/metrics"
	"github.com/milo-os/assistant/internal/ratelimit"
	"github.com/milo-os/assistant/internal/server"
	"github.com/milo-os/assistant/internal/taskstore"
	"github.com/milo-os/assistant/internal/tracing"
)

// shutdownGrace bounds the graceful-drain window: after a signal the server
// stops accepting new connections and lets in-flight requests — including
// long-lived SSE streams from SendStreamingMessage — finish within this budget
// before the process exits.
const shutdownGrace = 20 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		// Config errors are user-facing: print the readable message, exit 1.
		return err
	}

	log := logger.New(logger.Level(cfg.LogLevel))

	// Boot-time context: bounds the control-plane client setup so a bad
	// issuer fails fast rather than on the first request.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Tracing: no-op unless OTEL_EXPORTER_OTLP_ENDPOINT is set (see
	// internal/tracing). Safe to call unconditionally — it never dials or
	// blocks startup when unconfigured.
	tracingShutdown, err := tracing.Setup(ctx, "assistant")
	if err != nil {
		return fmt.Errorf("failed to initialize tracing: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracingShutdown(shutdownCtx); err != nil {
			log.Warn("tracing.shutdown.failed", "error", err.Error())
		}
	}()

	authenticator, err := auth.NewAuthenticator(ctx, cfg, log)
	if err != nil {
		return fmt.Errorf("failed to initialize authenticator: %w", err)
	}
	authorizer, err := auth.NewAuthorizer(cfg, log)
	if err != nil {
		return fmt.Errorf("failed to initialize authorizer: %w", err)
	}

	// Durable task store when a conversation store URL is configured (the two
	// share the same database); in-memory otherwise (dev). Fails boot on an
	// unreachable database — a service configured for durable tasks must not
	// silently forget them across restarts.
	var durableTasks *taskstore.PostgresStore
	taskStoreCleanup := func() {}
	if cfg.ConversationStoreURL != "" {
		durableTasks, err = taskstore.NewPostgresStore(ctx, cfg.ConversationStoreURL, log)
		if err != nil {
			return fmt.Errorf("failed to initialize task store: %w", err)
		}
		taskStoreCleanup = durableTasks.Close
	}

	// One shared Metrics instance for the whole process: injected into the
	// agent runner below (conversation/tool/model/compaction/gap-report
	// telemetry) and into server.Deps (HTTP telemetry) so both land on the
	// same /metrics registry — see internal/metrics's package doc.
	metrics := appmetrics.New()

	runner, convStore, runnerCleanup, err := newAgentRunner(ctx, cfg, log, metrics)
	if err != nil {
		return fmt.Errorf("failed to initialize agent runner: %w", err)
	}
	defer runnerCleanup()
	defer taskStoreCleanup()

	chatLimiter, chatLimiterCleanup, err := newChatLimiter(ctx, cfg, log, metrics)
	if err != nil {
		return fmt.Errorf("failed to initialize chat rate limit: %w", err)
	}
	defer chatLimiterCleanup()

	// runner also implements assistanta2a.Compactor (conversationRunner.Compact,
	// see runner.go) over the exact same agent.Conversation instance Run turns
	// against, so this is just exposing existing wiring, not building a second
	// one. The assertion always succeeds today (newAgentRunner's only return
	// type implements it) but is left as an assertion rather than a direct
	// field so a future AgentRunner implementation without compaction support
	// degrades to "compaction unavailable" instead of failing to build.
	compactor, _ := runner.(assistanta2a.Compactor)
	// Same optional-interface shape for the authenticated extended agent card:
	// a runner that can't describe a project's entitlement simply doesn't offer
	// one (the method then answers EXTENDED_AGENT_CARD_NOT_CONFIGURED).
	advertiser, _ := runner.(assistanta2a.SkillAdvertiser)

	deps := server.Deps{
		Config:          cfg,
		Logger:          log,
		Authenticator:   authenticator,
		Authorizer:      authorizer,
		Runner:          runner,
		Compactor:       compactor,
		Renamer:         convStore,
		SkillAdvertiser: advertiser,
		ReadyCheck:      readyCheck(cfg, durableTasks, log),
		Metrics:         metrics,
		ChatLimiter:     chatLimiter,
	}
	if durableTasks != nil {
		deps.TaskStore = durableTasks
	}
	chatTurns := server.NewChatTurns(cfg.ChatTurns, metrics)
	deps.ChatTurns = chatTurns
	app := server.New(deps)

	addr := net.JoinHostPort(cfg.Host, fmt.Sprintf("%d", cfg.Port))
	srv := &http.Server{
		Addr:    addr,
		Handler: app,
		// ReadHeaderTimeout guards slowloris on headers; ReadTimeout bounds the
		// whole request read so a slow-drip body (paired with the middleware's
		// MaxBytesReader size cap) can't tie up a connection indefinitely.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	chatTurns.AttachTo(srv)

	log.Info("server.listening",
		"addr", addr,
		"publicBaseUrl", cfg.PublicBaseURL,
		"controlPlane", cfg.Auth.TokenReviewAPIURL,
		"modelMode", string(cfg.Model.Mode),
		"durableTasks", durableTasks != nil,
		"capabilityDocsFixture", nullable(cfg.CapabilityDocsFixture),
		"capabilityProviderUrl", nullable(cfg.CapabilityProviderURL),
		"personaPromptFile", nullable(cfg.PersonaPromptFile),
		"usageGateway", nullable(cfg.Usage.GatewayURL),
		"chatRateLimit", cfg.ChatRateLimit.Limit,
		"chatRateLimitWindow", cfg.ChatRateLimit.Window.String(),
		"chatMaxRunningTurns", cfg.ChatTurns.MaxRunningPerUser,
		"chatMaxBufferedBytes", cfg.ChatTurns.MaxBufferedBytes,
	)

	// Serve until a signal arrives, then drain in-flight requests.
	serveErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("server error: %w", err)
	case <-ctx.Done():
		log.Info("server.shutdown.begin", "grace", shutdownGrace.String())
		// srv.Shutdown stops accepting new connections and BLOCKS until every
		// in-flight request handler returns (or the grace deadline passes).
		// Because a request is what drives an agent turn, and the usage emitter
		// posts its CloudEvents synchronously WITHIN that turn (no async buffer),
		// draining in-flight requests inherently flushes usage — there is no
		// separate emitter queue to drain. Long-lived SSE streams count as
		// in-flight, so they finish (or are cut at the deadline) here.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		// Portal chat turns run detached from their requests, so the drain
		// above does not wait for them (and AttachTo ended the streams
		// watching them). Give them the rest of the grace period; past it
		// they are canceled and record their end as interrupted. This runs
		// even when Shutdown failed, so no turn is left unrecorded.
		chatTurns.Drain(shutdownCtx)
		if shutdownErr != nil {
			return fmt.Errorf("graceful shutdown failed: %w", shutdownErr)
		}
		log.Info("server.shutdown.done")
		return nil
	}
}

func newChatLimiter(ctx context.Context, cfg *config.Config, log *slog.Logger, metrics *appmetrics.Metrics) (*ratelimit.Limiter, func(), error) {
	if cfg.ChatRateLimit.Limit <= 0 {
		return nil, func() {}, nil
	}
	if cfg.ConversationStoreURL == "" {
		return ratelimit.New(ratelimit.NewMemoryStore(), cfg.ChatRateLimit.Limit, cfg.ChatRateLimit.Window, log, metrics), func() {}, nil
	}
	store, err := ratelimit.NewPostgresStore(ctx, cfg.ConversationStoreURL)
	if err != nil {
		return nil, nil, err
	}
	return ratelimit.New(store, cfg.ChatRateLimit.Limit, cfg.ChatRateLimit.Window, log, metrics), store.Close, nil
}

// readyCheck composes the readiness probe: the durable task store must be
// reachable, and in gateway mode the model gateway must accept a TCP connection.
// A nil result (no durable store, non-gateway mode) means "no external
// dependencies" ⇒ always ready.
func readyCheck(cfg *config.Config, tasks *taskstore.PostgresStore, log *slog.Logger) func(context.Context) error {
	needGateway := cfg.Model.Mode == config.ModelModeGateway && cfg.Model.GatewayURL != ""
	if tasks == nil && !needGateway {
		return nil
	}
	return func(ctx context.Context) error {
		if tasks != nil {
			if err := tasks.Ping(ctx); err != nil {
				return err
			}
		}
		if needGateway {
			if err := dialGateway(ctx, cfg.Model.GatewayURL); err != nil {
				return fmt.Errorf("model gateway unreachable: %w", err)
			}
		}
		return nil
	}
}

// dialGateway is a cheap reachability signal: a bounded TCP connect to the
// gateway host:port. It does not issue a model call (no credentials, no cost) —
// a successful connection is enough to report the dependency reachable.
func dialGateway(ctx context.Context, gatewayURL string) error {
	u, err := url.Parse(gatewayURL)
	if err != nil {
		return fmt.Errorf("invalid GATEWAY_URL: %w", err)
	}
	host := u.Host
	if u.Port() == "" {
		switch u.Scheme {
		case "https":
			host = net.JoinHostPort(u.Hostname(), "443")
		default:
			host = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
