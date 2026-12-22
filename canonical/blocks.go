package canonical

import (
	"encoding/json"
	"fmt"
)

type Block = json.RawMessage

const (
	BlockTypeText            = "text"
	BlockTypeImage           = "image"
	BlockTypeVideo           = "video"
	BlockTypeAudio           = "audio"
	BlockTypeFile            = "file"
	BlockTypeButtons         = "buttons"
	BlockTypeListPicker      = "list_picker"
	BlockTypeProductCarousel = "product_carousel"
	BlockTypeCTAURL          = "cta_url"
	BlockTypeQuickReplies    = "quick_replies"
	BlockTypeForm            = "form"
	BlockTypeFlow            = "flow"
)

type TextBlock struct {
	Type       string `json:"type"`
	Content    string `json:"content"`
	Formatting string `json:"formatting,omitempty"`
}

type ImageBlock struct {
	Type     string `json:"type"`
	URL      string `json:"url"`
	Caption  string `json:"caption,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
}

type ButtonOption struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Action  string `json:"action,omitempty"`
	Payload string `json:"payload,omitempty"`
}

type ButtonsBlock struct {
	Type    string         `json:"type"`
	Prompt  string         `json:"prompt"`
	Options []ButtonOption `json:"options"`
}

type ListItem struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type ListPickerBlock struct {
	Type  string     `json:"type"`
	Title string     `json:"title"`
	Items []ListItem `json:"items"`
}

type QuickReplyOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type QuickRepliesBlock struct {
	Type    string             `json:"type"`
	Options []QuickReplyOption `json:"options"`
}

type CTAURLBlock struct {
	Type  string `json:"type"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

type FlowBlock struct {
	Type             string         `json:"type"`
	FlowID           string         `json:"flow_id"`
	CorrelationToken string         `json:"correlation_token"`
	Screen           string         `json:"screen,omitempty"`
	ButtonLabel      string         `json:"button_label"`
	Body             string         `json:"body"`
	Header           string         `json:"header,omitempty"`
	Footer           string         `json:"footer,omitempty"`
	InitialData      map[string]any `json:"initial_data,omitempty"`
	FallbackText     string         `json:"fallback_text"`
}

func MustMarshalBlock(v any) Block {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("canonical: MustMarshalBlock: %v", err))
	}
	return b
}

func BlockTypeOf(b Block) string {
	var m struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(b, &m)
	return m.Type
}
