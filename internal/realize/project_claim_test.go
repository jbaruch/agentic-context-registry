//go:build !windows

package realize

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestProjectClaimWaitsForLiveHolder(t *testing.T) {
	const releaseDelay = 11 * time.Second
	project := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		holder, err := ClaimProject(project)
		if err != nil {
			t.Fatal(err)
		}
		released := make(chan error, 1)
		go func() {
			time.Sleep(releaseDelay)
			released <- holder.Close()
		}()

		started := time.Now()
		successor, err := ClaimProject(project)
		elapsed := time.Since(started)
		if releaseErr := <-released; releaseErr != nil {
			t.Error(releaseErr)
		}
		if elapsed < releaseDelay {
			t.Error("claim returned before the holder released the lock")
		}
		if err != nil {
			t.Fatalf("claim after holder release: %v", err)
		}
		if err := successor.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestProjectClaimStopsWaiting(t *testing.T) {
	const bound = 50 * time.Millisecond
	project := t.TempDir()
	for _, cancel := range []bool{false, true} {
		name := "deadline"
		if cancel {
			name = "cancellation"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				holder, err := ClaimProject(project)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := holder.Close(); err != nil {
						t.Error(err)
					}
				}()
				root, err := OpenProjectRoot(project)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()

				ctx, stop := context.WithTimeout(t.Context(), bound)
				defer stop()
				want := context.DeadlineExceeded
				if cancel {
					want = context.Canceled
					time.AfterFunc(bound/2, stop)
				}
				started := time.Now()
				contender, err := ClaimRootProjectContext(ctx, root)
				if err == nil {
					t.Fatalf("claim succeeded while holder owned the lock. Close: %v", contender.Close())
				}
				if !errors.Is(err, want) {
					t.Fatalf("claim error = %v, want %v", err, want)
				}
				var busy *TransactionBusyError
				if !errors.As(err, &busy) || busy.fence || busy.Path != projectClaimLabel {
					t.Fatalf("claim error = %v, want transaction_busy for project directory", err)
				}
				if elapsed := time.Since(started); !cancel && elapsed != bound {
					t.Fatalf("claim returned after %s, want %s", elapsed, bound)
				}
			})
		})
	}
}

func TestCanceledProjectClaimWithoutContention(t *testing.T) {
	project := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	claim, err := claimProject(ctx, project)
	if claim != nil {
		t.Fatalf("canceled claim acquired the project: close returned %v", claim.Close())
	}
	var busy *TransactionBusyError
	if !errors.Is(err, context.Canceled) || errors.As(err, &busy) {
		t.Fatalf("claim error = %v, want cancellation without transaction_busy", err)
	}
	successor, err := ClaimProject(project)
	if err != nil {
		t.Fatalf("claim after cancellation: %v", err)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectClaimReleaseAllowsSuccessorWithDuplicatedDescriptor(t *testing.T) {
	project := t.TempDir()
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	// A concurrent fork can temporarily keep a copy open until exec.
	copyFD, err := syscall.Dup(int(claim.directory.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(copyFD)
	t.Cleanup(func() {
		if err := syscall.Close(copyFD); err != nil {
			t.Error(err)
		}
	})
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	successor, err := ClaimProject(project)
	if err != nil {
		t.Fatalf("released claim still barred a successor: %v", err)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectClaimRefusesReplacedDirectory(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Rename(project, project+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := claim.Recover(t.Context()); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("recovery accepted a replaced project: %v", err)
	}
	if _, err := NewEngine().ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, nil, nil); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("apply accepted a replaced project: %v", err)
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatalf("refused calls left entries %v: %v", entries, err)
	}
}

func TestProjectClaimFencesOpenedStateWriters(t *testing.T) {
	project := t.TempDir()
	held, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	root, err := OpenProjectRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, mutate := range map[string]func(*testing.T) error{
		"ordinary state write": func(t *testing.T) error {
			closeClaim, err := ClaimRootStateMutationContext(contentionContext(t), root)
			if err == nil {
				return closeClaim()
			}
			return err
		},
		"local state transaction": func(t *testing.T) error { return ApplyRootFileTransaction(contentionContext(t), root, nil) },
		"first selected install":  func(t *testing.T) error { return CommitSelectedInstall(contentionContext(t), root, false, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var busy *TransactionBusyError
				err := mutate(t)
				if !errors.As(err, &busy) {
					t.Fatalf("contending state writer returned %v", err)
				}
				if got := err.Error(); got != "transaction_busy: another ACR mutation holds project directory; waiting was interrupted, rerun the command to wait again" {
					t.Fatalf("unexpected contention diagnostic: %q", got)
				}
			})
			if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
				t.Fatalf("contending writer left %v, err=%v", entries, err)
			}
		})
	}
}

func TestConvergedApplyRequiresSharedGitClaim(t *testing.T) {
	for _, fixture := range []struct {
		name              string
		existing, gitBusy bool
	}{
		{"absent", false, true},
		{"empty", true, true},
		{"staging", true, false},
		{"replacement", true, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			directory := filepath.Join(project, transactionDirectory)
			if fixture.existing {
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			claim, err := ClaimProject(project)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := claim.Close(); err != nil {
					t.Error(err)
				}
			})
			if fixture.gitBusy {

				initGit(t, project)
				root, err := OpenProjectRoot(project)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				layout, err := requireGitLayout(t.Context(), root)
				if err != nil {
					t.Fatal(err)
				}
				var sibling gitExclusionClaim
				if err := sibling.lock(t.Context(), root, layout); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := sibling.close(); err != nil {
						t.Error(err)
					}
				})
				if fixture.existing {
					if err := os.Chmod(directory, 0o500); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() {
						if err := os.Chmod(directory, 0o700); err != nil {
							t.Error(err)
						}
					})
				}

				if _, err := claim.Recover(t.Context()); err != nil {
					t.Fatal(err)
				}
				synctest.Test(t, func(t *testing.T) {
					_, err := NewEngine().ApplyClaimed(contentionContext(t), claim, testLedger(), Ledger{}, nil, nil, nil)
					var busy *TransactionBusyError
					if !errors.As(err, &busy) || busy.Path != gitExclusionMetadata {
						t.Fatalf("%s scaffold: want competing Git exclusion claim, got %v", fixture.name, err)
					}
				})
				if fixture.name == "absent" {
					if _, err := os.Lstat(filepath.Join(project, ".agents")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("refused project created a journal claim: %v", err)
					}
				}
				if _, err := os.Lstat(filepath.Join(project, transactionLockPath)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s scaffold: refused apply left a journal lock: %v", fixture.name, err)
				}
				return
			}

			engine := newEngine(newPlanner(fakeGitInspector{}))
			if fixture.name == "replacement" {
				// Model refusal to lock the replacement without depending on test privileges.
				ops := defaultTransactionClaimOps()
				ops.open = func(*os.Root, string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission }
				engine.claimOps = &ops
			}
			staging := filepath.Join(directory, ".staging-test")
			changed := false
			finalize := func(Ledger) ([]StateFile, error) {
				if changed {
					return nil, nil
				}
				changed = true
				if fixture.name == "staging" {
					return nil, os.Mkdir(staging, 0o700)
				}
				if err := os.Rename(directory, directory+"-old"); err != nil {
					t.Fatal(err)
				}
				return nil, os.Mkdir(directory, 0o700)
			}
			plan, err := engine.ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, finalize, nil)
			if !changed {
				t.Fatalf("apply did not reach planning before the scaffold change: %v", err)
			}
			if fixture.name == "replacement" {
				if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("want journal lock refusal after scaffold replacement, got %v", err)
				}
				return
			}
			if err != nil || plan.HasChanges() {
				t.Fatalf("want converged apply after staging cleanup, got %v, %v", plan, err)
			}
			if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("apply did not clean staging that appeared during planning: %v", err)
			}
		})
	}
}

func TestProjectWaitNotice(t *testing.T) {
	for _, tc := range []struct {
		terminal, json bool
		want           int
	}{{true, false, 1}, {false, false, 0}, {true, true, 0}} {
		synctest.Test(t, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			app := cli.ApplicationFunc(func(ctx context.Context, _ cli.Invocation) (cli.Result, error) {
				for _, delay := range []time.Duration{100 * time.Millisecond, 2 * time.Second, 2 * time.Second} {
					start := time.Now()
					err := waitTransactionLock(ctx, func() error {
						if time.Since(start) < delay {
							return syscall.EWOULDBLOCK
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
					if delay < time.Second && stderr.Len() != 0 {
						t.Errorf("short wait: %s", stderr.String())
					}
				}
				return cli.Result{}, nil
			})
			args := []string{"realize"}
			if tc.json {
				args = append(args, "--json")
			}
			runner := cli.New(&stdout, &stderr, app, cli.Build{Version: "test"}).WithTerminalProgress(tc.terminal)
			code := runner.Run(t.Context(), args)
			if code != 0 || strings.Count(stderr.String(), "Waiting for another ACR command") != tc.want || strings.Contains(stdout.String(), "Waiting") {
				t.Errorf("%+v exit %d: %s%s", tc, code, stdout.String(), stderr.String())
			}
		})
	}
}
