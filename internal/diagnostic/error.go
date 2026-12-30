// Package diagnostic bounds and escapes untrusted error details for display.
package diagnostic

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type opaqueError struct {
	display  string
	original error
}

func (err *opaqueError) Error() string { return err.display }
func (err *opaqueError) Unwrap() error { return err.original }

// OpaqueError bounds a native error's display while preserving its identity.
// A directly received URL error displays its cause, without the request URL.
// ACR context and recovery instructions belong outside this wrapper.
func OpaqueError(err error) error {
	if err == nil {
		return nil
	}
	source := err
	if urlErr, ok := err.(*url.Error); ok && urlErr.Err != nil {
		source = urlErr.Err
	}
	return boundOpaqueError(err, source.Error())
}

func boundOpaqueError(err error, detail string) error {
	return &opaqueError{display: BoundedText(detail), original: err}
}

// BoundedText limits external diagnostic detail at a UTF-8 boundary.
func BoundedText(detail string) string {
	display := strings.ToValidUTF8(detail, "\ufffd")
	const limit = 16384
	if len(display) > limit {
		end := limit
		for !utf8.RuneStart(display[end]) {
			end--
		}
		display = display[:end] + "...[truncated]"
	}
	return display
}

// Token bounds and quotes one untrusted operand. It lives here for the
// packages cli imports, which cannot call cli.DiagnosticToken.
func Token(value string) string {
	const limit = 128
	if len(value) > limit {
		value = value[:limit] + "...[truncated]"
	}
	return strconv.Quote(value)
}

// PathCause is OpaqueError for a caller that already displays the failed path
// as a bounded operand, so the cause does not repeat that untrusted path.
// Composed operation context remains intact.
func PathCause(err error) error {
	source := err
	if opaque, ok := source.(*opaqueError); ok {
		source = opaque.original
	}
	switch pathErr := source.(type) {
	case *fs.PathError:
		source = pathErr.Err
	case *os.LinkError:
		source = pathErr.Err
	default:
		return OpaqueError(err)
	}
	return &opaqueError{display: OpaqueError(source).Error(), original: err}
}

// FilesystemCause renders ordinary access failures without syscall or host
// path text, even when the native cause has already been wrapped.
func FilesystemCause(err error) error {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return boundOpaqueError(err, "permission denied")
	case errors.Is(err, fs.ErrNotExist):
		return boundOpaqueError(err, "path no longer exists")
	default:
		return PathCause(err)
	}
}

// Escape makes a composed explanation safe to print without truncating it.
// Untrusted operands inside the explanation are bounded by their producers.
func Escape(value string) string {
	var builder strings.Builder
	consumed := 0
	for consumed < len(value) {
		r, size := utf8.DecodeRuneInString(value[consumed:])
		consumed += size
		if unicode.IsPrint(r) {
			builder.WriteRune(r)
		} else if r <= 0xffff {
			fmt.Fprintf(&builder, `\u%04x`, r)
		} else {
			fmt.Fprintf(&builder, `\U%08x`, r)
		}
	}
	return builder.String()
}

// A displayError carries trusted line boundaries alongside the legacy diagnostic.
type displayError struct {
	error
	text string
}

func (e *displayError) Unwrap() error       { return e.error }
func (e *displayError) TextMessage() string { return e.text }

// AdviceError retains the diagnosis separately for callers that own recovery.
type AdviceError struct {
	*displayError
	Diagnosis error
}

// WithAdvice adds a remedy while retaining the original cause.
func WithAdvice(cause error, remedy string) error {
	text := AdviceText(cause)
	if text == "" {
		text = Escape(cause.Error())
	}
	return &AdviceError{&displayError{fmt.Errorf("%w; %s", cause, remedy), text + "\n" + Escape(remedy)}, cause}
}

// WithContext adds operation context to both forms of the diagnostic.
func WithContext(operation string, cause error) error {
	wrapped := fmt.Errorf("%s: %w", operation, cause)
	if text := AdviceText(cause); text != "" {
		return &displayError{wrapped, Escape(operation) + ": " + text}
	}
	return wrapped
}

// AdviceText returns the human diagnostic when the producer supplied separate advice.
func AdviceText(err error) string {
	if err == nil {
		return ""
	}
	if _, opaque := err.(*opaqueError); opaque {
		return ""
	}
	if producer, ok := err.(interface{ TextMessage() string }); ok {
		if text := producer.TextMessage(); text != "" {
			return text
		}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var text strings.Builder
		remaining := err.Error()
		found := false
		for _, child := range joined.Unwrap() {
			if child == nil {
				continue
			}
			before, after, ok := strings.Cut(remaining, child.Error())
			if !ok {
				return ""
			}
			if before == "\n" {
				text.WriteByte('\n')
			} else {
				text.WriteString(Escape(before))
			}
			detail := AdviceText(child)
			if detail != "" {
				found = true
			} else {
				detail = Escape(child.Error())
			}
			text.WriteString(detail)
			remaining = after
		}
		if found {
			text.WriteString(Escape(remaining))
			return text.String()
		}
		return ""
	}
	if child := errors.Unwrap(err); child != nil {
		if text := AdviceText(child); text != "" {
			before, after, ok := strings.Cut(err.Error(), child.Error())
			if ok {
				return Escape(before) + text + Escape(after)
			}
		}
	}
	return ""
}

// Messagef formats trusted line breaks for a human or legacy diagnostic.
func Messagef(human bool, format string, args ...any) string {
	if human {
		return Textf(format, args...)
	}
	return fmt.Sprintf(strings.ReplaceAll(format, "\n", "; "), args...)
}

// Textf preserves line boundaries in the format and escapes formatted operands.
func Textf(format string, args ...any) string {
	operands := make([]any, len(args))
	for i, arg := range args {
		if command, ok := arg.(CommandLine); ok {
			operands[i] = command
		} else {
			operands[i] = textOperand{arg}
		}
	}
	return fmt.Sprintf(format, operands...)
}

type textOperand struct{ value any }

func (arg textOperand) Format(state fmt.State, verb rune) {
	fmt.Fprint(state, Escape(fmt.Sprintf(fmt.FormatString(state, verb), arg.value)))
}

// Steps retains distinct remedies in the order their causes were reported.
type Steps []string

func (steps *Steps) Add(values ...string) {
	for _, value := range values {
		if value != "" && !slices.Contains(*steps, value) {
			*steps = append(*steps, value)
		}
	}
}

// ShellQuote renders one literal shell argument, including zsh's =command syntax.
func ShellQuote(value string) string {
	if value != "" && !strings.ContainsRune("~#=", rune(value[0])) && !strings.ContainsAny(value, " \t\r\n'\"\\$`;&|<>()*?[]{}!") {
		return value
	}
	return SingleQuote(value)
}

// SingleQuote renders a literal shell word even when quoting is optional.
func SingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
