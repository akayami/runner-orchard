// Package update replaces the installed orchard binary with the newest signed
// GitHub release, then rolls back if the new collector does not report.
//
// Layout under Dir:
//
//	versions/<tag>/orchard   one directory per installed release
//	orchard                  symlink to the running version (services use it)
//	bad-versions             tags that failed their health check here
package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akayami/runner-orchard/internal/release"
)

type Options struct {
	Repo          string // owner/name
	API           string // GitHub API base URL
	Dir           string // install directory
	Stamp         string // file the collector writes after an accepted report
	Prerelease    bool   // also consider pre-releases
	Current       string // running version
	OS, Arch      string
	Keys          []ed25519.PublicKey
	Client        *http.Client
	Restart       func() error
	HealthTimeout time.Duration
	Logf          func(string, ...any)
	// InstallWindows installs a verified Windows bundle. It runs from a
	// different executable than the Windows supervisor it replaces.
	InstallWindows func(context.Context, string, []byte) error
}

var semverRE = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.]+))?$`)

type semver struct {
	nums [3]int
	pre  []string
}

func parse(v string) (semver, bool) {
	m := semverRE.FindStringSubmatch(v)
	if m == nil {
		return semver{}, false
	}
	var s semver
	for i := range 3 {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return semver{}, false
		}
		s.nums[i] = n
	}
	if m[4] != "" {
		s.pre = strings.Split(m[4], ".")
	}
	return s, true
}

// Compare orders versions by semver precedence. Both must parse.
func Compare(a, b string) int {
	x, _ := parse(a)
	y, _ := parse(b)
	for i := range 3 {
		if c := x.nums[i] - y.nums[i]; c != 0 {
			return c
		}
	}
	switch {
	case len(x.pre) == 0 && len(y.pre) == 0:
		return 0
	case len(x.pre) == 0:
		return 1
	case len(y.pre) == 0:
		return -1
	}
	for i := 0; i < len(x.pre) && i < len(y.pre); i++ {
		p, q := x.pre[i], y.pre[i]
		pn, pe := strconv.Atoi(p)
		qn, qe := strconv.Atoi(q)
		switch {
		case pe == nil && qe == nil:
			if pn != qn {
				return pn - qn
			}
		case pe == nil:
			return -1
		case qe == nil:
			return 1
		default:
			if c := strings.Compare(p, q); c != 0 {
				return c
			}
		}
	}
	return len(x.pre) - len(y.pre)
}

type asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}
type ghRelease struct {
	Tag        string  `json:"tag_name"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []asset `json:"assets"`
}

func (o *Options) assetName(tag string) string {
	if o.OS == "windows" {
		return fmt.Sprintf("runner-orchard-%s-%s-%s.zip", tag, o.OS, o.Arch)
	}
	return fmt.Sprintf("runner-orchard-%s-%s-%s.tar.gz", tag, o.OS, o.Arch)
}

func (o *Options) get(ctx context.Context, url string, limit int64, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "runner-orchard/"+o.Current)
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("GET %s: response too large", url)
	}
	return nil
}

func (o *Options) bad() []string {
	data, _ := os.ReadFile(filepath.Join(o.Dir, "bad-versions"))
	return strings.Fields(string(data))
}

// pick returns the newest eligible release newer than the running version.
func (o *Options) pick(releases []ghRelease) *ghRelease {
	var best *ghRelease
	bad := o.bad()
	for i := range releases {
		r := &releases[i]
		if r.Draft || (r.Prerelease && !o.Prerelease) || slices.Contains(bad, r.Tag) {
			continue
		}
		if _, ok := parse(r.Tag); !ok || Compare(r.Tag, o.Current) <= 0 {
			continue
		}
		if best != nil && Compare(r.Tag, best.Tag) <= 0 {
			continue
		}
		names := map[string]bool{}
		for _, a := range r.Assets {
			names[a.Name] = true
		}
		if names["SHA256SUMS"] && names["SHA256SUMS.sig"] && names[o.assetName(r.Tag)] {
			best = r
		}
	}
	return best
}

// Run performs one update check. It returns nil when nothing needed doing.
func Run(ctx context.Context, o Options) error {
	if _, ok := parse(o.Current); !ok {
		o.Logf("running %s, not a release build; not updating", o.Current)
		return nil
	}
	if o.OS == "windows" && o.InstallWindows == nil {
		return errors.New("Windows updates require a Windows installation handler")
	}
	var buf bytes.Buffer
	if err := o.get(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=30", o.API, o.Repo), 4<<20, &buf); err != nil {
		return err
	}
	var releases []ghRelease
	if err := json.Unmarshal(buf.Bytes(), &releases); err != nil {
		return fmt.Errorf("cannot read release list: %w", err)
	}
	r := o.pick(releases)
	if r == nil {
		o.Logf("%s is current", o.Current)
		return nil
	}
	urls := map[string]string{}
	for _, a := range r.Assets {
		urls[a.Name] = a.URL
	}
	var sums, sig bytes.Buffer
	if err := o.get(ctx, urls["SHA256SUMS"], 64<<10, &sums); err != nil {
		return err
	}
	if err := o.get(ctx, urls["SHA256SUMS.sig"], 4<<10, &sig); err != nil {
		return err
	}
	verified := false
	for _, key := range o.Keys {
		if release.Verify(key, sums.Bytes(), sig.Bytes()) == nil {
			verified = true
			break
		}
	}
	if !verified {
		return fmt.Errorf("%s: SHA256SUMS signature is not from a trusted key", r.Tag)
	}
	parsed, err := release.ParseSums(sums.Bytes())
	if err != nil {
		return err
	}
	name := o.assetName(r.Tag)
	want, ok := parsed[name]
	if !ok {
		return fmt.Errorf("%s is not listed in SHA256SUMS", name)
	}
	var archive bytes.Buffer
	if err := o.get(ctx, urls[name], 256<<20, &archive); err != nil {
		return err
	}
	if got := sha256.Sum256(archive.Bytes()); hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("%s does not match SHA256SUMS", name)
	}
	o.Logf("installing %s", r.Tag)
	if o.OS == "windows" {
		return o.InstallWindows(ctx, r.Tag, archive.Bytes())
	}
	binary, err := o.extract(r.Tag, archive.Bytes())
	if err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, binary, "version").Output()
	if err != nil || strings.TrimSpace(string(out)) != r.Tag {
		return fmt.Errorf("%s: new binary failed its version check", r.Tag)
	}
	return o.activate(r.Tag, binary)
}

// extract writes <bundle>/bin/orchard to versions/<tag>/orchard.
func (o *Options) extract(tag string, data []byte) (string, error) {
	want := fmt.Sprintf("runner-orchard-%s-%s-%s/bin/orchard", tag, o.OS, o.Arch)
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("%s: archive has no orchard binary", tag)
		}
		if err != nil {
			return "", err
		}
		if h.Name != want || h.Typeflag != tar.TypeReg {
			continue
		}
		dir := filepath.Join(o.Dir, "versions", tag)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
		target := filepath.Join(dir, "orchard")
		tmp := target + ".tmp"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
		if err != nil {
			return "", err
		}
		_, err = io.Copy(f, io.LimitReader(tr, 128<<20))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, target)
		}
		if err != nil {
			os.Remove(tmp)
			return "", err
		}
		return target, nil
	}
}

func (o *Options) link(target string) error {
	path := filepath.Join(o.Dir, "orchard")
	tmp := path + ".new"
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// activate points the service at the new binary, restarts it and waits for an
// accepted report from it. Without one it restores the previous binary.
func (o *Options) activate(tag, binary string) error {
	path := filepath.Join(o.Dir, "orchard")
	previous, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("%s is not a symlink; reinstall to enable updates", path)
	}
	if err := o.link(binary); err != nil {
		return err
	}
	started := time.Now()
	if err := o.Restart(); err == nil && o.healthy(tag, started) {
		o.Logf("%s is running and reporting", tag)
		o.prune(binary, previous)
		return nil
	}
	o.Logf("%s did not report; rolling back", tag)
	if err := o.link(previous); err != nil {
		return fmt.Errorf("rollback failed: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(o.Dir, "bad-versions"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err == nil {
		fmt.Fprintln(f, tag)
		f.Close()
	}
	if err := o.Restart(); err != nil {
		return fmt.Errorf("%s rolled back, but restarting failed: %w", tag, err)
	}
	return fmt.Errorf("%s failed its health check and was rolled back", tag)
}

func (o *Options) healthy(tag string, since time.Time) bool {
	deadline := time.Now().Add(o.HealthTimeout)
	for time.Now().Before(deadline) {
		if info, err := os.Stat(o.Stamp); err == nil && !info.ModTime().Before(since.Add(-time.Second)) {
			if data, err := os.ReadFile(o.Stamp); err == nil && strings.TrimSpace(string(data)) == tag {
				return true
			}
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

// prune keeps only the running and previous versions.
func (o *Options) prune(keep ...string) {
	entries, _ := os.ReadDir(filepath.Join(o.Dir, "versions"))
	for _, e := range entries {
		dir := filepath.Join(o.Dir, "versions", e.Name())
		if !slices.ContainsFunc(keep, func(k string) bool { return filepath.Dir(k) == dir }) {
			os.RemoveAll(dir)
		}
	}
}
