// Command acr-catalog refreshes the public plugin catalog snapshot.
//
// Usage:
//
//	acr-catalog (-prior FILE | -bootstrap) -out FILE
//
// It validates the prior catalog.json, runs one pass and writes the next
// snapshot to -out atomically. A missing, corrupt or unsupported prior is
// unavailable: the command writes nothing and the live snapshot stays
// published. Only an explicit -bootstrap starts from an empty catalog.
//
// It reads the GitHub credential only from ACR_CATALOG_TOKEN and never from
// ambient GitHub, gh or Git credentials. The token must be the crawler's
// alone, a GitHub App token or a fine-grained token nothing else uses: the
// pass report counts all of the token's core quota use as the crawler's.
//
// On success it exits 0 and prints the pass report to stdout as
// newline-delimited key=value lines: partial=true or partial=false, then one
// count=integer line per count in key order, then core.run_out= with the UTC
// time the core quota runs out at the current pace or none, then one
// alert=text line per owner alert. Diagnostics go to stderr. Failures exit 1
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

	"github.com/jbaruch/agentic-context-registry/internal/catalog"
)

// tokenVariable names the only credential source.
const tokenVariable = "ACR_CATALOG_TOKEN"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], nil, http.DefaultTransport, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, clock catalog.Clock, network http.RoundTripper, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("acr-catalog", flag.ContinueOnError)
	flags.SetOutput(stderr)
	priorPath := flags.String("prior", "", "validated catalog.json from the previous pass")
	outPath := flags.String("out", "", "where to write the refreshed catalog.json")
	bootstrap := flags.Bool("bootstrap", false, "start from an empty catalog instead of -prior")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *outPath == "" || flags.NArg() != 0 || (*priorPath == "") == !*bootstrap {
		fmt.Fprintln(stderr, "usage: acr-catalog (-prior FILE | -bootstrap) -out FILE")
		return 2
	}
	prior := catalog.Catalog{SchemaVersion: catalog.SchemaVersion, GeneratedAt: "1970-01-01T00:00:00Z", Plugins: []catalog.Plugin{}}
	if !*bootstrap {
		var err error
		if prior, err = readPrior(*priorPath); err != nil {
			fmt.Fprintf(stderr, "error: prior catalog unavailable: %v\nRepair or restore it, or run an explicit -bootstrap, then retry.\n", err)
			return 1
		}
	}
	next, report, err := catalog.Refresh(ctx, prior, catalog.Options{
		Token:     func(context.Context) string { return os.Getenv(tokenVariable) },
		Transport: network,
		Clock:     clock,
		Limits:    catalog.DefaultLimits(),
	})
	if errors.Is(err, catalog.ErrCredentials) {
		fmt.Fprintf(stderr, "error: %v\nThe token is read only from %s.\n", err, tokenVariable)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: refresh catalog: %v\nNothing was written and the live snapshot stays published.\n", err)
		return 1
	}
	contents, err := catalog.Encode(next)
	if err == nil {
		err = writeAtomic(*outPath, contents)
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: write catalog: %v\nMake sure the -out directory exists and is writable, then retry.\n", err)
		return 1
	}
	if _, err := stdout.Write(formatReport(next.Partial, report)); err != nil {
		fmt.Fprintf(stderr, "error: write report: %v\nThe catalog was written; rerun the pass to see its report.\n", err)
		return 1
	}
	return 0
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
