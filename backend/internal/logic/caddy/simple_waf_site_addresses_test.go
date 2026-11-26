package caddy

import (
	"slices"
	"strings"
	"testing"

	"logflux/internal/svc"
	"logflux/internal/types"
	commonmodel "logflux/model/common"
	wafmodel "logflux/model/waf"

	"github.com/zeromicro/go-zero/core/logx"
)

// 站点选择存进 policy.Config 后必须能原样读回。
//
// 写入时是 []string，从库里读回时经 jsonb 解析成 []interface{}，
// 两条路径都要覆盖，否则保存后刷新页面站点选择会丢。
func TestResolveSimpleWafSiteAddresses(t *testing.T) {
	imported := []string{"a.example.com", "b.example.com"}

	cases := []struct {
		name   string
		policy *wafmodel.WafPolicy
		want   []string
	}{
		{
			name:   "无策略时回退 Caddyfile 现状",
			policy: nil,
			want:   imported,
		},
		{
			name:   "Config 为空时回退 Caddyfile 现状",
			policy: &wafmodel.WafPolicy{},
			want:   imported,
		},
		{
			name: "写入形态 []string",
			policy: &wafmodel.WafPolicy{Config: commonmodel.JSONMap{
				simpleWafSiteAddressesKey: []string{"a.example.com"},
			}},
			want: []string{"a.example.com"},
		},
		{
			name: "读库形态 []interface{}",
			policy: &wafmodel.WafPolicy{Config: commonmodel.JSONMap{
				simpleWafSiteAddressesKey: []interface{}{"a.example.com", "b.example.com"},
			}},
			want: []string{"a.example.com", "b.example.com"},
		},
		{
			name: "空选择回退 Caddyfile 现状",
			policy: &wafmodel.WafPolicy{Config: commonmodel.JSONMap{
				simpleWafSiteAddressesKey: []interface{}{},
			}},
			want: imported,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveSimpleWafSiteAddresses(tc.policy, imported)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBuildSimpleWafCandidateConfigSiteSelection(t *testing.T) {
	directives, err := buildWafPolicyDirectives(testWafPolicy())
	if err != nil {
		t.Fatalf("buildWafPolicyDirectives() error = %v", err)
	}

	baseConfig := "{\n  order coraza_waf first\n}\n\n" +
		renderWafProtectSnippet("\n") + "\n" +
		"a.example.com {\n  import waf_protect\n  reverse_proxy localhost:8081\n}\n\n" +
		"b.example.com {\n  import waf_protect\n  reverse_proxy localhost:8082\n}\n"

	// 取消勾选 b.example.com 时必须移除其 import waf_protect 并记录动作。
	updated, actions, snapshot, err := buildSimpleWafCandidateConfig(nil, baseConfig, directives, simpleWafNormalizedConfig{
		Enabled:       true,
		Mode:          "on",
		Strength:      "balanced",
		SiteAddresses: []string{"a.example.com"},
	})
	if err != nil {
		t.Fatalf("buildSimpleWafCandidateConfig() uncheck error = %v", err)
	}
	if !slices.Equal(snapshot.ImportedSites, []string{"a.example.com"}) {
		t.Fatalf("expected importedSites=[a.example.com], got %v", snapshot.ImportedSites)
	}
	if !slices.Contains(actions, "取消站点 b.example.com 的 waf_protect 挂载") {
		t.Fatalf("expected unmount action for b.example.com, got %v", actions)
	}

	// 重新只勾选 b.example.com 时，为 b 挂载并取消 a 的挂载。
	swapped, actions, snapshot, err := buildSimpleWafCandidateConfig(nil, updated, directives, simpleWafNormalizedConfig{
		Enabled:       true,
		Mode:          "on",
		Strength:      "balanced",
		SiteAddresses: []string{"b.example.com"},
	})
	if err != nil {
		t.Fatalf("buildSimpleWafCandidateConfig() swap error = %v", err)
	}
	if !slices.Equal(snapshot.ImportedSites, []string{"b.example.com"}) {
		t.Fatalf("expected importedSites=[b.example.com], got %v", snapshot.ImportedSites)
	}
	if !slices.Contains(actions, "为站点 b.example.com 挂载 waf_protect") {
		t.Fatalf("expected mount action for b.example.com, got %v", actions)
	}
	if !slices.Contains(actions, "取消站点 a.example.com 的 waf_protect 挂载") {
		t.Fatalf("expected unmount action for a.example.com, got %v", actions)
	}

	// SiteAddresses 为空时保持原语义：挂载全部可识别站点，不误删已有挂载。
	allSites, actions, snapshot, err := buildSimpleWafCandidateConfig(nil, swapped, directives, simpleWafNormalizedConfig{
		Enabled:       true,
		Mode:          "on",
		Strength:      "balanced",
		SiteAddresses: nil,
	})
	if err != nil {
		t.Fatalf("buildSimpleWafCandidateConfig() empty sites error = %v", err)
	}
	if !slices.Equal(snapshot.ImportedSites, []string{"a.example.com", "b.example.com"}) {
		t.Fatalf("expected all sites imported when SiteAddresses is empty, got %v", snapshot.ImportedSites)
	}
	for _, action := range actions {
		if strings.Contains(action, "取消站点") {
			t.Fatalf("empty SiteAddresses must not unmount existing sites, actions=%v, config=\n%s", actions, allSites)
		}
	}
}

func TestSimpleWafConfigCustomDirectives(t *testing.T) {
	custom := "SecRule REQUEST_URI \"@beginsWith /callback\" \"id:1000902,phase:1,pass,nolog,ctl:ruleRemoveById=942100\""

	// 1. 校验并归一化请求中的自定义指令。
	normalized, err := normalizeSimpleWafConfigReq(&types.SimpleWafConfigUpdateReq{
		Enabled:          true,
		Mode:             "on",
		Strength:         "low_fp",
		Audit:            "relevantonly",
		SiteAddresses:    []string{"a.example.com"},
		CustomDirectives: "\r\n  " + custom + "  \r\n",
	})
	if err != nil {
		t.Fatalf("normalizeSimpleWafConfigReq() error = %v", err)
	}
	if normalized.CustomDirectives != custom {
		t.Fatalf("got normalized CustomDirectives=%q, want %q", normalized.CustomDirectives, custom)
	}

	// 含反引号时必须拦截。
	if _, err := normalizeSimpleWafConfigReq(&types.SimpleWafConfigUpdateReq{
		Enabled:          true,
		Mode:             "on",
		Strength:         "low_fp",
		CustomDirectives: "SecRule REQUEST_URI \"@rx `\" \"id:1000903,phase:1,pass\"",
	}); err == nil || !strings.Contains(err.Error(), "反引号") {
		t.Fatalf("expected backtick error, got %v", err)
	}

	// 2. 落库写入 policy.Config 后，经过 JSON 序列化/反序列化仍可透传到响应。
	policy := &wafmodel.WafPolicy{}
	if err := applySimpleWafConfigToPolicy(normalized, policy); err != nil {
		t.Fatalf("applySimpleWafConfigToPolicy() error = %v", err)
	}
	if got, ok := policy.Config[simpleWafCustomDirectivesKey].(string); !ok || got != custom {
		t.Fatalf("expected policy.Config[%q]=%q, got %#v", simpleWafCustomDirectivesKey, custom, policy.Config[simpleWafCustomDirectivesKey])
	}

	rawJSON, err := policy.Config.Value()
	if err != nil {
		t.Fatalf("policy.Config.Value() error = %v", err)
	}
	var reloadedConfig commonmodel.JSONMap
	if err := reloadedConfig.Scan(rawJSON); err != nil {
		t.Fatalf("reloadedConfig.Scan() error = %v", err)
	}
	reloadedPolicy := &wafmodel.WafPolicy{
		Enabled:                   policy.Enabled,
		EngineMode:                policy.EngineMode,
		AuditEngine:               policy.AuditEngine,
		AuditLogFormat:            policy.AuditLogFormat,
		AuditRelevantStatus:       policy.AuditRelevantStatus,
		RequestBodyAccess:         policy.RequestBodyAccess,
		RequestBodyLimit:          policy.RequestBodyLimit,
		RequestBodyNoFilesLimit:   policy.RequestBodyNoFilesLimit,
		CrsTemplate:               policy.CrsTemplate,
		CrsParanoiaLevel:          policy.CrsParanoiaLevel,
		CrsDetectionParanoiaLevel: policy.CrsDetectionParanoiaLevel,
		Config:                    reloadedConfig,
	}

	svcInstance := newSimpleWafConfigService(t.Context(), &svc.ServiceContext{}, logx.WithContext(t.Context()))
	directives, err := buildWafPolicyDirectives(reloadedPolicy)
	if err != nil {
		t.Fatalf("buildWafPolicyDirectives() error = %v", err)
	}
	resp := svcInstance.buildResponse(nil, reloadedPolicy, nil, nil, []string{directives})
	if resp.CustomDirectives != custom {
		t.Fatalf("expected resp.CustomDirectives=%q, got %q", custom, resp.CustomDirectives)
	}
	if !strings.Contains(resp.Directives, custom) {
		t.Fatalf("expected resp.Directives to include custom directives, got %q", resp.Directives)
	}

	// 3. 清空自定义指令后应从 policy.Config 中移除。
	cleared, err := normalizeSimpleWafConfigReq(&types.SimpleWafConfigUpdateReq{
		Enabled:  true,
		Mode:     "on",
		Strength: "low_fp",
	})
	if err != nil {
		t.Fatalf("normalizeSimpleWafConfigReq() clear error = %v", err)
	}
	if err := applySimpleWafConfigToPolicy(cleared, reloadedPolicy); err != nil {
		t.Fatalf("applySimpleWafConfigToPolicy() clear error = %v", err)
	}
	if _, exists := reloadedPolicy.Config[simpleWafCustomDirectivesKey]; exists {
		t.Fatalf("expected %q to be deleted when cleared", simpleWafCustomDirectivesKey)
	}
}
