package actionrun

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"unicode/utf8"
)

type decodeError struct {
	path    string
	message string
}

func (err *decodeError) Error() string { return err.message }

type msgpackReader struct {
	data   []byte
	offset int
	depth  int
}

func decodeStrictMsgpack(data []byte) (any, error) {
	reader := &msgpackReader{data: data}
	value, err := reader.value("")
	if err != nil {
		return nil, err
	}
	if reader.offset != len(data) {
		return nil, &decodeError{message: "trailing bytes after the msgpack value"}
	}
	return value, nil
}

func (reader *msgpackReader) take(count uint64, path string) ([]byte, error) {
	if uint64(len(reader.data)-reader.offset) < count {
		return nil, &decodeError{path: path, message: "truncated msgpack"}
	}
	bytes := reader.data[reader.offset : reader.offset+int(count)]
	reader.offset += int(count)
	return bytes, nil
}

func (reader *msgpackReader) length(size int, path string) (uint64, error) {
	bytes, err := reader.take(uint64(size), path)
	if err != nil {
		return 0, err
	}
	switch size {
	case 1:
		return uint64(bytes[0]), nil
	case 2:
		return uint64(binary.BigEndian.Uint16(bytes)), nil
	}
	return uint64(binary.BigEndian.Uint32(bytes)), nil
}

func (reader *msgpackReader) value(path string) (any, error) {
	head, err := reader.take(1, path)
	if err != nil {
		return nil, err
	}
	b := head[0]
	switch {
	case b <= 0x7f:
		return int64(b), nil
	case b >= 0xe0:
		return int64(int8(b)), nil
	case b&0xf0 == 0x80:
		return reader.mapOf(uint64(b&0x0f), path)
	case b&0xf0 == 0x90:
		return reader.arrayOf(uint64(b&0x0f), path)
	case b&0xe0 == 0xa0:
		return reader.text(uint64(b&0x1f), path)
	}
	switch b {
	case 0xc0:
		return nil, nil
	case 0xc2:
		return false, nil
	case 0xc3:
		return true, nil
	case 0xc4, 0xc5, 0xc6:
		return nil, &decodeError{path: path, message: "msgpack bin is not a JSON value"}
	case 0xc7, 0xc8, 0xc9, 0xd4, 0xd5, 0xd6, 0xd7, 0xd8:
		return nil, &decodeError{path: path, message: "msgpack extensions (timestamps included) are not JSON values"}
	case 0xca:
		bytes, err := reader.take(4, path)
		if err != nil {
			return nil, err
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(bytes))), nil
	case 0xcb:
		bytes, err := reader.take(8, path)
		if err != nil {
			return nil, err
		}
		return math.Float64frombits(binary.BigEndian.Uint64(bytes)), nil
	case 0xcc, 0xcd, 0xce:
		size := map[byte]int{0xcc: 1, 0xcd: 2, 0xce: 4}[b]
		number, err := reader.length(size, path)
		return int64(number), err
	case 0xcf:
		bytes, err := reader.take(8, path)
		if err != nil {
			return nil, err
		}
		number := binary.BigEndian.Uint64(bytes)
		if number > maxSafeInteger {
			return nil, &decodeError{path: path, message: "integer outside the safe range"}
		}
		return int64(number), nil
	case 0xd0, 0xd1, 0xd2, 0xd3:
		size := map[byte]int{0xd0: 1, 0xd1: 2, 0xd2: 4, 0xd3: 8}[b]
		bytes, err := reader.take(uint64(size), path)
		if err != nil {
			return nil, err
		}
		var number int64
		switch size {
		case 1:
			number = int64(int8(bytes[0]))
		case 2:
			number = int64(int16(binary.BigEndian.Uint16(bytes)))
		case 4:
			number = int64(int32(binary.BigEndian.Uint32(bytes)))
		default:
			number = int64(binary.BigEndian.Uint64(bytes))
		}
		if number > maxSafeInteger || number < -maxSafeInteger {
			return nil, &decodeError{path: path, message: "integer outside the safe range"}
		}
		return number, nil
	case 0xd9, 0xda, 0xdb:
		size, err := reader.length(map[byte]int{0xd9: 1, 0xda: 2, 0xdb: 4}[b], path)
		if err != nil {
			return nil, err
		}
		return reader.text(size, path)
	case 0xdc, 0xdd:
		size, err := reader.length(map[byte]int{0xdc: 2, 0xdd: 4}[b], path)
		if err != nil {
			return nil, err
		}
		return reader.arrayOf(size, path)
	case 0xde, 0xdf:
		size, err := reader.length(map[byte]int{0xde: 2, 0xdf: 4}[b], path)
		if err != nil {
			return nil, err
		}
		return reader.mapOf(size, path)
	}
	return nil, &decodeError{path: path, message: "unknown msgpack type 0x" + strconv.FormatUint(uint64(b), 16)}
}

func (reader *msgpackReader) text(size uint64, path string) (string, error) {
	bytes, err := reader.take(size, path)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(bytes) {
		return "", &decodeError{path: path, message: "string is not valid UTF-8"}
	}
	return string(bytes), nil
}

func (reader *msgpackReader) enter(path string) error {
	reader.depth++
	if reader.depth > MaxDepth {
		return &decodeError{path: path, message: "nesting deeper than " + strconv.Itoa(MaxDepth) + " levels"}
	}
	return nil
}

func (reader *msgpackReader) arrayOf(size uint64, path string) ([]any, error) {
	if err := reader.enter(path); err != nil {
		return nil, err
	}
	if uint64(len(reader.data)-reader.offset) < size {
		return nil, &decodeError{path: path, message: "truncated msgpack"}
	}
	values := make([]any, 0, size)
	for index := uint64(0); index < size; index++ {
		value, err := reader.value(atIndex(path, int(index)))
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	reader.depth--
	return values, nil
}

func (reader *msgpackReader) mapOf(size uint64, path string) (map[string]any, error) {
	if err := reader.enter(path); err != nil {
		return nil, err
	}
	if uint64(len(reader.data)-reader.offset) < size*2 {
		return nil, &decodeError{path: path, message: "truncated msgpack"}
	}
	values := make(map[string]any, size)
	for index := uint64(0); index < size; index++ {
		rawKey, err := reader.value(path)
		if err != nil {
			return nil, err
		}
		key, ok := rawKey.(string)
		if !ok {
			return nil, &decodeError{path: path, message: "map keys are strings"}
		}
		if _, duplicate := values[key]; duplicate {
			return nil, &decodeError{path: at(path, key), message: "duplicate key " + key}
		}
		value, err := reader.value(at(path, key))
		if err != nil {
			return nil, err
		}
		values[key] = value
	}
	reader.depth--
	return values, nil
}

func encodeMsgpack(out []byte, value any) []byte {
	switch typed := value.(type) {
	case nil:
		return append(out, 0xc0)
	case bool:
		if typed {
			return append(out, 0xc3)
		}
		return append(out, 0xc2)
	case int64:
		return encodeInteger(out, typed)
	case float64:
		out = append(out, 0xcb)
		return binary.BigEndian.AppendUint64(out, math.Float64bits(typed))
	case string:
		out = encodeHead(out, uint64(len(typed)), 0xa0, 32, 0xd9, 0xda, 0xdb)
		return append(out, typed...)
	case []any:
		out = encodeHead(out, uint64(len(typed)), 0x90, 16, 0, 0xdc, 0xdd)
		for _, entry := range typed {
			out = encodeMsgpack(out, entry)
		}
		return out
	case map[string]any:
		out = encodeHead(out, uint64(len(typed)), 0x80, 16, 0, 0xde, 0xdf)
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			out = encodeMsgpack(out, key)
			out = encodeMsgpack(out, typed[key])
		}
		return out
	}
	panic(fmt.Sprintf("actionrun: cannot encode %T", value))
}

func encodeHead(out []byte, size uint64, fix byte, fixLimit uint64, head8, head16, head32 byte) []byte {
	switch {
	case size < fixLimit:
		return append(out, fix|byte(size))
	case head8 != 0 && size <= math.MaxUint8:
		return append(out, head8, byte(size))
	case size <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, head16), uint16(size))
	}
	return binary.BigEndian.AppendUint32(append(out, head32), uint32(size))
}

func encodeInteger(out []byte, value int64) []byte {
	switch {
	case value >= 0 && value < 0x80:
		return append(out, byte(value))
	case value >= 0 && value <= math.MaxUint8:
		return append(out, 0xcc, byte(value))
	case value >= 0 && value <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(out, 0xcd), uint16(value))
	case value >= 0 && value <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(out, 0xce), uint32(value))
	case value >= 0:
		return binary.BigEndian.AppendUint64(append(out, 0xcf), uint64(value))
	case value >= -0x20:
		return append(out, byte(int8(value)))
	case value >= math.MinInt8:
		return append(out, 0xd0, byte(int8(value)))
	case value >= math.MinInt16:
		return binary.BigEndian.AppendUint16(append(out, 0xd1), uint16(int16(value)))
	case value >= math.MinInt32:
		return binary.BigEndian.AppendUint32(append(out, 0xd2), uint32(int32(value)))
	}
	return binary.BigEndian.AppendUint64(append(out, 0xd3), uint64(value))
}

func fromJSON(value any) (any, error) {
	switch typed := value.(type) {
	case json.Number:
		number, err := strconv.ParseFloat(string(typed), 64)
		if err != nil {
			return nil, err
		}
		if number == math.Trunc(number) && math.Abs(number) <= maxSafeInteger {
			return int64(number), nil
		}
		return number, nil
	case []any:
		for index, entry := range typed {
			converted, err := fromJSON(entry)
			if err != nil {
				return nil, err
			}
			typed[index] = converted
		}
	case map[string]any:
		for key, entry := range typed {
			converted, err := fromJSON(entry)
			if err != nil {
				return nil, err
			}
			typed[key] = converted
		}
	}
	return value, nil
}
