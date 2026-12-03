package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"

	"github.com/Miku0139oao/go-agent/internal/config"
)

// commandTestREST records the application-command REST traffic and answers
// interaction responses.
type commandTestREST struct {
	rest.Rest // unused endpoints; only the ones below are exercised

	mu          sync.Mutex
	globalCalls [][]string // command names per SetGlobalCommands call
	guildCalls  map[snowflake.ID][][]string
	deletes     []string // interaction tokens passed to DeleteInteractionResponse
	globalErr   error
}

func (f *commandTestREST) SetGlobalCommands(_ snowflake.ID, commands []discord.ApplicationCommandCreate, _ ...rest.RequestOpt) ([]discord.ApplicationCommand, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.globalCalls = append(f.globalCalls, commandNames(commands))
	return nil, f.globalErr
}

func (f *commandTestREST) SetGuildCommands(_ snowflake.ID, guildID snowflake.ID, commands []discord.ApplicationCommandCreate, _ ...rest.RequestOpt) ([]discord.ApplicationCommand, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.guildCalls == nil {
		f.guildCalls = make(map[snowflake.ID][][]string)
	}
	f.guildCalls[guildID] = append(f.guildCalls[guildID], commandNames(commands))
	return nil, nil
}

func (f *commandTestREST) DeleteInteractionResponse(_ snowflake.ID, token string, _ ...rest.RequestOpt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes = append(f.deletes, token)
	return nil
}

func commandNames(commands []discord.ApplicationCommandCreate) []string {
	names := make([]string, 0, len(commands))
	for _, command := range commands {
		names = append(names, command.CommandName())
	}
	return names
}

// recordedResponse is one interaction response the adapter sent.
type recordedResponse struct {
	typ       discord.InteractionResponseType
	content   string
	ephemeral bool
}

// interactionRecorder stands in for disgo's Respond function.
type interactionRecorder struct {
	mu        sync.Mutex
	responses []recordedResponse
}

func (rec *interactionRecorder) respond(typ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	entry := recordedResponse{typ: typ}
	if message, ok := data.(discord.MessageCreate); ok {
		entry.content = message.Content
		entry.ephemeral = message.Flags.Has(discord.MessageFlagEphemeral)
	}
	rec.responses = append(rec.responses, entry)
	return nil
}

func (rec *interactionRecorder) snapshot() []recordedResponse {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([]recordedResponse(nil), rec.responses...)
}

// slashInteractionPayload builds the JSON Discord sends for one slash
// command invocation in a DM.
func slashInteractionPayload(t *testing.T, userID, command string, options map[string]string) []byte {
	t.Helper()
	data := map[string]any{
		"id":   "1",
		"name": command,
		"type": 1, // CHAT_INPUT
	}
	if len(options) > 0 {
		optionPayload := make([]map[string]any, 0, len(options))
		for name, value := range options {
			optionPayload = append(optionPayload, map[string]any{
				"name":  name,
				"type":  3, // STRING
				"value": value,
			})
		}
		data["options"] = optionPayload
	}
	payload := map[string]any{
		"id":             "900",
		"type":           2, // APPLICATION_COMMAND
		"application_id": "77",
		"token":          "tok-900",
		"channel":        map[string]any{"id": "7777", "type": 1}, // DM
		"user":           map[string]any{"id": userID, "username": "alice"},
		"data":           data,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal interaction payload: %v", err)
	}
	return encoded
}

// newSlashCommandEvent parses the payload the way disgo's gateway handler
// does and wraps it in the event the adapter listens for.
func newSlashCommandEvent(t *testing.T, client *bot.Client, payload []byte, respond events.InteractionResponderFunc) *events.ApplicationCommandInteractionCreate {
	t.Helper()
	interaction, err := discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	appCommand, ok := interaction.(discord.ApplicationCommandInteraction)
	if !ok {
		t.Fatalf("interaction parsed as %T, want ApplicationCommandInteraction", interaction)
	}
	return &events.ApplicationCommandInteractionCreate{
		GenericEvent:                  events.NewGenericEvent(client, 0, 0),
		ApplicationCommandInteraction: appCommand,
		Respond:                       respond,
	}
}

// newCommandTestAdapter wires an adapter to the fake REST client and collects
// the synthetic messages it dispatches.
func newCommandTestAdapter(t *testing.T, cfg config.DiscordConfig, fake *commandTestREST) (*DiscordAdapter, *bot.Client, func() []IncomingMessage) {
	t.Helper()
	client := &bot.Client{Rest: fake}
	a := NewDiscordAdapter(cfg, "token")
	a.botUserID = "999"
	a.started = true
	a.runCtx = context.Background()
	a.dc = client

	var mu sync.Mutex
	var dispatched []IncomingMessage
	a.onMessage = func(_ context.Context, msg IncomingMessage) {
		mu.Lock()
		dispatched = append(dispatched, msg)
		mu.Unlock()
	}
	return a, client, func() []IncomingMessage {
		mu.Lock()
		defer mu.Unlock()
		return append([]IncomingMessage(nil), dispatched...)
	}
}

// TestDiscordNativeCommandDispatch pins the bridge from an interaction to the
// text pipeline: the command plus its options becomes "/command args", the
// interaction is deferred ephemerally and its placeholder deleted, and the
// answer itself is left to the router's normal reply path.
func TestDiscordNativeCommandDispatch(t *testing.T) {
	cases := []struct {
		command string
		options map[string]string
		want    string
	}{
		{command: "status", want: "/status"},
		{command: "btw", options: map[string]string{"question": "why did that happen?"}, want: "/btw why did that happen?"},
		{command: "clear", options: map[string]string{"confirm": "confirm"}, want: "/clear confirm"},
		{command: "effort", options: map[string]string{"level": "high"}, want: "/effort high"},
		{command: "mcp", options: map[string]string{"server": "fs"}, want: "/mcp fs"},
		{command: "skill", options: map[string]string{"name": "demo", "args": "rotate it"}, want: "/skill demo" + skillNameSeparator + "rotate it"},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			fake := &commandTestREST{}
			a, client, dispatched := newCommandTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)

			recorder := &interactionRecorder{}
			event := newSlashCommandEvent(t, client, slashInteractionPayload(t, "42", tc.command, tc.options), recorder.respond)
			a.handleApplicationCommand(context.Background(), event, nil, 0)

			got := dispatched()
			if len(got) != 1 {
				t.Fatalf("dispatched %d messages, want 1", len(got))
			}
			message := got[0]
			if message.Text != tc.want {
				t.Fatalf("synthetic text = %q, want %q", message.Text, tc.want)
			}
			if message.Target.ChatID != "7777" || message.Target.UserID != "42" {
				t.Fatalf("target = %+v", message.Target)
			}
			if !message.IsDM || !message.IsMentioned {
				t.Fatalf("IsDM=%v IsMentioned=%v, want both true", message.IsDM, message.IsMentioned)
			}
			if message.ID != "" {
				t.Fatalf("synthetic message carries ID %q; interactions are not channel messages", message.ID)
			}

			responses := recorder.snapshot()
			if len(responses) != 1 || responses[0].typ != discord.InteractionResponseTypeDeferredCreateMessage || !responses[0].ephemeral {
				t.Fatalf("interaction responses = %+v, want one ephemeral deferred response", responses)
			}
			fake.mu.Lock()
			deletes := append([]string(nil), fake.deletes...)
			fake.mu.Unlock()
			if len(deletes) != 1 || deletes[0] != "tok-900" {
				t.Fatalf("deleted placeholders = %v, want [tok-900]", deletes)
			}
		})
	}
}

// TestDiscordNativeCommandDenied pins the allowlist: an unlisted user gets a
// private refusal instead of a dispatched command.
func TestDiscordNativeCommandDenied(t *testing.T) {
	fake := &commandTestREST{}
	a, client, dispatched := newCommandTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)

	recorder := &interactionRecorder{}
	event := newSlashCommandEvent(t, client, slashInteractionPayload(t, "7", "status", nil), recorder.respond)
	a.handleApplicationCommand(context.Background(), event, nil, 0)

	if got := dispatched(); len(got) != 0 {
		t.Fatalf("denied user dispatched %d commands", len(got))
	}
	responses := recorder.snapshot()
	if len(responses) != 1 || responses[0].typ != discord.InteractionResponseTypeCreateMessage || !responses[0].ephemeral {
		t.Fatalf("denial responses = %+v", responses)
	}
	if !strings.Contains(responses[0].content, "authorized") {
		t.Fatalf("denial content = %q", responses[0].content)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deletes) != 0 {
		t.Fatalf("denied interaction deleted %d responses", len(fake.deletes))
	}
}

// TestDiscordNativeCommandRegistration pins Ready-time registration: the
// command set goes out globally and per guild exactly once. READY marks every
// guild unavailable until its GUILD_CREATE arrives; those guilds must be
// registered anyway, or guild-scoped commands never appear.
func TestDiscordNativeCommandRegistration(t *testing.T) {
	fake := &commandTestREST{}
	a, client, _ := newCommandTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)

	ready := func() *events.Ready {
		return &events.Ready{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			EventReady: gateway.EventReady{
				User:        discord.OAuth2User{User: discord.User{ID: 123}},
				Application: discord.PartialApplication{ID: 77},
				Guilds: []discord.UnavailableGuild{
					{ID: 5, Unavailable: true},
					{ID: 6, Unavailable: true},
				},
			},
		}
	}
	a.onReady(ready())
	a.wg.Wait()
	// A reconnect must not re-register the same set.
	a.onReady(ready())
	a.wg.Wait()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.globalCalls) != 1 {
		t.Fatalf("SetGlobalCommands called %d times, want 1", len(fake.globalCalls))
	}
	names := fake.globalCalls[0]
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	for _, want := range []string{"help", "status", "stop", "steer", "new", "reset", "mcp", "btw", "bg", "clear", "yolo", "effort", "model", "undo", "retry", "export", "skills", "skill", "memory", "compress"} {
		if !set[want] {
			t.Fatalf("registered set is missing %q: %v", want, names)
		}
	}
	for _, guildID := range []snowflake.ID{5, 6} {
		if got := len(fake.guildCalls[guildID]); got != 1 {
			t.Fatalf("guild %d registration calls = %d, want 1", guildID, got)
		}
	}
}

// TestDiscordCommandRegistrationRetriesAfterFailure pins the retry: one
// registration run retries a transient failure, and a run that still fails
// leaves the flag unset so the next Ready tries again instead of staying
// silent until a restart.
func TestDiscordCommandRegistrationRetriesAfterFailure(t *testing.T) {
	fake := &commandTestREST{globalErr: errors.New("network down")}
	a, client, _ := newCommandTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	a.registerRetryDelay = 0

	ready := func() *events.Ready {
		return &events.Ready{
			GenericEvent: events.NewGenericEvent(client, 0, 0),
			EventReady: gateway.EventReady{
				User:        discord.OAuth2User{User: discord.User{ID: 123}},
				Application: discord.PartialApplication{ID: 77},
			},
		}
	}
	a.onReady(ready())
	a.wg.Wait()

	fake.mu.Lock()
	if len(fake.globalCalls) != 3 {
		fake.mu.Unlock()
		t.Fatalf("global calls after a failed run = %d, want 3 attempts", len(fake.globalCalls))
	}
	fake.globalErr = nil
	fake.mu.Unlock()

	// The failed run cleared the flag, so the next Ready retries and succeeds.
	a.onReady(ready())
	a.wg.Wait()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.globalCalls) != 4 {
		t.Fatalf("global calls after recovery = %d, want 4", len(fake.globalCalls))
	}
}

// TestDiscordNativeCommandRegistrationDisabled pins the config escape hatch.
func TestDiscordNativeCommandRegistrationDisabled(t *testing.T) {
	off := false
	fake := &commandTestREST{}
	a, client, _ := newCommandTestAdapter(t, config.DiscordConfig{
		AllowedUserIDs: []string{"42"},
		SlashCommands:  &off,
	}, fake)

	a.onReady(&events.Ready{
		GenericEvent: events.NewGenericEvent(client, 0, 0),
		EventReady: gateway.EventReady{
			User:        discord.OAuth2User{User: discord.User{ID: 123}},
			Application: discord.PartialApplication{ID: 77},
			Guilds:      []discord.UnavailableGuild{{ID: 5}},
		},
	})
	a.wg.Wait()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.globalCalls) != 0 || len(fake.guildCalls) != 0 {
		t.Fatalf("registration ran with slash_commands=false: global=%d guild=%d",
			len(fake.globalCalls), len(fake.guildCalls))
	}
}

// TestSlashCommandText pins option flattening order and unknown commands.
func TestSlashCommandText(t *testing.T) {
	// Build data through the JSON parser, as the gateway does.
	payload := slashInteractionPayload(t, "42", "mcp", map[string]string{"server": "fs"})
	interaction, err := discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data := interaction.(discord.ApplicationCommandInteraction).Data.(discord.SlashCommandInteractionData)
	if got := slashCommandText(data); got != "/mcp fs" {
		t.Fatalf("slashCommandText = %q", got)
	}

	payload = slashInteractionPayload(t, "42", "status", nil)
	interaction, err = discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data = interaction.(discord.ApplicationCommandInteraction).Data.(discord.SlashCommandInteractionData)
	if got := slashCommandText(data); got != "/status" {
		t.Fatalf("slashCommandText = %q", got)
	}
}
