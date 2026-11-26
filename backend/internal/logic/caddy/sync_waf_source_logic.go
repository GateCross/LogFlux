package caddy

import (
	"context"
	"crypto/x509"
	"fmt"
	wafmodel "logflux/model/waf"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"logflux/internal/svc"
	"logflux/internal/types"
	"logflux/internal/waf"

	"github.com/zeromicro/go-zero/core/logx"
)

const maxWafChecksumTextBytes int64 = 1024 * 1024

var sha256HexPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

type SyncWafSourceLogic struct {
	logx.Logger
	ctx         context.Context
	svcCtx      *svc.ServiceContext
	testRootCAs *x509.CertPool
}

func NewSyncWafSourceLogic(ctx context.Context, svcCtx *svc.ServiceContext) *SyncWafSourceLogic {
	return &SyncWafSourceLogic{
		Logger: logx.WithContext(ctx),
		ctx:    ctx,
		svcCtx: svcCtx,
	}
}

func (l *SyncWafSourceLogic) SyncWafSource(req *types.WafSourceSyncReq) (resp *types.BaseResp, err error) {
	helper := newWafLogicHelper(l.ctx, l.svcCtx, l.Logger)

	if err := helper.ensureStoreDirs(); err != nil {
		return nil, err
	}

	var source wafmodel.WafSource
	if err := helper.svcCtx.DB.WithContext(helper.ctx).First(&source, req.ID).Error; err != nil {
		return nil, fmt.Errorf("源不存在")
	}
	if !source.Enabled {
		return nil, fmt.Errorf("源已禁用")
	}
	if normalizeWafKind(source.Kind) == wafKindCorazaEngine {
		return nil, fmt.Errorf("Coraza 引擎更新源无需手工同步，请直接使用引擎版本检查")
	}
	if source.Mode != wafModeRemote {
		return nil, fmt.Errorf("源模式不是远程模式")
	}
	if strings.TrimSpace(source.URL) == "" {
		return nil, fmt.Errorf("源 URL 为空")
	}

	fetchTimeoutSec := helper.svcCtx.Config.Waf.FetchTimeoutSec
	if fetchTimeoutSec <= 0 {
		fetchTimeoutSec = 180
	}

	downloadURL := strings.TrimSpace(source.URL)
	version := deriveVersionFromURL(downloadURL)
	if normalizeWafKind(source.Kind) == wafKindCRS {
		resolvedURL, resolvedVersion := helper.resolveCRSSyncTarget(&source)
		if strings.TrimSpace(resolvedURL) != "" {
			downloadURL = strings.TrimSpace(resolvedURL)
		}
		if strings.TrimSpace(resolvedVersion) != "" {
			version = strings.TrimSpace(resolvedVersion)
		}
	}

	job := helper.startJob(source.ID, 0, "download", "manual")
	existingRelease, err := findLatestReleaseByKindAndVersion(helper.svcCtx.DB.WithContext(helper.ctx), source.Kind, version)
	if err != nil {
		helper.updateSourceLastCheck(source.ID, version, err.Error())
		helper.finishJob(job, wafJobStatusFailed, err.Error(), 0)
		return nil, err
	}
	if existingRelease != nil && helper.canReuseRelease(existingRelease) {
		helper.updateSourceLastCheck(source.ID, existingRelease.Version, "")
		helper.finishJob(job, wafJobStatusSuccess, "版本已存在，复用已有版本", existingRelease.ID)

		if normalizeWafKind(source.Kind) != wafKindCorazaEngine && (req.ActivateNow || source.AutoActivate) {
			activateLogic := NewActivateWafReleaseLogic(l.ctx, l.svcCtx)
			if _, activateErr := activateLogic.ActivateWafRelease(existingRelease.ID); activateErr != nil {
				return nil, activateErr
			}
		}

		return &types.BaseResp{Code: 200, Msg: "成功"}, nil
	}

	ext := detectPackageExt(downloadURL)
	if ext == "" {
		ext = ".tar.gz"
	}
	tempName := fmt.Sprintf("%s_%d%s", sanitizeToken(source.Name), time.Now().UnixNano(), ext)
	tempPath := helper.store.StagePath(tempName)
	defer func() {
		if strings.TrimSpace(tempPath) != "" {
			_ = os.Remove(tempPath)
		}
	}()

	fetchOptions := waf.FetchOptions{
		AllowedDomains: helper.svcCtx.Config.Waf.AllowedDomains,
		AuthType:       source.AuthType,
		AuthSecret:     source.AuthSecret,
		ProxyURL:       source.ProxyURL,
		TimeoutSec:     fetchTimeoutSec,
		MaxBytes:       helper.svcCtx.Config.Waf.MaxPackageBytes,
		RootCAs:        l.testRootCAs,
	}

	fetchResult, err := waf.FetchPackage(downloadURL, tempPath, fetchOptions)
	if err != nil && strings.TrimSpace(source.ProxyURL) != "" {
		l.Logger.Errorf("代理下载失败，改用直连: source=%s proxy=%s err=%v", source.Name, source.ProxyURL, err)
		directOptions := fetchOptions
		directOptions.ProxyURL = ""
		fetchResult, err = waf.FetchPackage(downloadURL, tempPath, directOptions)
	}
	if err != nil {
		normalizedErr := normalizeWafSyncFetchError(err, strings.TrimSpace(source.ProxyURL) != "")
		l.Logger.Errorf("同步源下载失败: source=%s url=%s timeoutSec=%d err=%v", source.Name, downloadURL, fetchTimeoutSec, err)
		helper.updateSourceLastCheck(source.ID, "", normalizedErr.Error())
		helper.finishJob(job, wafJobStatusFailed, normalizedErr.Error(), 0)
		return nil, normalizedErr
	}

	expectedSHA256, err := l.resolveExpectedSHA256(&source, downloadURL, fetchOptions)
	if err != nil {
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, err.Error(), 0)
		return nil, err
	}

	verifyResult, err := waf.VerifyPackage(fetchResult.SavedPath, waf.VerifyOptions{
		AllowedExt:      []string{".tar.gz", ".zip"},
		MaxPackageBytes: helper.svcCtx.Config.Waf.MaxPackageBytes,
		ExpectedSHA256:  expectedSHA256,
	})
	if err != nil {
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, err.Error(), 0)
		return nil, err
	}

	packageName := fmt.Sprintf("%s_%s%s", sanitizeToken(source.Name), sanitizeToken(version), verifyResult.Ext)
	packagePath := helper.store.PackagePath(packageName)
	if err := os.Rename(fetchResult.SavedPath, packagePath); err != nil {
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, fmt.Sprintf("移动包文件失败: %v", err), 0)
		return nil, fmt.Errorf("移动包文件失败: %w", err)
	}
	tempPath = ""

	releaseDir := helper.store.ReleaseDir(version)
	if err := os.MkdirAll(releaseDir, 0o755); err != nil {
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, fmt.Sprintf("创建版本目录失败: %v", err), 0)
		return nil, fmt.Errorf("创建版本目录失败: %w", err)
	}

	if _, err := waf.ExtractPackage(packagePath, releaseDir, waf.ExtractOptions{
		MaxFiles:      helper.svcCtx.Config.Waf.ExtractMaxFiles,
		MaxTotalBytes: helper.svcCtx.Config.Waf.ExtractMaxTotalBytes,
	}); err != nil {
		_ = os.RemoveAll(releaseDir)
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, err.Error(), 0)
		return nil, err
	}

	release := &wafmodel.WafRelease{
		SourceID:     source.ID,
		Kind:         source.Kind,
		Version:      version,
		ArtifactType: artifactTypeFromExt(verifyResult.Ext),
		Checksum:     verifyResult.SHA256,
		SizeBytes:    verifyResult.SizeBytes,
		StoragePath:  filepath.Clean(releaseDir),
		Status:       wafReleaseStatusVerified,
	}

	if err := helper.svcCtx.DB.WithContext(helper.ctx).Create(release).Error; err != nil {
		helper.updateSourceLastCheck(source.ID, "", err.Error())
		helper.finishJob(job, wafJobStatusFailed, fmt.Sprintf("创建版本失败: %v", err), 0)
		return nil, fmt.Errorf("创建版本失败: %w", err)
	}
	helper.applyReleaseRetention(release.Kind)

	helper.updateSourceLastCheck(source.ID, release.Version, "")
	helper.finishJob(job, wafJobStatusSuccess, "同步成功", release.ID)

	if normalizeWafKind(source.Kind) != wafKindCorazaEngine && (req.ActivateNow || source.AutoActivate) {
		activateLogic := NewActivateWafReleaseLogic(l.ctx, l.svcCtx)
		if _, activateErr := activateLogic.ActivateWafRelease(release.ID); activateErr != nil {
			return nil, activateErr
		}
	}

	return &types.BaseResp{Code: 200, Msg: "成功"}, nil
}

func normalizeWafSyncFetchError(fetchErr error, hasProxy bool) error {
	if fetchErr == nil {
		return nil
	}

	raw := strings.ToLower(strings.TrimSpace(fetchErr.Error()))
	switch {
	case strings.Contains(raw, "context deadline exceeded"), strings.Contains(raw, "client.timeout exceeded"), strings.Contains(raw, "i/o timeout"):
		if hasProxy {
			return fmt.Errorf("下载源超时（代理与直连均失败），请检查代理连通性或稍后重试")
		}
		return fmt.Errorf("下载源超时，请配置可用代理后重试")
	case strings.Contains(raw, "host not allowed"), strings.Contains(raw, "主机不在允许列表中"):
		return fmt.Errorf("下载源域名未加入允许列表，请联系管理员在 Waf.AllowedDomains 中添加该域名")
	default:
		return fetchErr
	}
}

func (l *SyncWafSourceLogic) resolveExpectedSHA256(source *wafmodel.WafSource, downloadURL string, baseOptions waf.FetchOptions) (string, error) {
	if source == nil {
		return "", nil
	}
	checksumURL := strings.TrimSpace(source.ChecksumURL)
	if checksumURL == "" {
		return "", nil
	}

	checksumOptions := baseOptions
	checksumOptions.MaxBytes = maxWafChecksumTextBytes

	checksumText, err := waf.FetchText(checksumURL, checksumOptions)
	if err != nil && strings.TrimSpace(source.ProxyURL) != "" {
		l.Logger.Errorf("代理获取校验文件失败，改用直连: source=%s proxy=%s err=%v", source.Name, source.ProxyURL, err)
		directOptions := checksumOptions
		directOptions.ProxyURL = ""
		checksumText, err = waf.FetchText(checksumURL, directOptions)
	}
	if err != nil {
		return "", normalizeWafSyncFetchError(err, strings.TrimSpace(source.ProxyURL) != "")
	}

	expectedSHA256, err := parseSHA256Checksum(checksumText, targetFileNameFromURL(downloadURL))
	if err != nil {
		return "", fmt.Errorf("解析校验文件失败: %w", err)
	}
	return expectedSHA256, nil
}

func targetFileNameFromURL(rawURL string) string {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	baseName := path.Base(strings.TrimSpace(parsedURL.Path))
	if baseName == "." || baseName == "/" {
		return ""
	}
	return baseName
}

// 解析 SHA256 校验文本，支持 "<sha256>  <filename>" 和纯哈希格式。
func parseSHA256Checksum(content, targetFileName string) (string, error) {
	type checksumEntry struct {
		hash string
		file string
	}

	var entries []checksumEntry
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) == 0 || !sha256HexPattern.MatchString(fields[0]) {
			continue
		}

		fileName := ""
		if len(fields) >= 2 {
			fileName = path.Base(strings.TrimSpace(strings.TrimPrefix(fields[1], "*")))
			if fileName == "." || fileName == "/" {
				fileName = ""
			}
		}
		entries = append(entries, checksumEntry{
			hash: strings.ToLower(fields[0]),
			file: fileName,
		})
	}

	if len(entries) == 0 {
		return "", fmt.Errorf("未找到有效的 64 位 SHA256 哈希")
	}
	if len(entries) == 1 {
		return entries[0].hash, nil
	}

	targetBase := strings.TrimSpace(targetFileName)
	if targetBase != "" {
		for _, entry := range entries {
			if entry.file == targetBase {
				return entry.hash, nil
			}
		}
	}

	return "", fmt.Errorf("校验文件包含多条记录且未匹配目标文件 %s", targetBase)
}
