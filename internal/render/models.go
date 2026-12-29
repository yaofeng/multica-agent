package render

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

type Model struct {
	ID            string
	DisplayName   *string
	ContextWindow *int
	MaxTokens     *int
	Input         []string
}

var urlUserinfoPattern = regexp.MustCompile(`//[^/@]+@`)

func redactURL(raw string) string {
	return urlUserinfoPattern.ReplaceAllString(raw, "//***@")
}

func validateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("invalid URL")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("URL scheme must be http or https")
	}
	if parsed.Opaque != "" {
		return errors.New("URL must be absolute")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return errors.New("URL host is required")
	}
	if parsed.User != nil {
		return errors.New("URL userinfo is not allowed")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return errors.New("URL query is not allowed")
	}
	if parsed.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("URL fragment is not allowed")
	}
	path := parsed.Path
	if strings.Contains(path, "//") {
		return errors.New("URL path is ambiguous")
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return errors.New("URL path is ambiguous")
		}
	}
	return nil
}

func readModelResponseBody(reader io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(reader)
	}
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds configured limit of %d bytes", limit)
	}
	return body, nil
}

func sprintf(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}

// fetchModels mirrors the legacy /v1/models discovery: a failed or malformed
// response only warns and returns no models so the rest of the configuration is
// still rendered from the environment.
func (r *Renderer) fetchModels() ([]Model, bool) {
	url := r.cfg.BaseURL + "/v1/models"
	var request *http.Request
	var err error
	if r.cfg.Context != nil {
		request, err = http.NewRequestWithContext(r.cfg.Context, http.MethodGet, url, nil)
	} else {
		request, err = http.NewRequest(http.MethodGet, url, nil)
	}
	if err != nil {
		r.warnf("could not fetch the model list from %s: %s", redactURL(url), redactURL(err.Error()))
		return nil, false
	}
	request.Header.Set("Accept", "application/json")
	if r.cfg.APIKey != "" {
		request.Header.Set("Authorization", "Bearer "+r.cfg.APIKey)
	}
	response, err := r.cfg.HTTPClient.Do(request)
	if err != nil {
		r.warnf("could not fetch the model list from %s: %s", redactURL(url), redactURL(err.Error()))
		return nil, false
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		drainLimit := r.cfg.MaxModelsResponseBytes
		if drainLimit <= 0 {
			drainLimit = 1 << 20
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, drainLimit))
		status := response.Status
		if status == "" {
			status = fmt.Sprintf("%d", response.StatusCode)
		}
		status = strings.Replace(status, " ", ": ", 1)
		r.warnf("could not fetch the model list from %s: HTTP Error %s", redactURL(url), status)
		return nil, false
	}
	body, err := readModelResponseBody(response.Body, r.cfg.MaxModelsResponseBytes)
	if err != nil {
		r.warnf("could not fetch the model list from %s: %s", redactURL(url), redactURL(err.Error()))
		return nil, false
	}
	models, parseErr := ParseModelsResponse(body)
	if parseErr != nil {
		switch {
		case errors.Is(parseErr, errModelListNotRecognized):
			r.warnf("model list from %s is not a recognized list", redactURL(url))
		case errors.Is(parseErr, errModelListEmpty):
			r.warnf("model list from %s was empty or in an unknown shape", redactURL(url))
		default:
			r.warnf("could not fetch the model list from %s: %s", redactURL(url), redactURL(parseErr.Error()))
		}
		return nil, false
	}
	return models, true
}

var (
	errModelListNotRecognized = errors.New("model list is not a recognized list")
	errModelListEmpty         = errors.New("model list is empty or in an unknown shape")
)

// ParseModelsResponse parses a /v1/models response body using the same rules
// as the legacy startup renderer and CLI. It performs no network I/O.
func ParseModelsResponse(body []byte) ([]Model, error) {
	var payload any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			err = errors.New("extra data after JSON document")
		}
		return nil, err
	}

	var items []any
	switch typed := payload.(type) {
	case []any:
		items = typed
	case map[string]any:
		if data, ok := typed["data"]; ok {
			if list, ok := data.([]any); ok {
				items = list
			}
		}
		if items == nil {
			if models, ok := typed["models"]; ok {
				if list, ok := models.([]any); ok {
					items = list
				}
			}
		}
	}
	if items == nil {
		return nil, errModelListNotRecognized
	}
	if len(items) == 0 {
		// A recognized, empty model list is a legal authoritative response.
		// It must be distinguishable from a fetch/parse failure so callers
		// can clear managed models while preserving unmanaged entries.
		return []Model{}, nil
	}

	var models []Model
	seen := make(map[string]bool)
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		modelID := firstString(item, "id", "model", "slug", "name")
		if modelID == "" || seen[modelID] {
			continue
		}
		seen[modelID] = true
		displayName := firstString(item, "display_name", "displayName", "name")
		if displayName == modelID {
			displayName = ""
		}
		model := Model{
			ID: modelID,
			ContextWindow: firstInt(item, "context_window", "context_length", "max_context_length",
				"limits.context_window", "top_provider.context_length", "architecture.context_window"),
			MaxTokens: firstInt(item, "max_output_tokens", "max_completion_tokens", "max_tokens",
				"limits.max_output_tokens", "top_provider.max_completion_tokens"),
			Input: firstModalities(item, "input_modalities", "modalities",
				"architecture.input_modalities", "capabilities.input_modalities", "input"),
		}
		if displayName != "" {
			model.DisplayName = &displayName
		}
		models = append(models, model)
	}
	if len(models) == 0 {
		return nil, errModelListEmpty
	}
	return models, nil
}

func firstString(obj map[string]any, paths ...string) string {
	for _, path := range paths {
		value, ok := getPath(obj, path)
		if !ok {
			continue
		}
		if text, ok := value.(string); ok {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func firstInt(obj map[string]any, paths ...string) *int {
	for _, path := range paths {
		value, ok := getPath(obj, path)
		if !ok {
			continue
		}
		switch typed := value.(type) {
		case bool:
			continue
		case json.Number:
			parsed, err := strconv.ParseFloat(string(typed), 64)
			if err == nil && parsed > 0 {
				result := int(parsed)
				return &result
			}
		case float64:
			if typed > 0 {
				result := int(typed)
				return &result
			}
		case int:
			if typed > 0 {
				result := typed
				return &result
			}
		case int64:
			if typed > 0 {
				result := int(typed)
				return &result
			}
		case string:
			if typed != "" && isASCIIDigits(typed) {
				parsed, err := strconv.Atoi(typed)
				if err == nil && parsed > 0 {
					return &parsed
				}
			}
		}
	}
	return nil
}

func isASCIIDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return len(value) > 0
}

func firstModalities(obj map[string]any, paths ...string) []string {
	for _, path := range paths {
		value, ok := getPath(obj, path)
		if !ok {
			continue
		}
		if mapping, ok := value.(map[string]any); ok {
			if input, exists := mapping["input"]; exists && pyTruthy(input) {
				value = input
			} else {
				value = mapping["input_modalities"]
			}
		}
		list, ok := value.([]any)
		if !ok {
			continue
		}
		var out []string
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				continue
			}
			lower := strings.ToLower(text)
			if lower == "text" || lower == "image" {
				out = append(out, lower)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func pyTruthy(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return typed != ""
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	case *Map:
		return typed.Len() > 0
	case json.Number:
		parsed, err := strconv.ParseFloat(string(typed), 64)
		return err == nil && parsed != 0
	case float64:
		return typed != 0
	case int:
		return typed != 0
	case int64:
		return typed != 0
	default:
		return true
	}
}

func defaultMeta(models []Model, modelID string) *Model {
	for index := range models {
		if models[index].ID == modelID {
			return &models[index]
		}
	}
	return nil
}
