package ai

import "encoding/json/jsontext"

// Role says who wrote a Message.
type Role string

const (
	// RoleUser is the person, or the app, that prompts.
	RoleUser Role = "user"
	// RoleAssistant is the model.
	RoleAssistant Role = "assistant"
	// RoleTool returns the results of tools to the model.
	RoleTool Role = "tool"
)

// Message is one turn of a conversation. It encodes to JSON and back without loss, so that an
// app can store Response.Messages and give them to Pending.Messages later.
type Message struct {
	Role Role   `json:"role"`
	Text string `json:"text,omitzero"`
	// Calls are the tools the model asks for.
	Calls []Call `json:"calls,omitempty"`
	// Results answer the Calls of the message before.
	Results []Result `json:"results,omitempty"`
	// Native is what the model wrote in the format of its provider, reasoning included. The
	// provider that NativeTo names gets it back instead of the other fields.
	Native   jsontext.Value `json:"native,omitzero"`
	NativeTo string         `json:"native_to,omitzero"`
}

// Call is a tool that the model asks to run.
type Call struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Input is the JSON the model wrote. When that was no valid JSON, it is a string of it.
	Input jsontext.Value `json:"input"`
}

// Result is what a tool answered to a Call.
type Result struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Content is the JSON of the output, or the text of the public error.
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitzero"`
}

// UserMessage is a Message of the user, for Pending.Messages.
func UserMessage(text string) Message { return Message{Role: RoleUser, Text: text} }

// AssistantMessage is a Message of the model, for Pending.Messages.
func AssistantMessage(text string) Message { return Message{Role: RoleAssistant, Text: text} }
