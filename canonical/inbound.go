package canonical

import "encoding/json"

type InboundEvent struct {
	SchemaVersion string          `json:"schema_version"`
	MessageUID    string          `json:"message_uid"`
	Provider      Provider        `json:"provider"`
	Channel       string          `json:"channel,omitempty"`
	SessionUID    string          `json:"session_uid"`
	Contact       Contact         `json:"contact"`
	ReceivedAt    string          `json:"received_at"`
	Event         json.RawMessage `json:"event"`
}

const (
	EventTypeMessage      = "message"
	EventTypeAction       = "action"
	EventTypeMedia        = "media"
	EventTypeStatus       = "status"
	EventTypeFlowResponse = "flow_response"
)

type MessageEvent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ActionEvent struct {
	Type     string `json:"type"`
	ActionID string `json:"action_id"`
	Payload  string `json:"payload,omitempty"`
}

type MediaEvent struct {
	Type     string `json:"type"`
	MimeType string `json:"mime_type"`
	URL      string `json:"url,omitempty"`
	Caption  string `json:"caption,omitempty"`
}

type StatusEvent struct {
	Type      string `json:"type"`
	Status    string `json:"status"`
	MessageID string `json:"message_id"`
}

type FlowResponseEvent struct {
	Type             string          `json:"type"`
	CorrelationToken string          `json:"correlation_token"`
	FlowID           string          `json:"flow_id"`
	Fields           map[string]any  `json:"fields"`
	RawResponse      json.RawMessage `json:"raw_response,omitempty"`
}
