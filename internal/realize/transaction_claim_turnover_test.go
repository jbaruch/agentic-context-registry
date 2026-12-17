package realize

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestClaimCreationErrorsStayBounded(t *testing.T) {
	for _, fixture := range []struct {
		name, site      string
		fault           syscall.Errno
		attempts, opens int
		recover         bool
	}{
		{"permanent mkdir turnover", "mkdir", syscall.EINVAL, transactionClaimAttempts, 0, false},
		{"permanent open turnover", "open", syscall.EINVAL, transactionClaimAttempts, 0, false},
		{"mkdir denied", "mkdir", syscall.EACCES, 1, 0, false},
		{"open denied", "open", syscall.EACCES, 1, 0, false},
		{"temporary mkdir turnover", "mkdir", syscall.EINVAL, 2, 1, true},
		{"temporary open turnover", "open", syscall.EINVAL, 2, 1, true},
		{"open missing directory", "open", syscall.ENOENT, 2, 1, true},
		{"directory lstat", "lstat", syscall.EINVAL, 1, 0, false},
		{"locked descriptor stat", "locked-stat", syscall.EINVAL, 1, 1, false},
		{"locked path check", "locked-lstat", syscall.EINVAL, 1, 1, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			ops := defaultTransactionClaimOps()
			attempts, opens, closes, stats := 0, 0, 0, 0
			failure := func(name string) error {
				attempts++
				if fixture.recover && attempts > 1 {
					return nil
				}
				return &os.PathError{Op: fixture.site, Path: name, Err: fixture.fault}
			}
			ops.mkdir = func(root *os.Root, name string, mode os.FileMode) error {
				if fixture.site == "mkdir" && name == ".agents" {
					if err := failure(name); err != nil {
						return err
					}
				}
				return root.Mkdir(name, mode)
			}
			ops.open = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
				if fixture.site == "open" {
					if err := failure(name); err != nil {
						return nil, err
					}
				}
				opens++
				return root.OpenFile(name, flags, mode)
			}
			ops.close = func(f *os.File) error { closes++; return f.Close() }
			ops.stat = func(f *os.File) (os.FileInfo, error) {
				stats++
				if fixture.site == "locked-stat" && stats == 2 {
					return nil, failure(f.Name())
				}
				return f.Stat()
			}
			lstat := ops.lstat
			ops.lstat = func(root *os.Root, name string) (os.FileInfo, error) {
				if fixture.site == "lstat" && name == ".agents" ||
					fixture.site == "locked-lstat" && stats == 2 && attempts == 0 {
					return nil, failure(name)
				}
				return lstat(root, name)
			}
			claim, err := claimTransactionsWithOps(t.Context(), project, &ops)
			if fixture.recover {
				if err != nil {
					t.Fatalf("temporary fault prevented acquisition: %v", err)
				}
				t.Cleanup(func() { closeTestClaim(t, claim) })
				requireBusyClaim(t, project)
				closeTestClaim(t, claim)
				if fixture.site == "open" {
					if entries, err := os.ReadDir(filepath.Join(project, transactionDirectory)); err != nil || len(entries) != 0 {
						t.Fatalf("want empty directory retained across retry, got %v, %v", entries, err)
					}
				}
			} else {
				if claim != nil {
					closeTestClaim(t, claim)
					t.Fatal("accepted failed acquisition")
				}
				if !errors.Is(err, fixture.fault) || strings.Contains(err.Error(), project) {
					t.Fatalf("lost contextual cause: %v", err)
				}
			}
			if attempts != fixture.attempts || opens != fixture.opens || closes != opens {
				t.Fatalf("attempts=%d, opens=%d, closes=%d; want attempts=%d and opens=closes=%d",
					attempts, opens, closes, fixture.attempts, fixture.opens)
			}
		})
	}
}
