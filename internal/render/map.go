package render

// JsExpr is a `!!js` scalar from a DSH patch file, kept verbatim so it can be
// written back with the same tag and expression.
type JsExpr string

// Map is an insertion-ordered string-keyed mapping. YAML and JSON both rely on
// key order to keep rendered files stable across releases, and Go's built-in
// map type would sort keys alphabetically instead.
type Map struct {
	keys []string
	vals map[string]any
}

func NewMap() *Map {
	return &Map{vals: make(map[string]any)}
}

func (m *Map) Set(key string, value any) {
	if m.vals == nil {
		m.vals = make(map[string]any)
	}
	if _, ok := m.vals[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = value
}

func (m *Map) Get(key string) (any, bool) {
	if m == nil {
		return nil, false
	}
	value, ok := m.vals[key]
	return value, ok
}

func (m *Map) GetString(key string) (string, bool) {
	value, ok := m.Get(key)
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

func (m *Map) Has(key string) bool {
	if m == nil {
		return false
	}
	_, ok := m.vals[key]
	return ok
}

func (m *Map) Delete(key string) {
	if m == nil {
		return
	}
	if _, ok := m.vals[key]; !ok {
		return
	}
	delete(m.vals, key)
	for index, existing := range m.keys {
		if existing == key {
			m.keys = append(m.keys[:index], m.keys[index+1:]...)
			break
		}
	}
}

// DeleteFold removes every key matching name case-insensitively.
func (m *Map) DeleteFold(name string) {
	if m == nil {
		return
	}
	for _, key := range append([]string(nil), m.keys...) {
		if equalFoldASCII(key, name) {
			m.Delete(key)
		}
	}
}

func (m *Map) Keys() []string {
	if m == nil {
		return nil
	}
	return append([]string(nil), m.keys...)
}

func (m *Map) Len() int {
	if m == nil {
		return 0
	}
	return len(m.keys)
}

func (m *Map) Clone() *Map {
	if m == nil {
		return nil
	}
	out := NewMap()
	for _, key := range m.keys {
		out.Set(key, deepCopyValue(m.vals[key]))
	}
	return out
}

func deepCopyValue(value any) any {
	switch typed := value.(type) {
	case *Map:
		return typed.Clone()
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = deepCopyValue(item)
		}
		return out
	default:
		return typed
	}
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for index := 0; index < len(a); index++ {
		ca, cb := a[index], b[index]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// getPath walks dot-separated keys through nested maps (JSON or YAML *Map).
func getPath(obj any, path string) (any, bool) {
	current := obj
	for _, part := range splitPath(path) {
		switch typed := current.(type) {
		case map[string]any:
			next, ok := typed[part]
			if !ok {
				return nil, false
			}
			current = next
		case *Map:
			next, ok := typed.Get(part)
			if !ok {
				return nil, false
			}
			current = next
		default:
			return nil, false
		}
	}
	return current, true
}

func splitPath(path string) []string {
	var parts []string
	start := 0
	for index := 0; index < len(path); index++ {
		if path[index] == '.' {
			parts = append(parts, path[start:index])
			start = index + 1
		}
	}
	parts = append(parts, path[start:])
	return parts
}

// asMap returns a map for either a YAML *Map or a decoded JSON object.
func asMap(value any) (any, bool) {
	switch value.(type) {
	case *Map, map[string]any:
		return value, true
	default:
		return nil, false
	}
}
