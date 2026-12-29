package render

import (
	"fmt"
	"strings"
)

// StepResult reports the outcome of one tool render step. Success is false when
// the step panicked, returned an error, or emitted a warning; Error carries the
// step's error or warning text for diagnostics. Written is true when the step
// completed its configuration pass and the tool's files are in the rendered
// state (including when they already matched on a retry), even if warnings were
// emitted for content that could not be completed.
type StepResult struct {
	Name    string
	Success bool
	Written bool
	Error   string
}

// RunResult summarizes one render pass. Warnings is non-empty when any tool
// could not be rendered or model discovery failed; legacy Run still exits 0.
type RunResult struct {
	Ran           bool
	ClaudeSkipped bool
	ModelsFetched bool
	Steps         []StepResult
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

	models, fetched := renderer.fetchModels()
	renderer.fetched = models
	renderer.modelsFetched = fetched
	result.ModelsFetched = fetched
	renderer.warnDefaultModelMissing()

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
		warningsBefore := len(renderer.warnings)
		renderer.stepApplied = false
		changed, err := runRendererSafely(current.render)
		stepWarnings := append([]string(nil), renderer.warnings[warningsBefore:]...)
		step := StepResult{Name: current.name, Written: err == nil && renderer.stepApplied}
		if err != nil {
			renderer.warnf("%s rendering failed: %v", current.name, err)
			failures++
			step.Error = err.Error()
		} else if len(stepWarnings) > 0 {
			step.Error = strings.Join(stepWarnings, "；")
		} else {
			step.Success = true
		}
		result.Steps = append(result.Steps, step)
		if err != nil {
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
