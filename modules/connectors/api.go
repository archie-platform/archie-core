package connectors

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// extensionKinds lists the API path and names for each kind of accepted
// package. The group comes from the contract's entry in store.Contracts.
func extensionKinds() []extensionKind {
	return []extensionKind{
		{store.ContractConnector, "/api/connectors", "connector", "connector", "connectors", "Connectors"},
		{store.ContractSecretEngine, "/api/secret-engines", "secret-engine", "secret engine", "secret engines", "Secret engines"},
		{store.ContractGuard, "/api/guards", "guard", "guard", "guards", "Guards"},
		{store.ContractMCP, "/api/mcp-servers", "mcp-server", "MCP server", "MCP servers", "MCP servers"},
	}
}

type extensionKind struct {
	contract, path, noun, singular, plural, tag string
}

// ExtensionKind is one kind of accepted package and the group it belongs to.
type ExtensionKind struct {
	Kind     string `json:"kind" doc:"The API path segment that lists this kind"`
	Contract string `json:"contract" doc:"The package contract this kind accepts"`
	Label    string `json:"label"`
	Singular string `json:"singular"`
	Group    string `json:"group" enum:"platform,integration,agent"`
}

func listExtensionKinds(context.Context, *struct{}) (*httpapi.Reply[[]ExtensionKind], error) {
	kinds := extensionKinds()
	out := make([]ExtensionKind, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, ExtensionKind{
			Kind: strings.TrimPrefix(k.path, "/api/"), Contract: k.contract, Label: k.tag, Singular: k.singular,
			Group: string(store.GroupOf(k.contract)),
		})
	}
	return httpapi.OK(out), nil
}

// Register adds the API for packages, installations and credentials. Accepting
// or removing a package is for an instance administrator; installations and
// credentials are checked against the scope that owns them in each handler.
func (m *Module) Register(api huma.API) {
	read := httpapi.Authorized(governance.ActionRead, governance.KindConnector)
	httpapi.Register(api, read, huma.Operation{
		OperationID: "list-extension-kinds", Method: http.MethodGet, Path: "/api/extension-kinds",
		Summary: "List the kinds of extension and the group each belongs to", Tags: []string{"Connectors"},
	}, listExtensionKinds)
	for _, k := range extensionKinds() {
		tags := []string{k.tag}
		httpapi.Register(api, read, huma.Operation{
			OperationID: "list-" + k.noun + "s", Method: http.MethodGet, Path: k.path,
			Summary: "List the " + k.plural + " the caller can use", Tags: tags,
		}, m.list(k.contract))
		if k.contract == store.ContractGuard {
			httpapi.Register(api, httpapi.Authorized(governance.ActionDelete, governance.KindConnector), huma.Operation{
				OperationID: "remove-" + k.noun, Method: http.MethodDelete, Path: k.path + "/{id}",
				Summary: "Remove an accepted package", Tags: tags,
			}, m.removeByID(k.contract))
		} else {
			httpapi.Register(api, httpapi.Authorized(governance.ActionDelete, governance.KindConnector), huma.Operation{
				OperationID: "remove-" + k.noun, Method: http.MethodDelete, Path: k.path + "/{name}",
				Summary: "Remove an accepted package", Tags: tags,
			}, m.remove(k.contract))
		}
		if k.contract == store.ContractMCP {
			httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindMCPServer), huma.Operation{
				OperationID: "accept-mcp-server", Method: http.MethodPut, Path: k.path + "/{name}",
				Summary: "Accept an MCP server and the tools it may offer", Tags: tags,
			}, m.acceptServer)
		}
	}
	m.registerInstallations(api)
	tags := []string{"Credentials"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSecret), huma.Operation{
		OperationID: "list-credentials", Method: http.MethodGet, Path: "/api/credentials",
		Summary: "List the credentials the caller can see, never their values", Tags: tags,
	}, m.listCredentials)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSecret), huma.Operation{
		OperationID: "get-credential", Method: http.MethodGet, Path: "/api/credentials/{name}",
		Summary: "Get the credential a name resolves to for the caller, never its values", Tags: tags,
	}, m.getCredential)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSecret), huma.Operation{
		OperationID: "put-credential", Method: http.MethodPut, Path: "/api/credentials/{name}",
		Summary: "Store a credential sealed at a scope and restart what uses it", Tags: tags,
	}, m.putCredential)
	httpapi.Register(api, httpapi.Authorized(governance.ActionDelete, governance.KindSecret), huma.Operation{
		OperationID: "delete-credential", Method: http.MethodDelete, Path: "/api/credentials/{name}",
		Summary: "Delete a credential unless an installation still uses it", Tags: tags,
	}, m.deleteCredential)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSecret), huma.Operation{
		OperationID: "list-credential-kinds", Method: http.MethodGet, Path: "/api/credential-kinds",
		Summary: "List credential kinds and the fields each takes", Tags: tags,
	}, listCredentialKinds)
	m.registerCatalogue(api)
	m.registerExtensions(api)
	m.registerPackages(api)
	m.registerSandboxes(api)
}

type nameInput struct {
	Name string `path:"name"`
}

type idOrNameInput struct {
	ID string `path:"id" doc:"The guard's stable id, or its name as a deprecated alias"`
}

// packageState is an accepted package's name and state after a change.
type packageState struct {
	Name  string `json:"name"`
	State string `json:"state" enum:"running,removed"`
}

// localVersion names the version an installation runs after its digest, so
// accepting a different one records a new version.
func localVersion(sha256 string) string {
	d := strings.ToLower(strings.TrimPrefix(sha256, "sha256:"))
	if len(d) > 12 {
		d = d[:12]
	}
	return "local-" + d
}

// acceptError maps an error returned by commit to an HTTP error.
func acceptError(err error) error {
	if errors.As(err, new(persistError)) {
		return huma.NewError(http.StatusInternalServerError, err.Error())
	}
	return huma.NewError(http.StatusUnprocessableEntity, err.Error())
}

// errNoPackage is the refusal to install a package the instance hasn't accepted.
func errNoPackage(name string) error {
	return huma.NewError(http.StatusNotFound, fmt.Sprintf("the instance hasn't accepted a package named %s", name))
}
