package tools

// SendMediaToolName is the tool that sends a local file to the active chat.
// The implementation lives in internal/gateway because the tool is bound to
// one chat; the name is shared here so the agent package can exclude it from
// subagent registries.
const SendMediaToolName = "send_media"

// SendMessageToolName is the tool that sends one or more messages (each with
// optional file attachments) to a chat on a messaging platform. The
// implementation lives in internal/gateway (it needs the live platform
// adapters); the name is shared so the agent package excludes it from
// subagent registries and config can name it in tool allow-lists.
const SendMessageToolName = "send_message"
