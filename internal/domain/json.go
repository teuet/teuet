package domain

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// Options for DecodeJSON.
var (
	RejectUnknownFields = jsonv2.RejectUnknownMembers(true)
	IgnoreFieldCase     = jsonv2.MatchCaseInsensitiveNames(true)
	AllowRepeatedFields = jsontext.AllowDuplicateNames(true)
)

// JSONError is a refused JSON document. Error gives the full cause, which can quote the document.
type JSONError struct {
	// Problem names the field and what was expected, and never repeats a value: it can be a secret.
	Problem string
	cause   error
}

func (e *JSONError) Error() string { return e.cause.Error() }
func (e *JSONError) Unwrap() error { return e.cause }

// DecodeJSON is the only strict decoder of the program. It reads a duration as the nanoseconds
// that encoding/json writes, and returns a *JSONError.
func DecodeJSON(data []byte, value any, options ...json.Options) error {
	options = append([]json.Options{json.FormatDurationAsNano(true)}, options...)
	if err := jsonv2.Unmarshal(data, value, options...); err != nil {
		return &JSONError{Problem: jsonProblem(err), cause: err}
	}
	return nil
}

func jsonProblem(err error) string {
	var syntax *jsontext.SyntacticError
	if errors.As(err, &syntax) {
		if errors.Is(err, jsontext.ErrDuplicateName) {
			return jsonField(syntax.JSONPointer) + " is given more than once"
		}
		return fmt.Sprintf("not valid JSON at byte %d", syntax.ByteOffset)
	}
	var semantic *jsonv2.SemanticError
	if !errors.As(err, &semantic) {
		return "not valid JSON"
	}
	if errors.Is(err, jsonv2.ErrUnknownName) {
		return "unknown " + jsonField(semantic.JSONPointer) + ": expected " + jsonFieldNames(semantic.GoType)
	}
	field, want := semantic.JSONPointer, semantic.GoType
	// A type with its own UnmarshalJSON reports the inner field through encoding/json.
	var inner *json.UnmarshalTypeError
	if errors.As(semantic.Err, &inner) {
		want = inner.Type
		if inner.Field != "" {
			field += jsontext.Pointer("/" + strings.ReplaceAll(inner.Field, ".", "/"))
		}
	}
	return jsonField(field) + ": expected " + jsonKind(want)
}

func jsonField(pointer jsontext.Pointer) string {
	var names []string
	for name := range pointer.Tokens() {
		names = append(names, name)
	}
	if len(names) == 0 {
		return "document"
	}
	return fmt.Sprintf("field %q", strings.Join(names, "."))
}

func jsonFieldNames(t reflect.Type) string {
	var names []string
	for _, field := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" || field.Anonymous && name == "" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "no fields"
	}
	return "one of " + strings.Join(names, ", ")
}

func jsonKind(t reflect.Type) string {
	if t == nil {
		return "another value"
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t {
	case reflect.TypeFor[time.Duration]():
		return "a whole number of nanoseconds"
	case reflect.TypeFor[time.Time]():
		return "an RFC 3339 time"
	}
	switch t.Kind() {
	case reflect.Bool:
		return "true or false"
	case reflect.String:
		return "a string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "a whole number (" + t.Kind().String() + ")"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			return "a base64 string"
		}
		return "a list"
	case reflect.Map, reflect.Struct:
		return "an object"
	}
	return "another value"
}
