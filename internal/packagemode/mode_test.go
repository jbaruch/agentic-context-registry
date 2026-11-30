package packagemode

import (
	"io/fs"
	"testing"
)

func TestNormalize(t *testing.T) {
	t.Parallel()

	for _, test := range []struct{ mode, want fs.FileMode }{
		{0o000, 0o644},
		{fs.ModeSetuid | 0o664, 0o644},
		{0o100, 0o755},
		{0o010, 0o755},
		{0o001, 0o755},
		{fs.ModeSticky | 0o775, 0o755},
	} {
		if got := Normalize(test.mode); got != test.want {
			t.Errorf("Normalize(%#o) = %#o, want %#o", test.mode, got, test.want)
		}
	}
}
