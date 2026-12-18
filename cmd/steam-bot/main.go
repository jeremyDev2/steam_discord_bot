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
	"time"
	// Embeds the IANA timezone database into the binary, so
	// time.LoadLocation("Europe/Kyiv") also works in a minimal
	// container with no system tzdata installed (SPEC.md §4.9).
	_ "time/tzdata"

	"github.com/bwmarrin/discordgo"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
	"github.com/jeremyDev2/steam_discord_bot/internal/catalog"
	"github.com/jeremyDev2/steam_discord_bot/internal/config"
	"github.com/jeremyDev2/steam_discord_bot/internal/pipeline"
	"github.com/jeremyDev2/steam_discord_bot/internal/scheduler"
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
	//    /rescan is real as of ticket 05: the same digest run with
	//    the normal cap, retrying a scan that previously failed
	//    (its failure already posted a channel notice from the
	//    shared digest core in internal/pipeline).
	steamSpy := catalog.NewClient("")
	steamSpy.HTTP.Logger = logger
	// SteamSpy's on-disk catalog cache (24h TTL; see
	// internal/catalog/cache.go): <DATA_DIR>/steamspy-catalog-cache.json,
	// i.e. /data/... in Docker, so it persists across restarts in
	// the same volume as state.json and the 24h rule survives
	// redeploys.
	steamSpy.CachePath = filepath.Join(cfg.DataDir, catalog.CacheFileName)
	steamSpy.CacheTTL = catalog.DefaultCacheTTL
	// SCAN_LIMIT (default 100): the catalog client fetches only
	// enough SteamSpy pages to cover it (page 0 alone at the
	// default, so the first refresh never waits out the 60 s
	// per-page pacing), and the pipeline re-applies the same cap
	// to whatever catalog a run scans — fresh, cached or persisted
	// — logging "selected N of M catalog games" each time.
	steamSpy.Limit = cfg.ScanLimit
	steamClient := steam.NewClient("")
	steamClient.HTTP.Logger = logger
	// APPDETAILS_MIN_INTERVAL (default 2s): the pacing between
	// every appdetails request — cc=ua, cc=us and fallback calls
	// all share this one HTTP client, so one setting governs the
	// whole scan's request rate. The client's 429 backoff stays
	// the httpclient defaults (30s doubling to a 2m cap, honouring
	// Retry-After, with a client-wide cooldown): long enough that
	// a rate-limited scan waits properly instead of re-tripping
	// Steam seconds later.
	steamClient.HTTP.MinInterval = cfg.AppDetailsMinInterval
	scanService := pipeline.New(steamSpy, steamClient, store, logger)
	scanService.ScanLimit = cfg.ScanLimit
	// One sender adapter shared by /digest, /rescan, failure
	// notices and the scheduler: all post through the exact same
	// path.
	sender := bot.NewDiscordSender(session)

	b := bot.New(cfg.OwnerUserID, bot.NewDiscordResponder(session), logger)
	b.Register("refresh-catalog", scanService.RefreshCatalogHandler())
	b.Register("digest", scanService.DigestHandler(sender, cfg.ChannelID))
	b.Register("rescan", scanService.RescanHandler(sender, cfg.ChannelID))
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
		"timezone", cfg.Timezone,
		"scan_limit", cfg.ScanLimit,
		"appdetails_min_interval", cfg.AppDetailsMinInterval)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 7. Weekly scheduler (ticket 04): an in-process timer that
	//    fires pipeline.RunScheduledDigest every Monday 09:00 in
	//    the configured timezone — the same sender, scan and
	//    posting path as /digest, plus the persisted-slot guard
	//    that makes restarts idempotent. It runs on the shutdown
	//    context, so Ctrl+C / SIGTERM stops it with the bot.
	weekly := scheduler.New(cfg.Location, logger,
		func(ctx context.Context, scheduledFor time.Time) (bool, error) {
			result, err := scanService.RunScheduledDigest(ctx, scheduledFor, sender, cfg.ChannelID)
			return result.AlreadyRan, err
		})
	schedulerDone := make(chan error, 1)
	go func() { schedulerDone <- weekly.Run(ctx) }()

	<-ctx.Done()

	logger.Info("shutdown signal received, stopping scheduler and closing Discord session")
	// The context is already cancelled, so the scheduler exits
	// promptly (an in-flight run aborts via its context). Wait
	// for it before closing the session it posts through.
	if err := <-schedulerDone; err != nil {
		return fmt.Errorf("weekly scheduler: %w", err)
	}
	return session.Close()
}
