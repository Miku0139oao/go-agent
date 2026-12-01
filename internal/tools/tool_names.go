package tools

// SendMediaToolName is the tool that sends a local file to the active chat.
// The implementation lives in internal/gateway because the tool is bound to
// one chat; the name is shared here so the agent package can exclude it from
// subagent registries.
const SendMediaToolName = "send_media"
