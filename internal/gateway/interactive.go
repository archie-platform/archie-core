package gateway

import "github.com/archie-platform/archie-core/internal/domain/messaging"

// Interactive request and answer types.
type (
	InteractiveChoice = messaging.InteractiveChoice
	ClarifyRequest    = messaging.ClarifyRequest
	PickerRequest     = messaging.PickerRequest
)

// Interactive is the per-turn bundle of requesters a channel adapter can
// carry. WithInteractive stores it on a turn's context and
// InteractiveFromContext reads it back, so the gateway can offer a question
// tool only when the channel can answer it.
type Interactive = messaging.Interactive

var (
	WithInteractive        = messaging.WithInteractive
	InteractiveFromContext = messaging.InteractiveFromContext
)

// Re-exported text rendering and parsing helpers.
var (
	FormatPickerText = messaging.FormatPickerText
	ParsePickerReply = messaging.ParsePickerReply
)
