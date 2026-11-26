package waf

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultFetchTimeoutSec = 60
	maxFetchRedirects      = 10
	defaultMaxTextBytes    = 1024 * 1024
)

var githubRedirectAllowDomains = []string{
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
	"codeload.github.com",
}

type FetchOptions struct {
	AllowedDomains []string
	AuthType       string
	AuthSecret     string
	ProxyURL       string
	TimeoutSec     int
	MaxBytes       int64
	RootCAs        *x509.CertPool
}

type FetchResult struct {
	SavedPath  string
	SizeBytes  int64
	StatusCode int
}

func FetchPackage(downloadURL, targetPath string, options FetchOptions) (*FetchResult, error) {
	if strings.TrimSpace(targetPath) == "" {
		return nil, fmt.Errorf("目标路径不能为空")
	}

	response, err := executeSafeFetch(downloadURL, options)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return nil, fmt.Errorf("准备目标目录失败: %w", err)
	}

	tempFilePath := targetPath + ".part"
	tempFile, err := os.Create(tempFilePath)
	if err != nil {
		return nil, fmt.Errorf("创建临时文件失败: %w", err)
	}

	source := io.Reader(response.Body)
	if options.MaxBytes > 0 {
		source = &io.LimitedReader{R: response.Body, N: options.MaxBytes + 1}
	}
	writtenBytes, copyErr := io.Copy(tempFile, source)
	closeErr := tempFile.Close()
	if copyErr != nil {
		_ = os.Remove(tempFilePath)
		return nil, fmt.Errorf("写入临时文件失败: %w", copyErr)
	}
	if options.MaxBytes > 0 && writtenBytes > options.MaxBytes {
		_ = os.Remove(tempFilePath)
		return nil, fmt.Errorf("包文件过大: %d > %d", writtenBytes, options.MaxBytes)
	}
	if closeErr != nil {
		_ = os.Remove(tempFilePath)
		return nil, fmt.Errorf("关闭临时文件失败: %w", closeErr)
	}

	if err := os.Rename(tempFilePath, targetPath); err != nil {
		_ = os.Remove(tempFilePath)
		return nil, fmt.Errorf("移动临时文件失败: %w", err)
	}

	return &FetchResult{
		SavedPath:  targetPath,
		SizeBytes:  writtenBytes,
		StatusCode: response.StatusCode,
	}, nil
}

// 使用与安装包下载一致的安全传输、域名白名单和重定向策略读取远程文本内容。
func FetchText(downloadURL string, options FetchOptions) (string, error) {
	response, err := executeSafeFetch(downloadURL, options)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()

	maxBytes := options.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxTextBytes
	}

	bodyBytes, err := io.ReadAll(&io.LimitedReader{R: response.Body, N: maxBytes + 1})
	if err != nil {
		return "", fmt.Errorf("读取响应内容失败: %w", err)
	}
	if int64(len(bodyBytes)) > maxBytes {
		return "", fmt.Errorf("响应内容过大: %d > %d", len(bodyBytes), maxBytes)
	}

	return string(bodyBytes), nil
}

func executeSafeFetch(downloadURL string, options FetchOptions) (*http.Response, error) {
	if strings.TrimSpace(downloadURL) == "" {
		return nil, fmt.Errorf("下载地址不能为空")
	}

	parsedURL, err := url.Parse(downloadURL)
	if err != nil {
		return nil, fmt.Errorf("URL 无效: %w", err)
	}
	if parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("仅允许 HTTPS 协议")
	}
	if err := validateDomainAllowlist(parsedURL.Hostname(), options.AllowedDomains); err != nil {
		return nil, err
	}

	httpClient, err := buildSafeHTTPClient(options)
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %w", err)
	}
	applyAuth(request, options.AuthType, options.AuthSecret)

	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("获取资源失败: %w", err)
	}

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_ = response.Body.Close()
		return nil, fmt.Errorf("响应状态码异常: %d", response.StatusCode)
	}

	return response, nil
}

func buildSafeHTTPClient(options FetchOptions) (*http.Client, error) {
	timeout := time.Duration(options.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = DefaultFetchTimeoutSec * time.Second
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    options.RootCAs,
		},
	}

	proxyURL := strings.TrimSpace(options.ProxyURL)
	if proxyURL != "" {
		parsedProxyURL, proxyErr := url.Parse(proxyURL)
		if proxyErr != nil {
			return nil, fmt.Errorf("代理 URL 无效: %w", proxyErr)
		}
		if parsedProxyURL.Scheme != "http" && parsedProxyURL.Scheme != "https" {
			return nil, fmt.Errorf("代理 URL 协议必须是 HTTP 或 HTTPS")
		}
		transport.Proxy = http.ProxyURL(parsedProxyURL)
	}

	redirectAllowlist := buildRedirectAllowlist(options.AllowedDomains)
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return validateRedirectRequest(req, via, redirectAllowlist)
		},
	}, nil
}

// 构造重定向校验白名单；允许 github.com 时额外放行 GitHub 官方发布附件和归档域名。
func buildRedirectAllowlist(allowlist []string) []string {
	if len(allowlist) == 0 {
		return nil
	}

	hasGitHub := false
	expanded := make([]string, 0, len(allowlist)+len(githubRedirectAllowDomains))
	for _, domain := range allowlist {
		trimmed := strings.TrimSpace(domain)
		if trimmed == "" {
			continue
		}
		expanded = append(expanded, trimmed)
		if strings.EqualFold(trimmed, "github.com") {
			hasGitHub = true
		}
	}

	if hasGitHub {
		expanded = append(expanded, githubRedirectAllowDomains...)
	}
	return expanded
}

// 校验单次 HTTP 重定向的跳数上限、HTTPS 协议与目标域名白名单。
func validateRedirectRequest(req *http.Request, via []*http.Request, allowlist []string) error {
	if len(via) > maxFetchRedirects {
		return fmt.Errorf("重定向次数超过限制（最多 %d 次）", maxFetchRedirects)
	}
	if req == nil || req.URL == nil {
		return fmt.Errorf("重定向目标 URL 无效")
	}
	if !strings.EqualFold(strings.TrimSpace(req.URL.Scheme), "https") {
		return fmt.Errorf("重定向仅允许 HTTPS 协议")
	}
	if err := validateDomainAllowlist(req.URL.Hostname(), allowlist); err != nil {
		return fmt.Errorf("重定向目标域名不被允许: %w", err)
	}
	return nil
}

func validateDomainAllowlist(host string, allowlist []string) error {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return fmt.Errorf("主机名为空")
	}

	if len(allowlist) == 0 {
		return nil
	}

	for _, allowedDomain := range allowlist {
		normalizedAllowed := strings.ToLower(strings.TrimSpace(allowedDomain))
		if normalizedAllowed == "" {
			continue
		}
		if host == normalizedAllowed {
			return nil
		}
		if strings.HasSuffix(host, "."+normalizedAllowed) {
			return nil
		}
	}

	return fmt.Errorf("主机不在允许列表中: %s", host)
}

func applyAuth(request *http.Request, authType, authSecret string) {
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "token":
		secret := strings.TrimSpace(authSecret)
		if secret != "" {
			request.Header.Set("Authorization", "Bearer "+secret)
		}
	case "basic":
		parts := strings.SplitN(authSecret, ":", 2)
		if len(parts) == 2 {
			request.SetBasicAuth(parts[0], parts[1])
		}
	}
}
