package skillquality

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

var errTruncatedJSON = errors.New("truncated JSON review")

// Validate against the same embedded schema that every native runner receives.
var compiledReviewSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	const resource = "urn:acr:skill-review"
	var document any
	if err := json.Unmarshal(reviewSchema, &document); err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(resource, document); err != nil {
		return nil, err
	}
	return compiler.Compile(resource)
})

// A model can put skill text in a property name, so repeat only schema names.
func diagnosticField(name string) string {
	if bytes.Contains(reviewSchema, []byte(strconv.Quote(name))) {
		return name
	}
	return "<redacted>"
}

func decodeReview(response []byte, dest any, ignored *[]string) error {
	if len(response) > maxResponseBytes {
		return fmt.Errorf("review too large (limit %d bytes)", maxResponseBytes)
	}
	response = unfence(response)
	if _, err := jsontext.NewDecoder(bytes.NewReader(response)).ReadValue(); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) && len(bytes.TrimSpace(response)) > 0 {
			return errTruncatedJSON
		}
		if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok && errors.Is(syntax, jsontext.ErrDuplicateName) {
			return fmt.Errorf("duplicate field %s", diagnosticField(syntax.JSONPointer.LastToken()))
		}
		return notJSON(response, err)
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(response))
	if err != nil {
		return notJSON(response, err)
	}
	schema, err := compiledReviewSchema()
	if err != nil {
		return fmt.Errorf("cannot compile built-in review schema: %w", err)
	}
	if err := schema.Validate(value); err != nil {
		if issue, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			if problem := schemaFailure(issue, ignored); problem != "" {
				return errors.New(problem)
			}
			slices.Sort(*ignored)
			*ignored = slices.Compact(*ignored)
		} else {
			return errors.New("cannot validate review object")
		}
	}
	if err := json.Unmarshal(response, dest); err != nil {
		// A schema integer can still exceed the Go field's range.
		if issue, ok := errors.AsType[*json.SemanticError](err); ok {
			return fmt.Errorf("invalid field %s: number too large", issue.JSONPointer)
		}
		return errors.New("cannot decode validated review")
	}
	return nil
}

// Models sometimes wrap the object in one Markdown fence despite the prompt.
func unfence(response []byte) []byte {
	text := bytes.TrimSpace(response)
	if body, ok := bytes.CutSuffix(text, []byte("```")); ok && bytes.HasPrefix(text, []byte("```")) {
		if _, body, ok = bytes.Cut(body, []byte("\n")); ok {
			return bytes.TrimSpace(body)
		}
	}
	return response
}

// notJSON describes a rejected answer without repeating its text.
func notJSON(response []byte, err error) error {
	text := bytes.TrimSpace(response)
	switch {
	case len(text) == 0:
		return errors.New("review is empty")
	case text[0] != '{' && text[0] != '[':
		return fmt.Errorf("review is not JSON (%d bytes that start with text)", len(text))
	}
	if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		return fmt.Errorf("review is not JSON (syntax error at byte %d of the %d-byte JSON text)", syntax.ByteOffset, len(response))
	}
	return fmt.Errorf("review is not JSON (text after the object, %d bytes in all)", len(text))
}

// Only schema paths, array indexes and bounded field names belong in errors.
// Choose a stable diagnostic if several fields fail in an unordered object.
func schemaFailure(issue *jsonschema.ValidationError, ignored *[]string) string {
	if len(issue.Causes) > 0 {
		first := ""
		for _, cause := range issue.Causes {
			if msg := schemaFailure(cause, ignored); msg != "" && (first == "" || msg < first) {
				first = msg
			}
		}
		return first
	}
	path := "review"
	if len(issue.InstanceLocation) > 0 {
		path += "." + strings.Join(issue.InstanceLocation, ".")
	}
	switch k := issue.ErrorKind.(type) {
	case *kind.Required:
		return "missing field " + path + "." + slices.Min(k.Missing)
	case *kind.AdditionalProperties:
		*ignored = append(*ignored, k.Properties...)
		return ""
	case *kind.Type:
		return "invalid field " + path + ": expected " + strings.Join(k.Want, " or ") + " (wrong type)"
	case *kind.Enum:
		rule := "not an allowed value"
		if text, ok := k.Got.(string); ok && strings.TrimSpace(text) == "" {
			rule = "blank"
		}
		return "invalid field " + path + ": " + rule
	case *kind.MaxLength:
		return "invalid field " + path + ": too long"
	case *kind.Minimum:
		return "invalid field " + path + ": must be at least " + k.Want.RatString()
	}
	return "invalid field " + path
}
