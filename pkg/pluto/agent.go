package pluto

import "encoding/json"

// The voice assistant's side (design 4.3): tools that pass the user's words
// to an agent and say what it is doing. The hub declares them to Gemini in
// a hub voice session; nexus-pet serves them over MCP for the board's own
// Gemini when there is no hub (5a).

const (
	TellAgentName   = "tell_agent"
	AgentStatusName = "agent_status"
	StopAgentName   = "stop_agent"
)

const (
	TellAgentDescription = "Passes a message from the user to a coding agent on their laptop (Claude, for example). " +
		"Use for 'tell Claude to …', 'ask Claude …', 'Claude, …'. Say in a few words what happened: " +
		"delivered, not listening (its session is not taking messages), or offline (and since when)."
	AgentStatusDescription = "Says whether a coding agent is online and what it is doing (its state and status line, since when), " +
		"or when it was last seen. Use for 'what is Claude doing', 'is Claude done', 'is Claude there'."

	StopAgentDescription = "Interrupts what a coding agent is doing right now, as pressing Escape in its session would. " +
		"Use for 'Claude, stop', 'tell Claude to stop'. Says stopping, or cannot_interrupt (its session can't be interrupted from here)."

	AgentArgDescription    = "The agent's name, e.g. 'Claude'; omit when there is only one."
	TextArgDescription     = "The message for the agent, in the user's words as closely as possible."
	VerbatimArgDescription = "True when the user dictated an exact text to pass on."
	StatusAgentDescription = "The agent's name; omit for all of them."
)

// TellAgentSchema and AgentStatusSchema are the JSON Schemas (MCP inputSchema).
var (
	TellAgentSchema = mustJSON(map[string]any{"type": "object", "required": []string{"text"}, "properties": map[string]any{
		"agent":    map[string]any{"type": "string", "description": AgentArgDescription},
		"text":     map[string]any{"type": "string", "description": TextArgDescription},
		"verbatim": map[string]any{"type": "boolean", "description": VerbatimArgDescription},
	}})
	AgentStatusSchema = mustJSON(map[string]any{"type": "object", "properties": map[string]any{
		"agent": map[string]any{"type": "string", "description": StatusAgentDescription},
	}})
	StopAgentSchema = mustJSON(map[string]any{"type": "object", "properties": map[string]any{
		"agent": map[string]any{"type": "string", "description": AgentArgDescription},
	}})
)

// TellAgentArgs are tell_agent's arguments.
type TellAgentArgs struct {
	Agent    string `json:"agent"`
	Text     string `json:"text"`
	Verbatim bool   `json:"verbatim"`
}

func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}
