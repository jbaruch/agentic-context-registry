package producerconvert

import "testing"

func TestFormatTextIndentsMultiLineBlockerReason(t *testing.T) {
	t.Parallel()

	report := Report{Blockers: []Blocker{{Path: ".gitignore", Lines: []int{3}, Reason: "cause; fix", textReason: "cause\nfix", Remedy: "edit it"}}}
	want := "Clean conversion refused before writes:\n  .gitignore:3: cause\n    fix\n    edit it\n"
	if got := FormatText(report); got != want {
		t.Fatalf("FormatText() = %q, want %q", got, want)
	}
}
