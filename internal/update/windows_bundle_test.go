package update

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func windowsZip(t *testing.T, tag string, extra ...string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	prefix := "runner-orchard-" + tag + "-windows-amd64/"
	files := map[string]string{
		"VERSION": tag + "\n", "bin/orchard.exe": "supervisor",
		"bin/orchard-tray.exe": "tray", "windows/install.ps1": "installer",
		"windows/update-task.ps1": "scheduled task tool",
		"windows/tray.ps1":        "tray compatibility entry point",
		"windows/build-tray.ps1":  "tray build tool", "docs/releases.md": "release documentation",
	}
	for _, name := range extra {
		files[name] = "unexpected"
	}
	for name, content := range files {
		entry, err := writer.Create(prefix + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestExtractCompleteWindowsBundle(t *testing.T) {
	root := t.TempDir()
	tag := "v0.2.0-rc.6"
	archive := windowsZip(t, tag)
	dir, err := extractWindowsBundle(root, tag, archive)
	if err != nil {
		t.Fatal(err)
	}
	for name, expected := range map[string]string{"bin/orchard.exe": "supervisor", "bin/orchard-tray.exe": "tray", "windows/install.ps1": "installer", "windows/build-tray.ps1": "tray build tool"} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || string(data) != expected {
			t.Fatalf("%s: got %q, %v", name, data, err)
		}
	}
	// A reboot after extraction must not prevent the next task from retrying.
	if retry, err := extractWindowsBundle(root, tag, archive); err != nil || retry != dir {
		t.Fatalf("retry: %q, %v", retry, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "orchard-tray.exe"), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractWindowsBundle(root, tag, archive); err == nil {
		t.Fatal("reused a modified staged tray")
	}
}

func TestWindowsBundleRejectsUnsafePaths(t *testing.T) {
	for _, name := range []string{"../escape", `bin\orchard.exe`, "bin/orchard.exe:alternate", "bin/CON.txt", "bin/ORCHARD.EXE", "windows/../outside", "bin/trailing. "} {
		t.Run(strings.ReplaceAll(name, "/", "_"), func(t *testing.T) {
			if _, err := extractWindowsBundle(t.TempDir(), "v1.0.0", windowsZip(t, "v1.0.0", name)); err == nil {
				t.Fatalf("accepted unsafe entry %q", name)
			}
		})
	}
}

func TestWindowsSignedReleaseSelection(t *testing.T) {
	trusted := key(t)
	tag := "v0.2.0-rc.6"
	archive := windowsZip(t, tag)
	name := "runner-orchard-" + tag + "-windows-amd64.zip"
	digest := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(digest[:]) + "  " + name + "\n")
	var releases []ghRelease
	files := map[string][]byte{
		"/" + name: archive, "/SHA256SUMS": sums,
		"/SHA256SUMS.sig": []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(trusted, sums))),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases") {
			json.NewEncoder(w).Encode(releases)
			return
		}
		w.Write(files[r.URL.Path])
	}))
	defer srv.Close()
	releases = []ghRelease{{Tag: tag, Prerelease: true, Assets: []asset{{name, srv.URL + "/" + name}, {"SHA256SUMS", srv.URL + "/SHA256SUMS"}, {"SHA256SUMS.sig", srv.URL + "/SHA256SUMS.sig"}}}}
	called := 0
	opts := Options{Repo: "o/r", API: srv.URL, Dir: t.TempDir(), OS: "windows", Arch: "amd64", Current: "v0.2.0-rc.5", Keys: []ed25519.PublicKey{trusted.Public().(ed25519.PublicKey)}, Client: srv.Client(), Logf: t.Logf}
	opts.InstallWindows = func(_ context.Context, got string, payload []byte) error {
		called++
		if got != tag || !bytes.Equal(payload, archive) {
			t.Fatalf("wrong bundle %s", got)
		}
		_, err := extractWindowsBundle(opts.Dir, got, payload)
		return err
	}
	if err := Run(context.Background(), opts); err != nil || called != 0 {
		t.Fatalf("prerelease was not opted in: %v, %d", err, called)
	}
	opts.Prerelease = true
	if err := Run(context.Background(), opts); err != nil || called != 1 {
		t.Fatalf("verified Windows update: %v, %d", err, called)
	}
	files["/SHA256SUMS.sig"] = []byte("invalid")
	if err := Run(context.Background(), opts); err == nil || called != 1 {
		t.Fatalf("untrusted Windows bundle reached installer: %v, %d", err, called)
	}
	files["/SHA256SUMS.sig"] = []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(trusted, sums)))
	files["/"+name] = []byte("tampered bundle")
	if err := Run(context.Background(), opts); err == nil || called != 1 {
		t.Fatalf("modified Windows bundle reached installer: %v, %d", err, called)
	}
}
