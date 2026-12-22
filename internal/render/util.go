package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type controlledPathKind int

const (
	controlledPathFile controlledPathKind = iota
	controlledPathDir
)

// checkSafePath validates every existing path component from root down to
// target with Lstat before callers read it. It rejects symlinks and
// non-directory ancestors, and requires an existing leaf to match kind. A
// missing root or missing component is reported as (false, nil) so callers
// can treat the target as absent without following or creating anything.
func checkSafePath(root, target string, kind controlledPathKind) (bool, error) {
	if strings.TrimSpace(root) == "" {
		return false, fmt.Errorf("controlled root is empty")
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false, err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false, err
	}
	rootClean := filepath.Clean(rootAbs)
	targetClean := filepath.Clean(targetAbs)
	rel, err := filepath.Rel(rootClean, targetClean)
	if err != nil {
		return false, err
	}
	if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, fmt.Errorf("path %s is outside controlled root %s", targetClean, rootClean)
	}
	info, err := os.Lstat(rootClean)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is a symlink", rootClean)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%s is not a directory", rootClean)
	}
	if rel == "." {
		if kind == controlledPathDir {
			return true, nil
		}
		return false, fmt.Errorf("%s is not a regular file", rootClean)
	}
	current := rootClean
	parts := strings.Split(rel, string(filepath.Separator))
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("%s is a symlink", current)
		}
		last := index == len(parts)-1
		if last {
			if kind == controlledPathDir {
				if !info.IsDir() {
					return false, fmt.Errorf("%s is not a directory", current)
				}
			} else if !info.Mode().IsRegular() {
				return false, fmt.Errorf("%s is not a regular file", current)
			}
			return true, nil
		}
		if !info.IsDir() {
			return false, fmt.Errorf("%s is not a directory", current)
		}
	}
	return false, fmt.Errorf("path check failed for %s", targetClean)
}

// writeIfChanged atomically writes text unless the target already has exactly
// that content. Existing file modes are preserved; new files use newMode.
// It refuses symlinked targets, symlinked parent directories, and non-regular
// targets so shared host directories cannot redirect writes. The temporary
// file is created exclusively in the target directory with os.CreateTemp.
func (r *Renderer) writeIfChanged(path, text string, newMode os.FileMode) (bool, error) {
	targetInfo, err := os.Lstat(path)
	oldExists := false
	switch {
	case err == nil:
		if targetInfo.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("refusing to write symlink %s", path)
		}
		if !targetInfo.Mode().IsRegular() {
			return false, fmt.Errorf("refusing to write non-regular file %s", path)
		}
		oldExists = true
	case os.IsNotExist(err):
	default:
		return false, err
	}
	mode := newMode
	if oldExists {
		old, readErr := os.ReadFile(path)
		if readErr != nil {
			return false, readErr
		}
		if string(old) == text {
			return false, nil
		}
		mode = targetInfo.Mode().Perm()
	}
	dir := filepath.Dir(path)
	if err := ensureSafeParentDir(dir); err != nil {
		return false, err
	}
	tmpFile, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp.*")
	if err != nil {
		return false, err
	}
	tmpName := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
	}
	if _, err := tmpFile.WriteString(text); err != nil {
		cleanup()
		return false, err
	}
	if err := tmpFile.Chmod(mode); err != nil {
		cleanup()
		return false, err
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	// Re-check the target immediately before replacement to avoid following a
	// symlink or replacing a non-regular file created after the first check.
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = os.Remove(tmpName)
			return false, fmt.Errorf("refusing to replace unsafe target %s", path)
		}
	} else if !os.IsNotExist(err) {
		_ = os.Remove(tmpName)
		return false, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return false, err
	}
	return true, nil
}

// ensureSafeParentDir checks the nearest existing parent path and creates
// missing directories. It rejects symlinked or non-directory ancestors that
// it encounters, including the direct parent when it already exists.
func ensureSafeParentDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write under symlink directory %s", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("refusing to write under non-directory %s", dir)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	current := dir
	for {
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		info, err := os.Lstat(parent)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to write under symlink directory %s", parent)
			}
			if !info.IsDir() {
				return fmt.Errorf("refusing to write under non-directory %s", parent)
			}
			break
		}
		if !os.IsNotExist(err) {
			return err
		}
		current = parent
	}
	return os.MkdirAll(dir, 0o755)
}

func parseJSONOrdered(data []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder)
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

func decodeJSONValue(decoder *json.Decoder) (any, error) {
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
		out := NewMap()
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
			value, err := decodeJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			out.Set(key, value)
		}
		if _, err := decoder.Token(); err != nil {
			return nil, err
		}
		return out, nil
	case '[':
		out := make([]any, 0)
		for decoder.More() {
			value, err := decodeJSONValue(decoder)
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

// loadJSON reads a JSON object. It returns (nil, false) when the file exists
// but cannot be parsed or is not an object, so callers leave it untouched.
func (r *Renderer) loadJSON(path string) (*Map, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return NewMap(), true
		}
		r.warnf("cannot read %s: %v", path, err)
		return nil, false
	}
	if strings.TrimSpace(string(raw)) == "" {
		return NewMap(), true
	}
	value, err := parseJSONOrdered(raw)
	if err != nil {
		r.warnf("cannot parse %s: %v", path, err)
		return nil, false
	}
	object, ok := value.(*Map)
	if !ok {
		r.warnf("%s is not a JSON object; leaving it untouched", path)
		return nil, false
	}
	return object, true
}

func encodeJSONString(text string) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return strings.TrimSuffix(buffer.String(), "\n")
}

func writeJSONValue(buffer *bytes.Buffer, value any, pretty bool, depth int) {
	switch typed := value.(type) {
	case *Map:
		if typed == nil || typed.Len() == 0 {
			buffer.WriteString("{}")
			return
		}
		if !pretty {
			buffer.WriteByte('{')
			for index, key := range typed.keys {
				if index > 0 {
					buffer.WriteByte(',')
				}
				buffer.WriteString(encodeJSONString(key))
				buffer.WriteByte(':')
				writeJSONValue(buffer, typed.vals[key], false, 0)
			}
			buffer.WriteByte('}')
			return
		}
		buffer.WriteString("{\n")
		for index, key := range typed.keys {
			buffer.WriteString(strings.Repeat("  ", depth+1))
			buffer.WriteString(encodeJSONString(key))
			buffer.WriteString(": ")
			writeJSONValue(buffer, typed.vals[key], true, depth+1)
			if index < len(typed.keys)-1 {
				buffer.WriteByte(',')
			}
			buffer.WriteByte('\n')
		}
		buffer.WriteString(strings.Repeat("  ", depth))
		buffer.WriteByte('}')
	case map[string]any:
		ordered := NewMap()
		// Only used for constructed values; sort is not required for fixture
		// data because parsed JSON always arrives as *Map.
		for key, item := range typed {
			ordered.Set(key, item)
		}
		writeJSONValue(buffer, ordered, pretty, depth)
	case []any:
		if len(typed) == 0 {
			buffer.WriteString("[]")
			return
		}
		if !pretty {
			buffer.WriteByte('[')
			for index, item := range typed {
				if index > 0 {
					buffer.WriteByte(',')
				}
				writeJSONValue(buffer, item, false, 0)
			}
			buffer.WriteByte(']')
			return
		}
		buffer.WriteString("[\n")
		for index, item := range typed {
			buffer.WriteString(strings.Repeat("  ", depth+1))
			writeJSONValue(buffer, item, true, depth+1)
			if index < len(typed)-1 {
				buffer.WriteByte(',')
			}
			buffer.WriteByte('\n')
		}
		buffer.WriteString(strings.Repeat("  ", depth))
		buffer.WriteByte(']')
	case []string:
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = item
		}
		writeJSONValue(buffer, items, pretty, depth)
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
		buffer.WriteString(fmt.Sprintf("%d", typed))
	case int64:
		buffer.WriteString(fmt.Sprintf("%d", typed))
	case float64:
		buffer.WriteString(fmt.Sprintf("%v", typed))
	case nil:
		buffer.WriteString("null")
	default:
		buffer.WriteString(encodeJSONString(fmt.Sprintf("%v", typed)))
	}
}

func formatJSON(value any, pretty bool) string {
	var buffer bytes.Buffer
	writeJSONValue(&buffer, value, pretty, 0)
	return buffer.String()
}

func dumpJSON(data *Map) string {
	return formatJSON(data, true) + "\n"
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for index, line := range lines {
		lines[index] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

func joinLines(lines []string) string {
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func replaceLineRange(lines []string, start, end int, block []string) []string {
	out := make([]string, 0, len(lines)-(end-start)+len(block))
	out = append(out, lines[:start]...)
	out = append(out, block...)
	out = append(out, lines[end:]...)
	return out
}
