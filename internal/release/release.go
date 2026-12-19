// Package release signs and verifies the SHA256SUMS file of an Orchard release.
//
// CI builds the release assets and their SHA256SUMS but never holds the
// signing key. A maintainer verifies the draft locally, signs SHA256SUMS with
// an Ed25519 key kept off GitHub, and publishes. Hosts that update themselves
// trust an asset only if its hash is listed in a SHA256SUMS whose signature
// verifies against a public key compiled into the updater.
package release

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const keyPrefix = "runner-orchard-ed25519-private:"

// WriteNewKey writes a new private key to w and returns the base64 public key
// to embed in updaters. Pipe it straight into a secret store so the private
// key never touches disk.
func WriteNewKey(w io.Writer) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	if _, err := fmt.Fprintln(w, keyPrefix+base64.StdEncoding.EncodeToString(priv.Seed())); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// GenerateKey writes a new private key to path (mode 0600, never overwriting)
// and returns the base64 public key.
func GenerateKey(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	pub, err := WriteNewKey(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return pub, nil
}

// ReadKey loads a private key from path, or from stdin when path is "-".
func ReadKey(path string) (ed25519.PrivateKey, error) {
	var data []byte
	if path == "-" {
		var err error
		if data, err = io.ReadAll(io.LimitReader(os.Stdin, 4096)); err != nil {
			return nil, err
		}
	} else {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%s must not be readable by group or others", path)
		}
		if data, err = os.ReadFile(path); err != nil {
			return nil, err
		}
	}
	return parseKey(data)
}

func parseKey(data []byte) (ed25519.PrivateKey, error) {
	text := strings.TrimSpace(string(data))
	if !strings.HasPrefix(text, keyPrefix) {
		return nil, errors.New("not a Runner Orchard signing key")
	}
	seed, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(text, keyPrefix))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("malformed signing key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// ParsePublicKey decodes a base64 Ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, errors.New("malformed public key")
	}
	return ed25519.PublicKey(key), nil
}

// PublicKey returns the base64 public key matching a private key.
func PublicKey(key ed25519.PrivateKey) string {
	return base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey))
}

// Sign returns the base64 signature line for data.
func Sign(keyPath string, data []byte) ([]byte, error) {
	key, err := ReadKey(keyPath)
	if err != nil {
		return nil, err
	}
	return []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, data)) + "\n"), nil
}

// Verify checks a signature produced by Sign.
func Verify(pub ed25519.PublicKey, data, sig []byte) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || len(raw) != ed25519.SignatureSize || !ed25519.Verify(pub, data, raw) {
		return errors.New("signature does not verify")
	}
	return nil
}

var sumLine = regexp.MustCompile(`^([0-9a-f]{64})  ([A-Za-z0-9][A-Za-z0-9._+-]{0,127})$`)

// ParseSums reads a SHA256SUMS file (sha256sum/shasum text format) into
// name -> hex digest. Paths, duplicates and malformed lines are rejected.
func ParseSums(data []byte) (map[string]string, error) {
	sums := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		m := sumLine.FindStringSubmatch(scanner.Text())
		if m == nil {
			return nil, fmt.Errorf("malformed SHA256SUMS line %q", scanner.Text())
		}
		if _, dup := sums[m[2]]; dup {
			return nil, fmt.Errorf("duplicate SHA256SUMS entry %q", m[2])
		}
		sums[m[2]] = m[1]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(sums) == 0 {
		return nil, errors.New("empty SHA256SUMS")
	}
	return sums, nil
}

// CheckFiles verifies that every file listed in sums exists in dir with the
// listed digest, and that dir holds no unlisted assets besides the sums and
// signature files themselves.
func CheckFiles(dir string, sums map[string]string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if name := e.Name(); name != "SHA256SUMS" && name != "SHA256SUMS.sig" {
			if _, ok := sums[name]; !ok {
				return fmt.Errorf("%s is not listed in SHA256SUMS", name)
			}
		}
	}
	for name, want := range sums {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return fmt.Errorf("%s: sha256 %s, SHA256SUMS says %s", name, got, want)
		}
	}
	return nil
}

//go:embed signing.pub
var signingPub string

// TrustedKeys returns the release public keys built into this binary, one per
// non-empty, non-comment line of signing.pub.
func TrustedKeys() ([]ed25519.PublicKey, error) {
	var keys []ed25519.PublicKey
	for _, line := range strings.Split(signingPub, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, err := ParsePublicKey(line)
		if err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, errors.New("no trusted release keys")
	}
	return keys, nil
}
