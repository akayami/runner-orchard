package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/akayami/runner-orchard/internal/release"
)

// releaseCommand implements the maintainer-side release tools:
//
//	orchard release keygen -out FILE|-
//	orchard release pubkey -key FILE|-
//	orchard release sign   -key FILE|- -dir DIR
//	orchard release verify -pubkey BASE64 -dir DIR
func releaseCommand(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: orchard release keygen|pubkey|sign|verify")
	}
	fs := flag.NewFlagSet("release "+args[0], flag.ContinueOnError)
	out := fs.String("out", "", "private key file to create, or - for stdout (keygen)")
	key := fs.String("key", "", "private key file, or - for stdin (sign, pubkey)")
	pub := fs.String("pubkey", "", "base64 public key (verify)")
	dir := fs.String("dir", "", "directory holding the release assets and SHA256SUMS")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "keygen":
		if *out == "" {
			return errors.New("-out is required (- writes the private key to stdout)")
		}
		if *out == "-" {
			// Private key on stdout for piping into a secret store; the
			// public key goes to stderr so it never mixes with the secret.
			public, err := release.WriteNewKey(os.Stdout)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, public)
			return nil
		}
		public, err := release.GenerateKey(*out)
		if err != nil {
			return err
		}
		fmt.Printf("Private key written to %s; keep it off GitHub and backed up.\nPublic key: %s\n", *out, public)
		return nil
	case "pubkey":
		if *key == "" {
			return errors.New("-key is required (- reads it from stdin)")
		}
		k, err := release.ReadKey(*key)
		if err != nil {
			return err
		}
		fmt.Println(release.PublicKey(k))
		return nil
	case "sign", "verify":
		if *dir == "" {
			return errors.New("-dir is required")
		}
		data, err := os.ReadFile(filepath.Join(*dir, "SHA256SUMS"))
		if err != nil {
			return err
		}
		sums, err := release.ParseSums(data)
		if err != nil {
			return err
		}
		// Signing vouches for the assets, so check them first either way.
		if err := release.CheckFiles(*dir, sums); err != nil {
			return err
		}
		sigPath := filepath.Join(*dir, "SHA256SUMS.sig")
		if args[0] == "sign" {
			if *key == "" {
				return errors.New("-key is required")
			}
			sig, err := release.Sign(*key, data)
			if err != nil {
				return err
			}
			if err := os.WriteFile(sigPath, sig, 0o644); err != nil {
				return err
			}
			fmt.Printf("Verified %d assets and wrote %s\n", len(sums), sigPath)
			return nil
		}
		public, err := release.ParsePublicKey(*pub)
		if err != nil {
			return err
		}
		sig, err := os.ReadFile(sigPath)
		if err != nil {
			return err
		}
		if err := release.Verify(public, data, sig); err != nil {
			return err
		}
		fmt.Printf("Signature and %d assets verified\n", len(sums))
		return nil
	}
	return errors.New("usage: orchard release keygen|pubkey|sign|verify")
}
