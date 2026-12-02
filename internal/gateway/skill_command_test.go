package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/disgoorg/disgo/rest"

	"github.com/Miku0139oao/go-agent/internal/config"
	"github.com/Miku0139oao/go-agent/internal/skills"
)

// lastUserMessage returns the newest user-role message the provider saw.
func lastUserMessage(t *testing.T, f *routerFixture) string {
	t.Helper()
	f.provider.mu.Lock()
	defer f.provider.mu.Unlock()
	if len(f.provider.requests) == 0 {
		t.Fatal("provider received no requests")
	}
	req := f.provider.requests[len(f.provider.requests)-1]
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			return req.Messages[i].Content
		}
	}
	t.Fatal("request has no user message")
	return ""
}

// TestRouterSkillCommandLoadsSkillIntoTheTurn pins "/skill <name> [args]": the
// turn prompt carries the skill's SKILL.md body plus the user's arguments, and
// the turn itself answers normally.
func TestRouterSkillCommandLoadsSkillIntoTheTurn(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-skill", "/skill demo-skill rotate it")
	if got := f.lastText(); got != "mock reply" {
		t.Fatalf("reply = %q", got)
	}
	user := lastUserMessage(t, f)
	if !strings.Contains(user, `<skill name="demo-skill">`) || !strings.Contains(user, "Do the demo.") {
		t.Fatalf("turn prompt lacks the skill body:\n%s", user)
	}
	if !strings.Contains(user, "rotate it") {
		t.Fatalf("turn prompt lacks the user's arguments:\n%s", user)
	}
}

// TestRouterSkillCommandResolvesSkillNamesWithSpaces pins the longest-prefix
// resolution: a skill's own name (which may contain spaces) works even when
// followed by arguments.
func TestRouterSkillCommandResolvesSkillNamesWithSpaces(t *testing.T) {
	f := newRouterFixture(t)
	dir := filepath.Join(f.skillsDir, "pdf")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"),
		[]byte("---\nname: PDF Tools\ndescription: pdf helper\n---\nExtract the text.\n"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	f.send("chat-skill-space", "/skill PDF Tools rotate it")
	user := lastUserMessage(t, f)
	if !strings.Contains(user, `<skill name="PDF Tools">`) || !strings.Contains(user, "Extract the text.") {
		t.Fatalf("turn prompt lacks the spaced-name skill:\n%s", user)
	}
	if !strings.Contains(user, "rotate it") {
		t.Fatalf("turn prompt lacks the arguments:\n%s", user)
	}
}

// TestRouterSkillCommandUsageAndUnknown pins the diagnostics.
func TestRouterSkillCommandUsageAndUnknown(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-skill-usage", "/skill")
	if got := f.lastText(); !strings.Contains(got, "Usage: /skill") {
		t.Fatalf("bare /skill reply = %q", got)
	}
	f.send("chat-skill-usage", "/skill nope")
	if got := f.lastText(); !strings.Contains(got, "Unknown skill") {
		t.Fatalf("unknown skill reply = %q", got)
	}
}

// TestRouterSkillsSummaryShowsSkillCommand pins the discoverability hint.
func TestRouterSkillsSummaryShowsSkillCommand(t *testing.T) {
	f := newRouterFixture(t)
	f.send("chat-skills", "/skills")
	got := f.lastText()
	if !strings.Contains(got, "Available skills (1)") {
		t.Fatalf("/skills reply = %q", got)
	}
	if !strings.Contains(got, "Send /skill <name> [args]") {
		t.Fatalf("/skills reply lacks the /skill hint: %q", got)
	}
}

// TestRouterSkillsSummaryShowsRename pins the conflict rule on the gateway: a
// skill whose slug is a gateway command is listed under its renamed command,
// and /skill still reaches it through the skill's own name.
func TestRouterSkillsSummaryShowsRename(t *testing.T) {
	f := newRouterFixture(t)
	dir := filepath.Join(f.skillsDir, "help")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"),
		[]byte("---\nname: help\ndescription: shadow attempt\n---\nHelp the user.\n"), 0o644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	f.send("chat-skills-rename", "/skills")
	got := f.lastText()
	if !strings.Contains(got, "(use /skill skill-help") {
		t.Fatalf("/skills does not show the rename: %q", got)
	}

	// /help stays the builtin command.
	f.send("chat-skills-rename", "/help")
	if got := f.lastText(); !strings.Contains(got, "Available commands") {
		t.Fatalf("/help was shadowed by the skill: %q", got)
	}

	// /skill help resolves the skill by its own name.
	f.send("chat-skills-rename", "/skill help")
	user := lastUserMessage(t, f)
	if !strings.Contains(user, `<skill name="help">`) {
		t.Fatalf("/skill help did not load the skill:\n%s", user)
	}
}

// autocompletePayload builds the JSON Discord sends for one /skill name
// autocomplete interaction in a DM.
func autocompletePayload(t *testing.T, userID, command, optionName, value string) []byte {
	t.Helper()
	payload := map[string]any{
		"id":             "901",
		"type":           4, // AUTOCOMPLETE
		"application_id": "77",
		"token":          "tok-901",
		"channel":        map[string]any{"id": "7777", "type": 1}, // DM
		"user":           map[string]any{"id": userID, "username": "alice"},
		"data": map[string]any{
			"id":   "9",
			"name": command,
			"type": 1, // CHAT_INPUT
			"options": []map[string]any{
				{"name": optionName, "type": 3, "value": value, "focused": true},
			},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal autocomplete payload: %v", err)
	}
	return encoded
}

// newAutocompleteEvent parses the payload the way disgo's gateway handler does
// and wraps it in the event the adapter listens for.
func newAutocompleteEvent(t *testing.T, client *bot.Client, payload []byte, respond events.InteractionResponderFunc) *events.AutocompleteInteractionCreate {
	t.Helper()
	interaction, err := discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal interaction: %v", err)
	}
	autocomplete, ok := interaction.(discord.AutocompleteInteraction)
	if !ok {
		t.Fatalf("interaction parsed as %T, want AutocompleteInteraction", interaction)
	}
	return &events.AutocompleteInteractionCreate{
		GenericEvent:            events.NewGenericEvent(client, 0, 0),
		AutocompleteInteraction: autocomplete,
		Respond:                 respond,
	}
}

// autocompleteRecorder captures autocomplete results.
type autocompleteRecorder struct {
	mu      sync.Mutex
	results [][]discord.AutocompleteChoice
}

func (rec *autocompleteRecorder) respond(typ discord.InteractionResponseType, data discord.InteractionResponseData, _ ...rest.RequestOpt) error {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if typ != discord.InteractionResponseTypeAutocompleteResult {
		return nil
	}
	if result, ok := data.(discord.AutocompleteResult); ok {
		rec.results = append(rec.results, result.Choices)
	}
	return nil
}

func (rec *autocompleteRecorder) snapshot() [][]discord.AutocompleteChoice {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return append([][]discord.AutocompleteChoice(nil), rec.results...)
}

// TestDiscordSkillAutocomplete pins /skill's autocomplete: the focused name
// option filters the installed skills, choice values are command names (skill
// names may contain spaces), and denied users get no suggestions.
func TestDiscordSkillAutocomplete(t *testing.T) {
	fake := &commandTestREST{}
	a, client, _ := newCommandTestAdapter(t, config.DiscordConfig{AllowedUserIDs: []string{"42"}}, fake)
	a.started = false // answer inline so the test can read the result
	a.SetSkillLister(func() []skills.SkillMeta {
		return []skills.SkillMeta{
			{Name: "PDF Tools", Description: "work with PDFs"},
			{Name: "deploy", Description: "ship it"},
		}
	})

	rec := &autocompleteRecorder{}
	a.onAutocompleteInteraction(newAutocompleteEvent(t, client, autocompletePayload(t, "42", "skill", "name", "pdf"), rec.respond))
	results := rec.snapshot()
	if len(results) != 1 {
		t.Fatalf("autocomplete results = %d, want 1", len(results))
	}
	choices := results[0]
	if len(choices) != 1 {
		t.Fatalf("choices = %+v, want only the PDF skill", choices)
	}
	choice, ok := choices[0].(discord.AutocompleteChoiceString)
	if !ok {
		t.Fatalf("choice type = %T", choices[0])
	}
	if choice.Value != "pdf-tools" {
		t.Fatalf("choice value = %q, want the command name", choice.Value)
	}
	if !strings.Contains(choice.Name, "PDF Tools") && !strings.Contains(choice.Name, "pdf-tools") {
		t.Fatalf("choice label = %q", choice.Name)
	}

	// An empty query lists everything (capped at Discord's 25).
	rec = &autocompleteRecorder{}
	a.onAutocompleteInteraction(newAutocompleteEvent(t, client, autocompletePayload(t, "42", "skill", "name", ""), rec.respond))
	if results := rec.snapshot(); len(results) != 1 || len(results[0]) != 2 {
		t.Fatalf("empty-query choices = %+v, want both skills", results)
	}

	// A denied user learns nothing about the skill library.
	rec = &autocompleteRecorder{}
	a.onAutocompleteInteraction(newAutocompleteEvent(t, client, autocompletePayload(t, "7", "skill", "name", ""), rec.respond))
	if results := rec.snapshot(); len(results) != 1 || len(results[0]) != 0 {
		t.Fatalf("denied-user choices = %+v, want none", results)
	}
}

// TestDiscordSkillSelectionIsNotHijackedByPrefix pins the native /skill path
// against prefix aliasing: with skills "web" and "web search" installed, a user
// who selects "web" in autocomplete and types args "search the docs" must run
// "web", not the longer name the joined text would wrongly resolve to.
func TestDiscordSkillSelectionIsNotHijackedByPrefix(t *testing.T) {
	f := newRouterFixture(t)
	for dir, name := range map[string]string{"web": "web", "web-search": "web search"} {
		d := filepath.Join(f.skillsDir, dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		body := "---\nname: " + name + "\ndescription: d\n---\nBODY OF " + name + "\n"
		if err := os.WriteFile(filepath.Join(d, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// What the adapter forwards when the user picks the "web" choice and types
	// args "search the docs".
	payload := slashInteractionPayload(t, "42", "skill", map[string]string{"name": "web", "args": "search the docs"})
	interaction, err := discord.UnmarshalInteraction(payload)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	data := interaction.(discord.ApplicationCommandInteraction).Data.(discord.SlashCommandInteractionData)
	f.send("chat-prefix", slashCommandText(data))
	user := lastUserMessage(t, f)
	if strings.Contains(user, "BODY OF web search") {
		t.Fatalf("selected skill 'web' was hijacked by 'web search':\n%s", user)
	}
	if !strings.Contains(user, "BODY OF web\n") {
		t.Fatalf("did not load the selected skill 'web':\n%s", user)
	}
	if !strings.Contains(user, "search the docs") {
		t.Fatalf("args were lost:\n%s", user)
	}
}

// TestSlashCommandTextSkillWithoutName pins the separator rule: the NUL
// separator is only written after a skill name, so a /skill invocation with
// only the optional args option synthesizes a bare "/skill" and reaches the
// usage reply instead of an undispatchable "/skill\x00…" command token.
func TestSlashCommandTextSkillWithoutName(t *testing.T) {
	decode := func(options map[string]string) discord.SlashCommandInteractionData {
		t.Helper()
		payload := slashInteractionPayload(t, "42", "skill", options)
		interaction, err := discord.UnmarshalInteraction(payload)
		if err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		return interaction.(discord.ApplicationCommandInteraction).Data.(discord.SlashCommandInteractionData)
	}

	if got := slashCommandText(decode(map[string]string{"args": "rotate it"})); got != "/skill" {
		t.Fatalf("args-only text = %q, want a bare /skill", got)
	}
	if got := slashCommandText(decode(map[string]string{"name": "  ", "args": "rotate it"})); got != "/skill" {
		t.Fatalf("blank-name text = %q, want a bare /skill", got)
	}
	if got := slashCommandText(decode(map[string]string{"name": "demo"})); got != "/skill demo" {
		t.Fatalf("name-only text = %q, want /skill demo without a separator", got)
	}

	// The args-only form routes to the usage reply, not an unknown command.
	f := newRouterFixture(t)
	f.send("chat-skill-no-name", slashCommandText(decode(map[string]string{"args": "rotate it"})))
	if got := f.lastText(); !strings.Contains(got, "Usage: /skill") {
		t.Fatalf("args-only /skill reply = %q", got)
	}
}

// TestRouterSkillArgsKeepTheirShape pins that the gateway hands arguments to
// the model verbatim: a pasted code block keeps its newlines and indentation
// instead of being flattened onto one line.
func TestRouterSkillArgsKeepTheirShape(t *testing.T) {
	f := newRouterFixture(t)
	block := "explain this:\n```go\nfunc f() { // note\n}\n```"
	f.send("chat-skill-multiline", "/skill demo-skill "+block)
	user := lastUserMessage(t, f)
	if !strings.Contains(user, block) {
		t.Fatalf("multi-line args were flattened:\n%s", user)
	}
}

// TestAutocompleteMatches pins the filter: empty matches everything; command
// name, skill name and description are searched case-insensitively.
func TestAutocompleteMatches(t *testing.T) {
	cmd := skills.Command{Name: "pdf-tools", Skill: skills.SkillMeta{Name: "PDF Tools", Description: "Work with PDFs"}}
	for _, query := range []string{"", "pdf", "tools", "work"} {
		if !autocompleteMatches(cmd, query) {
			t.Errorf("autocompleteMatches(%q) = false, want true", query)
		}
	}
	if autocompleteMatches(cmd, "deploy") {
		t.Error("autocompleteMatches(deploy) matched an unrelated skill")
	}
}

// TestDiscordSkillCommandRegistration pins the /skill command shape: one
// command with an autocompleting name option plus free-form args, and no
// static choices (Discord rejects autocomplete combined with choices).
func TestDiscordSkillCommandRegistration(t *testing.T) {
	for _, cmd := range discordSlashCommands() {
		if cmd.CommandName() != "skill" {
			continue
		}
		slash, ok := cmd.(discord.SlashCommandCreate)
		if !ok {
			t.Fatalf("/skill is %T, want SlashCommandCreate", cmd)
		}
		if len(slash.Options) != 2 {
			t.Fatalf("/skill options = %d, want name + args", len(slash.Options))
		}
		name, ok := slash.Options[0].(discord.ApplicationCommandOptionString)
		if !ok || name.Name != "name" || !name.Autocomplete {
			t.Fatalf("/skill name option = %+v, want an autocompleting string option", slash.Options[0])
		}
		if len(name.Choices) != 0 {
			t.Fatalf("/skill name option carries static choices; Discord rejects autocomplete + choices")
		}
		args, ok := slash.Options[1].(discord.ApplicationCommandOptionString)
		if !ok || args.Name != "args" || args.Autocomplete {
			t.Fatalf("/skill args option = %+v, want a free-form string option", slash.Options[1])
		}
		return
	}
	t.Fatal("/skill is not registered")
}
