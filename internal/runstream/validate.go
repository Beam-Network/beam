package runstream

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	CodeTypeMismatch = "type_mismatch"
	CodeUnknownField = "unknown_field"
	CodeMissingField = "missing_field"
	CodeInvalidValue = "invalid_value"
)

type Issue struct {
	Code    string `json:"code"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

type Issues []Issue

func (issues Issues) Error() string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		path := issue.Path
		if path == "" {
			path = "<root>"
		}
		parts = append(parts, issue.Code+" at "+path+": "+issue.Message)
	}
	return "run-stream/v1: " + strings.Join(parts, "; ")
}

type status uint8

const (
	valid status = iota
	dirty
	aborted
)

type checker struct{ issues Issues }

func (c *checker) add(code, path, message string) {
	c.issues = append(c.issues, Issue{Code: code, Path: path, Message: message})
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

type node struct {
	value   any
	present bool
}

func kindOf(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return "unknown"
}

func (c *checker) typeIssue(path string, n node, expected string) status {
	if !n.present {
		c.add(CodeMissingField, path, "required "+expected)
	} else {
		c.add(CodeInvalidValue, path, "expected "+expected+", received "+kindOf(n.value))
	}
	return aborted
}

type schema func(c *checker, path string, n node) status

func str(pattern string, maxLength int) schema {
	re := regexp.MustCompile(pattern)
	return func(c *checker, path string, n node) status {
		text, ok := n.value.(string)
		if !n.present || !ok {
			return c.typeIssue(path, n, "string")
		}
		result := valid
		if maxLength >= 0 && utf16Length(text) > maxLength {
			c.add(CodeInvalidValue, path, fmt.Sprintf("at most %d characters", maxLength))
			result = dirty
		}
		if !re.MatchString(text) {
			c.add(CodeInvalidValue, path, "does not match "+pattern)
			result = dirty
		}
		return result
	}
}

func utf16Length(text string) int {
	length := 0
	for _, char := range text {
		if char > 0xffff {
			length += 2
		} else {
			length++
		}
	}
	return length
}

func refined(inner schema, ok func(string) bool, message string) schema {
	return func(c *checker, path string, n node) status {
		result := inner(c, path, n)
		if result == aborted {
			return result
		}
		if !ok(n.value.(string)) {
			c.add(CodeInvalidValue, path, message)
			return dirty
		}
		return result
	}
}

func literal(want string) schema {
	return func(c *checker, path string, n node) status {
		if text, ok := n.value.(string); !n.present || !ok || text != want {
			c.add(CodeInvalidValue, path, "expected "+want)
			return aborted
		}
		return valid
	}
}

func enum(values ...string) schema {
	return func(c *checker, path string, n node) status {
		text, ok := n.value.(string)
		if !n.present || !ok {
			return c.typeIssue(path, n, "string")
		}
		if !slices.Contains(values, text) {
			c.add(CodeInvalidValue, path, fmt.Sprintf("%q is not one of %s", text, strings.Join(values, ", ")))
			return aborted
		}
		return valid
	}
}

func boolean() schema {
	return func(c *checker, path string, n node) status {
		if _, ok := n.value.(bool); !n.present || !ok {
			return c.typeIssue(path, n, "boolean")
		}
		return valid
	}
}

func number(n node) (float64, bool) {
	value, ok := n.value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseFloat(string(value), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return parsed, true
}

func integer(lo, hi float64) schema {
	return func(c *checker, path string, n node) status {
		value, ok := number(n)
		if !n.present || !ok {
			return c.typeIssue(path, n, "number")
		}
		result := valid
		if math.IsInf(value, 0) || value != math.Trunc(value) {
			c.add(CodeInvalidValue, path, "expected an integer")
			result = dirty
		}
		if value < lo {
			c.add(CodeInvalidValue, path, "at least "+strconv.FormatFloat(lo, 'f', -1, 64))
			result = dirty
		}
		if value > hi {
			c.add(CodeInvalidValue, path, "at most "+strconv.FormatFloat(hi, 'f', -1, 64))
			result = dirty
		}
		return result
	}
}

func nullable(inner schema) schema {
	return func(c *checker, path string, n node) status {
		if n.present && n.value == nil {
			return valid
		}
		return inner(c, path, n)
	}
}

func optional(inner schema) schema {
	return func(c *checker, path string, n node) status {
		if !n.present {
			return valid
		}
		return inner(c, path, n)
	}
}

func array(item schema, max int) schema {
	return func(c *checker, path string, n node) status {
		items, ok := n.value.([]any)
		if !n.present || !ok {
			return c.typeIssue(path, n, "array")
		}
		result := valid
		if len(items) > max {
			c.add(CodeInvalidValue, path, fmt.Sprintf("at most %d items", max))
			result = dirty
		}
		for index, value := range items {
			result = max2(result, item(c, joinPath(path, strconv.Itoa(index)), node{value, true}))
		}
		return result
	}
}

func pairRange(item schema) schema {
	return func(c *checker, path string, n node) status {
		items, ok := n.value.([]any)
		if !n.present || !ok {
			return c.typeIssue(path, n, "array")
		}
		if len(items) < 2 {
			c.add(CodeInvalidValue, path, "a range of 2 items")
			return aborted
		}
		result := valid
		if len(items) > 2 {
			c.add(CodeInvalidValue, path, "a range of 2 items")
			result = dirty
		}
		for index := range 2 {
			result = max2(result, item(c, joinPath(path, strconv.Itoa(index)), node{items[index], true}))
		}
		if result != aborted {
			first, _ := number(node{items[0], true})
			last, _ := number(node{items[1], true})
			if first > last {
				c.add(CodeInvalidValue, path, "first ≤ last")
				result = dirty
			}
		}
		return result
	}
}

func max2(a, b status) status { return max(a, b) }

type field struct {
	name   string
	schema schema
}

func object(fields []field, rules ...func(c *checker, path string, value map[string]any)) schema {
	names := make([]string, len(fields))
	for index, f := range fields {
		names[index] = f.name
	}
	return func(c *checker, path string, n node) status {
		value, ok := n.value.(map[string]any)
		if !n.present || !ok {
			return c.typeIssue(path, n, "object")
		}
		result := valid
		for _, f := range fields {
			child, present := value[f.name]
			result = max2(result, f.schema(c, joinPath(path, f.name), node{child, present}))
		}
		unknown := []string{}
		for key := range value {
			if !slices.Contains(names, key) {
				unknown = append(unknown, key)
			}
		}
		sort.Strings(unknown)
		for _, key := range unknown {
			c.add(CodeUnknownField, joinPath(path, key), "unknown field "+key)
			result = max2(result, dirty)
		}
		if result == aborted || len(rules) == 0 {
			return result
		}
		before := len(c.issues)
		for _, rule := range rules {
			rule(c, path, value)
		}
		if len(c.issues) > before {
			result = max2(result, dirty)
		}
		return result
	}
}

func parseJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON value")
	}
	return value, nil
}

func depth(value any) int {
	deepest := 0
	switch value := value.(type) {
	case []any:
		for _, item := range value {
			deepest = max(deepest, depth(item))
		}
		return deepest + 1
	case map[string]any:
		for _, item := range value {
			deepest = max(deepest, depth(item))
		}
		return deepest + 1
	}
	return 0
}

const maxDepth = 64

func validateValue(messageType string, data []byte) (map[string]any, Issues) {
	value, err := parseJSON(data)
	if err != nil {
		return nil, Issues{{Code: CodeInvalidValue, Message: "not JSON: " + err.Error()}}
	}
	if object, ok := value.(map[string]any); ok {
		if kind, ok := object["type"].(string); ok && kind != messageType {
			return nil, Issues{{Code: CodeTypeMismatch, Path: "type", Message: fmt.Sprintf("payload type %s does not match %s", kind, messageType)}}
		}
	}
	if depth(value) > maxDepth {
		return nil, Issues{{Code: CodeInvalidValue, Message: fmt.Sprintf("nesting deeper than %d levels", maxDepth)}}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err == nil && compact.Len() > MaxControlBytes {
		return nil, Issues{{Code: CodeInvalidValue, Message: fmt.Sprintf("%d bytes exceed %d", compact.Len(), MaxControlBytes)}}
	}
	s, found := schemas[messageType]
	if !found {
		return nil, Issues{{Code: CodeTypeMismatch, Message: messageType + " is not a run-stream/v1 message type"}}
	}
	c := &checker{}
	s(c, "", node{value, true})
	if len(c.issues) > 0 {
		return nil, c.issues
	}
	object, _ := value.(map[string]any)
	return object, nil
}
