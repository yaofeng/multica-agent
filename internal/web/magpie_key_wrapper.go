package web

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// RunToolWrapper is the entry point for the multica-codex-wrapper and
// multica-dsh-wrapper executables installed next to runtime-manager. It asks
// the local key broker for the current Magpie key, replaces any inherited key
// environment, and execs the real tool. Version queries and plugin installs
// still run without a key; Magpie calls fail closed with no key when the
// wrapper is denied or the broker is unavailable.
func RunToolWrapper(tool string, args []string) int {
	self, _ := os.Executable()
	path, argv, env, err := prepareToolWrapper(tool, args, os.Environ(), exec.LookPath, self)
	if err != nil {
		fmt.Fprintf(os.Stderr, "multica %s wrapper: %v\n", tool, err)
		return 127
	}
	if err := syscall.Exec(path, argv, env); err != nil {
		fmt.Fprintf(os.Stderr, "multica %s wrapper: exec failed: %v\n", tool, err)
		return 126
	}
	return 0
}

func prepareToolWrapper(tool string, args, env []string, lookPath func(string) (string, error), self string) (string, []string, []string, error) {
	if !isTaskTool(tool) {
		return "", nil, nil, errors.New("unsupported tool")
	}
	// Apply the shared Harness PATH before resolving the real tool so wrappers
	// always select the Web-managed codex/dsh over a host npm-global copy.
	env = normalizeWrapperEnvironment(env)
	target, err := findRealTool(tool, env, lookPath, self)
	if err != nil {
		return "", nil, nil, err
	}
	childEnv := filterEnvironment(env, map[string]bool{
		"MAGPIE_API_KEY":  true,
		"MAGPIE_BASE_URL": true,
		"MULTICA_DEBUG":   true,
	})
	if socketPath := wrapperSocketPath(env); socketPath != "" {
		response, requestErr := requestMagpieKey(socketPath, tool)
		if requestErr == nil && response.Version == magpieKeyRequestVersion && response.Allowed && validWrapperSecret(response.APIKey) {
			childEnv = append(childEnv, "MAGPIE_API_KEY="+response.APIKey)
			if response.BaseURL != "" && !strings.ContainsAny(response.BaseURL, "\x00\r\n") {
				childEnv = append(childEnv, "MAGPIE_BASE_URL="+response.BaseURL)
			}
		}
	}
	argv := append([]string{target}, args...)
	return target, argv, childEnv, nil
}

// wrapperSocketPath locates the local key broker without relying on
// MULTICA_MAGPIE_KEY_SOCKET reaching the task environment: Multica strips
// MULTICA_* variables from task subprocesses. The explicit variable remains
// supported for tests and custom deployments; otherwise the broker's default
// runtime-contract location under the user's home is used.
func wrapperSocketPath(env []string) string {
	if socketPath := strings.TrimSpace(environmentValue(env, MagpieKeySocketEnv)); socketPath != "" {
		return socketPath
	}
	for _, home := range wrapperHomeCandidates(env) {
		candidate := filepath.Join(RuntimeContractForHome(home).Dir, RuntimeMagpieKeySocketName)
		if info, err := os.Lstat(candidate); err == nil && info.Mode()&os.ModeSocket != 0 {
			return candidate
		}
	}
	return ""
}

func wrapperHomeCandidates(env []string) []string {
	homes := make([]string, 0, 3)
	add := func(home string) {
		home = strings.TrimSpace(home)
		if home != "" && !slices.Contains(homes, home) {
			homes = append(homes, home)
		}
	}
	add(environmentValue(env, "HOME"))
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	if current, err := user.Current(); err == nil {
		add(current.HomeDir)
	}
	return homes
}

func validWrapperSecret(value string) bool {
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return false
	}
	return strings.TrimSpace(value) != ""
}

func environmentValue(env []string, name string) string {
	prefix := name + "="
	for index := len(env) - 1; index >= 0; index-- {
		if strings.HasPrefix(env[index], prefix) {
			return env[index][len(prefix):]
		}
	}
	return ""
}

func findRealTool(tool string, env []string, lookPath func(string) (string, error), self string) (string, error) {
	pathValue := environmentValue(env, "PATH")
	selfResolved := resolveExecutable(self)
	candidates := make([]string, 0)
	if pathValue != "" {
		for _, dir := range filepath.SplitList(pathValue) {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			candidate := filepath.Join(dir, tool)
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
				continue
			}
			if selfResolved != "" && resolveExecutable(candidate) == selfResolved {
				continue
			}
			candidates = append(candidates, candidate)
		}
	}
	if len(candidates) > 0 {
		return candidates[0], nil
	}
	if lookPath != nil {
		path, err := lookPath(tool)
		if err == nil && path != "" && (selfResolved == "" || resolveExecutable(path) != selfResolved) {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s executable not found", tool)
}

func resolveExecutable(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	if evaluated, err := filepath.EvalSymlinks(path); err == nil {
		return evaluated
	}
	return filepath.Clean(path)
}

func requestMagpieKey(socketPath, tool string) (magpieKeyResponse, error) {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	conn, err := dialer.Dial("unix", socketPath)
	if err != nil {
		return magpieKeyResponse{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(magpieKeySocketIOTimeout))
	request := magpieKeyRequest{Version: magpieKeyRequestVersion, Tool: tool}
	encoder := json.NewEncoder(conn)
	if err := encoder.Encode(request); err != nil {
		return magpieKeyResponse{}, err
	}
	reader := bufio.NewReader(io.LimitReader(conn, magpieKeySocketMaxResponse))
	var response magpieKeyResponse
	if err := json.NewDecoder(reader).Decode(&response); err != nil {
		return magpieKeyResponse{}, err
	}
	return response, nil
}
