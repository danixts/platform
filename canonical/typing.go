package canonical

type TypingPayload struct {
	Typing     bool     `json:"typing"`
	SessionUID string   `json:"session_uid"`
	Provider   Provider `json:"provider"`
}
