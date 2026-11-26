package caddy

import (
	commonmodel "logflux/model/common"
	wafmodel "logflux/model/waf"
	"strings"
	"testing"
)

func TestBuildWafPolicyDirectivesDeterministic(t *testing.T) {
	policy := &wafmodel.WafPolicy{
		Name:                        "default-runtime",
		Enabled:                     true,
		IsDefault:                   true,
		EngineMode:                  "detectiononly",
		AuditEngine:                 "relevantonly",
		AuditLogFormat:              "json",
		AuditRelevantStatus:         "^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
		RequestBodyAccess:           true,
		RequestBodyLimit:            10485760,
		RequestBodyNoFilesLimit:     1048576,
		CrsTemplate:                 "balanced",
		CrsParanoiaLevel:            2,
		CrsInboundAnomalyThreshold:  5,
		CrsOutboundAnomalyThreshold: 4,
	}
	// 平衡档的检测 PL 比阻断 PL 高一档，未显式赋值时由预设补齐。

	first, err := buildWafPolicyDirectives(policy)
	if err != nil {
		t.Fatalf("buildWafPolicyDirectives first call failed: %v", err)
	}

	second, err := buildWafPolicyDirectives(policy)
	if err != nil {
		t.Fatalf("buildWafPolicyDirectives second call failed: %v", err)
	}

	if first != second {
		t.Fatalf("expected deterministic output, first=%q second=%q", first, second)
	}

	expectedFragments := []string{
		"SecRuleEngine DetectionOnly",
		"SecAuditEngine RelevantOnly",
		"SecAuditLogFormat JSON",
		"SecAuditLogRelevantStatus ^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
		"SecRequestBodyAccess On",
		"SecRequestBodyLimit 10485760",
		"SecRequestBodyNoFilesLimit 1048576",
		`SecAction "id:900000,phase:1,pass,nolog,t:none,setvar:tx.blocking_paranoia_level=2"`,
		`SecAction "id:900001,phase:1,pass,nolog,t:none,setvar:tx.detection_paranoia_level=3"`,
		`SecAction "id:900110,phase:1,pass,nolog,t:none,setvar:tx.inbound_anomaly_score_threshold=5,setvar:tx.outbound_anomaly_score_threshold=4"`,
	}
	for _, fragment := range expectedFragments {
		if !strings.Contains(first, fragment) {
			t.Fatalf("directives missing fragment %q, output=%q", fragment, first)
		}
	}

	// CRS 4.x 不再读取裸 tx.paranoia_level，出现即说明回退到了失效写法。
	if strings.Contains(first, "tx.paranoia_level") {
		t.Fatalf("directives must not use tx.paranoia_level, output=%q", first)
	}

	// 管理面请求体排除规则只能匹配管理端点，不能放行业务站点的通用 /api/。
	if !strings.Contains(first, `SecRule REQUEST_URI "@rx ^/api/caddy/(config|waf/simple-config|sites)"`) {
		t.Fatalf("expected narrowed management API exclusion rule, output=%q", first)
	}
	if strings.Contains(first, `@beginsWith /api/`) {
		t.Fatalf("directives must not bypass request body inspection for all /api/, output=%q", first)
	}
}

func TestRenderManagedCaddyfile(t *testing.T) {
	config, err := renderManagedCaddyfile(managedCaddyfileOptions{
		WafEnabled: true,
		Directives: strings.Join([]string{
			"SecRuleEngine DetectionOnly",
			"SecAuditEngine RelevantOnly",
			"SecAuditLogFormat JSON",
			"SecAuditLogRelevantStatus ^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
			"SecRequestBodyAccess On",
			"SecRequestBodyLimit 10485760",
			"SecRequestBodyNoFilesLimit 1048576",
		}, "\n"),
	})
	if err != nil {
		t.Fatalf("renderManagedCaddyfile() error = %v", err)
	}

	expectedFragments := []string{
		logfluxManagedCaddyfileMarker,
		"admin localhost:2019",
		"encode zstd gzip",
		"order coraza_waf first",
		"import waf_protect",
		managedCRSCorazaConfigInclude,
		managedCRSSetupConfigInclude,
		managedCRSRulesInclude,
		"SecAuditLog /var/log/caddy/waf_audit.log",
		"reverse_proxy localhost:8888",
		"root * /app/frontend",
		"precompressed gzip",
	}
	for _, fragment := range expectedFragments {
		if !strings.Contains(config, fragment) {
			t.Fatalf("managed config missing fragment %q, output=%s", fragment, config)
		}
	}

	// /api/health 须落到后端反代，不能由 Caddy 静态应答，否则健康检查无法反映后端状态。
	if strings.Contains(config, `respond "OK"`) {
		t.Fatalf("managed config must not respond /api/health statically, output=%s", config)
	}
	if strings.Index(config, "handle /api/*") > strings.Index(config, "root * /app/frontend") {
		t.Fatalf("API proxy must precede frontend fallback, output=%s", config)
	}
}

func TestRenderManagedCaddyfileDisabledWaf(t *testing.T) {
	config, err := renderManagedCaddyfile(managedCaddyfileOptions{WafEnabled: false})
	if err != nil {
		t.Fatalf("renderManagedCaddyfile() disabled WAF error = %v", err)
	}
	if strings.Contains(config, "coraza_waf") || strings.Contains(config, "import waf_protect") {
		t.Fatalf("expected disabled WAF config without Coraza, output=%s", config)
	}
	if !strings.Contains(config, "reverse_proxy localhost:8888") {
		t.Fatalf("expected API proxy in disabled WAF config")
	}
}

func TestBuildWafPolicyDirectivesInvalidEnum(t *testing.T) {
	policy := &wafmodel.WafPolicy{
		EngineMode:                  "invalid_mode",
		AuditEngine:                 "relevantonly",
		AuditLogFormat:              "json",
		AuditRelevantStatus:         "^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
		RequestBodyAccess:           true,
		RequestBodyLimit:            10485760,
		RequestBodyNoFilesLimit:     1048576,
		CrsTemplate:                 "low_fp",
		CrsParanoiaLevel:            1,
		CrsInboundAnomalyThreshold:  10,
		CrsOutboundAnomalyThreshold: 8,
	}

	_, err := buildWafPolicyDirectives(policy)
	if err == nil {
		t.Fatalf("expected 执行模式无效 error")
	}
	if !strings.Contains(err.Error(), "执行模式无效") {
		t.Fatalf("expected 执行模式无效 error, got %v", err)
	}
}

func TestBuildWafPolicyDirectivesOutOfRange(t *testing.T) {
	policy := &wafmodel.WafPolicy{
		EngineMode:                  "on",
		AuditEngine:                 "relevantonly",
		AuditLogFormat:              "json",
		AuditRelevantStatus:         "^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
		RequestBodyAccess:           true,
		RequestBodyLimit:            1024*1024*1024 + 1,
		RequestBodyNoFilesLimit:     1048576,
		CrsTemplate:                 "low_fp",
		CrsParanoiaLevel:            1,
		CrsInboundAnomalyThreshold:  10,
		CrsOutboundAnomalyThreshold: 8,
	}

	_, err := buildWafPolicyDirectives(policy)
	if err == nil {
		t.Fatalf("expected requestBodyLimit out-of-range error")
	}
	if !strings.Contains(err.Error(), "requestBodyLimit 过大") {
		t.Fatalf("expected requestBodyLimit too large error, got %v", err)
	}
}

func TestBuildWafPolicyDirectivesCustomDirectives(t *testing.T) {
	basePolicy := func(custom string) *wafmodel.WafPolicy {
		return &wafmodel.WafPolicy{
			EngineMode:                  "on",
			AuditEngine:                 "relevantonly",
			AuditLogFormat:              "json",
			AuditRelevantStatus:         "^(5[0-9][0-9]|40[0-35-9]|4[1-9][0-9])$",
			RequestBodyAccess:           true,
			RequestBodyLimit:            10485760,
			RequestBodyNoFilesLimit:     1048576,
			CrsTemplate:                 "low_fp",
			CrsParanoiaLevel:            1,
			CrsInboundAnomalyThreshold:  5,
			CrsOutboundAnomalyThreshold: 4,
			Config: commonmodel.JSONMap{
				simpleWafCustomDirectivesKey: custom,
			},
		}
	}

	custom := "SecRule REQUEST_URI \"@beginsWith /webhook\" \"id:1000900,phase:1,pass,nolog,ctl:ruleRemoveById=942100\""
	directives, err := buildWafPolicyDirectives(basePolicy("\r\n  " + custom + "  \r\n"))
	if err != nil {
		t.Fatalf("buildWafPolicyDirectives() error = %v", err)
	}
	if !strings.Contains(directives, "# 自定义误报排除规则\n"+custom) {
		t.Fatalf("expected custom directives block at tail, output=%q", directives)
	}
	if strings.LastIndex(directives, custom) < strings.LastIndex(directives, "id:1000302") {
		t.Fatalf("custom directives must follow built-in exclusions, output=%q", directives)
	}

	// 写入 Caddyfile 后仍须排在 CRS 规则加载之前。
	config := renderWafProtectSnippet("\n") + "\nexample.com {\n  import waf_protect\n}\n"
	updated, err := applyWafPolicyToCaddyConfig(config, directives)
	if err != nil {
		t.Fatalf("applyWafPolicyToCaddyConfig() error = %v", err)
	}
	if strings.Index(updated, managedCRSRulesInclude) < strings.Index(updated, "id:1000900") {
		t.Fatalf("custom directives must precede CRS include, output=\n%s", updated)
	}

	// 包含反引号的自定义指令必须被拦截，避免截断 Caddyfile directives 块。
	if _, err := buildWafPolicyDirectives(basePolicy("SecAction \"id:1000901\" `")); err == nil || !strings.Contains(err.Error(), "反引号") {
		t.Fatalf("expected backtick rejection error, got %v", err)
	}
}
