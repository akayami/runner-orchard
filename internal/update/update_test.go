package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCompare(t *testing.T) {
	ordered := []string{"v0.1.0", "v0.2.0-rc.1", "v0.2.0-rc.2", "v0.2.0-rc.10", "v0.2.0", "v0.2.1", "v0.10.0", "v1.0.0"}
	for i := range ordered {
		for j := range ordered {
			got := Compare(ordered[i], ordered[j])
			if (i < j && got >= 0) || (i > j && got <= 0) || (i == j && got != 0) {
				t.Fatalf("Compare(%s, %s) = %d", ordered[i], ordered[j], got)
			}
		}
	}
}

type fixture struct {
	t        *testing.T
	dir      string
	opts     Options
	releases []ghRelease
	files    map[string][]byte
	restarts int
}

func bundle(t *testing.T, tag, script string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte(script)
	name := fmt.Sprintf("runner-orchard-%s-linux-amd64/bin/orchard", tag)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write(body)
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func newFixture(t *testing.T, key ed25519.PrivateKey) *fixture {
	if runtime.GOOS == "windows" {
		t.Skip("Unix updater fixture requires POSIX shell executables and symlinks")
	}
	f := &fixture{t: t, dir: t.TempDir(), files: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/releases" {
			json.NewEncoder(w).Encode(f.releases)
			return
		}
		data, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	}))
	t.Cleanup(srv.Close)
	old := filepath.Join(f.dir, "versions", "v0.1.0", "orchard")
	os.MkdirAll(filepath.Dir(old), 0755)
	os.WriteFile(old, []byte("#!/bin/sh\necho v0.1.0\n"), 0755)
	os.Symlink(old, filepath.Join(f.dir, "orchard"))
	f.opts = Options{Repo: "o/r", API: srv.URL, Dir: f.dir, Stamp: filepath.Join(f.dir, "last-report"),
		Current: "v0.1.0", OS: "linux", Arch: "amd64", Keys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)},
		Client: srv.Client(), HealthTimeout: 3 * time.Second, Logf: t.Logf}
	f.opts.Restart = func() error {
		f.restarts++
		return nil
	}
	return f
}

func (f *fixture) publish(tag string, pre bool, key ed25519.PrivateKey, script string) {
	archive := bundle(f.t, tag, script)
	name := fmt.Sprintf("runner-orchard-%s-linux-amd64.tar.gz", tag)
	h := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(h[:]) + "  " + name + "\n")
	base := f.opts.API + "/dl/" + tag + "/"
	f.files["/dl/"+tag+"/"+name] = archive
	f.files["/dl/"+tag+"/SHA256SUMS"] = sums
	f.files["/dl/"+tag+"/SHA256SUMS.sig"] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(key, sums)) + "\n")
	f.releases = append(f.releases, ghRelease{Tag: tag, Prerelease: pre, Assets: []asset{
		{name, base + name}, {"SHA256SUMS", base + "SHA256SUMS"}, {"SHA256SUMS.sig", base + "SHA256SUMS.sig"}}})
}

func (f *fixture) running() string {
	target, _ := os.Readlink(filepath.Join(f.dir, "orchard"))
	return filepath.Base(filepath.Dir(target))
}

func key(t *testing.T) ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestUpdatesToNewestStableAndPrunes(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.publish("v0.2.0", false, k, "#!/bin/sh\necho v0.2.0\n")
	f.publish("v0.3.0-rc.1", true, k, "#!/bin/sh\necho v0.3.0-rc.1\n")
	f.opts.Restart = func() error {
		f.restarts++
		return os.WriteFile(f.opts.Stamp, []byte(f.running()+"\n"), 0600)
	}
	if err := Run(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	if f.running() != "v0.2.0" || f.restarts != 1 {
		t.Fatalf("running %s after %d restarts", f.running(), f.restarts)
	}
	f.opts.Current, f.opts.Prerelease = "v0.2.0", true
	if err := Run(context.Background(), f.opts); err != nil {
		t.Fatal(err)
	}
	if f.running() != "v0.3.0-rc.1" {
		t.Fatalf("running %s", f.running())
	}
	entries, _ := os.ReadDir(filepath.Join(f.dir, "versions"))
	if len(entries) != 2 {
		t.Fatalf("kept %d versions, want current and previous", len(entries))
	}
}

func TestRollsBackWhenNewVersionDoesNotReport(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.publish("v0.2.0", false, k, "#!/bin/sh\necho v0.2.0\n")
	if err := Run(context.Background(), f.opts); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("got %v", err)
	}
	if f.running() != "v0.1.0" || f.restarts != 2 {
		t.Fatalf("running %s after %d restarts", f.running(), f.restarts)
	}
	// The failed version is not retried.
	f.restarts = 0
	if err := Run(context.Background(), f.opts); err != nil || f.restarts != 0 {
		t.Fatalf("retried bad version: %v, %d restarts", err, f.restarts)
	}
}

func TestRejectsUntrustedSignatureAndBadBinary(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.publish("v0.2.0", false, key(t), "#!/bin/sh\necho v0.2.0\n")
	if err := Run(context.Background(), f.opts); err == nil || !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("got %v", err)
	}
	f = newFixture(t, k)
	f.publish("v0.2.0", false, k, "#!/bin/sh\necho v9.9.9\n")
	if err := Run(context.Background(), f.opts); err == nil || !strings.Contains(err.Error(), "version check") {
		t.Fatalf("got %v", err)
	}
	if f.running() != "v0.1.0" || f.restarts != 0 {
		t.Fatalf("activated a bad binary")
	}
}

func TestIgnoresOlderVersionsAndDevBuilds(t *testing.T) {
	k := key(t)
	f := newFixture(t, k)
	f.publish("v0.0.9", false, k, "#!/bin/sh\necho v0.0.9\n")
	if err := Run(context.Background(), f.opts); err != nil || f.restarts != 0 {
		t.Fatalf("downgraded: %v", err)
	}
	f.publish("v0.2.0", false, k, "#!/bin/sh\necho v0.2.0\n")
	f.opts.Current = "dev+abc1234"
	if err := Run(context.Background(), f.opts); err != nil || f.restarts != 0 {
		t.Fatalf("updated a dev build: %v", err)
	}
}
