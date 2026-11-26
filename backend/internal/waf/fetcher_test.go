package waf

import (
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateDomainAllowlist(t *testing.T) {
	if err := validateDomainAllowlist("api.github.com", []string{"api.github.com", "github.com"}); err != nil {
		t.Fatalf("expected host allowed, got error: %v", err)
	}

	if err := validateDomainAllowlist("codeload.github.com", []string{"github.com"}); err != nil {
		t.Fatalf("expected subdomain host allowed, got error: %v", err)
	}

	if err := validateDomainAllowlist("malicious.example", []string{"api.github.com"}); err == nil {
		t.Fatalf("expected host blocked")
	}
}

func TestApplyAuth(t *testing.T) {
	reqToken, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	applyAuth(reqToken, "token", "abc123")
	if reqToken.Header.Get("Authorization") != "Bearer abc123" {
		t.Fatalf("unexpected token auth header: %s", reqToken.Header.Get("Authorization"))
	}

	reqBasic, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	applyAuth(reqBasic, "basic", "user:pass")
	username, password, ok := reqBasic.BasicAuth()
	if !ok || username != "user" || password != "pass" {
		t.Fatalf("unexpected basic auth: ok=%v user=%s pass=%s", ok, username, password)
	}
}

func TestFetchPackage_RejectNonHTTPS(t *testing.T) {
	_, err := FetchPackage("http://example.com/test.zip", "/tmp/test.zip", FetchOptions{})
	if err == nil {
		t.Fatalf("expected non-https error")
	}
}

func TestFetchPackage_InvalidProxyURL(t *testing.T) {
	_, err := FetchPackage("https://example.com/test.zip", "/tmp/test.zip", FetchOptions{ProxyURL: "://bad-proxy"})
	if err == nil {
		t.Fatalf("expected invalid proxy url error")
	}
}

func TestFetchPackage_RejectInvalidProxyScheme(t *testing.T) {
	_, err := FetchPackage("https://example.com/test.zip", "/tmp/test.zip", FetchOptions{ProxyURL: "socks5://127.0.0.1:1080"})
	if err == nil {
		t.Fatalf("expected invalid proxy scheme error")
	}
}

func TestFetchPackage_AcceptHTTPProxyURL(t *testing.T) {
	proxyURL := "http://127.0.0.1:8080"
	parsed, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if parsed.Scheme != "http" {
		t.Fatalf("unexpected proxy scheme: %s", parsed.Scheme)
	}
}

func TestFetchPackage_RejectRedirectToNonHTTPS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1/downgrade.tar.gz", http.StatusFound)
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	targetPath := filepath.Join(t.TempDir(), "downgrade.tar.gz")
	_, err := FetchPackage(server.URL, targetPath, FetchOptions{
		AllowedDomains: []string{serverURL.Hostname()},
		RootCAs:        certPoolFromServer(server),
	})
	if err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("expected non-https redirect error, got %v", err)
	}
}

func TestFetchPackage_RejectRedirectToDisallowedDomain(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/crs.tar.gz", http.StatusFound)
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	targetPath := filepath.Join(t.TempDir(), "blocked.tar.gz")
	_, err := FetchPackage(server.URL, targetPath, FetchOptions{
		AllowedDomains: []string{serverURL.Hostname()},
		RootCAs:        certPoolFromServer(server),
	})
	if err == nil || !strings.Contains(err.Error(), "重定向目标域名不被允许") {
		t.Fatalf("expected disallowed redirect domain error, got %v", err)
	}
}

func TestFetchPackage_RedirectLimit(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var hop int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &hop)
		switch {
		case strings.HasPrefix(r.URL.Path, "/ok/"):
			_, _ = fmt.Sscanf(r.URL.Path, "/ok/%d", &hop)
			if hop < maxFetchRedirects {
				http.Redirect(w, r, fmt.Sprintf("/ok/%d", hop+1), http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case strings.HasPrefix(r.URL.Path, "/too-many/"):
			_, _ = fmt.Sscanf(r.URL.Path, "/too-many/%d", &hop)
			if hop <= maxFetchRedirects {
				http.Redirect(w, r, fmt.Sprintf("/too-many/%d", hop+1), http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("unreachable"))
		}
	}))
	defer server.Close()

	serverURL, _ := url.Parse(server.URL)
	options := FetchOptions{
		AllowedDomains: []string{serverURL.Hostname()},
		RootCAs:        certPoolFromServer(server),
	}

	okTarget := filepath.Join(t.TempDir(), "ok.tar.gz")
	res, err := FetchPackage(server.URL+"/ok/0", okTarget, options)
	if err != nil {
		t.Fatalf("expected 10 redirects to succeed, got %v", err)
	}
	if res.SizeBytes != 2 {
		t.Fatalf("unexpected size: %d", res.SizeBytes)
	}
	if data, readErr := os.ReadFile(okTarget); readErr != nil || string(data) != "ok" {
		t.Fatalf("unexpected downloaded content: %q err=%v", string(data), readErr)
	}

	failTarget := filepath.Join(t.TempDir(), "fail.tar.gz")
	if _, err := FetchPackage(server.URL+"/too-many/0", failTarget, options); err == nil || !strings.Contains(err.Error(), "重定向次数超过限制") {
		t.Fatalf("expected redirect limit error on 11th redirect, got %v", err)
	}
}

func TestValidateRedirectRequest_GitHubAllowlist(t *testing.T) {
	githubAllowlist := buildRedirectAllowlist([]string{"github.com"})
	via := []*http.Request{{}}

	for _, allowedDomain := range []string{
		"objects.githubusercontent.com",
		"release-assets.githubusercontent.com",
		"codeload.github.com",
	} {
		req, _ := http.NewRequest(http.MethodGet, "https://"+allowedDomain+"/archive.tar.gz", nil)
		if err := validateRedirectRequest(req, via, githubAllowlist); err != nil {
			t.Fatalf("expected github redirect domain %s allowed, got %v", allowedDomain, err)
		}
	}

	nonGitHubAllowlist := buildRedirectAllowlist([]string{"example.com"})
	req, _ := http.NewRequest(http.MethodGet, "https://objects.githubusercontent.com/archive.tar.gz", nil)
	if err := validateRedirectRequest(req, via, nonGitHubAllowlist); err == nil {
		t.Fatalf("expected objects.githubusercontent.com blocked when github.com not in allowlist")
	}
}

func certPoolFromServer(server *httptest.Server) *x509.CertPool {
	pool := x509.NewCertPool()
	if server != nil && server.Certificate() != nil {
		pool.AddCert(server.Certificate())
	}
	return pool
}
