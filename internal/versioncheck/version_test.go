package versioncheck

import "testing"

// TestNewerOrdersStableReleasesOnly is the comparison table: a notice fires
// only for a stable release strictly after a comparable running version.
func TestNewerOrdersStableReleasesOnly(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		running string
		latest  string
		want    bool
	}{
		{name: "older linker version", running: "0.1.0", latest: "v0.2.0", want: true},
		{name: "pseudo-version behind", running: "v0.0.0-20260901120000-abcdefabcdef", latest: "v0.2.0", want: true},
		{name: "current", running: "0.2.0", latest: "v0.2.0", want: false},
		{name: "newer", running: "0.3.0", latest: "v0.2.0", want: false},
		{name: "development build", running: "dev", latest: "v0.2.0", want: false},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := Newer(test.running, test.latest); got != test.want {
				t.Fatalf("Newer(%q, %q) = %t, want %t", test.running, test.latest, got, test.want)
			}
		})
	}
}
