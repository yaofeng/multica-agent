package web

import (
	"strings"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	ToolKeyStatusAvailable            = "available"
	ToolKeyStatusVerificationRequired = "verification_required"
	ToolKeyStatusBlocked              = "blocked"
)

type toolKeyEvaluation struct {
	Status    string
	Available bool
	Label     string
	Detail    string
	NextStep  string
}

func taskToolName(tool string) string {
	switch tool {
	case "dsh":
		return "DSH"
	case "codex":
		return "Codex"
	default:
		return tool
	}
}

func isTaskTool(tool string) bool {
	return tool == "dsh" || tool == "codex"
}

func toolKeyEvaluationLabel(status string) string {
	switch status {
	case ToolKeyStatusAvailable:
		return "可用"
	case ToolKeyStatusVerificationRequired:
		return "需重新同步"
	case ToolKeyStatusBlocked:
		return "不可用"
	default:
		return status
	}
}

func blockedToolKeyEvaluation(detail string) toolKeyEvaluation {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = "当前 Magpie 配置不可用。"
	}
	eval := toolKeyEvaluation{
		Status:   ToolKeyStatusBlocked,
		Label:    toolKeyEvaluationLabel(ToolKeyStatusBlocked),
		Detail:   detail,
		NextStep: "请检查 Magpie 连接后重新同步工具配置。",
	}
	return eval
}

func verificationRequiredToolKeyEvaluation(detail string) toolKeyEvaluation {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = "工具配置尚未完成同步回读验证。"
	}
	return toolKeyEvaluation{
		Status:   ToolKeyStatusVerificationRequired,
		Label:    toolKeyEvaluationLabel(ToolKeyStatusVerificationRequired),
		Detail:   detail,
		NextStep: "请到配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。",
	}
}

func availableToolKeyEvaluation() toolKeyEvaluation {
	return toolKeyEvaluation{
		Status:    ToolKeyStatusAvailable,
		Available: true,
		Label:     toolKeyEvaluationLabel(ToolKeyStatusAvailable),
		Detail:    "网关地址回读一致，新启动的 DSH、Codex 任务会按当前连接取得密钥。",
	}
}

func (c *RuntimeController) toolVerifyConfig(resolved magpieResolvedBinding, target CredentialTarget) render.Config {
	cfg := c.syncRenderConfig(resolved)
	cfg.BaseURL = DisplayMagpieTarget(target)
	return cfg
}

func (c *RuntimeController) liveVerifyToolAddress(tool string, target CredentialTarget) error {
	return c.liveVerifyToolAddressWithMCP(tool, target, nil)
}

func (c *RuntimeController) liveVerifyToolAddressWithMCP(tool string, target CredentialTarget, servers []render.MCPServer) error {
	resolved := magpieResolvedBinding{Target: target}
	return render.VerifyToolAddressesWithMCP(c.toolVerifyConfig(resolved, target), tool, servers)
}

func toolBindingAdoptable(snapshot State, resolved magpieResolvedBinding) bool {
	if !syncScopeConfirmed(snapshot) || snapshot.Sync.Connection == nil {
		return false
	}
	return snapshot.Sync.Connection.Mode == resolved.Mode && snapshot.Sync.Connection.Target == resolved.Target
}

// evaluateToolKey reports task-key availability without writing state.
func (c *RuntimeController) evaluateToolKey(snapshot State, resolved magpieResolvedBinding, resolveFailure *FailureInfo, tool string) toolKeyEvaluation {
	if !isTaskTool(tool) {
		return blockedToolKeyEvaluation("该工具不使用任务密钥注入。")
	}
	if resolveFailure != nil {
		return blockedToolKeyEvaluation(resolveFailure.Reason)
	}
	if strings.TrimSpace(resolved.Key) == "" {
		return blockedToolKeyEvaluation("当前连接没有可用的 Magpie 密钥。")
	}
	if resolved.Target.Validate() != nil {
		return blockedToolKeyEvaluation("当前 Magpie 地址不可用。")
	}
	liveErr := c.liveVerifyToolAddressWithMCP(tool, resolved.Target, syncSelectionVerifyMCPServersFromState(snapshot))
	switch resolved.Mode {
	case ConnectionModeTakeover:
		binding, exists := snapshot.Sync.ToolBindings[tool]
		if exists {
			if binding.Mode != resolved.Mode || binding.Target != resolved.Target {
				return verificationRequiredToolKeyEvaluation("网关地址或接管模式已变化，需要重新同步工具配置。")
			}
			if !binding.Verified {
				detail := strings.TrimSpace(binding.Reason)
				if detail == "" {
					detail = "上次同步未完成或回读未通过，任务密钥已阻断。"
				}
				return blockedToolKeyEvaluation(detail)
			}
			if liveErr != nil {
				return verificationRequiredToolKeyEvaluation(liveErr.Error())
			}
			return availableToolKeyEvaluation()
		}
		if toolBindingAdoptable(snapshot, resolved) && liveErr == nil {
			return availableToolKeyEvaluation()
		}
		if liveErr != nil {
			return verificationRequiredToolKeyEvaluation(liveErr.Error())
		}
		return verificationRequiredToolKeyEvaluation("尚未完成同步回读验证。")
	case ConnectionModeInherited:
		if binding, exists := snapshot.Sync.ToolBindings[tool]; exists {
			if binding.Mode != resolved.Mode || binding.Target != resolved.Target {
				return verificationRequiredToolKeyEvaluation("连接或网关地址已变化，需要重新同步工具配置。")
			}
			if !binding.Verified {
				detail := strings.TrimSpace(binding.Reason)
				if detail == "" {
					detail = "上次同步未完成或回读未通过，任务密钥已阻断。"
				}
				return blockedToolKeyEvaluation(detail)
			}
		}
		if liveErr != nil {
			return verificationRequiredToolKeyEvaluation(liveErr.Error())
		}
		return availableToolKeyEvaluation()
	default:
		return blockedToolKeyEvaluation("Magpie 当前模式不能提供任务密钥。")
	}
}

func (c *RuntimeController) syncToolKeyAvailability(snapshot State, resolved magpieResolvedBinding, resolveFailure *FailureInfo) []SyncToolKeyView {
	views := make([]SyncToolKeyView, 0, 2)
	for _, tool := range []string{"dsh", "codex"} {
		eval := c.evaluateToolKey(snapshot, resolved, resolveFailure, tool)
		views = append(views, SyncToolKeyView{
			Tool:      tool,
			ToolLabel: taskToolName(tool),
			Status:    eval.Status,
			Label:     eval.Label,
			Available: eval.Available,
			Detail:    eval.Detail,
			NextStep:  eval.NextStep,
		})
	}
	return views
}

func blockedToolKeyAvailability(detail string) []SyncToolKeyView {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		detail = "当前运行状态不可用，无法确认任务密钥可用性。"
	}
	views := make([]SyncToolKeyView, 0, 2)
	for _, tool := range []string{"dsh", "codex"} {
		views = append(views, SyncToolKeyView{
			Tool:      tool,
			ToolLabel: taskToolName(tool),
			Status:    ToolKeyStatusBlocked,
			Label:     toolKeyEvaluationLabel(ToolKeyStatusBlocked),
			Detail:    detail,
		})
	}
	return views
}

// authorizeToolKey resolves the current key for one wrapper process. The
// caller must hold magpieRenderMu so a sync write cannot be interleaved with
// verification or legacy binding adoption. It returns the key only when the
// tool has a verified binding for the current target, or (for an upgraded
// deployment or inherited mode) when live address verification succeeds.
func (c *RuntimeController) authorizeToolKey(tool string, adopt bool) (string, string, bool, string) {
	baseURL := ""
	if !isTaskTool(tool) {
		return "", "", false, "不支持的工具"
	}
	if c.lockErr != nil || c.recoveryErr() != nil || c.stateErr != nil || c.shutting.Load() {
		return "", "", false, "运行状态不可用"
	}
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		return "", "", false, blocked.Reason
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return "", "", false, "状态存储只读"
	}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	if resolveFailure != nil {
		return "", "", false, resolveFailure.Reason
	}
	if strings.TrimSpace(resolved.Key) == "" || resolved.Target.Validate() != nil {
		return "", "", false, "密钥或地址不可用"
	}
	baseURL = DisplayMagpieTarget(resolved.Target)
	liveErr := c.liveVerifyToolAddressWithMCP(tool, resolved.Target, syncSelectionVerifyMCPServersFromState(snapshot))
	switch resolved.Mode {
	case ConnectionModeTakeover:
		binding, exists := snapshot.Sync.ToolBindings[tool]
		if exists {
			if binding.Mode != resolved.Mode || binding.Target != resolved.Target {
				return "", "", false, "网关地址或模式已变化，请重新同步工具配置"
			}
			if !binding.Verified {
				return "", "", false, "上次同步未完成或回读未通过，请重新同步工具配置"
			}
			if liveErr != nil {
				return "", "", false, liveErr.Error()
			}
			return resolved.Key, baseURL, true, ""
		}
		if !toolBindingAdoptable(snapshot, resolved) || liveErr != nil {
			return "", "", false, "尚未完成同步回读验证，请重新同步工具配置"
		}
		if adopt {
			c.adoptToolBinding(tool, resolved)
		}
		return resolved.Key, baseURL, true, ""
	case ConnectionModeInherited:
		if binding, exists := snapshot.Sync.ToolBindings[tool]; exists {
			if binding.Mode != resolved.Mode || binding.Target != resolved.Target {
				return "", "", false, "连接或网关地址已变化，请重新同步工具配置"
			}
			if !binding.Verified {
				return "", "", false, "上次同步未完成或回读未通过，请重新同步工具配置"
			}
		}
		if liveErr != nil {
			return "", "", false, "继承配置地址尚未核验通过，请重新同步工具配置"
		}
		return resolved.Key, baseURL, true, ""
	default:
		return "", "", false, "Magpie 当前模式不提供任务密钥"
	}
}

func (c *RuntimeController) adoptToolBinding(tool string, resolved magpieResolvedBinding) {
	now := c.cfg.Now().UTC().Format(time.RFC3339Nano)
	credentialVersion := resolved.Binding.CredentialVersion
	_ = c.store.Update(func(state *State) error {
		if state.Sync.ToolBindings == nil {
			state.Sync.ToolBindings = make(map[string]ToolBinding)
		}
		if _, exists := state.Sync.ToolBindings[tool]; exists {
			return nil
		}
		state.Sync.ToolBindings[tool] = ToolBinding{
			Tool:              tool,
			Mode:              resolved.Mode,
			Target:            resolved.Target,
			CredentialVersion: credentialVersion,
			Verified:          true,
			VerifiedAt:        now,
		}
		return nil
	})
}

func (c *RuntimeController) syncToolBindingsFromItems(cfg render.Config, binding SyncConnectionBinding, items []SyncItemResult, mcpServers []render.MCPServer, now time.Time) map[string]ToolBinding {
	out := make(map[string]ToolBinding)
	verifyCfg := cfg
	verifyCfg.BaseURL = DisplayMagpieTarget(binding.Target)
	verifiedAt := now.UTC().Format(time.RFC3339Nano)
	for index := range items {
		item := &items[index]
		if !isTaskTool(item.Tool) {
			continue
		}
		b := ToolBinding{
			Tool:              item.Tool,
			Mode:              binding.Mode,
			Target:            binding.Target,
			CredentialVersion: binding.CredentialVersion,
			VerifiedAt:        verifiedAt,
		}
		switch item.Result {
		case SyncResultWritten, SyncResultUnchanged:
			if err := render.VerifyToolAddressesWithMCP(verifyCfg, item.Tool, mcpServers); err != nil {
				b.Verified = false
				b.Reason = err.Error()
			} else {
				b.Verified = true
			}
		default:
			b.Verified = false
			b.Reason = "同步未成功，任务密钥已阻断；请重新同步工具配置。"
		}
		out[item.Tool] = b
		if b.Verified {
			item.KeyStatus = ToolKeyStatusAvailable
			item.KeyDetail = ""
		} else {
			item.KeyStatus = ToolKeyStatusBlocked
			item.KeyDetail = b.Reason
		}
		item.Description = ""
		fillSyncItemPresentation(item)
	}
	return out
}

func applyToolBindings(state *State, bindings map[string]ToolBinding) {
	if len(bindings) == 0 {
		return
	}
	if state.Sync.ToolBindings == nil {
		state.Sync.ToolBindings = make(map[string]ToolBinding)
	}
	for tool, binding := range bindings {
		state.Sync.ToolBindings[tool] = binding
	}
}

func reconcileToolBindingsOnConnectionChange(state *State, previous ServiceConnectionState, next ServiceConnectionState) {
	if next.Mode == ConnectionModeTakeover && next.Saved != nil {
		sameTargetRotation := previous.Mode == ConnectionModeTakeover && previous.Saved != nil && previous.Saved.Target == next.Saved.Target
		for tool, binding := range state.Sync.ToolBindings {
			if sameTargetRotation && binding.Mode == ConnectionModeTakeover && binding.Target == next.Saved.Target {
				binding.CredentialVersion = next.Saved.CredentialVersion
				state.Sync.ToolBindings[tool] = binding
				continue
			}
			delete(state.Sync.ToolBindings, tool)
		}
		if sameTargetRotation && state.Sync.Connection != nil && state.Sync.Connection.Mode == ConnectionModeTakeover && state.Sync.Connection.Target == next.Saved.Target {
			state.Sync.Connection.CredentialVersion = next.Saved.CredentialVersion
		}
		return
	}
	if len(state.Sync.ToolBindings) > 0 {
		state.Sync.ToolBindings = nil
	}
}
