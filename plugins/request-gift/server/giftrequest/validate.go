package giftrequest

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type ValidationError struct{ Errors []FieldError }

func (v *ValidationError) Error() string {
	parts := make([]string, len(v.Errors))
	for i, e := range v.Errors {
		parts[i] = e.Field + ": " + e.Message
	}
	return "form validation failed: " + strings.Join(parts, "; ")
}

func (v *ValidationError) Unwrap() error { return ErrValidation }

// Validate checks fields against the VIP OPS schema. When partial is true
// (draft saves) required fields may be missing, but present values must be valid
// and unknown fields are always rejected.
func (s FormSchema) Validate(fields map[string]any, partial bool) error {
	var errs []FieldError
	known := map[string]FieldDef{}
	for _, f := range s.Fields {
		known[f.Key] = f
	}
	for k := range fields {
		if _, ok := known[k]; !ok {
			errs = append(errs, FieldError{k, "unknown field"})
		}
	}
	for _, f := range s.Fields {
		v, present := fields[f.Key]
		if !present || isEmpty(v) {
			if f.Required && !partial {
				errs = append(errs, FieldError{f.Key, "required"})
			}
			continue
		}
		if msg := checkValue(f, v); msg != "" {
			errs = append(errs, FieldError{f.Key, msg})
		}
	}
	if len(errs) > 0 {
		slices.SortFunc(errs, func(a, b FieldError) int { return strings.Compare(a.Field, b.Field) })
		return &ValidationError{errs}
	}
	return nil
}

func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) == ""
	}
	return false
}

func checkValue(f FieldDef, v any) string {
	switch f.Type {
	case "string", "text":
		s, ok := v.(string)
		if !ok {
			return "must be a string"
		}
		if f.MaxLen > 0 && len([]rune(s)) > f.MaxLen {
			return fmt.Sprintf("must be at most %d characters", f.MaxLen)
		}
	case "enum":
		s, ok := v.(string)
		if !ok {
			return "must be a string"
		}
		if len(f.Options) > 0 && !slices.Contains(f.Options, s) {
			return "must be one of " + strings.Join(f.Options, ", ")
		}
	case "number":
		n, ok := toFloat(v)
		if !ok {
			return "must be a number"
		}
		if f.Min != nil && n < *f.Min {
			return fmt.Sprintf("must be >= %v", *f.Min)
		}
		if f.Max != nil && n > *f.Max {
			return fmt.Sprintf("must be <= %v", *f.Max)
		}
	case "date":
		s, ok := v.(string)
		if !ok {
			return "must be a date string"
		}
		if _, err := time.Parse("2006-01-02", s); err != nil {
			return "must be YYYY-MM-DD"
		}
	}
	return ""
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}
