package migrateapp

import "testing"

func TestMigrationRecoveryCommands(t *testing.T) {
	const path = "other team's $(echo wrong)/repo"
	base := []string{"tessl", "--project", path, "--map", "x/y=github:a/b", "--map=z/w=github:c/d", "--vendor-unmapped", "--non-interactive"}
	const token = "--accept-reviewed-changes"
	for _, tc := range []struct {
		name            string
		step            migrationStep
		input, expected []string
	}{
		{"control bytes", retryMigration, []string{"--mapping-file", "bad\x1b\t\u202efile"}, []string{"--mapping-file", "bad\x1b\t\u202efile"}},
		{"retry", retryMigration, []string{"--finalize", "--json"}, []string{"--finalize", "--json"}},
		{"preview", previewFinalization, []string{"--finalize", "--"}, []string{"--finalize", "--dry-run", "--"}},
		{"coexistence", applyCoexistence, []string{"--dry-run", token, "prior", "--finalize"}, nil},
		{"vendor", vendorCoexistence, []string{"--finalize"}, nil},
		{"refresh", reviewFinalization, []string{"--finalize", token + "=stale"}, []string{"--finalize", "--dry-run"}},
		{"unneeded acceptance", dropAcceptance, []string{"--finalize", token, "stale", "--dry-run"}, []string{"--finalize", "--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(migrationArgs(nil), base...)
			command := append(args, tc.input...).command(tc.step)
			want := append([]string{"acr", "migrate"}, base...)
			assertRetryArgs(t, command, append(want, tc.expected...))
		})
	}
}
