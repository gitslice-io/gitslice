package auth

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/servicetoken"
)

func runGenServiceKey(app clibase.App, opts clibase.Options, outDir string) error {
	priv, pub, err := servicetoken.GenerateKeyPair()
	if err != nil {
		return err
	}
	if outDir != "" {
		privPath := filepath.Join(outDir, "service-key.pem")
		pubPath := filepath.Join(outDir, "service-key.pub.pem")
		if err := WriteServicePrivateKey(privPath, []byte(priv)); err != nil {
			return err
		}
		if err := workspace.WriteAtomicFile(pubPath, []byte(pub), 0o644); err != nil {
			return err
		}
		if opts.JSONOutput() {
			return app.WriteJSONOutput(opts, map[string]any{"private_key_path": privPath, "public_key_path": pubPath})
		}
		fmt.Fprintf(app.Stdout(), "wrote %s (keep secret) and %s\n", privPath, pubPath)
		fmt.Fprintf(app.Stdout(), "Configure the server with GITSLICE_SERVICE_JWT_PUBLIC_KEY (contents of %s).\n", pubPath)
		return nil
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"private_key_pem": priv, "public_key_pem": pub})
	}
	fmt.Fprintf(app.Stdout(), "# Private key (keep secret; pass to `gs auth mint-service-token --key`):\n%s\n", priv)
	fmt.Fprintf(app.Stdout(), "# Public key (set as server GITSLICE_SERVICE_JWT_PUBLIC_KEY):\n%s\n", pub)
	return nil
}

func runMintServiceToken(app clibase.App, opts clibase.Options, keyPath, subject, email string, emailVerified bool, issuer string, ttl time.Duration) error {
	if keyPath == "" {
		return clibase.UserError("invalid_args", "--key is required", "Generate one with gs auth gen-service-key.")
	}
	if subject == "" {
		return clibase.UserError("invalid_args", "--subject is required", "Pass the subject id to authenticate as, e.g. --subject svc_test.")
	}
	if emailVerified && email == "" {
		return clibase.UserError("invalid_args", "--email-verified requires --email", "Pass --email user@example.com with --email-verified.")
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return err
	}
	var token string
	if emailVerified {
		token, err = servicetoken.MintVerifiedEmail(string(keyPEM), subject, email, issuer, ttl)
	} else {
		token, err = servicetoken.Mint(string(keyPEM), subject, email, issuer, ttl)
	}
	if err != nil {
		return err
	}
	if opts.JSONOutput() {
		return app.WriteJSONOutput(opts, map[string]any{"token": token})
	}
	fmt.Fprintln(app.Stdout(), token)
	return nil
}

// WriteServicePrivateKey atomically writes an Ed25519 private key PEM file with
// owner-only (0600) permissions.
func WriteServicePrivateKey(path string, pemData []byte) error {
	return workspace.WriteAtomicFile(path, pemData, 0o600)
}
