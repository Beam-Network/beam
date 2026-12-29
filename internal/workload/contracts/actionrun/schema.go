package actionrun

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type checker struct {
	issues []Issue
}

func (c *checker) fail(code, path, message string) {
	c.issues = append(c.issues, Issue{Code: code, Path: path, Message: message})
}

type node func(c *checker, path string, value any)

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
	return func(c *checker, path string, value any) {
		text, ok := value.(string)
		if !ok {
			c.fail(InvalidValue, path, "expected a string")
			return
		}
		if length := utf16Length(text); length < min || (max >= 0 && length > max) {
			c.fail(InvalidValue, path, fmt.Sprintf("length %d is outside %d..%d", length, min, max))
			return
		}
		if re != nil && !re.MatchString(text) {
			c.fail(InvalidValue, path, "invalid format")
			return
		}
		for _, check := range checks {
			if message := check(text); message != "" {
				c.fail(InvalidValue, path, message)
				return
			}
		}
	}
}

const maxSafeInteger = 1<<53 - 1

func integer(min, max int64) node {
	return func(c *checker, path string, value any) {
		number, ok := value.(int64)
		if !ok {
			c.fail(InvalidValue, path, "expected an integer")
			return
		}
		if number < min || number > max {
			c.fail(InvalidValue, path, fmt.Sprintf("%d is outside %d..%d", number, min, max))
		}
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

func float(min float64, check func(float64) string) node {
	return func(c *checker, path string, value any) {
		number, ok := numberValue(value)
		if !ok || math.IsNaN(number) || math.IsInf(number, 0) {
			c.fail(InvalidValue, path, "expected a finite number")
			return
		}
		if number < min {
			c.fail(InvalidValue, path, fmt.Sprintf("%v is below %v", number, min))
			return
		}
		if check != nil {
			if message := check(number); message != "" {
				c.fail(InvalidValue, path, message)
			}
		}
	}
}

func boolean(c *checker, path string, value any) {
	if _, ok := value.(bool); !ok {
		c.fail(InvalidValue, path, "expected a boolean")
	}
}

func literal(expected any) node {
	return func(c *checker, path string, value any) {
		if value != expected {
			c.fail(InvalidValue, path, fmt.Sprintf("expected %v", expected))
		}
	}
}

func enum(values ...string) node {
	return func(c *checker, path string, value any) {
		text, ok := value.(string)
		if ok && slices.Contains(values, text) {
			return
		}
		c.fail(InvalidValue, path, fmt.Sprintf("expected one of %s", strings.Join(values, ", ")))
	}
}

func nullable(inner node) node {
	return func(c *checker, path string, value any) {
		if value != nil {
			inner(c, path, value)
		}
	}
}

func array(element node, min, max int) node {
	return func(c *checker, path string, value any) {
		list, ok := value.([]any)
		if !ok {
			c.fail(InvalidValue, path, "expected an array")
			return
		}
		if len(list) < min || len(list) > max {
			c.fail(InvalidValue, path, fmt.Sprintf("%d entries is outside %d..%d", len(list), min, max))
		}
		for index, entry := range list {
			element(c, atIndex(path, index), entry)
		}
	}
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
	return func(c *checker, path string, value any) {
		values, ok := value.(map[string]any)
		if !ok {
			c.fail(InvalidValue, path, "expected an object")
			return
		}
		for _, f := range fields {
			entry, present := values[f.name]
			if !present {
				if !f.optional {
					c.fail(MissingField, at(path, f.name), "required")
				}
				continue
			}
			f.check(c, at(path, f.name), entry)
		}
		for _, key := range sortedKeys(values) {
			if !known[key] {
				c.fail(UnknownField, at(path, key), "unknown field "+key)
			}
		}
	}
}

func union(key string, variants map[any]node) node {
	return func(c *checker, path string, value any) {
		values, ok := value.(map[string]any)
		if !ok {
			c.fail(InvalidValue, path, "expected an object")
			return
		}
		discriminator, present := values[key]
		if !present {
			c.fail(MissingField, at(path, key), "required")
			return
		}
		var variant node
		switch discriminator.(type) {
		case string, bool:
			variant = variants[discriminator]
		}
		if variant == nil {
			c.fail(InvalidValue, at(path, key), "unknown "+key)
			return
		}
		variant(c, path, value)
	}
}

func record(key, value node, maxKeys int) node {
	return func(c *checker, path string, raw any) {
		values, ok := raw.(map[string]any)
		if !ok {
			c.fail(InvalidValue, path, "expected an object")
			return
		}
		for _, name := range sortedKeys(values) {
			key(c, at(path, name), name)
			value(c, at(path, name), values[name])
		}
		if maxKeys > 0 && len(values) > maxKeys {
			c.fail(InvalidValue, path, fmt.Sprintf("at most %d keys", maxKeys))
		}
	}
}

func notProto(key string) string {
	if key == "__proto__" {
		return "__proto__ is not a valid key"
	}
	return ""
}

func ascii(min, max int) node { return str(min, max, `^[\x20-\x7e]*$`) }

func recordKey(min, max int) node { return str(min, max, `^[\x20-\x7e]*$`, notProto) }

var (
	actionID    = str(1, 128, `^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	actionName  = str(0, -1, `^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	sha256Hex   = str(0, -1, `^[a-f0-9]{64}$`)
	timestamp   = str(0, -1, `^\d{4}-(0[1-9]|1[0-2])-(0[1-9]|[12]\d|3[01])T([01]\d|2[0-3]):[0-5]\d:[0-5]\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`, dayExists)
	workerID    = str(0, -1, `^[\x21-\x7e]{1,256}$`)
	hotkey      = str(1, 128, `^[A-Za-z0-9_-]+$`)
	detail      = nullable(str(0, 512, ""))
	packageName = str(0, 214, `^@[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$`)
	version     = str(0, 128, `^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$`)
	distTag     = str(0, 128, `^[a-z0-9][a-z0-9._-]*$`)
	storageRef  = str(1, 256, `^[A-Za-z0-9][A-Za-z0-9_.:/-]*$`, notURL)
	workspace   = str(0, 512, "", plainSegments, notReserved)

	trustLevel       = enum("builtin", "verified", "external")
	runtime          = enum("oci", "wasi")
	shape            = enum("single", "group", "fan_out")
	placement        = enum("external_workers")
	memberLossPolicy = enum("fail", "continue", "replace")
	runStatus        = enum("submitted", "planning", "provisioning", "ready", "running", "draining",
		"completed", "partial", "failed", "cancelled", "expired")
	attemptStatus = enum("offered", "provisioning", "acknowledged", "running", "completed", "failed",
		"cancelled", "expired", "lost")
	progressPhase = enum("preparing", "fetching_artifact", "staging_inputs", "running", "checkpointing", "finishing")

	groupSize       = integer(1, MaxGroupSize)
	rank            = integer(0, MaxGroupSize-1)
	attemptNumber   = positiveInt
	maxAttempts     = integer(1, MaxAttempts)
	membershipEpoch = positiveInt
	nonNegative     = float(0, nil)
	credits         = float(0, twoDecimals)
	ranks           = array(rank, 1, 256)
)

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

func httpsURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || !strings.HasPrefix(value, "https://") {
		return "expected an https URL"
	}
	return ""
}

func twoDecimals(value float64) string {

	scaled := float64(value * 100)
	if math.Abs(scaled-math.Round(scaled)) >= 1e-6 {
		return "credit amounts have at most two decimal places"
	}
	return ""
}

var failure = object(
	req("code", enum(failureCauses...)),
	req("detail", detail),
)

func coded(codes ...string) node {
	return object(req("code", enum(codes...)), req("detail", detail))
}

var (
	gpuRequest = object(
		req("count", integer(1, 64)),
		opt("models", array(ascii(1, 128), 1, 32)),
		opt("min_vram_bytes", positiveInt),
	)
	resourceRequest = object(
		opt("cpu_millis", positiveInt),
		req("memory_bytes", positiveInt),
		req("scratch_bytes", positiveInt),
		opt("shm_bytes", positiveInt),
		opt("gpu", gpuRequest),
	)
	resourceGrant = object(
		opt("cpu_millis", positiveInt),
		req("memory_bytes", positiveInt),
		req("scratch_bytes", positiveInt),
		opt("shm_bytes", positiveInt),
		opt("gpu", object(
			req("count", integer(1, 64)),
			req("model", ascii(1, 128)),
			req("vram_bytes", positiveInt),
		)),
	)
	gpuCapability = object(
		req("model", ascii(1, 128)),
		req("count", integer(1, 64)),
		req("vram_bytes", positiveInt),
		opt("driver_version", ascii(1, 64)),
		opt("cuda_version", str(0, -1, `^\d+\.\d+(?:\.\d+)?$`)),
	)
	exchangeLimits = object(
		req("max_file_bytes", positiveInt),
		req("total_bytes_budget", positiveInt),
		req("inbox_max_bytes", positiveInt),
	)
	usage = object(
		req("wall_seconds", nonNegative),
		opt("cpu_seconds", nonNegative),
		opt("gpu_seconds", nonNegative),
		opt("exchange_bytes_sent", nonNegativeInt),
		opt("exchange_bytes_received", nonNegativeInt),
	)
	metrics = record(recordKey(1, 64), float(math.Inf(-1), nil), 64)
)

func inlineJSON(c *checker, path string, value any) {
	if nestsDeeperThan(value, MaxInlineJSONDepth) {
		c.fail(InvalidValue, path, fmt.Sprintf("inline JSON nests deeper than %d levels", MaxInlineJSONDepth))
		return
	}
	values, ok := value.(map[string]any)
	if !ok {
		c.fail(InvalidValue, path, "expected an object")
		return
	}
	before := len(c.issues)
	for _, key := range sortedKeys(values) {
		if key == "__proto__" {
			c.fail(InvalidValue, at(path, key), "__proto__ is not a valid key")
		}
		jsonValue(c, at(path, key), values[key])
	}
	if len(c.issues) == before && jsonSize(values) > MaxInlineJSONBytes {
		c.fail(InvalidValue, path, fmt.Sprintf("inline JSON is limited to %d bytes", MaxInlineJSONBytes))
	}
}

func jsonValue(c *checker, path string, value any) {
	issues, refused := jsonIssues(path, value)
	if refused {
		c.fail(InvalidValue, path, "not a JSON value")
		return
	}
	c.issues = append(c.issues, issues...)
}

func jsonIssues(path string, value any) ([]Issue, bool) {
	switch typed := value.(type) {
	case nil, bool, string, int64:
		return nil, false
	case float64:
		if math.IsNaN(typed) {
			return nil, true
		}
		if math.IsInf(typed, 0) {
			return []Issue{{Code: InvalidValue, Path: path, Message: "expected a finite number"}}, false
		}
		return nil, false
	case []any:
		var issues []Issue
		for index, entry := range typed {
			entryIssues, refused := jsonIssues(atIndex(path, index), entry)
			if refused {
				return nil, true
			}
			issues = append(issues, entryIssues...)
		}
		return issues, false
	case map[string]any:
		var issues []Issue
		for _, key := range sortedKeys(typed) {
			if key == "__proto__" {
				issues = append(issues, Issue{Code: InvalidValue, Path: at(path, key), Message: "__proto__ is not a valid key"})
			}
			entryIssues, refused := jsonIssues(at(path, key), typed[key])
			if refused {
				return nil, true
			}
			issues = append(issues, entryIssues...)
		}
		return issues, false
	}
	return nil, true
}

func nestsDeeperThan(value any, max int) bool {
	type entry struct {
		value any
		depth int
	}
	stack := []entry{{value, 1}}
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch typed := current.value.(type) {
		case []any:
			if current.depth > max {
				return true
			}
			for _, child := range typed {
				stack = append(stack, entry{child, current.depth + 1})
			}
		case map[string]any:
			if current.depth > max {
				return true
			}
			for _, child := range typed {
				stack = append(stack, entry{child, current.depth + 1})
			}
		}
	}
	return false
}

func jsonSize(value any) int {
	switch typed := value.(type) {
	case nil:
		return 4
	case bool:
		if typed {
			return 4
		}
		return 5
	case int64:
		return len(strconv.FormatInt(typed, 10))
	case float64:
		return len(javaScriptNumber(typed))
	case string:
		return jsonStringSize(typed)
	case []any:
		size := 2 + max(0, len(typed)-1)
		for _, entry := range typed {
			size += jsonSize(entry)
		}
		return size
	case map[string]any:
		size := 2 + max(0, len(typed)-1)
		for key, entry := range typed {
			size += jsonStringSize(key) + 1 + jsonSize(entry)
		}
		return size
	}
	return 0
}

func jsonStringSize(value string) int {
	size := 2
	for _, r := range value {
		switch {
		case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
			size += 2
		case r < 0x20 || r == 0x2028 || r == 0x2029:
			size += 6
		default:
			size += utf8.RuneLen(r)
		}
	}
	return size
}

func javaScriptNumber(value float64) string {
	if value == 0 {
		return "0"
	}
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	exponential := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponentText, _ := strings.Cut(exponential, "e")
	digits := strings.Replace(mantissa, ".", "", 1)
	exponent, _ := strconv.Atoi(exponentText)
	point := exponent + 1
	switch {
	case point >= len(digits) && point <= 21:
		return sign + digits + strings.Repeat("0", point-len(digits))
	case point > 0 && point <= 21:
		return sign + digits[:point] + "." + digits[point:]
	case point > -6 && point <= 0:
		return sign + "0." + strings.Repeat("0", -point) + digits
	}
	result := digits[:1]
	if len(digits) > 1 {
		result += "." + digits[1:]
	}
	exponentSign := "+"
	if exponent < 0 {
		exponentSign = "-"
	}
	return sign + result + "e" + exponentSign + strconv.Itoa(abs(exponent))
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
