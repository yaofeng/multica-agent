package web

import (
	"strings"
	"time"
)

const (
	FailureMCPUnsupported = "接口不支持"
	FailureMCPTimeout     = "查询超时"
	FailureMCPInvalid     = "返回数据异常"

	magpieMCPEndpoint = "/v1/magpie/mcp"
	magpieV1Endpoint  = "/v1"
	magpieMCPHubEntry = "/mcp/magpie/hub"

	magpieMCPDirectoryScope = "directory"
	magpieMCPHubScope       = "hub"
)

// MagpieMCPServer is one read-only built-in MCP service reported by the
// gateway. Title is display-ready (it falls back to Name when the gateway
// omits title); Path is empty when the gateway did not return a safe relative
// gateway path.
type MagpieMCPServer struct {
	Title string `json:"title"`
	Name  string `json:"name"`
	Path  string `json:"path"`
}

// MagpieMCPExternalService is one signed-in external service. The gateway's
// raw URL is deliberately never stored or displayed.
type MagpieMCPExternalService struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type MagpieMCPDirectoryView struct {
	At              string                     `json:"at"`
	AtText          string                     `json:"at_text,omitempty"`
	AtTitle         string                     `json:"at_title,omitempty"`
	AtDatetime      string                     `json:"at_datetime,omitempty"`
	Status          string                     `json:"status"`
	Servers         []MagpieMCPServer          `json:"servers"`
	SignedInPresent bool                       `json:"signed_in_present"`
	SignedIn        []MagpieMCPExternalService `json:"signed_in,omitempty"`
}

type MagpieMCPHubView struct {
	Reported bool   `json:"reported"`
	Entry    string `json:"entry,omitempty"`
}

func magpieMCPInvalidFailure() FailureInfo {
	return magpieFailure(FailureMCPInvalid, "网关返回的数据格式异常。", "请确认网关服务可用后重试。")
}

func magpieMCPStatusFailure(status int, scope string) FailureInfo {
	switch {
	case status == 401:
		return magpieFailure(FailureCredentialRejected, "网关拒绝了当前密钥，请检查密钥是否正确或已失效。", "请更换为正确的密钥后重新查询。")
	case status == 403:
		if scope == magpieMCPHubScope {
			return magpieFailure(FailureForbidden, "当前密钥无权查看 Hub 信息。", "")
		}
		return magpieFailure(FailureForbidden, "当前密钥无权查看服务目录。", "")
	case status == 404 || status == 405 || status == 501:
		if scope == magpieMCPHubScope {
			return magpieFailure(FailureMCPUnsupported, "当前网关不支持 Hub 查询。", "")
		}
		return magpieFailure(FailureMCPUnsupported, "当前网关不支持服务目录查询。", "")
	case status == 429:
		return magpieFailure(FailureRateLimited, "请求过于频繁，请稍后重试。", "")
	case status >= 500 && status <= 599:
		return magpieFailure(FailureServerError, "Magpie 网关暂时不可用，请稍后重试。", "")
	case status >= 400 && status <= 499:
		return magpieFailure(FailureMCPInvalid, "网关拒绝了查询请求。", "")
	default:
		return magpieMCPInvalidFailure()
	}
}

func magpieMCPMappedFailure(failure *FailureInfo) FailureInfo {
	switch failure.Class {
	case FailureTimeout:
		return magpieFailure(FailureMCPTimeout, "请稍后重试。", "")
	case FailureNetwork:
		return magpieFailure(FailureNetwork, "无法连接 Magpie 网关。", "请检查服务根地址与网络后重试。")
	case FailureCredentialRejected:
		return magpieFailure(FailureCredentialRejected, "网关拒绝了当前密钥，请检查密钥是否正确或已失效。", "请更换为正确的密钥后重新查询。")
	case FailureRateLimited:
		return magpieFailure(FailureRateLimited, "请求过于频繁，请稍后重试。", "")
	case FailureServerError:
		return magpieFailure(FailureServerError, "Magpie 网关暂时不可用，请稍后重试。", "")
	case FailureInvalidResponse, FailureResponseTooLarge:
		return magpieMCPInvalidFailure()
	default:
		return *failure
	}
}

func magpieMCPRetryableFailure(class string) bool {
	switch class {
	case FailureMCPTimeout, FailureNetwork, FailureServerError, FailureRateLimited:
		return true
	}
	return false
}

func magpieMCPFailureTone(class string) string {
	if class == FailureMCPUnsupported {
		return "warn"
	}
	return "error"
}

// magpieSafeMCPPath keeps only a plain relative gateway path. Absolute URLs,
// protocol-relative paths, query strings, fragments, whitespace and control
// characters are dropped so raw external URLs or credentials can never be
// rendered.
func magpieSafeMCPPath(raw string) string {
	if raw == "" || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") {
		return ""
	}
	if strings.Contains(raw, "://") || strings.ContainsAny(raw, "?#\\") {
		return ""
	}
	for _, r := range raw {
		if r <= ' ' || r == 0x7f {
			return ""
		}
	}
	return raw
}

func magpieMCPOptionalString(object map[string]any, key string) (string, bool) {
	value, present := object[key]
	if !present || value == nil {
		return "", true
	}
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	return text, true
}

func parseMagpieMCPDirectoryResponse(raw map[string]any, now time.Time) (*MagpieMCPDirectoryView, *FailureInfo) {
	serversRaw, present := raw["servers"]
	if !present {
		f := magpieMCPInvalidFailure()
		return nil, &f
	}
	serversArray, ok := magpieArray(serversRaw)
	if !ok {
		f := magpieMCPInvalidFailure()
		return nil, &f
	}
	view := &MagpieMCPDirectoryView{
		At:      formatMagpieShortTime(now),
		Status:  "查询成功",
		Servers: make([]MagpieMCPServer, 0, len(serversArray)),
	}
	formatted := formatSyncTime(view.At, now)
	view.AtText, view.AtTitle, view.AtDatetime = formatted.Display, formatted.Title, formatted.Datetime
	for _, item := range serversArray {
		object, ok := magpieObject(item)
		if !ok {
			f := magpieMCPInvalidFailure()
			return nil, &f
		}
		name, valid := magpieMCPOptionalString(object, "name")
		if !valid {
			f := magpieMCPInvalidFailure()
			return nil, &f
		}
		title, valid := magpieMCPOptionalString(object, "title")
		if !valid {
			f := magpieMCPInvalidFailure()
			return nil, &f
		}
		path, valid := magpieMCPOptionalString(object, "path")
		if !valid {
			f := magpieMCPInvalidFailure()
			return nil, &f
		}
		name = strings.TrimSpace(name)
		title = strings.TrimSpace(title)
		if title == "" {
			title = name
		}
		view.Servers = append(view.Servers, MagpieMCPServer{
			Title: title,
			Name:  name,
			Path:  magpieSafeMCPPath(path),
		})
	}
	signedInRaw, signedInPresent := raw["signedIn"]
	if signedInPresent && signedInRaw != nil {
		signedInArray, ok := magpieArray(signedInRaw)
		if !ok {
			f := magpieMCPInvalidFailure()
			return nil, &f
		}
		view.SignedInPresent = true
		view.SignedIn = make([]MagpieMCPExternalService, 0, len(signedInArray))
		for _, item := range signedInArray {
			object, ok := magpieObject(item)
			if !ok {
				f := magpieMCPInvalidFailure()
				return nil, &f
			}
			name, valid := magpieMCPOptionalString(object, "name")
			if !valid {
				f := magpieMCPInvalidFailure()
				return nil, &f
			}
			path, valid := magpieMCPOptionalString(object, "path")
			if !valid {
				f := magpieMCPInvalidFailure()
				return nil, &f
			}
			view.SignedIn = append(view.SignedIn, MagpieMCPExternalService{
				Name: strings.TrimSpace(name),
				Path: magpieSafeMCPPath(path),
			})
		}
	}
	return view, nil
}

func parseMagpieMCPHubResponse(raw map[string]any) (*MagpieMCPHubView, *FailureInfo) {
	view := &MagpieMCPHubView{}
	value, present := raw["mcp_hub"]
	if !present || value == nil {
		return view, nil
	}
	reported, ok := value.(bool)
	if !ok {
		f := magpieMCPInvalidFailure()
		return nil, &f
	}
	if reported {
		view.Reported = true
		view.Entry = magpieMCPHubEntry
	}
	return view, nil
}

func (v MagpiePageView) MCPConfigured() bool {
	return v.KeyConfigured && (v.Status.State == MagpieStateInherited || v.Status.State == MagpieStateTakeover)
}

func (v MagpiePageView) MCPHasResult() bool {
	return v.MCPDirectory != nil || v.MCPDirectoryFailure != nil || v.MCPHub != nil || v.MCPHubFailure != nil
}
