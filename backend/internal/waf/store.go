package waf

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	CurrentLinkName  = "current"
	LastGoodLinkName = "last_good"
	ActiveLinkName   = "active"
	linkTargetSuffix = ".linktarget"
)

type Store struct {
	BaseDir     string
	PackagesDir string
	ReleasesDir string
	LayoutsDir  string
}

func NewStore(baseDir string) *Store {
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		baseDir = "/config/security"
	}
	baseDir = filepath.Clean(baseDir)
	return &Store{
		BaseDir:     baseDir,
		PackagesDir: filepath.Join(baseDir, "packages"),
		ReleasesDir: filepath.Join(baseDir, "releases"),
		LayoutsDir:  filepath.Join(baseDir, "layouts"),
	}
}

func (store *Store) EnsureDirs() error {
	directories := []string{store.BaseDir, store.PackagesDir, store.ReleasesDir, store.LayoutsDir}
	for _, directory := range directories {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("创建目录失败: %s, %w", directory, err)
		}
	}
	return nil
}

func (store *Store) ReleaseDir(version string) string {
	version = sanitizeVersion(version)
	return filepath.Join(store.ReleasesDir, version)
}

// 返回指定版本隔离布局目录，用于先离线构建布局再原子切换激活指针。
func (store *Store) LayoutDir(version string) string {
	layoutsDir := strings.TrimSpace(store.LayoutsDir)
	if layoutsDir == "" {
		layoutsDir = filepath.Join(store.BaseDir, "layouts")
	}
	return filepath.Join(layoutsDir, sanitizeLayoutName(version))
}

// 返回当前生效布局路径。
func (store *Store) ActiveLinkPath() string {
	return filepath.Join(store.BaseDir, ActiveLinkName)
}

func (store *Store) PackagePath(filename string) string {
	return filepath.Join(store.PackagesDir, filepath.Base(filename))
}

func (store *Store) StagePath(filename string) string {
	baseName := filepath.Base(filename)
	if baseName == "." || baseName == "/" || strings.TrimSpace(baseName) == "" {
		baseName = "package"
	}
	return filepath.Join(store.PackagesDir, fmt.Sprintf(".stage_%s", baseName))
}

func (store *Store) CurrentLinkPath() string {
	return filepath.Join(store.BaseDir, CurrentLinkName)
}

func (store *Store) LastGoodLinkPath() string {
	return filepath.Join(store.BaseDir, LastGoodLinkName)
}

func (store *Store) LinkTarget(linkPath string) (string, error) {
	targetPath, err := os.Readlink(linkPath)
	if err != nil {
		metaPath := filepath.Clean(linkPath) + linkTargetSuffix
		metaBytes, metaErr := os.ReadFile(metaPath)
		if metaErr != nil {
			return "", err
		}
		targetPath = strings.TrimSpace(string(metaBytes))
		if targetPath == "" {
			return "", err
		}
		if filepath.IsAbs(targetPath) {
			return filepath.Clean(targetPath), nil
		}
		return filepath.Clean(filepath.Join(filepath.Dir(linkPath), targetPath)), nil
	}
	if filepath.IsAbs(targetPath) {
		return filepath.Clean(targetPath), nil
	}
	return filepath.Clean(filepath.Join(filepath.Dir(linkPath), targetPath)), nil
}

func (store *Store) SetLink(linkPath, targetPath string) error {
	cleanLinkPath := filepath.Clean(linkPath)
	cleanTargetPath := filepath.Clean(targetPath)
	metaPath := cleanLinkPath + linkTargetSuffix

	if err := os.MkdirAll(filepath.Dir(cleanLinkPath), 0o755); err != nil {
		return fmt.Errorf("准备链接目录失败: %w", err)
	}

	tempLink := cleanLinkPath + ".tmp"
	_ = os.Remove(tempLink)
	if err := os.Symlink(cleanTargetPath, tempLink); err != nil {
		if shouldUseLinkMetadataFallback(err) {
			return writeLinkMetadata(cleanLinkPath, cleanTargetPath)
		}
		return fmt.Errorf("创建临时符号链接失败: %w", err)
	}
	_ = os.Remove(cleanLinkPath)
	if err := os.Rename(tempLink, cleanLinkPath); err != nil {
		_ = os.Remove(tempLink)
		return fmt.Errorf("替换符号链接失败: %w", err)
	}
	_ = os.Remove(metaPath)
	return nil
}

func sanitizeVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		version = "unknown"
	}

	replacer := strings.NewReplacer("/", "_", "\\", "_", "..", "_", " ", "_")
	sanitized := replacer.Replace(version)
	if sanitized == "." {
		return "unknown"
	}
	return sanitized
}

func sanitizeLayoutName(version string) string {
	return sanitizeVersion(version)
}

func shouldUseLinkMetadataFallback(err error) bool {
	if runtime.GOOS != "windows" || err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	lowerErr := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(lowerErr, "privilege") || strings.Contains(lowerErr, "operation not permitted")
}

func writeLinkMetadata(linkPath, targetPath string) error {
	cleanLinkPath := filepath.Clean(linkPath)
	cleanTargetPath := filepath.Clean(targetPath)
	metaPath := cleanLinkPath + linkTargetSuffix
	tempPath := metaPath + ".tmp"

	_ = os.Remove(cleanLinkPath)
	_ = os.Remove(tempPath)
	if err := os.WriteFile(tempPath, []byte(cleanTargetPath), 0o644); err != nil {
		return fmt.Errorf("写入链接元数据失败: %w", err)
	}
	if err := os.Rename(tempPath, metaPath); err != nil {
		_ = os.Remove(tempPath)
		return fmt.Errorf("替换链接元数据失败: %w", err)
	}
	return nil
}
