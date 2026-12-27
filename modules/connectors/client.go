package connectors

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
)

// connectorClient is what a Connector calls: the entry points of one package
// installation. scriptedClient serves it from the package's script.
type connectorClient interface {
	describe() description
	parse(ctx context.Context, body []byte, headers map[string]string) ([]Event, error)
	resolve(ctx context.Context, action string, input jsontext.Value) (Resolution, error)
	invoke(ctx context.Context, req invokeRequest) (invokeResponse, error)
	lookup(ctx context.Context, name string, input jsontext.Value) (lookupResponse, error)
	deliver(ctx context.Context, req deliverRequest) (externalID string, err error)
	targetFacts(ctx context.Context, t Target) (facts TargetFacts, found bool, err error)
	listen(ctx context.Context) (eventStream, error)
}

// eventStream yields the events a package's tick finds, and the cursor after
// each batch.
type eventStream interface {
	next() (events []Event, cursor string, err error)
}

// description is what a package declares about itself.
type description struct {
	version     string
	listens     bool
	targetFacts bool
	// linkURL is the template of the URL that delivers a link code to the
	// package, with {code} where the code goes. Empty means it links no accounts.
	linkURL string
	// webhook is how the package verifies a delivery before intake sees it.
	webhook    *Webhook
	keyFields  []string
	settings   []Setting
	events     []Capability
	actions    []actionDecl
	lookups    []lookupDecl
	deliveries []Capability
}

type actionDecl struct {
	Capability
	effect     Effect
	idempotent bool
}

type lookupDecl struct {
	Capability
	effect Effect
}

// The requests and responses below are recorded in the audit trail as written.
type invokeRequest struct {
	Action         string         `json:"action"`
	Input          jsontext.Value `json:"input,omitzero"`
	IdempotencyKey string         `json:"idempotency_key,omitzero"`
	Digest         string         `json:"digest"`
}

type invokeResponse struct {
	Output         string `json:"output,omitzero"`
	OutcomeUnknown bool   `json:"outcome_unknown,omitzero"`
	Pending        bool   `json:"pending,omitzero"`
}

type lookupRequest struct {
	Lookup string         `json:"lookup"`
	Input  jsontext.Value `json:"input,omitzero"`
}

type lookupResponse struct {
	Output string `json:"output,omitzero"`
	Found  bool   `json:"found"`
}

type deliverRequest struct {
	Delivery       string         `json:"delivery"`
	Input          jsontext.Value `json:"input,omitzero"`
	IdempotencyKey string         `json:"idempotency_key,omitzero"`
}

type deliverResponse struct {
	ExternalID string `json:"external_id,omitzero"`
}

type parseRequest struct {
	Body    []byte            `json:"body,omitzero"`
	Headers map[string]string `json:"headers,omitzero"`
}

type parseResponse struct {
	Events []Event `json:"events,omitzero"`
}

type resolveRequest struct {
	Action string         `json:"action"`
	Input  jsontext.Value `json:"input,omitzero"`
}

type targetFactsRequest struct {
	Target Target `json:"target"`
}

type targetFactsResponse struct {
	Found bool `json:"found"`
	TargetFacts
}

// capabilitiesOf lists what a connector described, each kind in name order.
func capabilitiesOf(desc description) Capabilities {
	caps := Capabilities{
		Events:        make([]Capability, 0, len(desc.events)),
		Actions:       make([]Capability, 0, len(desc.actions)),
		Deliveries:    make([]Capability, 0, len(desc.deliveries)),
		Lookups:       make([]Capability, 0, len(desc.lookups)),
		Listens:       desc.listens,
		TargetFacts:   desc.targetFacts,
		LinksAccounts: desc.linkURL != "",
		Webhook:       desc.webhook,
		KeyFields:     slices.Clone(desc.keyFields),
	}
	caps.Events = append(caps.Events, desc.events...)
	caps.Deliveries = append(caps.Deliveries, desc.deliveries...)
	for _, a := range desc.actions {
		caps.Actions = append(caps.Actions, a.Capability)
	}
	for _, l := range desc.lookups {
		caps.Lookups = append(caps.Lookups, l.Capability)
	}
	for _, list := range [][]Capability{caps.Events, caps.Actions, caps.Deliveries, caps.Lookups} {
		slices.SortFunc(list, func(a, b Capability) int { return strings.Compare(a.Name, b.Name) })
	}
	return caps
}

// rejectedForGood reports whether a package's error means that retrying the
// same call cannot succeed.
func rejectedForGood(err error) bool {
	for _, target := range []error{
		pkghost.ErrUndeclared, pkghost.ErrBadInput, pkghost.ErrDigestMismatch, pkghost.ErrNoIdempotencyKey,
		pkghost.ErrWebhookRejected, pkghost.ErrNotOffered, pkghost.ErrNotGranted,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
