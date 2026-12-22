package render

import (
	"sort"
	"strings"
)

// valueReferencesEnvironment reports whether a header value is an expression
// or interpolation that reads an environment variable, so the referenced
// credential would follow a changed address with the header.
func valueReferencesEnvironment(value any) bool {
	var text string
	switch typed := value.(type) {
	case string:
		text = typed
	case JsExpr:
		text = string(typed)
	default:
		return false
	}
	return strings.Contains(text, "process.env") || strings.Contains(text, "${")
}

func nonEmptyCredentialValue(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case JsExpr:
		return strings.TrimSpace(string(typed)) != ""
	default:
		return false
	}
}

func isCredentialEnvName(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" || lower == "keep_me" {
		return false
	}
	if lower == "anthropic_auth_token" || lower == "anthropic_api_key" ||
		lower == "authorization" || lower == "proxy-authorization" ||
		lower == "cookie" || lower == "x-api-key" || lower == "api-key" ||
		lower == "x-auth-token" {
		return true
	}
	return strings.Contains(lower, "secret") ||
		strings.HasSuffix(lower, "_token") ||
		strings.HasSuffix(lower, "_api_key") ||
		strings.HasSuffix(lower, "-token") ||
		strings.HasSuffix(lower, "-api-key")
}

// credentialHeaderKeysMap returns the header keys in a YAML/JSON Map that
// carry a credential or an environment-variable reference. When skipAuthorization
// is true, a managed Authorization header that the caller is about to replace
// or remove is ignored. When envHeader is true every non-empty entry is a
// reference to an environment variable.
func credentialHeaderKeysMap(headers *Map, skipAuthorization, envHeader bool) []string {
	if headers == nil {
		return nil
	}
	keys := make([]string, 0)
	for _, key := range headers.Keys() {
		if skipAuthorization && equalFoldASCII(strings.TrimSpace(key), "Authorization") {
			continue
		}
		value, _ := headers.Get(key)
		if !nonEmptyCredentialValue(value) {
			continue
		}
		if envHeader || isCredentialHeaderName(key) || valueReferencesEnvironment(value) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func credentialHeaderKeysRaw(headers map[string]any, skipAuthorization, envHeader bool) []string {
	keys := make([]string, 0)
	for key, value := range headers {
		if skipAuthorization && equalFoldASCII(strings.TrimSpace(key), "Authorization") {
			continue
		}
		if !nonEmptyCredentialValue(value) {
			continue
		}
		if envHeader || isCredentialHeaderName(key) || valueReferencesEnvironment(value) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func prefixCredentialKeys(field string, keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, field+"."+key)
	}
	return out
}

func rawMapsRetainedCredentialKeys(config map[string]any, pathPrefix string, withKey bool) []string {
	var keys []string
	for _, field := range []string{"http_headers", "env_http_headers"} {
		value, ok := getPath(config, pathPrefix+"."+field)
		if !ok {
			continue
		}
		headers, ok := value.(map[string]any)
		if !ok {
			continue
		}
		skipAuthorization := withKey && field == "http_headers"
		keys = append(keys, prefixCredentialKeys(field, credentialHeaderKeysRaw(headers, skipAuthorization, field == "env_http_headers"))...)
	}
	sort.Strings(keys)
	return keys
}

func codexProviderRetainedCredentialKeys(config map[string]any, withKey bool) []string {
	var keys []string
	if !withKey {
		providerPath := "model_providers." + Provider
		if value, ok := getPath(config, providerPath+".experimental_bearer_token"); ok && hasNonEmptyStringValue(value) {
			keys = append(keys, "experimental_bearer_token")
		}
	}
	providerPath := "model_providers." + Provider
	keys = append(keys, rawMapsRetainedCredentialKeys(config, providerPath, false)...)
	sort.Strings(keys)
	return keys
}

func codexMCPRetainedCredentialKeys(config map[string]any, server string, withKey bool) []string {
	return rawMapsRetainedCredentialKeys(config, "mcp_servers."+server, withKey)
}

func dshProviderRetainedCredentialKeys(provider *Map, withKey bool) []string {
	if provider == nil {
		return nil
	}
	var keys []string
	if value, ok := provider.Get("apiKeyEnv"); ok {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			// With a new key buildProvider installs the managed reference. Any
			// other retained reference, or a retained old reference without a
			// new key, would follow the changed baseURL.
			if !(withKey && text == APIKeyEnv) {
				keys = append(keys, "apiKeyEnv="+strings.TrimSpace(text))
			}
		}
	}
	if value, ok := provider.Get("apiKey"); ok && nonEmptyCredentialValue(value) {
		keys = append(keys, "apiKey")
	}
	if value, ok := provider.Get("headers"); ok {
		if headers, ok := value.(*Map); ok {
			keys = append(keys, prefixCredentialKeys("headers", credentialHeaderKeysMap(headers, false, false))...)
		}
	}
	if value, ok := provider.Get("env_http_headers"); ok {
		if headers, ok := value.(*Map); ok {
			keys = append(keys, prefixCredentialKeys("env_http_headers", credentialHeaderKeysMap(headers, false, true))...)
		}
	}
	sort.Strings(keys)
	return keys
}

func dshMCPRetainedCredentialKeys(item *Map, withKey bool) []string {
	configValue, ok := item.Get("config")
	if !ok {
		return nil
	}
	configMap, ok := configValue.(*Map)
	if !ok {
		return nil
	}
	var keys []string
	if value, ok := configMap.Get("headers"); ok {
		if headers, ok := value.(*Map); ok {
			keys = append(keys, prefixCredentialKeys("headers", credentialHeaderKeysMap(headers, withKey, false))...)
		}
	}
	if value, ok := configMap.Get("apiKeyEnv"); ok {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			if !(withKey && strings.TrimSpace(text) == APIKeyEnv) {
				keys = append(keys, "apiKeyEnv="+strings.TrimSpace(text))
			}
		}
	}
	sort.Strings(keys)
	return keys
}

func claudeSettingsRetainedCredentialKeys(environment *Map, withKey bool) []string {
	if environment == nil {
		return nil
	}
	keys := make([]string, 0)
	for _, key := range environment.Keys() {
		if key == "ANTHROPIC_BASE_URL" {
			continue
		}
		if withKey && key == "ANTHROPIC_AUTH_TOKEN" {
			// The managed AUTH_TOKEN is replaced by the new key.
			continue
		}
		value, _ := environment.Get(key)
		if !nonEmptyCredentialValue(value) {
			continue
		}
		if isCredentialEnvName(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func (r *Renderer) warnCredentialConflict(label, addressField string, keys []string) {
	r.warnf("skipping %s update: changing %s would send existing credential key(s) [%s] to the new address; remove or update these keys (or set MAGPIE_API_KEY) and rerun",
		label, addressField, strings.Join(keys, ", "))
}
