package runcontrol

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/Beam-Network/beam/internal/workload/contracts/actionrun"
)

type status uint8

const (
	valid status = iota
	dirty
	aborted
)

type absentValue struct{}

var absent any = absentValue{}

type checker struct {
	issues []Issue

	msgpack bool

	zodPaths bool
}

func (c *checker) fail(code, path, message string) {
	c.issues = append(c.issues, Issue{Code: code, Path: path, Message: message})
}

type node func(c *checker, path string, value any) status

func at(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func atIndex(path string, index int) string { return at(path, strconv.Itoa(index)) }

func sortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func typeError(c *checker, path string, value any, message string) status {
	if _, missing := value.(absentValue); missing {
		c.fail(MissingField, path, "required")
		return aborted
	}
	c.fail(InvalidValue, path, message)
	return aborted
}

func utf16Length(value string) int {
	length := 0
	for _, r := range value {
		length += utf16.RuneLen(r)
	}
	return length
}

func str(min, max int, pattern string, checks ...func(string) string) node {
	var re *regexp.Regexp
	if pattern != "" {
		re = regexp.MustCompile(pattern)
	}
	return func(c *checker, path string, value any) status {
		text, ok := value.(string)
		if !ok {
			return typeError(c, path, value, "expected a string")
		}
		if length := utf16Length(text); length < min || (max >= 0 && length > max) {
			c.fail(InvalidValue, path, fmt.Sprintf("length %d is outside %d..%d", length, min, max))
			return dirty
		}
		if re != nil && !re.MatchString(text) {
			c.fail(InvalidValue, path, "invalid format")
			return dirty
		}
		for _, check := range checks {
			if message := check(text); message != "" {
				c.fail(InvalidValue, path, message)
				return dirty
			}
		}
		return valid
	}
}

const maxSafeInteger = 1<<53 - 1

func integer(min, max int64) node {
	return func(c *checker, path string, value any) status {
		switch number := value.(type) {
		case int64:
			if number < min || number > max {
				c.fail(InvalidValue, path, fmt.Sprintf("%d is outside %d..%d", number, min, max))
				return dirty
			}
			return valid
		case float64:
			if c.msgpack || math.IsNaN(number) {
				return typeError(c, path, value, "expected an integer, not a float")
			}
			if number != math.Trunc(number) || number < float64(min) || number > float64(max) {
				c.fail(InvalidValue, path, fmt.Sprintf("%v is not an integer within %d..%d", number, min, max))
				return dirty
			}
			return valid
		}
		return typeError(c, path, value, "expected an integer")
	}
}

var (
	positiveInt    = integer(1, maxSafeInteger)
	nonNegativeInt = integer(0, maxSafeInteger)
)

func numberValue(value any) (float64, bool) {
	switch number := value.(type) {
	case int64:
		return float64(number), true
	case float64:
		return number, true
	}
	return 0, false
}

func float(min float64) node {
	return func(c *checker, path string, value any) status {
		number, ok := numberValue(value)
		if !ok || math.IsNaN(number) {
			return typeError(c, path, value, "expected a number")
		}
		if math.IsInf(number, 0) {
			c.fail(InvalidValue, path, "expected a finite number")
			return dirty
		}
		if number < min {
			c.fail(InvalidValue, path, fmt.Sprintf("%v is below %v", number, min))
			return dirty
		}
		return valid
	}
}

func boolean(c *checker, path string, value any) status {
	if _, ok := value.(bool); !ok {
		return typeError(c, path, value, "expected a boolean")
	}
	return valid
}

func literal(expected any) node {
	return func(c *checker, path string, value any) status {
		if value != expected {
			c.fail(InvalidValue, path, fmt.Sprintf("expected %v", expected))
			return aborted
		}
		return valid
	}
}

func enum(values ...string) node {
	return func(c *checker, path string, value any) status {
		text, ok := value.(string)
		if !ok {
			return typeError(c, path, value, "expected a string")
		}
		if !slices.Contains(values, text) {
			c.fail(InvalidValue, path, fmt.Sprintf("expected one of %s", strings.Join(values, ", ")))
			return aborted
		}
		return valid
	}
}

func nullable(inner node) node {
	return func(c *checker, path string, value any) status {
		if value == nil {
			return valid
		}
		return inner(c, path, value)
	}
}

func array(element node, min, max int) node {
	return func(c *checker, path string, value any) status {
		list, ok := value.([]any)
		if !ok {
			return typeError(c, path, value, "expected an array")
		}
		result := valid
		if len(list) < min || len(list) > max {
			c.fail(InvalidValue, path, fmt.Sprintf("%d entries is outside %d..%d", len(list), min, max))
			result = dirty
		}
		for index, entry := range list {
			result = max2(result, element(c, atIndex(path, index), entry))
		}
		return result
	}
}

func max2(left, right status) status {
	if right > left {
		return right
	}
	return left
}

type field struct {
	name     string
	check    node
	optional bool
}

func req(name string, check node) field { return field{name: name, check: check} }
func opt(name string, check node) field { return field{name: name, check: check, optional: true} }

func object(fields ...field) node {
	known := make(map[string]bool, len(fields))
	for _, f := range fields {
		known[f.name] = true
	}
	return func(c *checker, path string, value any) status {
		values, ok := value.(map[string]any)
		if !ok {
			return typeError(c, path, value, "expected an object")
		}
		result := valid
		for _, f := range fields {
			entry, present := values[f.name]
			if !present {
				if f.optional {
					continue
				}
				entry = absent
			}
			result = max2(result, f.check(c, at(path, f.name), entry))
		}
		var unknown []string
		for _, key := range sortedKeys(values) {
			if !known[key] {
				unknown = append(unknown, key)
			}
		}
		if len(unknown) > 0 {
			result = max2(result, dirty)
			if c.zodPaths {
				c.fail(UnknownField, path, "unknown fields "+strings.Join(unknown, ", "))
				return result
			}
			for _, key := range unknown {
				c.fail(UnknownField, at(path, key), "unknown field "+key)
			}
		}
		return result
	}
}

func fields(groups ...[]field) []field {
	var all []field
	for _, group := range groups {
		all = append(all, group...)
	}
	return all
}

func union(key string, variants map[any]node) node {
	return func(c *checker, path string, value any) status {
		values, ok := value.(map[string]any)
		if !ok {
			return typeError(c, path, value, "expected an object")
		}
		discriminator, present := values[key]
		if !present {
			c.fail(MissingField, at(path, key), "required")
			return aborted
		}
		var variant node
		switch discriminator.(type) {
		case string, bool:
			variant = variants[discriminator]
		}
		if variant == nil {
			c.fail(InvalidValue, at(path, key), "unknown "+key)
			return aborted
		}
		return variant(c, path, value)
	}
}

func anyOf(options ...node) node {
	return func(c *checker, path string, value any) status {
		var dirtyIssues []Issue
		found := false
		for _, option := range options {
			scratch := &checker{msgpack: c.msgpack, zodPaths: c.zodPaths}
			switch option(scratch, path, value) {
			case valid:
				return valid
			case dirty:
				if !found {
					found, dirtyIssues = true, scratch.issues
				}
			}
		}
		if found {
			c.issues = append(c.issues, dirtyIssues...)
			return dirty
		}
		c.fail(InvalidValue, path, "matches none of the allowed forms")
		return aborted
	}
}

func record(key, value node) node {
	return func(c *checker, path string, raw any) status {
		values, ok := raw.(map[string]any)
		if !ok {
			return typeError(c, path, raw, "expected an object")
		}
		result := valid
		for _, name := range sortedKeys(values) {
			result = max2(result, key(c, at(path, name), name))
			result = max2(result, value(c, at(path, name), values[name]))
		}
		return result
	}
}

func refine(inner node, rule func(c *checker, path string, value any)) node {
	return func(c *checker, path string, value any) status {
		result := inner(c, path, value)
		if result == aborted {
			return aborted
		}
		before := len(c.issues)
		rule(c, path, value)
		if len(c.issues) > before {
			return max2(result, dirty)
		}
		return result
	}
}

func maxKeys(inner node, min, count int, what string) node {
	return refine(inner, func(c *checker, path string, value any) {
		if keys := len(value.(map[string]any)); keys < min || keys > count {
			c.fail(InvalidValue, path, fmt.Sprintf("%s: %d..%d, got %d", what, min, count, keys))
		}
	})
}

func jsonValue(c *checker, path string, value any) status {
	scratch := &checker{msgpack: c.msgpack, zodPaths: c.zodPaths}
	if jsonInner(scratch, path, value) == aborted {
		c.fail(InvalidValue, path, "not a JSON value")
		return aborted
	}
	c.issues = append(c.issues, scratch.issues...)
	if len(scratch.issues) > 0 {
		return dirty
	}
	return valid
}

func jsonInner(c *checker, path string, value any) status {
	switch typed := value.(type) {
	case nil, bool, string, int64:
		return valid
	case float64:
		if math.IsNaN(typed) {
			return aborted
		}
		if math.IsInf(typed, 0) {
			c.fail(InvalidValue, path, "expected a finite number")
			return dirty
		}
		return valid
	case []any:
		result := valid
		for index, entry := range typed {
			result = max2(result, jsonValue(c, atIndex(path, index), entry))
		}
		return result
	case map[string]any:
		result := valid
		for _, key := range sortedKeys(typed) {
			if key == "__proto__" {
				c.fail(InvalidValue, at(path, key), "__proto__ is not a valid key")
				result = max2(result, dirty)
			}
			result = max2(result, jsonValue(c, at(path, key), typed[key]))
		}
		return result
	}
	return aborted
}

func notProto(key string) string {
	if key == "__proto__" {
		return "__proto__ is not a valid key"
	}
	return ""
}

func inlineJSON(c *checker, path string, value any) status {
	if actionrun.NestsDeeperThan(value, actionrun.MaxInlineJSONDepth) {
		c.fail(InvalidValue, path, fmt.Sprintf("inline JSON nests deeper than %d levels", actionrun.MaxInlineJSONDepth))
		return dirty
	}
	result := record(str(0, -1, "", notProto), jsonValue)(c, path, value)
	if result == aborted {
		return aborted
	}
	if actionrun.JSONSize(value) > actionrun.MaxInlineJSONBytes {
		c.fail(InvalidValue, path, fmt.Sprintf("inline JSON is limited to %d bytes", actionrun.MaxInlineJSONBytes))
		return dirty
	}
	return result
}

func dayExists(value string) string {
	year, _ := strconv.Atoi(value[0:4])
	month, _ := strconv.Atoi(value[5:7])
	day, _ := strconv.Atoi(value[8:10])
	days := 31
	switch month {
	case 2:
		days = 28
		if (year%4 == 0 && year%100 != 0) || year%400 == 0 {
			days = 29
		}
	case 4, 6, 9, 11:
		days = 30
	}
	if day > days {
		return "the day does not exist in that month"
	}
	return ""
}

var workspaceSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

func plainSegments(value string) string {
	for _, segment := range strings.Split(value, "/") {
		if !workspaceSegment.MatchString(segment) {
			return "workspace path must be relative with plain segments"
		}
	}
	return ""
}

func notReserved(value string) string {
	first, _, _ := strings.Cut(value, "/")
	if first == "rpc" || first == "inbox" {
		return "rpc/ and inbox/ are reserved for the Worker host"
	}
	return ""
}

func notURL(value string) string {
	if strings.Contains(value, "://") {
		return "a storage reference is not a URL"
	}
	return ""
}

func onPeriodClock(value string) string {
	if !periodClockPattern.MatchString(value) {
		return "a period starts on the 60 s clock: a whole minute, UTC (YYYY-MM-DDTHH:MM:00Z)"
	}
	return ""
}

var periodClockPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:00Z$`)
