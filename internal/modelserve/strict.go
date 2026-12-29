package modelserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"unicode/utf16"
)

var rawMessageType = reflect.TypeOf(json.RawMessage(nil))

func decodeStrict(data []byte, into any) error {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data after the JSON value")
	}
	if err := checkShape(value, reflect.TypeOf(into), "$"); err != nil {
		return err
	}
	strict := json.NewDecoder(bytes.NewReader(data))
	strict.DisallowUnknownFields()
	return strict.Decode(into)
}

func checkShape(value any, t reflect.Type, path string) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == rawMessageType || t.Kind() == reflect.Interface {
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		fields := map[string]reflect.StructField{}
		for index := 0; index < t.NumField(); index++ {
			field := t.Field(index)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if !field.IsExported() || name == "-" || name == "" {
				continue
			}
			fields[name] = field
		}
		for key, entry := range object {
			field, known := fields[key]
			if !known {
				return fmt.Errorf("%s: unknown key %q", path, key)
			}
			if entry == nil {
				return fmt.Errorf("%s.%s: null is not a value", path, key)
			}
			if text, isString := entry.(string); isString && text == "" && field.Type.Kind() == reflect.String && hasOmitEmpty(field) {
				return fmt.Errorf("%s.%s: an optional text is not empty", path, key)
			}
			if err := checkShape(entry, field.Type, path+"."+key); err != nil {
				return err
			}
		}
		for name, field := range fields {
			if _, present := object[name]; !present && !hasOmitEmpty(field) {
				return fmt.Errorf("%s.%s is required", path, name)
			}
		}
	case reflect.Slice:
		list, ok := value.([]any)
		if !ok {
			return nil
		}
		for index, entry := range list {
			if entry == nil {
				return fmt.Errorf("%s[%d]: null is not a value", path, index)
			}
			if err := checkShape(entry, t.Elem(), fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
	case reflect.Map:
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		for key, entry := range object {
			if entry == nil && t.Elem().Kind() != reflect.Interface && t.Elem() != rawMessageType {
				return fmt.Errorf("%s.%s: null is not a value", path, key)
			}
			if err := checkShape(entry, t.Elem(), path+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasOmitEmpty(field reflect.StructField) bool {
	_, options, _ := strings.Cut(field.Tag.Get("json"), ",")
	return strings.Contains(","+options+",", ",omitempty,")
}

func objectKeys(data []byte) map[string]bool {
	var object map[string]json.RawMessage
	if json.Unmarshal(data, &object) != nil || object == nil {
		return nil
	}
	keys := make(map[string]bool, len(object))
	for key := range object {
		keys[key] = true
	}
	return keys
}

func checkVariant(keys map[string]bool, required, optional []string) error {
	allowed := map[string]bool{}
	for _, key := range required {
		if !keys[key] {
			return fmt.Errorf("%s is required", key)
		}
		allowed[key] = true
	}
	for _, key := range optional {
		allowed[key] = true
	}
	for key := range keys {
		if !allowed[key] {
			return fmt.Errorf("unknown key %q", key)
		}
	}
	return nil
}

func jsLength(value string) int {
	length := 0
	for _, r := range value {
		length += utf16.RuneLen(r)
	}
	return length
}

func compactJSONBytes(data []byte) int {
	var buffer bytes.Buffer
	if json.Compact(&buffer, data) != nil {
		return len(data)
	}
	return buffer.Len()
}

func jsonDepth(value any) int {
	depth := 0
	switch typed := value.(type) {
	case map[string]any:
		for _, entry := range typed {
			depth = max(depth, jsonDepth(entry))
		}
		return depth + 1
	case []any:
		for _, entry := range typed {
			depth = max(depth, jsonDepth(entry))
		}
		return depth + 1
	}
	return 0
}

func decodeAny(data []byte) (any, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}
