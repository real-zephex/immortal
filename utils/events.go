package utils

type EventType string

const EventTypeUserMessage EventType = "user_message"

type Event struct {
	Type           EventType `json:"event"`
	Payload        any       `json:"payload"`
	ConversationID string    `json:"conversation_id,omitempty"`
}

var AbortCh chan struct{}
