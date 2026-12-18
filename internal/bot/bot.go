// Package bot contains the Discord-facing parts of the bot: the slash
// command definitions, owner-only authorisation, and dispatching an
// interaction to the right command handler.
//
// The core logic in this file is deliberately transport-agnostic:
// Dispatch takes a plain Request and returns the ephemeral reply text,
// without touching Discord. discord.go is the thin adapter that turns
// a real discordgo interaction into a Request and sends the reply.
// That split is what lets the tests cover authorisation and /help
// without any network access, and it is also where later tickets plug
// in: register a real handler with Bot.Register to replace a stub.
package bot

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/bwmarrin/discordgo"
)

// DenialMessage is the ephemeral reply a non-owner gets for any command.
// No handler runs for a non-owner — see Dispatch.
const DenialMessage = "Only the bot owner can use this command."

// HelpMessage is the full text of the /help reply. It lists every
// command and explains the weekly digest, so the bot is
// self-documenting (SPEC.md user story 26).
const HelpMessage = `Steam Sales Bot — commands (owner only):

- /digest — post a digest of new Steam sales to the configured channel now. Use /digest with full: true to show every qualifying discount with no cap.
- /rescan — retry the scan + digest after a failure (for example a Steam rate limit), using the normal cap.
- /refresh-catalog — refresh the catalog of popular Steam games (at least 10,000 total reviews) from SteamSpy and save it.
- /help — show this help.

Weekly digest: every Monday at 09:00 Europe/Kyiv the bot automatically posts a digest to the configured channel. A normal digest shows at most the top 15 new discounts (the very first digest shows at most 20; /digest with full: true has no cap), most-reviewed games first. A sale is reported only when it is new or its discount has deepened since the last digest — a sale already reported at the same discount is never repeated. If nothing qualifies, the scheduled digest sends nothing. Each scan checks only the first games in the catalog (SCAN_LIMIT, 100 by default — the top games in SteamSpy's catalog order), so scans stay fast.`

// Request is the transport-agnostic view of one slash command
// invocation. Discord-specific details stay in discord.go; handlers
// written here work for both live interactions and unit tests.
//
// Interaction is retained so later handlers (which run slow scans and
// must acknowledge the interaction first, then edit the reply) can
// reach the discordgo session through their Responder. Ticket 01
// handlers do not need it.
type Request struct {
	// UserID is the Discord user ID of whoever ran the command.
	UserID string
	// Command is the slash command name, without the leading "/".
	Command string
	// Full is the optional `full` boolean option of /digest.
	Full bool
	// Interaction is the raw discordgo interaction, if any.
	Interaction *discordgo.Interaction
}

// Handler runs one command and returns the ephemeral reply text shown
// to the owner. Returning an error does not leak internals to Discord:
// Dispatch logs it and replies with a generic failure message instead.
type Handler func(ctx context.Context, req Request) (string, error)

// Responder sends an ephemeral (only visible to the invoking user)
// reply to an interaction. Production code uses the discordgo-backed
// implementation in discord.go; tests substitute a recording fake.
type Responder interface {
	RespondEphemeral(interaction *discordgo.Interaction, content string) error
}

// DeferredResponder is the optional slow-command companion to
// Responder: acknowledge the interaction ephemerally right away,
// then edit that first reply once the slow work is done. Discord
// requires any first response within ~3 seconds, while a catalog
// refresh or price scan can take far longer — deferring is what
// lets those commands reply at all (SPEC.md §4.8). A Responder
// that does not implement this interface simply keeps the old
// respond-after-the-work behaviour, which is fine in tests.
type DeferredResponder interface {
	DeferEphemeral(interaction *discordgo.Interaction) error
	EditEphemeralReply(interaction *discordgo.Interaction, content string) error
}

// Bot dispatches slash commands to handlers, enforcing owner-only use.
type Bot struct {
	ownerID   string
	responder Responder
	logger    *slog.Logger
	handlers  map[string]Handler
}

// New creates a Bot for the given owner user ID. /help works
// immediately; /digest, /rescan, and /refresh-catalog start as safe
// stubs until main replaces them with their real handlers via
// Register (all three are real as of tickets 02/03/05).
func New(ownerID string, responder Responder, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	b := &Bot{
		ownerID:   ownerID,
		responder: responder,
		logger:    logger,
		handlers:  map[string]Handler{},
	}
	b.handlers["help"] = helpHandler
	for _, name := range []string{"digest", "rescan", "refresh-catalog"} {
		b.handlers[name] = stubHandler(name)
	}
	return b
}

// Register installs (or replaces) the handler for a command. Later
// tickets call this from main's wiring to slot real implementations
// in where the stubs are today — e.g. Register("digest", digestHandler).
func (b *Bot) Register(command string, h Handler) {
	b.handlers[command] = h
}

// IsOwnerID reports whether userID is the configured owner. An empty
// owner ID authorises nobody: authorisation fails closed, since a
// misconfigured bot must never silently become open to everyone.
func IsOwnerID(ownerID, userID string) bool {
	return ownerID != "" && ownerID == userID
}

// Dispatch runs the authorisation check and then the command's
// handler, returning the ephemeral reply text for the caller to send.
//
// Owner check first, before any work (SPEC.md §4.8): a non-owner gets
// DenialMessage and no handler is ever invoked.
func (b *Bot) Dispatch(ctx context.Context, req Request) (string, error) {
	if !IsOwnerID(b.ownerID, req.UserID) {
		b.logger.Info("command denied for non-owner",
			"command", req.Command, "user_id", req.UserID)
		return DenialMessage, nil
	}

	h, ok := b.handlers[req.Command]
	if !ok {
		return fmt.Sprintf("Unknown command `/%s`. Try `/help`.", req.Command), nil
	}

	reply, err := h(ctx, req)
	if err != nil {
		// Log the real error for debugging, but show the owner a
		// generic message: handler errors may contain internals
		// that do not belong in Discord.
		b.logger.Error("command handler failed",
			"command", req.Command, "error", err)
		return "That command failed. Please try again later.", nil
	}
	return reply, nil
}

// helpHandler implements /help.
func helpHandler(_ context.Context, _ Request) (string, error) {
	return HelpMessage, nil
}

// stubHandler returns a placeholder handler for a command whose real
// implementation lands in a later ticket. It does nothing in the
// world (no scans, no posts) — it only tells the owner, ephemerally,
// that the command is registered but not built yet.
func stubHandler(command string) Handler {
	return func(_ context.Context, _ Request) (string, error) {
		return fmt.Sprintf("`/%s` is not available yet. This build only supports `/help`.", command), nil
	}
}
