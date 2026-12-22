package render

import (
	"fmt"
)

// Run executes one render pass. It always returns 0: a failure in one tool only
// warns so the container keeps starting, matching the legacy script.
func Run(cfg Config) (exitCode int) {
	renderer := NewRenderer(cfg)
	if renderer.cfg.BaseURL == "" {
		renderer.logf("MAGPIE_BASE_URL is not set; leaving the tool configuration unchanged")
		return 0
	}
	if err := validateBaseURL(renderer.cfg.BaseURL); err != nil {
		renderer.warnf("invalid MAGPIE_BASE_URL: %v; leaving the tool configuration unchanged", err)
		return 0
	}

	renderer.fetched = renderer.fetchModels()

	type step struct {
		name   string
		render func() (bool, error)
	}
	steps := []step{
		{"dsh", renderer.renderDSH},
		{"dsh MCP", renderer.renderDSHMCP},
		{"Codex", renderer.renderCodex},
		{"Claude Code", renderer.renderClaude},
	}
	failures := 0
	for _, current := range steps {
		result, err := runRendererSafely(current.render)
		if err != nil {
			renderer.warnf("%s rendering failed: %v", current.name, err)
			failures++
			continue
		}
		if result {
			renderer.logf("updated %s configuration", current.name)
		}
	}
	if failures > 0 {
		renderer.warnf("%d renderer(s) failed; the container will keep starting", failures)
	}
	return 0
}

func runRendererSafely(fn func() (bool, error)) (changed bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	return fn()
}
