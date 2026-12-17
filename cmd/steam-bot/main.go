// Command steam-bot is the Steam sales notification Discord bot.
//
// This file is the wiring: load config -> create the Discord session
// -> register handlers -> connect to the gateway -> wait for a stop
// signal. All real logic lives in the internal/ packages; a beginner
// reading this project should start here, then read internal/config,
// internal/bot, and SPEC.md.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	// Embeds the IANA timezone database into the binary, so
	// time.LoadLocation("Europe/Kyiv") also works in a minimal
	// container with no system tzdata installed (SPEC.md §4.9).
	_ "time/tzdata"

	"github.com/bwmarrin/discordgo"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/config"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/state"
	"github.com/jeremyDev2/steam_discord_bot/internal/steam"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		// run's errors never contain the bot token (config errors
		// name variables, not values), so logging them is safe.
		logger.Error("bot stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	// 1. Configuration. Missing/invalid values fail here, before we
	//    ever connect to Discord, with the variable named.
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// 2. Make sure the data directory exists and is writable early,
	//    turning a bad path into a clear startup error instead of a
	//    crash during the first scan.
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return fmt.Errorf("create data directory %q: %w", cfg.DataDir, err)
	}

	// 2b. Load persisted state (catalog + last-reported discounts)
	//     from <DATA_DIR>/state.json. A missing file is a normal
	//     first run; a corrupt file fails fast here, before we
	//     connect to Discord, rather than silently resetting the
	//     reporting history (SPEC.md §4.7).
	store, err := state.NewStore(filepath.Join(cfg.DataDir, state.FileName))
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}
	logger.Info("state loaded",
		"path", store.Path, "catalog_games", len(store.Snapshot().Catalog))

	// 3. Discord session. The gateway connection is required: only
	//    it can deliver slash-command interactions — a REST-only
	//    client cannot receive them.
	session, err := discordgo.New("Bot " + cfg.DiscordToken)
	if err != nil {
		return fmt.Errorf("create Discord session: %w", err)
	}
	// No privileged intents: the bot only sends messages and handles
	// slash commands, never reads message content (SPEC.md §4.2).
	// IntentsGuilds is a plain, non-privileged intent.
	session.Identify.Intents = discordgo.IntentsGuilds

	// 4. Handlers. bot.New wires /help for real and safe stubs for
	//    the commands later tickets build; they slot in via
	//    b.Register(...) without touching this wiring's shape.
	//    /refresh-catalog is real as of ticket 02: it runs the
	//    shared pipeline (SteamSpy catalog -> appdetails price
	//    scan -> persisted state) behind the default base URLs.
	//    /digest is real as of ticket 03: same scan, then the
	//    digest engine's selection/format/chunk rules, posted to
	//    the configured channel through the sender adapter.
	steamSpy := catalog.NewClient("")
	steamSpy.HTTP.Logger = logger
	steamClient := steam.NewClient("")
	steamClient.HTTP.Logger = logger
	scanService := pipeline.New(steamSpy, steamClient, store, logger)

	b := bot.New(cfg.OwnerUserID, bot.NewDiscordResponder(session), logger)
	b.Register("refresh-catalog", scanService.RefreshCatalogHandler())
	b.Register("digest", scanService.DigestHandler(bot.NewDiscordSender(session), cfg.ChannelID))
	session.AddHandler(b.Handle)

	// 5. Register the slash commands once the gateway says Ready:
	//    only then is s.State.User (hence the application ID used
	//    for global registration) populated. sync.Once guards the
	//    theoretical case of Ready firing more than once.
	var registerOnce sync.Once
	session.AddHandler(func(s *discordgo.Session, _ *discordgo.Ready) {
		registerOnce.Do(func() {
			if s.State.User == nil {
				logger.Error("no bot user in Ready event; cannot register commands")
				return
			}
			if err := bot.RegisterCommands(s, s.State.User.ID); err != nil {
				logger.Error("register slash commands", "error", err)
				return
			}
			logger.Info("slash commands registered", "commands", len(bot.Commands()))
		})
	})

	// 6. Connect, then block until SIGINT/SIGTERM (Ctrl+C locally,
	//    `docker compose stop` in production) and shut down cleanly.
	if err := session.Open(); err != nil {
		return fmt.Errorf("connect to Discord gateway: %w", err)
	}
	logger.Info("bot connected to Discord",
		"channel_id", cfg.ChannelID,
		"owner_user_id", cfg.OwnerUserID,
		"data_dir", cfg.DataDir,
		"timezone", cfg.Timezone)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	logger.Info("shutdown signal received, closing Discord session")
	return session.Close()
}
