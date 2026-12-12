package realizeapp

import (
	"encoding/json"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// The nested realization of an install or update result reports its notices
// with the keys result.notices uses.
func TestResolvedRealizationNoticesUseResultNoticeKeys(t *testing.T) {
	t.Parallel()

	realized := Result{Agents: []string{"codex"}, Notices: []adapter.Notice{{Code: "directory_cleanup_skipped", Path: ".codex/skills", Message: "left in place"}}}
	encoded, err := json.Marshal(withRealization(dependency.ChangeResult{Changed: true}, realized))
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Realization struct {
			Agents  []string
			Notices []map[string]string
		}
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"code": "directory_cleanup_skipped", "message": ".codex/skills: left in place"}
	notices := decoded.Realization.Notices
	if len(notices) != 1 || len(notices[0]) != len(want) || notices[0]["code"] != want["code"] || notices[0]["message"] != want["message"] {
		t.Fatalf("result.realization.notices = %s, want %v", encoded, want)
	}
	if len(decoded.Realization.Agents) != 1 {
		t.Fatalf("result.realization = %s, want its agents kept", encoded)
	}
}
