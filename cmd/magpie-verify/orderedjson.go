package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

type orderedMap struct {
	keys []string
	vals map[string]any
}

func newOrderedMap() *orderedMap {
	return &orderedMap{vals: make(map[string]any)}
}

func (m *orderedMap) set(key string, value any) {
	if m.vals == nil {
		m.vals = make(map[string]any)
	}
	if _, exists := m.vals[key]; !exists {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = value
}

func (m *orderedMap) get(key string) (any, bool) {
	if m == nil {
		return nil, false
	}
	value, ok := m.vals[key]
	return value, ok
}

func (m *orderedMap) clone() *orderedMap {
	if m == nil {
		return nil
	}
	out := newOrderedMap()
	for _, key := range m.keys {
		out.set(key, cloneJSONValue(m.vals[key]))
	}
	return out
}

func cloneJSONValue(value any) any {
	switch typed := value.(type) {
	case *orderedMap:
		return typed.clone()
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = cloneJSONValue(item)
		}
		return out
	default:
		return typed
	}
}

func decodeOrderedJSON(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := decodeOrderedValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("extra data")
		}
		return nil, err
	}
	return value, nil
}

func decodeOrderedValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return token, nil
	}
	switch delim {
	case '{':
		out := newOrderedMap()
		seen := make(map[string]bool)
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("invalid object key")
			}
			if seen[key] {
				return nil, fmt.Errorf("duplicate object key %q", key)
			}
			seen[key] = true
			value, err := decodeOrderedValue(decoder)
			if err != nil {
				return nil, err
			}
			out.set(key, value)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return out, nil
	case '[':
		out := make([]any, 0)
		for decoder.More() {
			value, err := decodeOrderedValue(decoder)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unexpected delimiter %q", delim)
	}
}

func encodeJSONString(text string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return strings.TrimSuffix(buffer.String(), "\n")
}

func encodeJSONCompact(value any) string {
	var buffer strings.Builder
	writeCompact(&buffer, value)
	return buffer.String()
}

func writeCompact(buffer *strings.Builder, value any) {
	switch typed := value.(type) {
	case *orderedMap:
		buffer.WriteByte('{')
		for index, key := range typed.keys {
			if index > 0 {
				buffer.WriteByte(',')
			}
			buffer.WriteString(encodeJSONString(key))
			buffer.WriteByte(':')
			writeCompact(buffer, typed.vals[key])
		}
		buffer.WriteByte('}')
	case []any:
		buffer.WriteByte('[')
		for index, item := range typed {
			if index > 0 {
				buffer.WriteByte(',')
			}
			writeCompact(buffer, item)
		}
		buffer.WriteByte(']')
	case string:
		buffer.WriteString(encodeJSONString(typed))
	case json.Number:
		buffer.WriteString(string(typed))
	case bool:
		if typed {
			buffer.WriteString("true")
		} else {
			buffer.WriteString("false")
		}
	case int:
		buffer.WriteString(strconv.Itoa(typed))
	case int64:
		buffer.WriteString(strconv.FormatInt(typed, 10))
	case float64:
		if math.Trunc(typed) == typed && math.Abs(typed) < 1e15 {
			buffer.WriteString(strconv.FormatInt(int64(typed), 10))
		} else {
			buffer.WriteString(strconv.FormatFloat(typed, 'g', -1, 64))
		}
	case nil:
		buffer.WriteString("null")
	default:
		buffer.WriteString(encodeJSONString(fmt.Sprintf("%v", typed)))
	}
}

func trimFixtureText(value any) any {
	switch typed := value.(type) {
	case string:
		if utf8.RuneCountInString(typed) <= 120 {
			return typed
		}
		return "Fixture text (not used by tests)."
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = trimFixtureText(item)
		}
		return out
	case *orderedMap:
		out := newOrderedMap()
		for _, key := range typed.keys {
			out.set(key, trimFixtureText(typed.vals[key]))
		}
		return out
	default:
		return value
	}
}
