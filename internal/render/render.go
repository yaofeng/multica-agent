package render

import (
	"fmt"
)

// RunResult summarizes one render pass. Warnings is non-empty when any tool
// could not be rendered or model discovery failed; legacy Run still exits 0.
type RunResult struct {
	Ran           bool
	ClaudeSkipped bool
	Warnings      []string
}

// Failed reports whether the pass produced any warning.
func (r RunResult) Failed() bool {
	return len(r.Warnings) > 0
}

// Run executes one render pass. It always returns 0: a failure in one tool only
// warns so the container keeps starting, matching the legacy script.
func Run(cfg Config) (exitCode int) {
	_ = RunDetailed(cfg)
	return 0
}

// RunDetailed executes one render pass and returns its observed warnings so a
// caller such as the Web startup path can present a retryable failure reason.
func RunDetailed(cfg Config) (result RunResult) {
	renderer := NewRenderer(cfg)
	result.ClaudeSkipped = cfg.SkipClaude
	defer func() {
		if len(renderer.warnings) > 0 {
			result.Warnings = append([]string(nil), renderer.warnings...)
		}
	}()
	if renderer.cfg.BaseURL == "" {
		renderer.logf("MAGPIE_BASE_URL is not set; leaving the tool configuration unchanged")
		return result
	}
	if err := validateBaseURL(renderer.cfg.BaseURL); err != nil {
		renderer.warnf("invalid MAGPIE_BASE_URL: %v; leaving the tool configuration unchanged", err)
		return result
	}
	result.Ran = true

	renderer.fetched = renderer.fetchModels()

	type step struct {
		name   string
		render func() (bool, error)
	}
	steps := []step{
		{"dsh", renderer.renderDSH},
		{"Codex", renderer.renderCodex},
	}
	if !cfg.SkipClaude {
		steps = append(steps, step{"Claude Code", renderer.renderClaude})
	} else {
		renderer.logf("skipping Claude Code configuration on automatic startup")
	}
	failures := 0
	for _, current := range steps {
		changed, err := runRendererSafely(current.render)
		if err != nil {
			renderer.warnf("%s rendering failed: %v", current.name, err)
			failures++
			continue
		}
		if changed {
			renderer.logf("updated %s configuration", current.name)
		}
	}
	if failures > 0 {
		renderer.warnf("%d renderer(s) failed; the container will keep starting", failures)
	}
	return result
}

func runRendererSafely(fn func() (bool, error)) (changed bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%v", recovered)
		}
	}()
	return fn()
}
