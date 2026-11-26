package waf

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type mockCaddyLoader struct {
	adaptCalls int
	loadCalls  int
	adaptErr   error
	loadErr    error
}

func (loader *mockCaddyLoader) Adapt(config string) error {
	loader.adaptCalls++
	return loader.adaptErr
}

func (loader *mockCaddyLoader) Load(config string) error {
	loader.loadCalls++
	return loader.loadErr
}

const (
	oldRuleContent = "SecAction \"id:1001,phase:1,pass,msg:'v4.23.0'\"\n"
	newRuleContent = "SecAction \"id:1002,phase:1,pass,msg:'v4.23.1'\"\n"
)

func TestActivatorActivateVersionSuccess(t *testing.T) {
	store, oldReleaseDir, newReleaseDir := prepareActivatorStore(t)
	loader := &mockCaddyLoader{}
	activator := &Activator{Store: store, CaddyLoader: loader}

	if err := activator.ActivateVersion("v4.23.1", "example config"); err != nil {
		t.Fatalf("ActivateVersion returned error: %v", err)
	}

	currentTarget, err := store.LinkTarget(store.CurrentLinkPath())
	if err != nil {
		t.Fatalf("resolve current link failed: %v", err)
	}
	if currentTarget != filepath.Clean(newReleaseDir) {
		t.Fatalf("unexpected current target: %s", currentTarget)
	}

	lastGoodTarget, err := store.LinkTarget(store.LastGoodLinkPath())
	if err != nil {
		t.Fatalf("resolve last_good link failed: %v", err)
	}
	if lastGoodTarget != filepath.Clean(oldReleaseDir) {
		t.Fatalf("unexpected last_good target: %s", lastGoodTarget)
	}

	if got := readActiveInitRule(t, store); got != newRuleContent {
		t.Fatalf("unexpected active rule content after activate: got=%q want=%q", got, newRuleContent)
	}

	if loader.adaptCalls != 1 || loader.loadCalls != 1 {
		t.Fatalf("unexpected calls: adapt=%d load=%d", loader.adaptCalls, loader.loadCalls)
	}
}

func TestActivatorActivateVersionRollbackWhenAdaptFailed(t *testing.T) {
	store, oldReleaseDir, _ := prepareActivatorStore(t)
	loader := &mockCaddyLoader{adaptErr: fmt.Errorf("adapt failed")}
	activator := &Activator{Store: store, CaddyLoader: loader}

	err := activator.ActivateVersion("v4.23.1", "example config")
	if err == nil {
		t.Fatalf("expected activate error")
	}

	currentTarget, err := store.LinkTarget(store.CurrentLinkPath())
	if err != nil {
		t.Fatalf("resolve current link failed: %v", err)
	}
	if currentTarget != filepath.Clean(oldReleaseDir) {
		t.Fatalf("expected rollback to old release, got %s", currentTarget)
	}

	if got := readActiveInitRule(t, store); got != oldRuleContent {
		t.Fatalf("expected active rule content rolled back to old version: got=%q want=%q", got, oldRuleContent)
	}

	if loader.adaptCalls != 1 || loader.loadCalls != 1 {
		t.Fatalf("unexpected calls: adapt=%d load=%d", loader.adaptCalls, loader.loadCalls)
	}
}

func TestActivatorActivateVersionRollbackWhenLoadFailed(t *testing.T) {
	store, oldReleaseDir, _ := prepareActivatorStore(t)
	loader := &mockCaddyLoader{loadErr: fmt.Errorf("load failed")}
	activator := &Activator{Store: store, CaddyLoader: loader}

	err := activator.ActivateVersion("v4.23.1", "example config")
	if err == nil {
		t.Fatalf("expected activate error")
	}

	currentTarget, err := store.LinkTarget(store.CurrentLinkPath())
	if err != nil {
		t.Fatalf("resolve current link failed: %v", err)
	}
	if currentTarget != filepath.Clean(oldReleaseDir) {
		t.Fatalf("expected rollback to old release, got %s", currentTarget)
	}

	if got := readActiveInitRule(t, store); got != oldRuleContent {
		t.Fatalf("expected active rule content rolled back to old version: got=%q want=%q", got, oldRuleContent)
	}

	if loader.adaptCalls != 1 || loader.loadCalls != 2 {
		t.Fatalf("unexpected calls: adapt=%d load=%d", loader.adaptCalls, loader.loadCalls)
	}
}

func TestActivatorPreservesActiveWhenBuildLayoutFails(t *testing.T) {
	store, oldReleaseDir, _ := prepareActivatorStore(t)
	loader := &mockCaddyLoader{}
	activator := &Activator{Store: store, CaddyLoader: loader}

	if err := activator.ActivateVersion("v4.23.0", "example config"); err != nil {
		t.Fatalf("initial activate v4.23.0 failed: %v", err)
	}

	brokenReleaseDir := store.ReleaseDir("v4.23.2")
	if err := os.MkdirAll(brokenReleaseDir, 0o755); err != nil {
		t.Fatalf("create broken release dir failed: %v", err)
	}

	if err := activator.ActivateVersion("v4.23.2", "example config"); err == nil {
		t.Fatalf("expected error when release has no rules")
	}

	currentTarget, err := store.LinkTarget(store.CurrentLinkPath())
	if err != nil {
		t.Fatalf("resolve current link failed: %v", err)
	}
	if currentTarget != filepath.Clean(oldReleaseDir) {
		t.Fatalf("unexpected current target after failed build: %s", currentTarget)
	}
	if got := readActiveInitRule(t, store); got != oldRuleContent {
		t.Fatalf("active rule should stay untouched when layout build fails: got=%q want=%q", got, oldRuleContent)
	}
}

func prepareActivatorStore(t *testing.T) (*Store, string, string) {
	t.Helper()
	store := NewStore(filepath.Join(t.TempDir(), "waf"))
	if err := store.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs returned error: %v", err)
	}

	oldReleaseDir := store.ReleaseDir("v4.23.0")
	newReleaseDir := store.ReleaseDir("v4.23.1")
	writeTestReleaseRules(t, oldReleaseDir, "coreruleset-4.23.0", oldRuleContent)
	writeTestReleaseRules(t, newReleaseDir, "coreruleset-4.23.1", newRuleContent)

	if err := store.SetLink(store.CurrentLinkPath(), oldReleaseDir); err != nil {
		t.Fatalf("set initial current link failed: %v", err)
	}

	return store, oldReleaseDir, newReleaseDir
}

func readActiveInitRule(t *testing.T, store *Store) string {
	t.Helper()
	rulePath := filepath.Join(store.BaseDir, "active", "rules", "@owasp_crs", "REQUEST-901-INITIALIZATION.conf")
	data, err := os.ReadFile(rulePath)
	if err != nil {
		t.Fatalf("read active rule failed: %v", err)
	}
	return string(data)
}

// writeTestReleaseRules 在发布目录里写一份最小可用的 CRS 规则树。
//
// 激活流程会先把发布目录重构成布局再加载配置，因此发布目录必须含规则文件，
// 否则激活会在构建布局阶段直接失败。
func writeTestReleaseRules(t *testing.T, releaseDir, rootDirName, initRuleContent string) {
	t.Helper()

	rulesDir := filepath.Join(releaseDir, rootDirName, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatalf("create rules dir failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "REQUEST-901-INITIALIZATION.conf"), []byte(initRuleContent), 0o644); err != nil {
		t.Fatalf("write rule failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "crs-setup.conf.example"), []byte("SecAction \"id:2,pass\"\n"), 0o644); err != nil {
		t.Fatalf("write setup failed: %v", err)
	}
}
