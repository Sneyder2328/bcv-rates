package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

type inputSchema int

const (
	noInput inputSchema = iota
	dateInput
	historyInput
	createInput
	updateInput
	deleteInput
)

type arguments struct {
	date        time.Time
	currency    string
	limit       int64
	id          string
	label, rate *string
}

// The clients surface error.message. Preserve the validation issues returned by
// the TypeScript contract, including field paths and multiple invalid fields.
type issue struct {
	Expected  string   `json:"expected,omitempty"`
	Origin    string   `json:"origin,omitempty"`
	Code      string   `json:"code"`
	Values    []string `json:"values,omitempty"`
	Minimum   int      `json:"minimum,omitempty"`
	Maximum   int      `json:"maximum,omitempty"`
	Inclusive bool     `json:"inclusive,omitempty"`
	Format    string   `json:"format,omitempty"`
	Pattern   string   `json:"pattern,omitempty"`
	Path      []string `json:"path"`
	Message   string   `json:"message"`
}

func issuesError(issues []issue) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(issues)
	return invalid(strings.TrimSuffix(b.String(), "\n"))
}

func typeIssue(expected string, value any, present bool, path ...string) issue {
	got := "undefined"
	if present {
		switch value.(type) {
		case nil:
			got = "null"
		case string:
			got = "string"
		case bool:
			got = "boolean"
		case float64:
			got = "number"
		case []any:
			got = "array"
		default:
			got = "object"
		}
	}
	if path == nil {
		path = []string{}
	}
	return issue{Expected: expected, Code: "invalid_type", Path: path, Message: fmt.Sprintf("Invalid input: expected %s, received %s", expected, got)}
}

var validLabel = regexp.MustCompile(`^[A-Z0-9][A-Z0-9 _.-]*$`)

const datePattern = `/^(?:(?:\d\d[2468][048]|\d\d[13579][26]|\d\d0[48]|[02468][048]00|[13579][26]00)-02-29|\d{4}-(?:(?:0[13578]|1[02])-(?:0[1-9]|[12]\d|3[01])|(?:0[469]|11)-(?:0[1-9]|[12]\d|30)|(?:02)-(?:0[1-9]|1\d|2[0-8])))$/`

type validator struct {
	input  map[string]any
	issues []issue
}

func (v *validator) text(key string, optional bool) *string {
	raw, present := v.input[key]
	if optional && !present {
		return nil
	}
	value, ok := raw.(string)
	if !ok {
		v.issues = append(v.issues, typeIssue("string", raw, present, key))
		return nil
	}
	if key == "label" || key == "rate" {
		value = strings.TrimSpace(value)
	}
	path := []string{key}
	if key != "date" && value == "" {
		message := "Too small: expected string to have >=1 characters"
		if key == "label" {
			message = "Label is required"
		} else if key == "rate" && !optional {
			message = "Rate is required"
		}
		v.issues = append(v.issues, issue{Origin: "string", Code: "too_small", Minimum: 1, Inclusive: true, Path: path, Message: message})
	} else if key == "label" {
		if len(utf16.Encode([]rune(value))) > 16 {
			v.issues = append(v.issues, issue{Origin: "string", Code: "too_big", Maximum: 16, Inclusive: true, Path: path, Message: "Label must be 16 characters or fewer"})
		} else {
			value = cases.Upper(language.Und).String(value)
			if !validLabel.MatchString(value) {
				v.issues = append(v.issues, issue{Code: "custom", Path: path, Message: "Label can only contain letters, numbers, spaces, _ . -"})
			}
		}
	}
	return &value
}

func (schema inputSchema) parse(raw []byte) (arguments, error) {
	args := arguments{limit: 30}
	if schema == noInput {
		return args, nil
	}
	var value any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &value); err != nil {
			return args, invalid("Invalid JSON")
		}
	}
	input, ok := value.(map[string]any)
	if !ok {
		return args, issuesError([]issue{typeIssue("object", value, len(raw) > 0)})
	}
	v := validator{input: input}
	switch schema {
	case dateInput:
		if date := v.text("date", false); date != nil {
			var err error
			args.date, err = time.Parse(time.DateOnly, *date)
			if err != nil {
				v.issues = append(v.issues, issue{Origin: "string", Code: "invalid_format", Format: "date", Pattern: datePattern, Path: []string{"date"}, Message: "Invalid ISO date"})
			}
		}
	case historyInput:
		args.currency, _ = input["currency"].(string)
		if args.currency != "USD" && args.currency != "EUR" {
			v.issues = append(v.issues, issue{Code: "invalid_value", Values: []string{"USD", "EUR"}, Path: []string{"currency"}, Message: `Invalid option: expected one of "USD"|"EUR"`})
		}
		if raw, ok := input["limit"]; ok {
			number, ok := raw.(float64)
			if !ok {
				v.issues = append(v.issues, typeIssue("number", raw, true, "limit"))
			} else if number < 1 {
				v.issues = append(v.issues, issue{Origin: "number", Code: "too_small", Minimum: 1, Inclusive: true, Path: []string{"limit"}, Message: "Too small: expected number to be >=1"})
			} else {
				args.limit = int64(number)
			}
		}
	case updateInput, createInput, deleteInput:
		if schema != createInput {
			if id := v.text("id", false); id != nil {
				args.id = *id
			}
		}
		if schema != deleteInput {
			optional := schema == updateInput
			args.label = v.text("label", optional)
			args.rate = v.text("rate", optional)
			if optional && len(v.issues) == 0 && args.label == nil && args.rate == nil {
				v.issues = append(v.issues, issue{Code: "custom", Path: []string{}, Message: "No changes provided"})
			}
		}
	}
	if len(v.issues) > 0 {
		return args, issuesError(v.issues)
	}
	return args, nil
}
