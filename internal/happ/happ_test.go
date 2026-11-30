package happ

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFakeHerdrApp(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "herdr-app")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnsureSpaceForTerminalCreatesAndReusesByFolder(t *testing.T) {
	projDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "calls.log")
	stateFile := filepath.Join(t.TempDir(), "owned")

	fake := writeFakeHerdrApp(t, `
LOG="`+logFile+`"
STATE="`+stateFile+`"
echo "$*" >> "$LOG"
cmd="$1"
if [ "$cmd" = "ls" ]; then
  if [ -f "$STATE" ]; then
    echo '{"spaces":[{"id":"sp1","name":"proj","folder":"`+projDir+`","machine":null,"active":true,"tabs":[{"id":"tb1","name":"1","active":true,"settled":false,"terminals":[{"terminal":"t1"}]}]}]}'
  else
    echo '{"spaces":[]}'
  fi
  exit 0
fi
if [ "$cmd" = "do" ]; then
  sub="$2"
  if [ "$sub" = "space.new" ]; then
    echo '{"space":"sp1","tab":"tb_shell"}'
    exit 0
  fi
  if [ "$sub" = "terminal.keep" ]; then
    touch "$STATE"
    echo '{}'
    exit 0
  fi
  echo '{}'
  exit 0
fi
`)

	client := New(fake)
	// First call: no existing space -> Adopt creates sp1 with project name and keeps t1
	spID, created, err := client.EnsureSpaceForTerminal(context.Background(), "proj", projDir, "t1")
	if err != nil {
		t.Fatalf("EnsureSpaceForTerminal create failed: %v", err)
	}
	if spID != "sp1" || !created {
		t.Fatalf("expected (sp1, true), got (%q, %v)", spID, created)
	}

	// Second call on same folder: reuses sp1 via Keep without space.new
	spID2, created2, err := client.EnsureSpaceForTerminal(context.Background(), "proj", projDir, "t1")
	if err != nil {
		t.Fatalf("EnsureSpaceForTerminal reuse failed: %v", err)
	}
	if spID2 != "sp1" || created2 {
		t.Fatalf("expected (sp1, false), got (%q, %v)", spID2, created2)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(rawLog), "do space.new"); count != 1 {
		t.Fatalf("expected exactly 1 space.new call, got %d:\n%s", count, rawLog)
	}
}

func TestMoveTerminalParksOldSpaceAndRejectsCrossMachine(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "move.log")
	stateFile := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(stateFile, []byte("spA"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := writeFakeHerdrApp(t, `
LOG="`+logFile+`"
STATE="`+stateFile+`"
echo "$*" >> "$LOG"
cmd="$1"
if [ "$cmd" = "ls" ]; then
  cur=$(cat "$STATE")
  if [ "$cur" = "spA" ]; then
    echo '{"spaces":[{"id":"spA","name":"A","folder":"/tmp/a","machine":null,"active":true,"tabs":[{"id":"tbA","name":"1","active":true,"settled":false,"terminals":[{"terminal":"t9"}]}]},{"id":"spB","name":"B","folder":"/tmp/b","machine":null,"active":false,"tabs":[]},{"id":"myserver/spR","name":"R","folder":"/root","machine":"myserver","active":false,"tabs":[]}]}'
  elif [ "$cur" = "parked" ]; then
    echo '{"spaces":[{"id":"spA","name":"A","folder":"/tmp/a","machine":null,"active":true,"tabs":[]},{"id":"spB","name":"B","folder":"/tmp/b","machine":null,"active":false,"tabs":[]},{"id":"myserver/spR","name":"R","folder":"/root","machine":"myserver","active":false,"tabs":[]}]}'
  else
    echo '{"spaces":[{"id":"spA","name":"A","folder":"/tmp/a","machine":null,"active":false,"tabs":[]},{"id":"spB","name":"B","folder":"/tmp/b","machine":null,"active":true,"tabs":[{"id":"tbB","name":"1","active":true,"settled":false,"terminals":[{"terminal":"t9"}]}]},{"id":"myserver/spR","name":"R","folder":"/root","machine":"myserver","active":false,"tabs":[]}]}'
  fi
  exit 0
fi
if [ "$cmd" = "do" ]; then
  sub="$2"
  if [ "$sub" = "terminal.park" ]; then
    echo "parked" > "$STATE"
  elif [ "$sub" = "terminal.keep" ]; then
    echo "spB" > "$STATE"
  fi
  echo '{}'
  exit 0
fi
`)

	client := New(fake)

	// Cross-machine move must fail clearly before touching app state
	if _, err := client.MoveTerminal(context.Background(), "myserver/spR", "t9"); err == nil {
		t.Fatalf("expected cross-machine move error")
	}

	// Move t9 from spA -> spB
	folder, err := client.MoveTerminal(context.Background(), "spB", "t9")
	if err != nil {
		t.Fatalf("MoveTerminal failed: %v", err)
	}
	if folder != "/tmp/b" {
		t.Fatalf("expected target folder /tmp/b, got %q", folder)
	}

	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, "do terminal.park --terminal t9") {
		t.Fatalf("expected terminal.park in log:\n%s", logStr)
	}
	if !strings.Contains(logStr, "do terminal.keep --place tab --terminal t9") {
		t.Fatalf("expected terminal.keep in log:\n%s", logStr)
	}
}
