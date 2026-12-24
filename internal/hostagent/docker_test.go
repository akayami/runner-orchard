//go:build unix

package hostagent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The fake records arguments and stdin; FAKE_MODE selects its behaviour.
const fakeScript = `#!/bin/sh
d=$FAKE_DIR
echo "$* ${ORCHARD_DISPATCH:-}" >>"$d/args"
case "$1" in
inspect)
  case "$FAKE_MODE" in
  missing) echo "Error: No such container: box" >&2; exit 1 ;;
  down) echo "Cannot connect to the Docker daemon" >&2; exit 1 ;;
  esac
  [ -f "$d/stdin" ] && echo "running|7" || echo "created|7" ;;
top) printf 'PID COMMAND\n1 docker-init\n9 Runner.Worker\n' ;;
start)
  # As the real one: "docker start" has few flags.
  for a in "$@"; do case "$a" in --attach|--interactive|-a|-i) ;; -*) echo "unknown flag: $a" >&2; exit 125 ;; esac; done
  case "$FAKE_MODE" in
  fail) echo "boom" >&2; exit 1 ;;
  esac
  IFS= read -r line
  printf '%s\n' "$line" >"$d/stdin"
  echo "$line"
  exec sleep 30 ;;
esac
`

func fakeCLI(t *testing.T, mode string) (*CLI, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", dir)
	t.Setenv("FAKE_MODE", mode)
	return &CLI{ComposeFiles: []string{"a.yaml", "b.yaml"}, EnvFile: ".env",
		timeout: 5 * time.Second, check: 10 * time.Millisecond, settle: 10 * time.Millisecond}, dir
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCLI(t *testing.T) {
	ctx := context.Background()
	c, dir := fakeCLI(t, "")
	if err := c.Create(ctx, "runner-1", []string{"ORCHARD_DISPATCH=7"}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := c.Start(ctx, "box", "synthetic-jit"); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 4*time.Second {
		t.Fatal("the client was not ended")
	}
	if read(t, dir+"/stdin") != "synthetic-jit\n" {
		t.Fatal("line not delivered")
	}
	args := read(t, dir+"/args")
	if strings.Contains(args, "synthetic-jit") ||
		!strings.Contains(args, "compose -f a.yaml -f b.yaml --env-file .env up --no-start --force-recreate --no-deps runner-1 7\n") ||
		!strings.Contains(args, "start --attach --interactive box") {
		t.Fatal(args)
	}
	status, label, err := c.Inspect(ctx, "box")
	if status != "running" || label != "7" || err != nil {
		t.Fatal(status, label, err)
	}
	commands, err := c.Top(ctx, "box")
	if !slices.Equal(commands, []string{"docker-init", workerName}) || err != nil {
		t.Fatal(commands, err)
	}
	if err := c.Stop(ctx, "box"); err != nil {
		t.Fatal(err)
	}
}

func TestCLIFailures(t *testing.T) {
	ctx := context.Background()
	c, _ := fakeCLI(t, "missing")
	if status, _, err := c.Inspect(ctx, "box"); status != statusMissing || err != nil {
		t.Fatal(status, err)
	}
	t.Setenv("FAKE_MODE", "down")
	if _, _, err := c.Inspect(ctx, "box"); err == nil {
		t.Fatal("a daemon error is not a missing container")
	}
	t.Setenv("FAKE_MODE", "fail")
	err := c.Start(ctx, "box", "synthetic-jit")
	if err == nil || strings.Contains(err.Error(), "synthetic-jit") {
		t.Fatal(err)
	}
}
