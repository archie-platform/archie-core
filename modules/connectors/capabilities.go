package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"slices"
)

// The deliveries core itself sends on a channel connector. They are part of
// the extension contract: a connector that declares one must declare a schema
// that accepts what core sends.
const (
	DeliveryMessage               = "message"
	DeliveryChatMessage           = "chat_message"
	DeliveryChangeRequest         = "change_request"
	DeliveryChangeRequestWithdraw = "change_request_withdraw"
)

// coreDeliveries lists, for each delivery core sends itself, every payload
// shape core may put in it: a message always has a title, and may also carry
// a body and, for an approval request, its request id; a chat message always
// has a chat id and text; change requests carry short_description and
// description; withdrawals carry key and reason.
var coreDeliveries = map[string][]jsontext.Value{
	DeliveryMessage: {
		jsontext.Value(`{"title":"a title"}`),
		jsontext.Value(`{"title":"a title","body":"a body"}`),
		jsontext.Value(`{"title":"a title","approval_request_id":"00000000-0000-0000-0000-000000000000"}`),
		jsontext.Value(`{"title":"a title","body":"a body","approval_request_id":"00000000-0000-0000-0000-000000000000"}`),
	},
	DeliveryChatMessage: {
		jsontext.Value(`{"chat_id":"a chat","text":"a message"}`),
	},
	DeliveryChangeRequest: {
		jsontext.Value(`{"short_description":"a change","description":"details"}`),
	},
	DeliveryChangeRequestWithdraw: {
		jsontext.Value(`{"key":"req:change_request","reason":"approval expired"}`),
	},
}

// checkCoreDeliveries refuses a declaration of a delivery core sends itself
// whose input schema rejects a payload core sends, so the mismatch surfaces
// when the connector loads rather than when a delivery is mid-flight.
func checkCoreDeliveries(caps Capabilities) error {
	for _, name := range []string{DeliveryMessage, DeliveryChatMessage, DeliveryChangeRequest, DeliveryChangeRequestWithdraw} {
		d, ok := caps.Delivery(name)
		if !ok {
			continue
		}
		for _, payload := range coreDeliveries[name] {
			if err := d.CheckInput(payload); err != nil {
				return fmt.Errorf("delivery %q doesn't accept what core sends: %w", name, err)
			}
		}
	}
	return nil
}

// Capability is one event type, action, delivery or lookup a connector
// declared. Schema is the JSON Schema of an event's fields or of the input the
// others take.
type Capability struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Schema      jsontext.Value `json:"schema"`
}

// CheckInput reports why input doesn't match the declared schema, or nil.
func (c Capability) CheckInput(input jsontext.Value) error {
	schema, err := compile(c.Schema)
	if err != nil {
		return fmt.Errorf("%q: %w", c.Name, err)
	}
	return validate(schema, input)
}

// Capabilities is what a connector declared when it last loaded. It is stored
// with the accepted connector, so it stays available while the connector is
// stopped.
type Capabilities struct {
	Events     []Capability `json:"events"`
	Actions    []Capability `json:"actions"`
	Deliveries []Capability `json:"deliveries"`
	Lookups    []Capability `json:"lookups"`
	// Listens says the connector streams events from its own connection to a
	// source.
	Listens bool `json:"listens"`
	// TargetFacts says the connector answers target fact requests.
	TargetFacts bool `json:"target_facts"`
	// LinksAccounts says the connector can link a person's channel identity
	// to their account.
	LinksAccounts bool `json:"links_accounts"`
	// Webhook is how the connector's packages verify a delivery before the
	// connector parses it, so a source created for it starts with the settings
	// its deliveries already carry.
	Webhook *Webhook `json:"webhook,omitzero"`
	// KeyFields are the field paths identifying what a source's events are
	// about, used as the default grouping and subject key fields for sources of
	// this connector.
	KeyFields []string `json:"key_fields,omitzero"`
}

// Webhook is how a connector's packages verify a delivery.
type Webhook struct {
	// Scheme is WebhookHMAC or WebhookBearer.
	Scheme string `json:"scheme"`
	// Header carries the signature or the token.
	Header string `json:"header"`
	// Prefix is what precedes a signature in the header, such as "sha256=".
	Prefix string `json:"prefix"`
	// Encoding is "hex" or "base64".
	Encoding string `json:"encoding"`
	// Secret names the secret grant that holds the shared key.
	Secret string `json:"secret"`
}

// Schemes a package may declare its webhook with.
const (
	WebhookHMAC   = "hmac-sha256"
	WebhookBearer = "bearer"
)

// Event returns the named event type.
func (c Capabilities) Event(name string) (Capability, bool) { return find(c.Events, name) }

// Action returns the named action.
func (c Capabilities) Action(name string) (Capability, bool) { return find(c.Actions, name) }

// Delivery returns the named delivery.
func (c Capabilities) Delivery(name string) (Capability, bool) { return find(c.Deliveries, name) }

// Lookup returns the named lookup.
func (c Capabilities) Lookup(name string) (Capability, bool) { return find(c.Lookups, name) }

func find(list []Capability, name string) (Capability, bool) {
	i := slices.IndexFunc(list, func(c Capability) bool { return c.Name == name })
	if i < 0 {
		return Capability{}, false
	}
	return list[i], true
}

// Capabilities returns what the named connector declared when it last loaded,
// for the installation the name resolves to for the scope ctx acts for, running
// or not. ok is false when no such installation exists or it has never loaded.
func (m *Module) Capabilities(ctx context.Context, connector string) (caps Capabilities, ok bool, err error) {
	installed, err := m.store.List(ctx)
	if err != nil {
		return Capabilities{}, false, err
	}
	a, ok := pickInstalled(installed, ScopeFromContext(ctx), connector)
	if !ok || len(a.Capabilities) == 0 {
		return Capabilities{}, false, nil
	}
	if err := json.Unmarshal(a.Capabilities, &caps); err != nil {
		return Capabilities{}, false, fmt.Errorf("connector %q: stored capabilities: %w", connector, err)
	}
	return caps, true, nil
}
