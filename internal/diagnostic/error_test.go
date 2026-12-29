package diagnostic

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestShellQuoteLeadingEquals(t *testing.T) {
	if got := ShellQuote("=draft"); got != "'=draft'" {
		t.Fatalf("zsh expands a leading equals sign in %q", got)
	}
}

func TestOpaqueErrorDisplay(t *testing.T) {
	t.Parallel()
	if OpaqueError(nil) != nil {
		t.Fatal("nil error changed")
	}
	for _, test := range []struct{ name, input, want string }{
		{"ordinary", "read café 😀: permission denied", "read café 😀: permission denied"},
		{"multiline", "yaml: unmarshal errors:\n  line 2: " + strings.Repeat("unknown field; ", 20), "yaml: unmarshal errors:\n  line 2: " + strings.Repeat("unknown field; ", 20)},
		{"exact budget", strings.Repeat("x", 16384), strings.Repeat("x", 16384)},
		{"over budget", strings.Repeat("x", 16385), strings.Repeat("x", 16384) + "...[truncated]"},
		{"crossing rune", strings.Repeat("x", 16383) + "é!", strings.Repeat("x", 16383) + "...[truncated]"},
		{"invalid UTF-8", "bad\xfftext", "bad�text"},
		{"normalization crosses budget", strings.Repeat("x", 16383) + "\xff", strings.Repeat("x", 16383) + "...[truncated]"},
		{"controls left for consumer", "bad\n\x1b\u202e", "bad\n\x1b\u202e"},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := errors.New(test.input)
			wrapped := OpaqueError(original)
			if wrapped.Error() != test.want || !utf8.ValidString(wrapped.Error()) {
				t.Fatalf("display differs: got %d bytes, want %d", len(wrapped.Error()), len(test.want))
			}
			if errors.Unwrap(wrapped) != original || original.Error() != test.input {
				t.Fatal("original error changed")
			}
		})
	}
	if got := OpaqueError(&url.Error{Op: "Get", URL: strings.Repeat("u", 1<<20), Err: context.Canceled}).Error(); got != "context canceled" {
		t.Fatalf("direct URL error must display only its cause, got %.200q", got)
	}
	composed := fmt.Errorf("ACR context: %w; ACR guidance", &url.Error{Op: "Get", URL: "https://example.test", Err: context.Canceled})
	if OpaqueError(composed).Error() != `ACR context: Get "https://example.test": context canceled; ACR guidance` {
		t.Fatal("display selection searched through a composed error")
	}
}

func TestPathCauseDropsOnlyTheRepeatedPath(t *testing.T) {
	t.Parallel()
	cause := errors.New("file name too long")
	original := &os.PathError{Op: "open", Path: strings.Repeat("z", 1<<20), Err: cause}
	for _, err := range []error{original, OpaqueError(original)} {
		got := PathCause(err)
		var pathErr *os.PathError
		if got.Error() != cause.Error() || !errors.Is(got, cause) || !errors.As(got, &pathErr) || pathErr != original {
			t.Fatalf("path cause = %.200q", got)
		}
	}
	rename := &os.LinkError{Op: "rename", Old: "staged", New: original.Path, Err: cause}
	var linkErr *os.LinkError
	if got := PathCause(rename); got.Error() != cause.Error() || !errors.Is(got, cause) || !errors.As(got, &linkErr) || linkErr != rename {
		t.Fatalf("rename cause = %.200q", got)
	}
	composed := fmt.Errorf("close project file: %w; retry", &os.PathError{Op: "close", Path: "a", Err: cause})
	if got := PathCause(composed); got.Error() != composed.Error() || !errors.Is(got, cause) {
		t.Fatalf("composed context was dropped: %q", got)
	}
}

func TestAdviceBeforeWrappedDetail(t *testing.T) {
	detail := errors.New("bad\ndetail")
	err := fmt.Errorf("%w: %w", WithAdvice(errors.New("cannot verify"), "keep it intact"), detail)
	if got, want := err.Error(), "cannot verify; keep it intact: bad\ndetail"; got != want || !errors.Is(err, detail) {
		t.Fatalf("Error() = %q, want %q with original detail", got, want)
	}
	if got, want := AdviceText(err), "cannot verify\nkeep it intact: bad\\u000adetail"; got != want {
		t.Fatalf("AdviceText() = %q, want %q", got, want)
	}
}

func TestNestedAdvice(t *testing.T) {
	cause := errors.New("bad\nvalue")
	err := WithAdvice(fmt.Errorf("resolve: %w", errors.Join(WithAdvice(cause, "retry"), errors.New("cleanup\nfailed"))), "restore access")
	if got, want := AdviceText(err), "resolve: bad\\u000avalue\nretry\ncleanup\\u000afailed\nrestore access"; got != want || !errors.Is(err, cause) {
		t.Fatalf("%q, want %q with original cause", got, want)
	}
}
