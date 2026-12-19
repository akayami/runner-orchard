package update

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// extractWindowsBundle expands the entire verified release into a protected,
// version-specific directory. The updater, supervisor, tray and tooling all
// originate from the same signed asset.
func extractWindowsBundle(root, tag string, archive []byte) (string, error) {
	if _, ok := parse(tag); !ok {
		return "", fmt.Errorf("invalid Windows bundle version %q", tag)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return "", err
	}
	versions := filepath.Join(root, "versions")
	if err := os.MkdirAll(versions, 0755); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(versions, ".stage-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	prefix := "runner-orchard-" + tag + "-windows-amd64/"
	seen := map[string]bool{}
	var size uint64
	for _, entry := range reader.File {
		if !strings.HasPrefix(entry.Name, prefix) {
			return "", fmt.Errorf("unexpected bundle entry %q", entry.Name)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(entry.Name, prefix), "/")
		if name == "" && entry.FileInfo().IsDir() {
			continue
		}
		if !validWindowsBundlePath(name) || seen[strings.ToLower(name)] {
			return "", fmt.Errorf("unsafe or duplicate bundle entry %q", entry.Name)
		}
		seen[strings.ToLower(name)] = true
		target := filepath.Join(stage, filepath.FromSlash(name))
		if entry.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return "", err
			}
			continue
		}
		if !entry.Mode().IsRegular() || entry.UncompressedSize64 > 128<<20 || size+entry.UncompressedSize64 > 512<<20 {
			return "", fmt.Errorf("unsupported or oversized bundle entry %q", entry.Name)
		}
		size += entry.UncompressedSize64
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return "", err
		}
		if err := extractZipFile(entry, target); err != nil {
			return "", err
		}
	}
	for _, required := range []string{"VERSION", "bin/orchard.exe", "bin/orchard-tray.exe", "windows/install.ps1", "windows/update-task.ps1", "windows/tray.ps1"} {
		info, err := os.Stat(filepath.Join(stage, filepath.FromSlash(required)))
		if err != nil || !info.Mode().IsRegular() {
			return "", fmt.Errorf("%s: missing %s", tag, required)
		}
	}
	version, err := os.ReadFile(filepath.Join(stage, "VERSION"))
	if err != nil || strings.TrimSpace(string(version)) != tag {
		return "", fmt.Errorf("bundle VERSION does not match %s", tag)
	}
	// A prior interrupted attempt may have staged this tag. Keep it until the
	// new, independently verified archive has been expanded successfully.
	target := filepath.Join(versions, tag)
	if _, err := os.Stat(target); err == nil {
		if err := compareBundle(stage, target); err != nil {
			return "", err
		}
		return target, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Rename(stage, target); err != nil {
		return "", err
	}
	return target, nil
}

// Reuse an interrupted download only if its files still match the verified
// archive. Never overwrite a version directory that may contain running apps.
func compareBundle(stage, existing string) error {
	if err := filepath.WalkDir(stage, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(stage, name)
		if err != nil {
			return err
		}
		other := filepath.Join(existing, rel)
		info, err := os.Lstat(other)
		if err != nil || info.IsDir() != entry.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("existing staged bundle does not match %s", rel)
		}
		if entry.IsDir() {
			return nil
		}
		a, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(other)
		if err != nil || !bytes.Equal(a, b) {
			return fmt.Errorf("existing staged bundle does not match %s", rel)
		}
		return nil
	}); err != nil {
		return err
	}
	return filepath.WalkDir(existing, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(existing, name)
		if err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(stage, rel)); err != nil {
			return fmt.Errorf("existing staged bundle contains an unverified entry %s", rel)
		}
		return nil
	})
}

func validWindowsBundlePath(name string) bool {
	if name == "" || path.Clean(name) != name || path.IsAbs(name) || strings.ContainsAny(name, "\\:*?\"<>|\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "." || part == ".." || strings.TrimRight(part, " .") != part {
			return false
		}
		stem := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		if stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" ||
			(len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9') {
			return false
		}
	}
	return true
}

func extractZipFile(entry *zip.File, target string) error {
	input, err := entry.Open()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		return err
	}
	n, err := io.Copy(output, io.LimitReader(input, int64(entry.UncompressedSize64)+1))
	if closeErr := output.Close(); err == nil {
		err = closeErr
	}
	if err == nil && n != int64(entry.UncompressedSize64) {
		err = fmt.Errorf("invalid expanded size for %s", entry.Name)
	}
	return err
}
