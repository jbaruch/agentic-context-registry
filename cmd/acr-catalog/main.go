// Command acr-catalog refreshes the public plugin catalog snapshot.
//
// It reads the credential only from ACR_CATALOG_TOKEN and never from ambient
// GitHub, gh or Git credentials. Without a valid prior snapshot it refuses to
// run unless -bootstrap explicitly starts from an empty catalog.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/catalog"
)

// tokenVariable names the only credential source.
const tokenVariable = "ACR_CATALOG_TOKEN"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], http.DefaultTransport, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, network http.RoundTripper, stdout, stderr io.Writer) int {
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
		file, err := os.Open(*priorPath)
		if err != nil {
			fmt.Fprintf(stderr, "error: prior catalog unavailable: %v\n", err)
			return 1
		}
		prior, err = catalog.Decode(file)
		file.Close()
		if err != nil {
			fmt.Fprintf(stderr, "error: prior catalog unavailable: %v\nRepair or restore it, or run an explicit -bootstrap.\n", err)
			return 1
		}
	}
	next, report, err := catalog.Refresh(ctx, prior, catalog.Options{
		Token:     func(context.Context) string { return os.Getenv(tokenVariable) },
		Transport: network,
		Limits:    catalog.DefaultLimits(),
	})
	if errors.Is(err, catalog.ErrCredentials) {
		fmt.Fprintf(stderr, "error: %v; supply a read-only token in %s\n", err, tokenVariable)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	contents, err := catalog.Encode(next)
	if err == nil {
		err = writeAtomic(*outPath, contents)
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: write catalog: %v\n", err)
		return 1
	}
	keys := make([]string, 0, len(report.Counts))
	for key := range report.Counts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	fmt.Fprintf(stdout, "partial=%t\n", next.Partial)
	for _, key := range keys {
		fmt.Fprintf(stdout, "%s=%d\n", key, report.Counts[key])
	}
	for _, alert := range report.Alerts {
		fmt.Fprintf(stdout, "alert=%s\n", strings.ReplaceAll(alert, "\n", " "))
	}
	return 0
}

func writeAtomic(target string, contents []byte) error {
	file, err := os.CreateTemp(filepath.Dir(target), ".catalog-*.json")
	if err != nil {
		return err
	}
	_, writeErr := file.Write(contents)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	if err := os.Chmod(file.Name(), 0o644); err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	if err := os.Rename(file.Name(), target); err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return nil
}
