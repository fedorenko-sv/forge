// Command tgbot runs the Forge Telegram approval channel (WP-7) as its own
// process: same approval.Service pipeline as the web UI, hence the same
// R8 guarantees. Enabled only with TELEGRAM_BOT_TOKEN; operator access is
// limited to TELEGRAM_ALLOWED_CHAT_ID (comma-separated chat ids).
//
// Queue backend: shared PostgresRegistry when DATABASE_URL is set (the real
// cross-process queue), in-memory otherwise (dev mode — sees only its own
// enqueues, same caveat as webui pre-wiring; see docs/wps/wp-7-notes.md).
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/registry"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	if cfg.TelegramToken == "" {
		log.Error("TELEGRAM_BOT_TOKEN is empty — nothing to run")
		os.Exit(1)
	}
	// Not in the frozen config env map yet; read directly (docs/PLAN.md WP-7).
	allowed, err := approval.ParseAllowedChatIDs(os.Getenv("TELEGRAM_ALLOWED_CHAT_ID"))
	if err != nil {
		log.Error("bad TELEGRAM_ALLOWED_CHAT_ID", "err", err)
		os.Exit(1)
	}
	if len(allowed) == 0 {
		log.Error("TELEGRAM_ALLOWED_CHAT_ID is empty — refusing to start with a deny-all bot")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	c, err := client.Dial(client.Options{HostPort: cfg.TemporalAddress, Namespace: cfg.TemporalNS})
	if err != nil {
		log.Error("cannot dial temporal", "addr", cfg.TemporalAddress, "err", err)
		os.Exit(1)
	}
	defer c.Close()

	var reg registry.Registry
	if cfg.DatabaseURL != "" {
		pg, err := registry.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Error("cannot open registry", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		reg = pg
		log.Info("telegram queue backend: postgres pending_approvals")
	} else {
		reg = registry.NewMem()
		log.Warn("telegram queue backend: in-memory (DATABASE_URL unset) — queue is NOT shared with worker/webui")
	}

	svc := approval.NewService(approval.NewRegistryQueue(reg), approval.NewTemporalSender(c), log)
	if err := approval.StartTelegramBot(ctx, approval.TelegramBotConfig{
		Token:          cfg.TelegramToken,
		AllowedChatIDs: allowed,
		// WP-10: card links + QA screenshot photo (WORKSPACE_ROOT).
		Card: approval.CardOpts{
			PublicBaseURL: cfg.PublicBaseURL,
			QueueURL:      cfg.ApprovalsQueueURL(),
			WorkspaceRoot: cfg.WorkspaceRoot,
		},
	}, svc, log); err != nil {
		log.Error("telegram bot", "err", err)
		os.Exit(1)
	}
}
