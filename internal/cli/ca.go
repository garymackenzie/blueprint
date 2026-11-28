package cli

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/garymackenzie/blueprint/internal/pki"
)

// caInit creates a root and intermediate CA in a new directory ("managed"
// mode, ADR-0008). Only the intermediate goes to the hub; the root key should
// then be moved somewhere offline.
func caInit(e env, args []string) error {
	fset := flag.NewFlagSet("ca init", flag.ContinueOnError)
	out := fset.String("out", "", "")
	name := fset.String("name", "Blueprint", "")
	if _, err := parse(fset, args, 0); err != nil {
		return err
	}
	if *out == "" {
		return fmt.Errorf("%w: --out DIR is required", ErrUsage)
	}
	files := []string{"root.pem", "root-key.pem", "intermediate.pem", "intermediate-key.pem"}
	for _, f := range files {
		if _, err := os.Stat(filepath.Join(*out, f)); err == nil {
			return fmt.Errorf("%s already exists: refusing to overwrite a CA", filepath.Join(*out, f))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("checking %s: %w", *out, err)
		}
	}

	now := e.now()
	root, err := pki.NewRootCA(*name+" root CA", pki.RootValidity, now)
	if err != nil {
		return err
	}
	inter, err := root.NewIntermediate(*name+" intermediate CA", pki.IntermediateValidity, now)
	if err != nil {
		return err
	}
	rootKey, err := pki.EncodeKeyPEM(root.Signer)
	if err != nil {
		return err
	}
	interKey, err := pki.EncodeKeyPEM(inter.Signer)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(*out, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", *out, err)
	}
	for _, f := range []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{files[0], pki.EncodeCertsPEM(root.Cert), 0o644},
		{files[1], rootKey, 0o600},
		{files[2], pki.EncodeCertsPEM(inter.Cert, root.Cert), 0o644},
		{files[3], interKey, 0o600},
	} {
		// O_EXCL: never overwrite, even if a file appeared since the check above.
		fh, openErr := os.OpenFile(filepath.Join(*out, f.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.mode)
		if openErr != nil {
			return fmt.Errorf("writing %s: %w", f.name, openErr)
		}
		_, writeErr := fh.Write(f.data)
		if closeErr := fh.Close(); writeErr == nil {
			writeErr = closeErr
		}
		if writeErr != nil {
			return fmt.Errorf("writing %s: %w", f.name, writeErr)
		}
	}
	_, err = fmt.Fprintf(e.out, `Created a Blueprint CA in %[1]s:

  root.pem              root certificate (public; valid until %[2]s)
  root-key.pem          ROOT KEY: move it offline (USB key, vault) and delete it here
  intermediate.pem      intermediate + root bundle, for the hub
  intermediate-key.pem  intermediate key, for the hub (keep secret)

Give the intermediate to the hub, for example with Helm:

  kubectl create secret generic bp-hub-ca \
    --from-file=ca.crt=%[1]s/intermediate.pem --from-file=ca.key=%[1]s/intermediate-key.pem
  helm upgrade --install hub deploy/helm/hub --set ca.mode=managed --set ca.existingSecret=bp-hub-ca ...

The intermediate is valid until %[3]s; renew it with the root before then.
`, *out, root.Cert.NotAfter.Format("2006-01-02"), inter.Cert.NotAfter.Format("2006-01-02"))
	return err
}
