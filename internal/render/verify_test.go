package render

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const verifyTestBase = "https://magpie.example"

func writeVerifyFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func codexVerifyConfig(base, mcpURL, envKey, mcpEnv string, bearerToken string) string {
	var builder strings.Builder
	builder.WriteString("model_provider = \"magpie\"\n\n")
	builder.WriteString("[model_providers.magpie]\n")
	builder.WriteString("name = \"magpie\"\n")
	fmt.Fprintf(&builder, "base_url = %q\n", base+"/v1")
	if envKey != "" {
		fmt.Fprintf(&builder, "env_key = %q\n", envKey)
	}
	if bearerToken != "" {
		fmt.Fprintf(&builder, "experimental_bearer_token = %q\n", bearerToken)
	}
	builder.WriteString("\n[mcp_servers.magpie-web-search]\n")
	fmt.Fprintf(&builder, "url = %q\n", mcpURL)
	if mcpEnv != "" {
		fmt.Fprintf(&builder, "bearer_token_env_var = %q\n", mcpEnv)
	}
	return builder.String()
}

func dshProviderPatch(base, apiKeyEnv string) string {
	return fmt.Sprintf(`- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: %s
        baseURL: %s
        api: openai-completions
`, apiKeyEnv, base)
}

func dshMCPPatch(url, authorization string) string {
	return fmt.Sprintf(`- insert:
    - id: mcp-magpie-web-search
      name: "@deepseek-ai/dsh-mcp-client"
      config:
        serverName: magpie-web-search
        transport: streamable-http
        url: %s
        headers:
          Authorization: %s
`, url, authorization)
}

func writeCodexVerifyHome(t *testing.T, content string) Config {
	t.Helper()
	home := t.TempDir()
	writeVerifyFile(t, filepath.Join(home, ".codex", "config.toml"), content)
	return Config{BaseURL: verifyTestBase, Home: home}
}

func writeDSHVerifyHome(t *testing.T, profilePatch, globalPatch string) Config {
	t.Helper()
	home := t.TempDir()
	if profilePatch != "" {
		writeVerifyFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"), profilePatch)
	}
	if globalPatch != "" {
		writeVerifyFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml"), globalPatch)
	}
	return Config{BaseURL: verifyTestBase, Home: home}
}

func TestVerifyToolAddressesCodex(t *testing.T) {
	valid := codexVerifyConfig(verifyTestBase, verifyTestBase+WebSearchPath, APIKeyEnv, APIKeyEnv, "")
	t.Run("valid", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, valid)
		if err := VerifyToolAddresses(cfg, "codex"); err != nil {
			t.Fatalf("VerifyToolAddresses: %v", err)
		}
	})
	t.Run("trailing slash base is normalized", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, valid)
		cfg.BaseURL = verifyTestBase + "/"
		if err := VerifyToolAddresses(cfg, "codex"); err != nil {
			t.Fatalf("VerifyToolAddresses: %v", err)
		}
	})
	t.Run("missing config", func(t *testing.T) {
		cfg := Config{BaseURL: verifyTestBase, Home: t.TempDir()}
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex 配置不可用") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("stale model address", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig("https://old.example", verifyTestBase+WebSearchPath, APIKeyEnv, APIKeyEnv, ""))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex 模型地址与当前网关不一致") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("stale MCP address left by partial sync", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig(verifyTestBase, "https://old.example"+WebSearchPath, APIKeyEnv, APIKeyEnv, ""))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex MCP 地址与当前网关不一致") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing env key reference", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig(verifyTestBase, verifyTestBase+WebSearchPath, "", APIKeyEnv, ""))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex 模型配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("wrong env key reference", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig(verifyTestBase, verifyTestBase+WebSearchPath, "OLD_KEY", APIKeyEnv, ""))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex 模型配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("plaintext bearer token", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig(verifyTestBase, verifyTestBase+WebSearchPath, APIKeyEnv, APIKeyEnv, "sk-plaintext"))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex 模型配置包含明文凭据") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing MCP env reference", func(t *testing.T) {
		cfg := writeCodexVerifyHome(t, codexVerifyConfig(verifyTestBase, verifyTestBase+WebSearchPath, APIKeyEnv, "", ""))
		if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "Codex MCP 配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing MCP server is allowed when not synced", func(t *testing.T) {
		content := fmt.Sprintf("[model_providers.magpie]\nbase_url = %q\nenv_key = %q\n", verifyTestBase+"/v1", APIKeyEnv)
		cfg := writeCodexVerifyHome(t, content)
		if err := VerifyToolAddresses(cfg, "codex"); err != nil {
			t.Fatalf("VerifyToolAddresses: %v", err)
		}
	})
}

func TestVerifyToolAddressesDSH(t *testing.T) {
	validProvider := dshProviderPatch(verifyTestBase, APIKeyEnv)
	validMCP := dshMCPPatch(verifyTestBase+WebSearchPath, "!!js 'process.env.MAGPIE_API_KEY'")
	t.Run("valid", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, validMCP)
		if err := VerifyToolAddresses(cfg, "dsh"); err != nil {
			t.Fatalf("VerifyToolAddresses: %v", err)
		}
	})
	t.Run("trailing slash base is normalized", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, validMCP)
		cfg.BaseURL = verifyTestBase + "/"
		if err := VerifyToolAddresses(cfg, "dsh"); err != nil {
			t.Fatalf("VerifyToolAddresses: %v", err)
		}
	})
	t.Run("missing profiles directory reports missing model config", func(t *testing.T) {
		cfg := Config{BaseURL: verifyTestBase, Home: t.TempDir()}
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 模型配置缺失") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing provider", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, "- id: unrelated\n  config: {}\n", validMCP)
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 模型配置缺失") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("stale model address", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, dshProviderPatch("https://old.example", APIKeyEnv), validMCP)
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 模型地址与当前网关不一致") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("wrong apiKeyEnv", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, dshProviderPatch(verifyTestBase, "OLD_KEY"), validMCP)
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 模型配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("stale MCP address left by partial sync", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, dshMCPPatch("https://old.example"+WebSearchPath, "!!js 'process.env.MAGPIE_API_KEY'"))
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH MCP 地址与当前网关不一致") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("literal MCP credential", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, dshMCPPatch(verifyTestBase+WebSearchPath, "'Bearer old-key'"))
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH MCP 配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("plain string env name is not a JS expression", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, dshMCPPatch(verifyTestBase+WebSearchPath, "'process.env.MAGPIE_API_KEY'"))
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH MCP 配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("missing MCP Authorization", func(t *testing.T) {
		global := fmt.Sprintf(`- insert:
    - id: mcp-magpie-web-search
      name: "@deepseek-ai/dsh-mcp-client"
      config:
        serverName: magpie-web-search
        url: %s
`, verifyTestBase+WebSearchPath)
		cfg := writeDSHVerifyHome(t, validProvider, global)
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH MCP 配置未引用任务密钥") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("managed MCP missing config", func(t *testing.T) {
		global := `- insert:
    - id: mcp-magpie-web-search
      name: "@deepseek-ai/dsh-mcp-client"
`
		cfg := writeDSHVerifyHome(t, validProvider, global)
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH MCP 配置不可用") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("stale second profile blocks", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, validMCP)
		writeVerifyFile(t, filepath.Join(cfg.Home, ".dsh", "profiles", "other", "cordis.patch.yml"), dshProviderPatch("https://old.example", APIKeyEnv))
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 模型地址与当前网关不一致") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("symlinked profile fails closed", func(t *testing.T) {
		cfg := writeDSHVerifyHome(t, validProvider, validMCP)
		target := filepath.Join(cfg.Home, "outside-profile")
		if err := os.MkdirAll(target, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(cfg.Home, ".dsh", "profiles", "linked")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if err := VerifyToolAddresses(cfg, "dsh"); err == nil || !strings.Contains(err.Error(), "DSH 配置不可用") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestVerifyToolAddressesRejectsInvalidInputs(t *testing.T) {
	cfg := Config{BaseURL: "", Home: t.TempDir()}
	if err := VerifyToolAddresses(cfg, "codex"); err == nil || !strings.Contains(err.Error(), "网关地址未配置") {
		t.Fatalf("empty base error = %v", err)
	}
	cfg.BaseURL = verifyTestBase
	if err := VerifyToolAddresses(cfg, "claude"); err == nil || !strings.Contains(err.Error(), "不支持的工具") {
		t.Fatalf("unsupported tool error = %v", err)
	}
}
