package web

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func decodeMagpieTestJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	return value
}

func renderMagpieTestTemplate(t *testing.T, name string, data any) string {
	t.Helper()
	tmpl, err := parsePageTemplate("magpie")
	if err != nil {
		t.Fatalf("parse template: %v", err)
	}
	var buffer bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buffer, name, data); err != nil {
		t.Fatalf("execute %s: %v", name, err)
	}
	return buffer.String()
}

func TestMaskMagpieName(t *testing.T) {
	cases := map[string]string{
		"示例网关": "示***",
		"A":    "***",
		"":     "***",
		"ab":   "a***",
		"密钥":   "密***",
		"é":    "***",
		"éé":   "é***",
	}
	for input, want := range cases {
		if got := maskMagpieName(input); got != want {
			t.Errorf("maskMagpieName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestParseMagpieQueryResponseNonZeroUsageReadOnlyAndLimits(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{
	  "name": "示例网关", "version": "1.2.3", "readOnly": true,
	  "models": [{"id": "example/model", "label": "示例模型"}],
	  "tiers": {"opus": {"model": "claude-opus-x"}, "sonnet": "claude-sonnet-x", "haiku": {"id": "claude-haiku-x"}},
	  "topModels": [
	    {"model": "example/model", "tokens": 260},
	    {"model_id": "other/model", "input": 1, "output": 2, "cache_read": 3, "cache_write": 4}
	  ],
	  "limits": [
	    {"period": "today", "model": "m1", "exhausted": true, "resetAt": "2026-12-24T00:00:00+08:00",
	     "tokens": 100, "tokenLimit": 1000, "cost": 0.25, "costLimit": 5, "accountUsed": 12.5, "usedPct": 90},
	    {"period": "total", "resetAt": "2026-12-24T00:00:00Z", "tokens": 5},
	    {"period": "7d", "model": "m2"}
	  ],
	  "usage": {
	    "today": {"calls": 2, "errors": 1, "input": 10, "output": 20, "cache_read": 3, "cache_write": 4, "cost": 0.0012, "unpriced": 7},
	    "7d": {"calls": 0, "errors": 0, "input": 0, "output": 0, "cache_read": 0, "cache_write": 0, "cost": 0, "unpriced": 0},
	    "30d": {"calls": 9, "cost": 1.5}
	  }
	}`)
	now := time.Date(2026, 12, 23, 14, 32, 0, 0, time.FixedZone("UTC+8", 8*3600))
	view, failure := parseMagpieQueryResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	if view.At != "2026-12-23 14:32 UTC+8" || view.Status != "查询成功" {
		t.Fatalf("at/status = %q / %q", view.At, view.Status)
	}
	if view.Name != "示***" || view.Version != "1.2.3" || !view.ReadOnly {
		t.Fatalf("identity = %+v", view)
	}
	if len(view.Models) != 1 || view.Models[0].ID != "example/model" || view.Models[0].Label != "示例模型" {
		t.Fatalf("models = %+v", view.Models)
	}
	if len(view.Tiers) != 3 || view.Tiers[0].Tier != "opus" || view.Tiers[0].Model != "claude-opus-x" ||
		view.Tiers[1].Model != "claude-sonnet-x" || view.Tiers[2].Model != "claude-haiku-x" {
		t.Fatalf("tiers = %+v", view.Tiers)
	}
	if len(view.Top) != 2 || view.Top[0].ID != "example/model" || view.Top[0].Tokens != "260" ||
		view.Top[1].ID != "other/model" || view.Top[1].Tokens != "10" {
		t.Fatalf("top = %+v", view.Top)
	}
	if len(view.Usage) != 3 {
		t.Fatalf("usage length = %d", len(view.Usage))
	}
	today, week, month := view.Usage[0], view.Usage[1], view.Usage[2]
	if today.Label != "今天" || today.Calls != "2" || today.Errors != "1" || today.Input != "10" ||
		today.Output != "20" || today.CacheRead != "3" || today.CacheWrite != "4" ||
		today.Total != "37" || today.Cost != "0.00" {
		t.Fatalf("today = %+v", today)
	}
	if week.Label != "近 7 天" || week.Calls != "0" || week.Total != "0" || week.Cost != "0.00" {
		t.Fatalf("7d = %+v", week)
	}
	if month.Label != "近 30 天" || month.Calls != "9" || month.Total != "未知" || month.Cost != "1.50" || month.Errors != "未知" {
		t.Fatalf("30d = %+v", month)
	}
	if len(view.Limits) != 3 {
		t.Fatalf("limits = %+v", view.Limits)
	}
	first := view.Limits[0]
	if first.Period != "今天" || first.Model != "m1" || first.Exhausted != "已耗尽" ||
		first.ResetAt != "2026-12-24 00:00:00 UTC+8" || first.Tokens != "100" || first.TokenLimit != "1,000" ||
		first.Cost != "0.25" || first.CostLimit != "5.00" || first.AccountUse != "12.5%" || first.UsedPct != "90%" {
		t.Fatalf("first limit = %+v", first)
	}
	if !view.Limits[1].Total || view.Limits[1].Period != "总额" || view.Limits[1].Model != "" ||
		view.Limits[1].Exhausted != "未耗尽" || view.Limits[1].ResetAt != "未知" {
		t.Fatalf("total limit = %+v", view.Limits[1])
	}
	third := view.Limits[2]
	if third.Period != "近 7 天" || third.Model != "m2" || third.Exhausted != "未知" ||
		third.Tokens != "未知" || third.TokenLimit != "未知" || third.Cost != "未知" || third.CostLimit != "未知" ||
		third.AccountUse != "未知" || third.UsedPct != "未知" || third.ResetAt != "未知" {
		t.Fatalf("third limit = %+v", third)
	}

	page := MagpiePageView{
		Query: view, KeyConfigured: true,
		ReadOnlyTag: MagpieReadOnlyTag, ReadOnlyNote: MagpieReadOnlyNote,
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", page)
	for _, want := range []string{
		"2026-12-23 14:32 UTC+8 查询成功", "示***", "1.2.3", "只读", "只读密钥只能查看信息和用量，不能用于同步",
		"今天", "2 次", "37 tokens", "0.00", "近 7 天", "近 30 天", "已耗尽",
		"<div class=\"table-wrap\"><table class=\"tbl\">",
		"<div class=\"table-wrap\"><table class=\"tbl magpie-usage-breakdown\">",
		"<thead><tr><th>构成</th><th class=\"num\" data-magpie-period=\"today\">今天</th><th class=\"num\" data-magpie-period=\"7d\">近 7 天</th><th class=\"num\" data-magpie-period=\"30d\">近 30 天</th></tr></thead>",
		"<tr data-magpie-metric=\"input\"><th scope=\"row\">输入</th><td class=\"num\">10</td><td class=\"num\">0</td><td class=\"num\">未知</td></tr>",
		"<tr data-magpie-metric=\"output\"><th scope=\"row\">输出</th><td class=\"num\">20</td><td class=\"num\">0</td><td class=\"num\">未知</td></tr>",
		"<tr data-magpie-metric=\"cache_read\"><th scope=\"row\">缓存读取</th><td class=\"num\">3</td><td class=\"num\">0</td><td class=\"num\">未知</td></tr>",
		"<tr data-magpie-metric=\"cache_write\"><th scope=\"row\">缓存写入</th><td class=\"num\">4</td><td class=\"num\">0</td><td class=\"num\">未知</td></tr>",
		"<tr data-magpie-metric=\"errors\"><th scope=\"row\">错误</th><td class=\"num\">1</td><td class=\"num\">0</td><td class=\"num\">未知</td></tr>",
		"<b>总额</b> · 未耗尽", "<b>近 7 天</b> · m2 · 未知",
		"tokens 100 / 1,000", "账户已用 12.5%", "停止线 90%", "重置时间 2026-12-24 00:00:00 UTC+8",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("query HTML missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "unpriced") || strings.Contains(html, ">7<") || strings.Contains(html, "总额 · 未知") {
		t.Errorf("query HTML has leaked/extra total limit fields:\n%s", html)
	}
	for _, key := range []string{"today", "7d", "30d"} {
		if got := strings.Count(html, `data-magpie-period="`+key+`"`); got != 2 {
			t.Errorf("period %q rendered %d rows, want 2 (summary + breakdown):\n%s", key, got, html)
		}
	}
	if strings.Contains(html, "读取 错误") {
		t.Errorf("errors were mixed into detail line:\n%s", html)
	}
	keyHTML := renderMagpieTestTemplate(t, "magpie-key-models", page)
	for _, want := range []string{"密钥模型与档位", "example/model", "示例模型", "claude-opus-x"} {
		if !strings.Contains(keyHTML, want) {
			t.Errorf("key models HTML missing %q:\n%s", want, keyHTML)
		}
	}
}

func TestParseMagpieQueryResponseMissingFieldsShowUnknown(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{"name":"A","readOnly":false,"version":7}`)
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	if _, failure := parseMagpieQueryResponse(raw, now); failure == nil {
		t.Fatal("invalid version type should fail parsing")
	}
	raw = decodeMagpieTestJSON(t, `{"name":"A","readOnly":false,"models":[],"tiers":{},"limits":[],"topModels":[],"usage":{}}`)
	view, failure := parseMagpieQueryResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	if view.Name != "***" || view.Version != "未知" {
		t.Fatalf("view = %+v", view)
	}
	for _, period := range view.Usage {
		if period.Calls != "未知" || period.Errors != "未知" || period.Input != "未知" ||
			period.Output != "未知" || period.CacheRead != "未知" || period.CacheWrite != "未知" ||
			period.Total != "未知" || period.Cost != "未知" {
			t.Fatalf("missing period = %+v", period)
		}
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	for _, want := range []string{"未设额度限制", "近 30 天暂无模型使用记录。"} {
		if !strings.Contains(html, want) {
			t.Errorf("empty query HTML missing %q:\n%s", want, html)
		}
	}
	keyHTML := renderMagpieTestTemplate(t, "magpie-key-models", MagpiePageView{Query: view, KeyConfigured: true})
	for _, want := range []string{
		"这组密钥没有可用模型。", "网关未返回 Claude 档位配置。", "0 个模型",
	} {
		if !strings.Contains(keyHTML, want) {
			t.Errorf("empty key models HTML missing %q:\n%s", want, keyHTML)
		}
	}
	if strings.Contains(keyHTML, "Claude 档位未设置") || strings.Contains(html, `<p class="mini">Claude 档位</p>`) {
		t.Errorf("empty query moved/duplicated tier subtitle copy:\n%s", keyHTML)
	}
	if got := strings.Count(keyHTML, "网关未返回 Claude 档位配置。"); got != 1 {
		t.Errorf("empty key models rendered tier empty copy %d times, want 1:\n%s", got, keyHTML)
	}
	if strings.Contains(html, "只读") {
		t.Errorf("non-readonly query showed readonly tag:\n%s", html)
	}
}

func TestParseMagpieQueryResponseMalformedShapes(t *testing.T) {
	bad := []string{
		`{}`,
		`{"name":"x"}`,
		`{"name":1,"readOnly":false}`,
		`{"name":"x","readOnly":"no"}`,
		`{"name":"x","readOnly":false,"models":{}}`,
		`{"name":"x","readOnly":false,"models":[{"id":""}]}`,
		`{"name":"x","readOnly":false,"tiers":[]}`,
		`{"name":"x","readOnly":false,"tiers":{"opus":3}}`,
		`{"name":"x","readOnly":false,"usage":[]}`,
		`{"name":"x","readOnly":false,"usage":{"today":{"calls":"2"}}}`,
		`{"name":"x","readOnly":false,"usage":{"today":{"unpriced":"many"}}}`,
		`{"name":"x","readOnly":false,"topModels":{}}`,
		`{"name":"x","readOnly":false,"topModels":[{"tokens":1}]}`,
		`{"name":"x","readOnly":false,"limits":{}}`,
		`{"name":"x","readOnly":false,"limits":[{"exhausted":"yes"}]}`,
		`{"name":"x","readOnly":false,"limits":[{"accountUsed":"many"}]}`,
	}
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	for _, raw := range bad {
		view, failure := parseMagpieQueryResponse(decodeMagpieTestJSON(t, raw), now)
		if failure == nil || view != nil || failure.Class != FailureInvalidResponse {
			t.Errorf("parse(%s) = view=%+v failure=%+v, want invalid response", raw, view, failure)
		}
	}
}

func TestMagpieTotalLimitHidesResetTime(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{"name":"x","readOnly":false,"limits":[{"period":"total","resetAt":"2026-12-24T00:00:00Z","accountUsed":0}]}`)
	view, failure := parseMagpieQueryResponse(raw, time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC))
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	if strings.Contains(html, "重置时间") || strings.Contains(html, "2026-12-24") {
		t.Errorf("total limit rendered reset time:\n%s", html)
	}
	if !strings.Contains(html, "账户已用 0%") {
		t.Errorf("real zero account usage should show 0%%:\n%s", html)
	}
	if !strings.Contains(html, "<b>总额</b> · 未耗尽") || strings.Contains(html, "总额 · 未知") {
		t.Errorf("total limit title wrong:\n%s", html)
	}
	raw = decodeMagpieTestJSON(t, `{"name":"x","readOnly":false,"limits":[{"period":"today"}]}`)
	view, failure = parseMagpieQueryResponse(raw, time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC))
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	html = renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	if !strings.Contains(html, "账户已用 未知") || !strings.Contains(html, "重置时间 未知") {
		t.Errorf("missing limit fields were not rendered as 未知:\n%s", html)
	}
}

func TestMagpieLimitModelShownOnlyWhenRealAndTotalPeriodFallback(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{"name":"x","readOnly":false,"limits":[
	  {"period":"total","model":"m-total","exhausted":false},
	  {"period":"total","exhausted":false},
	  {"period":"total","model":"","exhausted":false},
	  {"period":"total","model":"未知","exhausted":false},
	  {"isTotal":true,"model":"m-flag"},
	  {"isTotal":true,"period":"quarterly"},
	  {"period":"today","model":"m1"},
	  {"period":"today"}
	]}`)
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	view, failure := parseMagpieQueryResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	if len(view.Limits) != 8 {
		t.Fatalf("limits = %+v", view.Limits)
	}
	limits := view.Limits
	if !limits[0].Total || limits[0].Period != "总额" || limits[0].Model != "m-total" {
		t.Fatalf("total with model = %+v", limits[0])
	}
	if !limits[1].Total || limits[1].Period != "总额" || limits[1].Model != "" || limits[1].Exhausted != "未耗尽" {
		t.Fatalf("total without model = %+v", limits[1])
	}
	if limits[2].Model != "" || limits[3].Model != "" {
		t.Fatalf("empty/unknown model should be omitted: %+v %+v", limits[2], limits[3])
	}
	if !limits[4].Total || limits[4].Period != "总额" || limits[4].Model != "m-flag" || limits[4].Exhausted != "未耗尽" {
		t.Fatalf("total flag without period = %+v", limits[4])
	}
	if !limits[5].Total || limits[5].Period != "总额" || limits[5].Model != "" {
		t.Fatalf("total flag with unrecognized period = %+v", limits[5])
	}
	if limits[6].Total || limits[6].Period != "今天" || limits[6].Model != "m1" {
		t.Fatalf("today with model = %+v", limits[6])
	}
	if limits[7].Total || limits[7].Period != "今天" || limits[7].Model != "" {
		t.Fatalf("today without model = %+v", limits[7])
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	for _, want := range []string{
		"<b>总额</b> · m-total · 未耗尽",
		"<b>总额</b> · m-flag · 未耗尽",
		"<b>今天</b> · m1 · 未知",
		"<b>总额</b> · 未耗尽",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("limit HTML missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "总额 · 未知") || strings.Contains(html, "· 未知 ·") {
		t.Errorf("limit HTML rendered unknown model name:\n%s", html)
	}
	// A total row without a model must not grow a model segment: its title is
	// followed directly by the exhausted value.
	if !strings.Contains(html, "<b>总额</b> · 未耗尽</p>") {
		t.Errorf("total without model still rendered a model segment:\n%s", html)
	}
}

func TestParseMagpieModelsResponseAndDisplay(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{"data":[
	  {"id":"example/model","display_name":"示例模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]},
	  {"id":"m2","context_length":128000,"max_tokens":16384,"modalities":{"input":["text","image"]}},
	  {"id":"m3","architecture":{"input_modalities":["audio"]},"top_provider":{"context_length":1048576,"max_completion_tokens":131072}}
	]}`)
	now := time.Date(2026, 12, 23, 14, 33, 0, 0, time.FixedZone("UTC+8", 8*3600))
	view, failure := parseMagpieModelsResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	if view.At != "2026-12-23 14:33 UTC+8" || view.Status != "刷新成功" || len(view.Models) != 3 {
		t.Fatalf("models view = %+v", view)
	}
	if view.Models[0].ID != "example/model" || view.Models[0].Label != "示例模型" ||
		view.Models[0].Context != "32K" || view.Models[0].MaxOutput != "4K" || view.Models[0].Modalities != "文本" {
		t.Fatalf("model 0 = %+v", view.Models[0])
	}
	if view.Models[1].Label != "未知" || view.Models[1].Context != "125K" || view.Models[1].MaxOutput != "16K" || view.Models[1].Modalities != "文本、图像" {
		t.Fatalf("model 1 = %+v", view.Models[1])
	}
	if view.Models[2].Context != "1024K" || view.Models[2].MaxOutput != "128K" || view.Models[2].Modalities != "音频" {
		t.Fatalf("model 2 = %+v", view.Models[2])
	}
	html := renderMagpieTestTemplate(t, "magpie-models-result", MagpiePageView{Models: view, KeyConfigured: true})
	for _, want := range []string{
		"2026-12-23 14:33 UTC+8 刷新成功", "example/model", "示例模型",
		"上下文 32K", "最大输出 4K", "文本", "文本、图像",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("models HTML missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "未知") {
		t.Errorf("models HTML rendered an unknown display label:\n%s", html)
	}
	empty, failure := parseMagpieModelsResponse(decodeMagpieTestJSON(t, `{"data":[]}`), now)
	if failure != nil {
		t.Fatalf("empty parse failure = %+v", failure)
	}
	html = renderMagpieTestTemplate(t, "magpie-models-result", MagpiePageView{Models: empty, KeyConfigured: true})
	if !strings.Contains(html, "网关没有返回任何模型。") {
		t.Errorf("empty models HTML = %s", html)
	}
	for _, bad := range []string{
		`{}`, `{"data":{}}`, `{"data":[{"id":""}]}`, `{"data":[{"id":"x","context_window":"many"}]}`,
		`{"data":[{"id":"x","top_provider":[]}]}`, `{"data":[{"id":"x","input_modalities":"text"}]}`,
	} {
		if _, failure := parseMagpieModelsResponse(decodeMagpieTestJSON(t, bad), now); failure == nil {
			t.Errorf("parse(%s) succeeded, want malformed failure", bad)
		}
	}
}

func TestMagpieTemplateEscapesGatewayContentAndHasExactCopy(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{"name":"<script>","readOnly":false,"models":[{"id":"m","label":"<img src=x>"}],"topModels":[{"model":"<b>","tokens":1}],"limits":[{"period":"today","model":"<i>"}]}`)
	view, failure := parseMagpieQueryResponse(raw, time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC))
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	if strings.Contains(html, "<script>") || strings.Contains(html, "<img src=x>") || strings.Contains(html, "<i>") || !strings.Contains(html, "&lt;b&gt;") {
		t.Errorf("gateway content was not escaped:\n%s", html)
	}
	full, err := parsePageTemplate("magpie")
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	pageView := MagpiePageView{KeyConfigured: false, Status: MagpieStatusView{State: MagpieStateUnconfigured, Label: "未配置 Magpie"}}
	if err := full.Execute(&buffer, magpiePageData{View: pageView, CSRF: "csrf"}); err != nil {
		t.Fatal(err)
	}
	page := buffer.String()
	for _, want := range []string{
		`id="magpie-page"`, `确认 Magpie 操作`, `id="magpie-confirm-cancel" autofocus`,
		`配置密钥后才能查询用量与额度。`, `配置密钥后才能显示模型目录。`, `查询密钥`, `/harness`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page HTML missing %q", want)
		}
	}
	if strings.Contains(page, `id="magpie-models-button"`) {
		t.Errorf("page HTML still renders the manual model refresh button:\n%s", page)
	}
	if strings.Contains(page, "还没有配置 Magpie 密钥") {
		t.Errorf("page HTML still repeats the no-key how-to copy:\n%s", page)
	}
}

func TestMagpieGroupThousands(t *testing.T) {
	cases := map[string]string{
		"":          "",
		"未知":        "未知",
		"0":         "0",
		"999":       "999",
		"1000":      "1,000",
		"1204":      "1,204",
		"312000":    "312,000",
		"104857600": "104,857,600",
		"987654321": "987,654,321",
		"1234.5678": "1,234.5678",
		"0.0012":    "0.0012",
		"-1234":     "-1,234",
		"1e3":       "1e3",
		"1.2e3":     "1.2e3",
		"0x1.8p2":   "0x1.8p2",
		"12.5%":     "12.5%",
		"1234%":     "1234%",
	}
	for input, want := range cases {
		if got := magpieGroupThousands(input); got != want {
			t.Errorf("magpieGroupThousands(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestMagpieUsageLimitAndTopNumbersAreGrouped(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{
	  "name": "大数网关", "version": "v9", "readOnly": false,
	  "usage": {
	    "today": {"calls": 1204, "errors": 1000, "input": 104857600, "output": 5000,
	              "cache_read": 1234, "cache_write": 0, "cost": 1234.5678}
	  },
	  "topModels": [
	    {"model": "m1", "tokens": 104857600},
	    {"model": "m2", "input": 1000, "output": 2000, "cache_read": 3000, "cache_write": 4000},
	    {"model": "m3"}
	  ],
	  "limits": [
	    {"period": "today", "tokens": 104857600, "tokenLimit": 200000000,
	     "cost": 1234.5678, "costLimit": 2000}
	  ]
	}`)
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	view, failure := parseMagpieQueryResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	today := view.Usage[0]
	if today.Calls != "1,204" || today.Errors != "1,000" || today.Input != "104,857,600" ||
		today.Output != "5,000" || today.CacheRead != "1,234" || today.CacheWrite != "0" ||
		today.Total != "104,863,834" || today.Cost != "1,234.57" {
		t.Fatalf("grouped usage = %+v", today)
	}
	if view.Usage[1].Calls != "未知" || view.Usage[1].Cost != "未知" {
		t.Fatalf("unknown usage changed = %+v", view.Usage[1])
	}
	if len(view.Top) != 3 || view.Top[0].Tokens != "104,857,600" || view.Top[1].Tokens != "10,000" || view.Top[2].Tokens != "未知" {
		t.Fatalf("grouped top models = %+v", view.Top)
	}
	if len(view.Limits) != 1 {
		t.Fatalf("limits = %+v", view.Limits)
	}
	limit := view.Limits[0]
	if limit.Tokens != "104,857,600" || limit.TokenLimit != "200,000,000" ||
		limit.Cost != "1,234.57" || limit.CostLimit != "2,000.00" {
		t.Fatalf("grouped limit = %+v", limit)
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	for _, want := range []string{
		"1,204 次", "105M tokens", "1,234.57", "5K", "1K",
		"0M tokens", "tokens 104,857,600 / 200,000,000", "1,234.57 / 2,000.00",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("grouped query HTML missing %q:\n%s", want, html)
		}
	}
}

func TestMagpieNumberFormatters(t *testing.T) {
	costCases := []struct {
		text    string
		present bool
		want    string
	}{
		{"0", true, "0.00"},
		{"0.0012", true, "0.00"},
		{"0.4546", true, "0.45"},
		{"159.5111", true, "159.51"},
		{"1.5", true, "1.50"},
		{"1234.5678", true, "1,234.57"},
		{"-0.001", true, "0.00"},
		{"", false, "未知"},
		{"bad", true, "未知"},
		{"NaN", true, "未知"},
	}
	for _, tc := range costCases {
		if got := magpieFormatCost(tc.text, tc.present); got != tc.want {
			t.Errorf("magpieFormatCost(%q, %v) = %q, want %q", tc.text, tc.present, got, tc.want)
		}
	}

	kCases := map[string]string{
		"":          "",
		"未知":        "未知",
		"0":         "0K",
		"512":       "1K",
		"4096":      "4K",
		"32768":     "32K",
		"393216":    "384K",
		"1000000":   "977K",
		"1048576":   "1024K",
		"1,048,576": "1024K",
		"1.0e5":     "98K",
		"many":      "many",
		"-5":        "-5",
	}
	for input, want := range kCases {
		if got := magpieFormatK(input); got != want {
			t.Errorf("magpieFormatK(%q) = %q, want %q", input, got, want)
		}
	}

	tokenCases := map[string]string{
		"":              "",
		"未知":            "未知",
		"0":             "0M",
		"1":             "0M",
		"260":           "0M",
		"10,000":        "0M",
		"499999":        "0M",
		"499,999":       "0M",
		"500000":        "1M",
		"500,000":       "1M",
		"999999":        "1M",
		"1000000":       "1M",
		"1303683":       "1M",
		"1499999":       "1M",
		"1500000":       "2M",
		"4535171":       "5M",
		"4,535,171":     "5M",
		"5499999":       "5M",
		"5500000":       "6M",
		"6818759":       "7M",
		"10499999":      "10M",
		"10500000":      "11M",
		"97810334":      "98M",
		"99499999":      "99M",
		"99500000":      "100M",
		"2317635698":    "2318M",
		"2,317,635,698": "2318M",
		"1,234.5":       "1,234.5",
		"12K":           "12K",
		"bad":           "bad",
	}
	for input, want := range tokenCases {
		if got := magpieFormatTokensM(input); got != want {
			t.Errorf("magpieFormatTokensM(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestMagpieTopModelTokensUseWholeMillions(t *testing.T) {
	raw := decodeMagpieTestJSON(t, `{
	  "name": "常用网关", "readOnly": false,
	  "topModels": [
	    {"model": "deepseek-v4.1-flash-1214", "tokens": 2317635698},
	    {"model": "deepseek-v4.1-flash-1017", "tokens": 1621649067},
	    {"model": "small/model", "tokens": 499999},
	    {"model": "boundary/model", "tokens": 500000}
	  ]
	}`)
	view, failure := parseMagpieQueryResponse(raw, time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC))
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: view, KeyConfigured: true})
	for _, want := range []string{"2318M tokens", "1622M tokens", "0M tokens", "1M tokens"} {
		if !strings.Contains(html, want) {
			t.Errorf("top models HTML missing %q:\n%s", want, html)
		}
	}
	for _, unwanted := range []string{"2,317,635,698 tokens", "1,621,649,067 tokens", "499,999 tokens", "500,000 tokens"} {
		if strings.Contains(html, unwanted) {
			t.Errorf("top models HTML still contains raw count %q:\n%s", unwanted, html)
		}
	}
}

func TestMagpieBarsKeepPercentagesWithGroupedNumbers(t *testing.T) {
	plain := &MagpieQueryView{
		Limits: []MagpieLimit{{Period: "今天", Tokens: "104857600", TokenLimit: "200000000", Cost: "500", CostLimit: "1000"}},
		Top:    []MagpieTopModel{{ID: "a", Tokens: "104857600"}, {ID: "b", Tokens: "52428800"}},
	}
	grouped := &MagpieQueryView{
		Limits: []MagpieLimit{{Period: "今天", Tokens: "104,857,600", TokenLimit: "200,000,000", Cost: "US$500", CostLimit: "US$1,000"}},
		Top:    []MagpieTopModel{{ID: "a", Tokens: "104,857,600"}, {ID: "b", Tokens: "52,428,800"}},
	}
	plainLimits, groupedLimits := plain.LimitBars(), grouped.LimitBars()
	if len(plainLimits) != 1 || len(groupedLimits) != 1 || !plainLimits[0].HasBar || !groupedLimits[0].HasBar {
		t.Fatalf("limit bars = %+v / %+v", plainLimits, groupedLimits)
	}
	if plainLimits[0].Percent != 52 || groupedLimits[0].Percent != plainLimits[0].Percent {
		t.Errorf("grouped token limit bar percent = %d, want %d", groupedLimits[0].Percent, plainLimits[0].Percent)
	}
	plainCost := (&MagpieQueryView{Limits: []MagpieLimit{{Period: "今天", Cost: "US$500", CostLimit: "US$1000"}}}).LimitBars()
	groupedCost := (&MagpieQueryView{Limits: []MagpieLimit{{Period: "今天", Cost: "US$500", CostLimit: "US$1,000"}}}).LimitBars()
	if !plainCost[0].HasBar || !groupedCost[0].HasBar || plainCost[0].Percent != 50 || groupedCost[0].Percent != plainCost[0].Percent {
		t.Errorf("cost limit bar percent = %+v / %+v", plainCost, groupedCost)
	}
	plainTops, groupedTops := plain.TopBars(), grouped.TopBars()
	if len(plainTops) != 2 || len(groupedTops) != 2 {
		t.Fatalf("top bars = %+v / %+v", plainTops, groupedTops)
	}
	for i := range plainTops {
		if !plainTops[i].HasBar || !groupedTops[i].HasBar || plainTops[i].Percent != groupedTops[i].Percent {
			t.Errorf("top bar %d percent = %+v / %+v", i, plainTops[i], groupedTops[i])
		}
	}
	if groupedTops[0].Percent != 100 || groupedTops[1].Percent != 50 {
		t.Errorf("top bar percents = %d/%d, want 100/50", groupedTops[0].Percent, groupedTops[1].Percent)
	}
}
