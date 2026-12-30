// Command acr-catalog refreshes the public plugin catalog snapshot.
//
// Usage:
//
//	acr-catalog -check FILE
//	acr-catalog (-prior FILE | -bootstrap) -out FILE
//
// With -check it only validates the named snapshot. A refresh validates the
// prior catalog.json, runs one pass and writes the next snapshot to -out
// atomically. A missing, corrupt or unsupported prior is
// unavailable: the command writes nothing and the live snapshot stays
// published. Only an explicit -bootstrap starts from an empty catalog.
//
// Set ACR_CATALOG_TOKEN to a read-only token for a dedicated GitHub App
// installation or a fine-grained token that reads public repositories. In Actions,
// when using an installation token, also expose github.token as GITHUB_TOKEN
// so the crawler can reject the shared job credential before making a request.
// core.used reports the crawler principal's usage in the current quota window.
//
// On success it exits 0 and prints the pass report to stdout as
// newline-delimited key=value lines: partial=true or partial=false, then one
// count=integer line per count in key order, then core.run_out= and code_search.run_out= with their UTC
// run-out time, none if quota lasts, or unavailable if usage is unconfirmed, then one
// alert=text line per owner alert. The local write summary and diagnostics go to stderr. Failures exit 1
// and usage errors exit 2.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/catalog"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// tokenVariable names the only credential source.
const tokenVariable = "ACR_CATALOG_TOKEN"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], nil, http.DefaultTransport, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, clock catalog.Clock, network http.RoundTripper, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("acr-catalog", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprintln(stderr, "Usage: acr-catalog (-prior FILE | -bootstrap) -out FILE")
		fmt.Fprintln(stderr, "       acr-catalog -check FILE")
		fmt.Fprintln(stderr, "For a refresh, set ACR_CATALOG_TOKEN to a read-only token for public repositories.")
		fmt.Fprintln(stderr, "Example: acr-catalog -prior catalog.json -out next.json")
		fmt.Fprintln(stderr, "Recheck prior entries against GitHub, discover plugins and expire stale entries. Write a local file to -out.")
		fmt.Fprintln(stderr, "partial=true means some work was incomplete in this or an earlier pass.")
		fmt.Fprintln(stderr, "published counts entries in the local file. skipped counts candidates passed over for verification.")
		flags.PrintDefaults()
	}
	checkPath := flags.String("check", "", "validate a catalog.json without crawling or writing")
	priorPath := flags.String("prior", "", "validated catalog.json from the previous pass")
	outPath := flags.String("out", "", "where to write the refreshed catalog.json")
	bootstrap := flags.Bool("bootstrap", false, "start from an empty catalog instead of -prior")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	checking := false
	flags.Visit(func(given *flag.Flag) { checking = checking || given.Name == "check" })
	if checking {
		if *checkPath == "" || flags.NFlag() != 1 || flags.NArg() != 0 {
			flags.Usage()
			return 2
		}
		if _, err := readPrior(*checkPath); err != nil {
			fmt.Fprintf(stderr, "error: invalid catalog: %v\nRepair or restore the published snapshot and retry.\n", err)
			return 1
		}
		return 0
	}
	if *outPath == "" || flags.NArg() != 0 || (*priorPath == "") == !*bootstrap {
		flags.Usage()
		return 2
	}
	retry := diagnostic.ShellCommand(append([]string{"acr-catalog"}, args...)...)
	prior := catalog.Catalog{SchemaVersion: catalog.SchemaVersion, GeneratedAt: "1970-01-01T00:00:00Z", Plugins: []catalog.Plugin{}}
	if !*bootstrap {
		var err error
		if prior, err = readPrior(*priorPath); err != nil {

			if errors.Is(err, catalog.ErrNonCanonical) {
				fmt.Fprintf(stderr, "%q is readable JSON, but the bytes differ from the generated format. Nothing was written to %q.\nRestore the generated catalog.json at %q and run %s\n", *priorPath, *outPath, *priorPath, retry)
			} else {
				fmt.Fprintf(stderr, "Cannot use %q: %v. Nothing was written to %q.\nRestore the previous generated catalog.json or use -bootstrap to start an empty catalog.\n", *priorPath, diagnostic.PathCause(err), *outPath)
			}

			return 1
		}
	}
	next, report, err := catalog.Refresh(ctx, prior, catalog.Options{
		Token:     crawlerToken,
		Transport: network,
		Clock:     clock,
		Limits:    catalog.DefaultLimits(),
	})
	if errors.Is(err, catalog.ErrFuturePrior) {
		fmt.Fprintf(stderr, "Nothing was written to %q. Check your clock and generated_at in %q, then rerun.\n", *outPath, *priorPath)
		return 1
	}
	if errors.Is(err, catalog.ErrCredentials) {
		fmt.Fprintf(stderr, "error: %v. Nothing was written.\nSet %s to a read-only token for a dedicated GitHub App installation or a fine-grained token that reads public repositories. In Actions, expose github.token as GITHUB_TOKEN for comparison when using an installation token.\n", err, tokenVariable)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "Cannot refresh the catalog: %v. Nothing was written to %q.\n", err, *outPath)
		return 1
	}
	contents, err := catalog.Encode(next)
	if err == nil {
		err = writeAtomic(*outPath, contents)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stderr, "Cannot write catalog to %q. Directory %q does not exist. Nothing was written.\nChoose an existing output directory, or create this one and then run %s\n", *outPath, filepath.Dir(*outPath), retry)
		} else {
			fmt.Fprintf(stderr, "Cannot write catalog to %q: %v. The output was not replaced. Check directory permissions and retry.\n", *outPath, diagnostic.PathCause(err))
		}
		return 1
	}
	if _, err := stdout.Write(formatReport(next.Partial, report)); err != nil {
		fmt.Fprintf(stderr, "Cannot write report: %v. The catalog was written to %q. Check stdout before rerunning.\n", err, *outPath)
		return 1
	}
	noun := "entries"
	if len(next.Plugins) == 1 {
		noun = "entry"
	}
	fmt.Fprintf(stderr, "Wrote %d %s to %q. Checked %d of %d prior entries against GitHub. Expired entries: %d.\n", len(next.Plugins), noun, *outPath, report.PriorChecked, len(prior.Plugins), report.Counts["expired"])
	return 0
}

func crawlerToken(context.Context) string {
	token := strings.TrimSpace(os.Getenv(tokenVariable))
	job := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if token == job {
		return ""
	}
	switch {
	case strings.HasPrefix(token, "github_pat_"):
		return token
	case strings.HasPrefix(token, "ghs_"):
		if os.Getenv("GITHUB_ACTIONS") == "true" && job == "" {
			return ""
		}
		return token
	default:
		return ""
	}
}

func readPrior(path string) (catalog.Catalog, error) {
	file, err := os.Open(path)
	if err != nil {
		return catalog.Catalog{}, err
	}
	value, err := catalog.Decode(file)
	return value, errors.Join(err, file.Close())
}

func formatReport(partial bool, report catalog.Report) []byte {
	var buffer bytes.Buffer
	fmt.Fprintf(&buffer, "partial=%t\n", partial)
	for _, key := range slices.Sorted(maps.Keys(report.Counts)) {
		fmt.Fprintf(&buffer, "%s=%d\n", key, report.Counts[key])
	}
	fmt.Fprintf(&buffer, "core.run_out=%s\n", report.QuotaRunOut)
	fmt.Fprintf(&buffer, "code_search.run_out=%s\n", report.SearchRunOut)
	for _, alert := range report.Alerts {
		fmt.Fprintf(&buffer, "alert=%s\n", alert)
	}
	return buffer.Bytes()
}

func writeAtomic(target string, contents []byte) error {
	file, err := os.CreateTemp(filepath.Dir(target), ".catalog-*.json")
	if err != nil {
		return err
	}
	_, writeErr := file.Write(contents)
	if writeErr == nil {
		writeErr = file.Chmod(0o644)
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return nil
}
