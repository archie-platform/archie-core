package archie

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/archie-platform/archie-core/modules/connectors"
)

// RunCatalogueCLI dispatches `archie catalogue <keygen|mirror>`.
func RunCatalogueCLI(ctx context.Context, args []string, stdout io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	if len(args) == 0 {
		return errors.New("usage: archie catalogue <keygen|mirror> [flags]")
	}
	switch args[0] {
	case "keygen":
		return runCatalogueKeygen(args[1:], stdout)
	case "mirror":
		return runCatalogueMirror(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown catalogue subcommand %q", args[0])
	}
}

func runCatalogueKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("catalogue keygen", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "emit output as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	priv, pub, err := connectors.GenerateCatalogueKeypair()
	if err != nil {
		return err
	}
	if *asJSON {
		out, err := json.Marshal(struct {
			PrivateKey string `json:"private_key"`
			PublicKey  string `json:"public_key"`
		}{PrivateKey: priv, PublicKey: pub})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(out))
		return err
	}
	_, err = fmt.Fprintf(stdout, "private_key: %s\npublic_key: %s\n", priv, pub)
	return err
}

func runCatalogueMirror(ctx context.Context, args []string, stdout io.Writer) error {
	defaultLoc, defaultKey := connectors.DefaultCatalogueSource()
	fs := flag.NewFlagSet("catalogue mirror", flag.ContinueOnError)
	from := fs.String("from", defaultLoc, "upstream OCI repository, HTTPS URL, or local path")
	pubKey := fs.String("public-key", defaultKey, "base64 Ed25519 public key for upstream verification")
	dest := fs.String("to", "", "destination directory for the offline mirror")
	signKeyFile := fs.String("sign-key-file", "", "path to base64 Ed25519 private signing key (or ARCHIE_CATALOGUE_SIGN_KEY_FILE)")
	authFile := fs.String("auth-file", "", "path to Docker config.json for private OCI auth (or ARCHIE_CATALOGUE_AUTH_FILE)")
	username := fs.String("username", "", "OCI registry username (or ARCHIE_CATALOGUE_USERNAME)")
	passwordFile := fs.String("password-file", "", "path to OCI registry password (or ARCHIE_CATALOGUE_PASSWORD_FILE)")
	asJSON := fs.Bool("json", false, "emit output as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dest) == "" {
		return errors.New("-to destination directory is required")
	}

	signKey, _, err := envOrFile("ARCHIE_CATALOGUE_SIGN_KEY", "ARCHIE_CATALOGUE_SIGN_KEY_FILE")
	if err != nil {
		return err
	}
	if *signKeyFile != "" {
		raw, err := os.ReadFile(*signKeyFile) //nolint:gosec // operator-configured signing key path
		if err != nil {
			return fmt.Errorf("read sign key file %s: %w", *signKeyFile, err)
		}
		signKey = strings.TrimSpace(string(raw))
	}
	if signKey == "" {
		return errors.New("a signing private key is required (-sign-key-file or ARCHIE_CATALOGUE_SIGN_KEY_FILE)")
	}

	regAuth, err := loadMirrorAuth(*username, *passwordFile, *authFile)
	if err != nil {
		return err
	}

	res, err := connectors.MirrorCatalogue(ctx, connectors.MirrorOptions{
		From:            *from,
		VerifyPublicKey: *pubKey,
		DestDir:         *dest,
		SignPrivateKey:  signKey,
		Auth:            regAuth,
	})
	if err != nil {
		return err
	}
	if *asJSON {
		out, err := json.Marshal(res)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, string(out))
		return err
	}
	_, err = fmt.Fprintf(stdout, "mirrored %d extension artifact(s) to %s\n", len(res.Mirrored), res.CataloguePath)
	return err
}

func loadMirrorAuth(username, passwordFile, authFile string) (connectors.CatalogueAuth, error) {
	if username == "" {
		username = strings.TrimSpace(os.Getenv("ARCHIE_CATALOGUE_USERNAME"))
	}
	var password string
	if passwordFile != "" {
		raw, err := os.ReadFile(passwordFile) //nolint:gosec // operator-configured password file path
		if err != nil {
			return connectors.CatalogueAuth{}, fmt.Errorf("read password file %s: %w", passwordFile, err)
		}
		password = strings.TrimSpace(string(raw))
	} else {
		var err error
		password, _, err = envOrFile("ARCHIE_CATALOGUE_PASSWORD", "ARCHIE_CATALOGUE_PASSWORD_FILE")
		if err != nil {
			return connectors.CatalogueAuth{}, err
		}
	}
	if authFile == "" {
		authFile = strings.TrimSpace(os.Getenv("ARCHIE_CATALOGUE_AUTH_FILE"))
	}
	return connectors.CatalogueAuth{
		Username: username,
		Password: password,
		AuthFile: authFile,
	}, nil
}
