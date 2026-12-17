package bot_test

import (
	"errors"
	"testing"

	"github.com/bwmarrin/discordgo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jeremyDev2/steam_discord_bot/internal/bot"
)

func TestCommandsDefinesAllFourWithDigestFullOption(t *testing.T) {
	byName := map[string]*discordgo.ApplicationCommand{}
	for _, cmd := range bot.Commands() {
		byName[cmd.Name] = cmd
		assert.NotEmptyf(t, cmd.Description, "command /%s needs a description", cmd.Name)
		assert.LessOrEqualf(t, len(cmd.Description), 100,
			"command /%s description exceeds Discord's 100 character limit", cmd.Name)
	}

	assert.Subset(t, keys(byName), []string{"digest", "rescan", "refresh-catalog", "help"})
	assert.Len(t, byName, 4)

	digest := byName["digest"]
	require.Len(t, digest.Options, 1)
	opt := digest.Options[0]
	assert.Equal(t, "full", opt.Name)
	assert.Equal(t, discordgo.ApplicationCommandOptionBoolean, opt.Type)
	assert.False(t, opt.Required, "the full option is optional")
}

func keys(m map[string]*discordgo.ApplicationCommand) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// fakeCommandAPI stands in for the Discord REST API during
// registration tests: it records creates/edits instead of making
// network calls.
type fakeCommandAPI struct {
	existing  []string // names of commands Discord already has
	listErr   error
	createErr error

	created []string
	edited  []string
}

func (f *fakeCommandAPI) ApplicationCommands(_, _ string, _ ...discordgo.RequestOption) ([]*discordgo.ApplicationCommand, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	cmds := make([]*discordgo.ApplicationCommand, 0, len(f.existing))
	for _, name := range f.existing {
		cmds = append(cmds, &discordgo.ApplicationCommand{ID: "id-" + name, Name: name})
	}
	return cmds, nil
}

func (f *fakeCommandAPI) ApplicationCommandCreate(_, _ string, data *discordgo.ApplicationCommand, _ ...discordgo.RequestOption) (*discordgo.ApplicationCommand, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.created = append(f.created, data.Name)
	return data, nil
}

func (f *fakeCommandAPI) ApplicationCommandEdit(_, _, _ string, data *discordgo.ApplicationCommand, _ ...discordgo.RequestOption) (*discordgo.ApplicationCommand, error) {
	f.edited = append(f.edited, data.Name)
	return data, nil
}

// TestRegisterCommandsCreatesMissingCommands covers a first run,
// where Discord has none of our commands yet.
func TestRegisterCommandsCreatesMissingCommands(t *testing.T) {
	api := &fakeCommandAPI{}

	err := bot.RegisterCommands(api, "app-1")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"digest", "rescan", "refresh-catalog", "help"}, api.created)
	assert.Empty(t, api.edited)
}

// TestRegisterCommandsEditsExisting covers a restart: /help already
// exists on Discord, so it must be edited in place — never created
// a second time.
func TestRegisterCommandsEditsExisting(t *testing.T) {
	api := &fakeCommandAPI{existing: []string{"help"}}

	err := bot.RegisterCommands(api, "app-1")
	require.NoError(t, err)

	assert.Equal(t, []string{"help"}, api.edited)
	assert.ElementsMatch(t, []string{"digest", "rescan", "refresh-catalog"}, api.created)
}

func TestRegisterCommandsRequiresApplicationID(t *testing.T) {
	err := bot.RegisterCommands(&fakeCommandAPI{}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "application ID")
}

func TestRegisterCommandsWrapsCreateError(t *testing.T) {
	api := &fakeCommandAPI{createErr: errors.New("discord unavailable")}

	err := bot.RegisterCommands(api, "app-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create command")
	assert.ErrorIs(t, err, api.createErr)
}

func TestRegisterCommandsWrapsListError(t *testing.T) {
	api := &fakeCommandAPI{listErr: errors.New("discord unavailable")}

	err := bot.RegisterCommands(api, "app-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "list existing commands")
	assert.ErrorIs(t, err, api.listErr)
}
