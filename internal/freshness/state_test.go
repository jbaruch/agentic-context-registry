package freshness

import (
	"os"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)

func TestStateRoundTripAndUnknownVersionRewrite(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	store := Store{BaseDirectory: t.TempDir()}
	if err := store.Write(project, fixedNow, PolicyOutdated, OutcomeOK); err != nil {
		t.Fatal(err)
	}
	state, usable, err := store.Read(project)
	if err != nil || !usable {
		t.Fatalf("Read() = %#v, %t, %v", state, usable, err)
	}
	if state.SchemaVersion != 1 || state.LastCheckedAt != fixedNow || state.LastPolicy != PolicyOutdated || state.LastOutcome != OutcomeOK {
		t.Fatalf("state = %#v", state)
	}
	statePath, _, err := store.Paths(project)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(content), `{"schemaVersion":1,"project":"sha256:`) || !strings.Contains(string(content), `"lastCheckedAt":"2026-09-01T12:00:00Z"`) {
		t.Fatalf("state JSON = %s", content)
	}
	newer := strings.Replace(string(content), `"schemaVersion":1`, `"schemaVersion":99`, 1)
	if err := os.WriteFile(statePath, []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, usable, err := store.Read(project); err != nil || usable {
		t.Fatalf("newer Read() usable = %t, error = %v", usable, err)
	}
	if err := store.Write(project, fixedNow.Add(time.Hour), PolicyInstall, OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	rewritten, usable, err := store.Read(project)
	if err != nil || !usable || rewritten.SchemaVersion != 1 || rewritten.LastPolicy != PolicyInstall {
		t.Fatalf("rewritten = %#v, %t, %v", rewritten, usable, err)
	}
}
