package waf

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type CaddyLoader interface {
	Adapt(config string) error
	Load(config string) error
}

type Activator struct {
	Store       *Store
	CaddyLoader CaddyLoader
	Lock        *sync.Mutex

	// LayoutBuilder 在激活前把发布目录重构成 Caddy 可直接加载的布局。
	//
	// 为空时退化为仅切换符号链接，用于测试或规则已就绪的场景。
	LayoutBuilder func(releaseDir, layoutRoot string) error
}

var defaultActivateLock sync.Mutex

// LayoutRoot 返回激活版本的布局根目录。
//
// 布局必须落在 current 链接外部：current 指向 release 目录，而布局是生成物，
// 若写进 release 目录会污染版本内容并阻碍回滚。
func (activator *Activator) LayoutRoot() string {
	if activator == nil || activator.Store == nil {
		return ""
	}
	return filepath.Join(activator.Store.BaseDir, "active")
}

func (activator *Activator) ActivateVersion(version, caddyConfig string) error {
	if activator == nil || activator.Store == nil {
		return fmt.Errorf("激活器存储为空")
	}
	if activator.CaddyLoader == nil {
		return fmt.Errorf("Caddy 加载器为空")
	}

	lock := activator.Lock
	if lock == nil {
		lock = &defaultActivateLock
	}
	lock.Lock()
	defer lock.Unlock()

	releaseDir := activator.Store.ReleaseDir(version)
	if !dirExists(releaseDir) {
		return fmt.Errorf("发布目录不存在: %s", releaseDir)
	}

	currentLink := activator.Store.CurrentLinkPath()
	lastGoodLink := activator.Store.LastGoodLinkPath()

	// 布局必须先于 Caddy 加载构建完成：Caddyfile 中的 Include 指向布局路径，
	// 若顺序颠倒，Adapt/Load 会因找不到规则文件而失败。
	if err := activator.buildLayout(version, releaseDir); err != nil {
		return err
	}

	previousCurrentTarget, _ := activator.Store.LinkTarget(currentLink)
	if previousCurrentTarget != "" {
		if err := activator.Store.SetLink(lastGoodLink, previousCurrentTarget); err != nil {
			return fmt.Errorf("设置 last_good 链接失败: %w", err)
		}
	}

	if err := activator.Store.SetLink(currentLink, releaseDir); err != nil {
		return fmt.Errorf("设置 current 链接失败: %w", err)
	}

	if err := activator.CaddyLoader.Adapt(caddyConfig); err != nil {
		rollbackErr := rollbackToPrevious(activator, previousCurrentTarget, caddyConfig)
		if rollbackErr != nil {
			return fmt.Errorf("适配失败: %v，回滚失败: %v", err, rollbackErr)
		}
		return fmt.Errorf("适配失败: %w", err)
	}

	if err := activator.CaddyLoader.Load(caddyConfig); err != nil {
		rollbackErr := rollbackToPrevious(activator, previousCurrentTarget, caddyConfig)
		if rollbackErr != nil {
			return fmt.Errorf("加载失败: %v，回滚失败: %v", err, rollbackErr)
		}
		return fmt.Errorf("加载失败: %w", err)
	}

	return nil
}

// 先在版本隔离目录构建规则布局，再将 active 原子切换到新布局，避免原地删除破坏线上规则。
func (activator *Activator) buildLayout(version, releaseDir string) error {
	layoutRoot := activator.LayoutRoot()
	if strings.TrimSpace(layoutRoot) == "" {
		return fmt.Errorf("布局目录为空")
	}

	versionLayoutDir := activator.Store.LayoutDir(version)
	if err := activator.buildLayoutToDir(releaseDir, versionLayoutDir); err != nil {
		return err
	}

	return switchActiveLayout(layoutRoot, versionLayoutDir)
}

func (activator *Activator) buildLayoutToDir(releaseDir, targetDir string) error {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetDir))
	if cleanTarget == "" || cleanTarget == "." {
		return fmt.Errorf("版本布局目录为空")
	}

	// 先清理再重建版本专属目录，保证布局与目标版本严格一致且不干扰其他版本。
	if err := os.RemoveAll(cleanTarget); err != nil {
		return fmt.Errorf("清理版本布局失败: %w", err)
	}
	if err := os.MkdirAll(cleanTarget, 0o755); err != nil {
		return fmt.Errorf("创建版本布局目录失败: %w", err)
	}

	if activator.LayoutBuilder != nil {
		return activator.LayoutBuilder(releaseDir, cleanTarget)
	}

	_, err := BuildCRSLayout(releaseDir, cleanTarget)
	return err
}

// 优先通过临时符号链接加原子重命名切换 active；若运行环境不支持目录符号链接，则备份旧 active 为 active.prev 后重命名目录。
func switchActiveLayout(layoutRoot, targetLayoutDir string) error {
	cleanRoot := filepath.Clean(strings.TrimSpace(layoutRoot))
	cleanTarget := filepath.Clean(strings.TrimSpace(targetLayoutDir))
	if cleanRoot == "" || cleanRoot == "." {
		return fmt.Errorf("布局目录为空")
	}
	if !dirExists(cleanTarget) {
		return fmt.Errorf("版本布局目录不存在: %s", cleanTarget)
	}
	if err := os.MkdirAll(filepath.Dir(cleanRoot), 0o755); err != nil {
		return fmt.Errorf("准备布局父目录失败: %w", err)
	}

	tempLink := cleanRoot + ".tmp"
	prevPath := cleanRoot + ".prev"
	_ = os.RemoveAll(tempLink)

	if err := os.Symlink(cleanTarget, tempLink); err == nil {
		return replaceLayoutWithSymlink(cleanRoot, tempLink, prevPath)
	}

	_ = os.RemoveAll(tempLink)
	return replaceLayoutWithRename(cleanRoot, cleanTarget, prevPath)
}

func replaceLayoutWithSymlink(cleanRoot, tempLink, prevPath string) error {
	info, lstatErr := os.Lstat(cleanRoot)
	if lstatErr != nil {
		if !os.IsNotExist(lstatErr) {
			_ = os.RemoveAll(tempLink)
			return fmt.Errorf("检查现有布局失败: %w", lstatErr)
		}
		if err := os.Rename(tempLink, cleanRoot); err != nil {
			_ = os.RemoveAll(tempLink)
			return fmt.Errorf("切换布局符号链接失败: %w", err)
		}
		_ = os.RemoveAll(prevPath)
		return nil
	}

	// 若当前 active 本身是符号链接，优先直接用 os.Rename 原子覆盖。
	if info.Mode()&os.ModeSymlink != 0 {
		if err := os.Rename(tempLink, cleanRoot); err == nil {
			_ = os.RemoveAll(prevPath)
			return nil
		}
	}

	// 目标是真实目录或当前平台不支持直接覆盖已存在的目录符号链接时，先移至 active.prev 备份再完成替换。
	if err := os.RemoveAll(prevPath); err != nil {
		_ = os.RemoveAll(tempLink)
		return fmt.Errorf("清理旧布局备份失败: %w", err)
	}
	if err := os.Rename(cleanRoot, prevPath); err != nil {
		_ = os.RemoveAll(tempLink)
		return fmt.Errorf("备份旧布局失败: %w", err)
	}
	if err := os.Rename(tempLink, cleanRoot); err != nil {
		_ = os.Rename(prevPath, cleanRoot)
		_ = os.RemoveAll(tempLink)
		return fmt.Errorf("切换布局符号链接失败: %w", err)
	}
	_ = os.RemoveAll(prevPath)
	return nil
}

func replaceLayoutWithRename(cleanRoot, cleanTarget, prevPath string) error {
	if err := os.RemoveAll(prevPath); err != nil {
		return fmt.Errorf("清理旧布局备份失败: %w", err)
	}

	backedUp := false
	if _, lstatErr := os.Lstat(cleanRoot); lstatErr == nil {
		if err := os.Rename(cleanRoot, prevPath); err != nil {
			return fmt.Errorf("备份旧布局失败: %w", err)
		}
		backedUp = true
	} else if !os.IsNotExist(lstatErr) {
		return fmt.Errorf("检查现有布局失败: %w", lstatErr)
	}

	if err := os.Rename(cleanTarget, cleanRoot); err != nil {
		if backedUp {
			_ = os.Rename(prevPath, cleanRoot)
		}
		return fmt.Errorf("重命名切换布局失败: %w", err)
	}
	return nil
}

// 在激活失败时恢复 current 软链与 active 布局，并重载上一版配置。
func rollbackToPrevious(activator *Activator, previousCurrentTarget, caddyConfig string) error {
	if activator == nil || activator.Store == nil {
		return fmt.Errorf("激活器存储为空")
	}
	if activator.CaddyLoader == nil {
		return fmt.Errorf("Caddy 加载器为空")
	}
	if strings.TrimSpace(previousCurrentTarget) == "" {
		return fmt.Errorf("没有可回滚的上一版 current 目标")
	}

	if err := activator.Store.SetLink(activator.Store.CurrentLinkPath(), previousCurrentTarget); err != nil {
		return err
	}

	if err := activator.restorePreviousLayout(previousCurrentTarget); err != nil {
		return fmt.Errorf("恢复上一版布局失败: %w", err)
	}

	if err := activator.CaddyLoader.Load(caddyConfig); err != nil {
		return fmt.Errorf("重载上一版配置失败: %w", err)
	}

	return nil
}

func (activator *Activator) restorePreviousLayout(previousCurrentTarget string) error {
	layoutRoot := activator.LayoutRoot()
	if strings.TrimSpace(layoutRoot) == "" {
		return fmt.Errorf("布局目录为空")
	}

	previousVersion := filepath.Base(filepath.Clean(previousCurrentTarget))
	previousLayoutDir := activator.Store.LayoutDir(previousVersion)
	if !dirExists(previousLayoutDir) {
		// 旧版本隔离布局不存在时，使用 previousCurrentTarget 重新构建并切回 active。
		if buildErr := activator.buildLayoutToDir(previousCurrentTarget, previousLayoutDir); buildErr != nil {
			prevBackupDir := layoutRoot + ".prev"
			if dirExists(prevBackupDir) {
				return switchActiveLayout(layoutRoot, prevBackupDir)
			}
			return buildErr
		}
	}

	return switchActiveLayout(layoutRoot, previousLayoutDir)
}

func dirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	stat, err := os.Stat(filepath.Clean(path))
	if err != nil {
		return false
	}
	return stat.IsDir()
}
