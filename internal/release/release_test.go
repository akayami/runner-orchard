package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSignVerify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("private signing key file permissions are POSIX-specific; Windows verifies releases")
	}
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "release.key")
	pubText, err := GenerateKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateKey(keyPath); err == nil {
		t.Fatal("GenerateKey overwrote an existing key")
	}
	pub, err := ParsePublicKey(pubText)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("abc  runner-orchard-v1.0.0-darwin-arm64.tar.gz\n")
	sig, err := Sign(keyPath, data)
	if err != nil {
		t.Fatal(err)
	}
	if err := Verify(pub, data, sig); err != nil {
		t.Fatal(err)
	}
	if Verify(pub, append(data, 'x'), sig) == nil {
		t.Fatal("tampered data verified")
	}
	other := filepath.Join(dir, "other.key")
	otherPub, _ := GenerateKey(other)
	op, _ := ParsePublicKey(otherPub)
	if Verify(op, data, sig) == nil {
		t.Fatal("signature verified under the wrong key")
	}
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Sign(keyPath, data); err == nil {
		t.Fatal("signed with a world-readable key")
	}
}

func TestWriteNewKeyRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	pub, err := WriteNewKey(&buf)
	if err != nil {
		t.Fatal(err)
	}
	key, err := parseKey(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if PublicKey(key) != pub {
		t.Fatal("public key does not match the written private key")
	}
	if _, err := parseKey([]byte("not a key")); err == nil {
		t.Fatal("garbage parsed as a key")
	}
}

func TestSumsAndFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256([]byte(body))
		return hex.EncodeToString(s[:])
	}
	a := write("a.tar.gz", "alpha")
	b := write("b.zip", "beta")
	sums, err := ParseSums([]byte(a + "  a.tar.gz\n" + b + "  b.zip\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckFiles(dir, sums); err != nil {
		t.Fatal(err)
	}
	write("b.zip", "tampered")
	if err := CheckFiles(dir, sums); err == nil || !strings.Contains(err.Error(), "b.zip") {
		t.Fatalf("tampered asset not caught: %v", err)
	}
	write("b.zip", "beta")
	write("extra.tar.gz", "unlisted")
	if CheckFiles(dir, sums) == nil {
		t.Fatal("unlisted asset accepted")
	}
	for _, bad := range []string{"", a + "  ../escape\n", a + " a.tar.gz\n", a + "  a.tar.gz\n" + a + "  a.tar.gz\n"} {
		if _, err := ParseSums([]byte(bad)); err == nil {
			t.Errorf("ParseSums accepted %q", bad)
		}
	}
}
