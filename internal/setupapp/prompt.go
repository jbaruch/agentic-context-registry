// Package setupapp is the outermost cli.Application decorator and the only
// place in acr that holds a Prompter. Every application beneath it — publish,
// freshness, realization, dependency — stays prompt-free, and the domain work
// the questions feed lives in internal/setup, which has no prompter at all.
package setupapp

import (
	"context"
	"fmt"
	"strings"
	"unicode"
)

// QuestionKind selects how many options one answer may name.
type QuestionKind string

const (
	// QuestionSingleChoice accepts exactly one option.
	QuestionSingleChoice QuestionKind = "single-choice"
	// QuestionMultipleChoice accepts one or more options.
	QuestionMultipleChoice QuestionKind = "multiple-choice"
)

// Option is one selectable answer. Selected marks what a bare newline accepts.
type Option struct {
	Value    string
	Label    string
	Selected bool

	explanation string // The conflict at the end of Label, shown separately when focused.
}

// Question is one prompt. Cancel names the option value that means the
// operator declined; leave it empty when a question cannot be declined.
type Question struct {
	ID      string
	Prompt  string
	Kind    QuestionKind
	Cancel  string
	Options []Option
	action  string

	optionsFor      func([]string) []Option
	longestConflict string
}

// Answer is a parsed response. Cancelled reports refusal or exhausted input.
type Answer struct {
	Values    []string
	Cancelled bool
}

// Prompter asks the operator one question. Interactive is fixed when the
// prompter is constructed: no implementation probes a terminal, so a test
// injects both the mode and the answers.
type Prompter interface {
	Interactive() bool
	Ask(ctx context.Context, question Question) (Answer, error)
}

// defaults returns the option values a bare newline accepts.
func (question Question) defaults() []string {
	var values []string
	for _, option := range question.Options {
		if option.Selected {
			values = append(values, option.Value)
		}
	}
	return values
}

// parse returns feedback for a line that needs another answer.
func (question Question) parse(line string) (Answer, string) {
	fields := strings.FieldsFunc(line, func(character rune) bool {
		return character == ',' || unicode.IsSpace(character)
	})
	if len(fields) == 0 {
		defaults := question.defaults()
		if len(defaults) == 0 && question.Kind == QuestionMultipleChoice {
			return Answer{}, "Choose at least one."
		}
		return Answer{Values: defaults, Cancelled: len(defaults) == 0 || defaults[0] == question.Cancel}, ""
	}
	if len(fields) == 1 && strings.EqualFold(fields[0], "cancel") {
		return Answer{Cancelled: true}, ""
	}
	if question.Kind == QuestionSingleChoice && len(fields) != 1 {
		return Answer{}, "Choose just one."
	}
	values := make([]string, 0, len(fields))
	for _, field := range fields {
		value, known := question.resolve(field)
		if !known {
			return Answer{}, fmt.Sprintf("Unknown choice %q.", field)
		}
		if value == question.Cancel {
			return Answer{Cancelled: true}, ""
		}
		if !contains(values, value) {
			values = append(values, value)
		}
	}
	return Answer{Values: values}, ""
}

// resolve accepts either an option's one-based position or its value.
func (question Question) resolve(field string) (string, bool) {
	for index, option := range question.Options {
		if field == positionLabel(index) || strings.EqualFold(field, option.Value) {
			return option.Value, true
		}
	}
	return "", false
}

func contains(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}
