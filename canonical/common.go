package canonical

type Provider string

const (
	ProviderMeta      Provider = "meta"
	ProviderWhatsmeow Provider = "whatsmeow"
)

type Contact struct {
	Phone string `json:"phone"`
	Name  string `json:"name,omitempty"`
}

type SchemaVersion = string

const CurrentSchemaVersion SchemaVersion = "0.1.0"
