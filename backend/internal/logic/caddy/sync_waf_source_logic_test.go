package caddy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"logflux/internal/config"
	"logflux/internal/svc"
	"logflux/internal/types"
)

func TestSyncWafSourceGuardFailures(t *testing.T) {
	cases := []struct {
		name       string
		sourceKind string
		sourceMode string
		enabled    bool
		url        string
		wantErr    string
	}{
		{
			name:       "disabled source",
			sourceKind: "crs",
			sourceMode: "remote",
			enabled:    false,
			url:        "https://example.com/crs.tar.gz",
			wantErr:    "源已禁用",
		},
		{
			name:       "coraza engine source",
			sourceKind: "coraza_engine",
			sourceMode: "remote",
			enabled:    true,
			url:        "https://example.com/coraza.tar.gz",
			wantErr:    "Coraza 引擎更新源无需手工同步",
		},
		{
			name:       "non-remote source mode",
			sourceKind: "crs",
			sourceMode: "manual",
			enabled:    true,
			url:        "https://example.com/crs.tar.gz",
			wantErr:    "源模式不是远程模式",
		},
		{
			name:       "empty source url",
			sourceKind: "crs",
			sourceMode: "remote",
			enabled:    true,
			url:        "   ",
			wantErr:    "源 URL 为空",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, cleanup := newSyncSourceMockDB(t)
			defer cleanup()

			now := time.Now()
			mock.ExpectQuery(`SELECT .* FROM "waf_sources"`).WillReturnRows(
				sqlmock.NewRows([]string{
					"id", "created_at", "updated_at",
					"name", "kind", "mode",
					"url", "checksum_url", "proxy_url",
					"auth_type", "auth_secret",
					"schedule",
					"enabled", "auto_check", "auto_download", "auto_activate",
					"last_checked_at", "last_release", "last_error",
					"meta",
				}).AddRow(
					uint(1), now, now,
					"default-source", tc.sourceKind, tc.sourceMode,
					tc.url, "", "",
					"none", "",
					"",
					tc.enabled, true, true, false,
					nil, "", "",
					[]byte(`{}`),
				),
			)

			logic := NewSyncWafSourceLogic(context.Background(), &svc.ServiceContext{
				DB: db,
				Config: config.Config{
					Waf: config.WafConf{
						WorkDir: t.TempDir(),
					},
				},
			})

			_, err := logic.SyncWafSource(&types.WafSourceSyncReq{ID: 1})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sql expectations not met: %v", err)
			}
		})
	}
}

func TestNormalizeWafSyncFetchError(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		hasProxy bool
		want     string
	}{
		{
			name:     "timeout without proxy",
			err:      fmt.Errorf("context deadline exceeded"),
			hasProxy: false,
			want:     "下载源超时，请配置可用代理后重试",
		},
		{
			name:     "timeout with proxy",
			err:      fmt.Errorf("i/o timeout"),
			hasProxy: true,
			want:     "下载源超时（代理与直连均失败），请检查代理连通性或稍后重试",
		},
		{
			name:     "host not allowed",
			err:      fmt.Errorf("host not allowed: github.com"),
			hasProxy: false,
			want:     "下载源域名未加入允许列表，请联系管理员在 Waf.AllowedDomains 中添加该域名",
		},
		{
			name:     "passthrough unknown error",
			err:      fmt.Errorf("响应状态码异常: 503"),
			hasProxy: false,
			want:     "响应状态码异常: 503",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeWafSyncFetchError(tc.err, tc.hasProxy)
			if got == nil {
				t.Fatalf("expected non-nil error")
			}
			if got.Error() != tc.want {
				t.Fatalf("unexpected error, want=%q got=%q", tc.want, got.Error())
			}
		})
	}
}

func newSyncSourceMockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock, func()) {
	t.Helper()

	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("failed to open sqlmock: %v", err)
	}

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqldb}), &gorm.Config{SkipDefaultTransaction: true})
	if err != nil {
		_ = sqldb.Close()
		t.Fatalf("failed to open gorm: %v", err)
	}

	cleanup := func() {
		_ = sqldb.Close()
	}
	return gdb, mock, cleanup
}

func TestParseSHA256Checksum(t *testing.T) {
	validHash := strings.Repeat("A1b2c3d4", 8)
	otherHash := strings.Repeat("f0e1d2c3", 8)

	cases := []struct {
		name       string
		content    string
		targetFile string
		want       string
		wantErr    bool
	}{
		{
			name:    "plain hash",
			content: "  " + validHash + "\n",
			want:    strings.ToLower(validHash),
		},
		{
			name:       "gnu sha256sum format",
			content:    fmt.Sprintf("%s  coreruleset-4.23.0.tar.gz\n", validHash),
			targetFile: "coreruleset-4.23.0.tar.gz",
			want:       strings.ToLower(validHash),
		},
		{
			name:       "binary asterisk format",
			content:    fmt.Sprintf("%s *coreruleset-4.23.0.tar.gz\n", validHash),
			targetFile: "other.tar.gz",
			want:       strings.ToLower(validHash),
		},
		{
			name:       "multiline selects matching filename",
			content:    fmt.Sprintf("# checksums\n%s  coreruleset-4.23.0.zip\n%s  coreruleset-4.23.0.tar.gz\n", otherHash, validHash),
			targetFile: "coreruleset-4.23.0.tar.gz",
			want:       strings.ToLower(validHash),
		},
		{
			name:    "invalid content",
			content: "not-a-sha256",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSHA256Checksum(tc.content, tc.targetFile)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("unexpected hash: got=%q want=%q", got, tc.want)
			}
		})
	}
}

func TestSyncWafSourceChecksumVerification(t *testing.T) {
	packageBytes := buildSyncTestTarGz(t, map[string]string{
		"coreruleset-4.23.0/rules/REQUEST-901-INITIALIZATION.conf": "SecAction \"id:1,pass\"\n",
	})
	sum := sha256.Sum256(packageBytes)
	validHash := hex.EncodeToString(sum[:])
	wrongHash := strings.Repeat("0", 64)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/crs-v4.23.0.tar.gz":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(packageBytes)
		case "/valid.sha256":
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "%s  crs-v4.23.0.tar.gz\n", validHash)
		case "/mismatch.sha256":
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "%s  crs-v4.23.0.tar.gz\n", wrongHash)
		case "/redirect-http.sha256":
			http.Redirect(w, r, "http://127.0.0.1/downgrade.sha256", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url failed: %v", err)
	}
	certPool := x509.NewCertPool()
	certPool.AddCert(server.Certificate())

	t.Run("checksum matched succeeds", func(t *testing.T) {
		db, mock, cleanup := newSyncSourceMockDB(t)
		defer cleanup()

		now := time.Now()
		mock.ExpectQuery(`SELECT .* FROM "waf_sources"`).WillReturnRows(
			newMockWafSourceRow(now, server.URL+"/crs-v4.23.0.tar.gz", server.URL+"/valid.sha256"),
		)
		mock.ExpectQuery(`INSERT INTO "waf_update_jobs"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(10))
		mock.ExpectQuery(`SELECT .* FROM "waf_releases"`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`INSERT INTO "waf_releases"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(20))
		mock.ExpectQuery(`SELECT .* FROM "waf_releases"`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectExec(`UPDATE "waf_sources"`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(`UPDATE "waf_update_jobs"`).WillReturnResult(sqlmock.NewResult(1, 1))

		workDir := t.TempDir()
		logic := NewSyncWafSourceLogic(context.Background(), &svc.ServiceContext{
			DB: db,
			Config: config.Config{
				Waf: config.WafConf{
					WorkDir:        workDir,
					AllowedDomains: []string{serverURL.Hostname()},
				},
			},
		})
		logic.testRootCAs = certPool

		resp, syncErr := logic.SyncWafSource(&types.WafSourceSyncReq{ID: 1})
		if syncErr != nil {
			t.Fatalf("SyncWafSource returned error: %v", syncErr)
		}
		if resp == nil || resp.Code != 200 {
			t.Fatalf("unexpected response: %+v", resp)
		}

		extractedRule := filepath.Join(workDir, "releases", "v4.23.0", "coreruleset-4.23.0", "rules", "REQUEST-901-INITIALIZATION.conf")
		if _, statErr := os.Stat(extractedRule); statErr != nil {
			t.Fatalf("expected extracted rule file at %s: %v", extractedRule, statErr)
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sql expectations not met: %v", err)
		}
	})

	t.Run("checksum mismatch fails", func(t *testing.T) {
		db, mock, cleanup := newSyncSourceMockDB(t)
		defer cleanup()

		now := time.Now()
		mock.ExpectQuery(`SELECT .* FROM "waf_sources"`).WillReturnRows(
			newMockWafSourceRow(now, server.URL+"/crs-v4.23.0.tar.gz", server.URL+"/mismatch.sha256"),
		)
		mock.ExpectQuery(`INSERT INTO "waf_update_jobs"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(11))
		mock.ExpectQuery(`SELECT .* FROM "waf_releases"`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectExec(`UPDATE "waf_sources"`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(`UPDATE "waf_update_jobs"`).WillReturnResult(sqlmock.NewResult(1, 1))

		logic := NewSyncWafSourceLogic(context.Background(), &svc.ServiceContext{
			DB: db,
			Config: config.Config{
				Waf: config.WafConf{
					WorkDir:        t.TempDir(),
					AllowedDomains: []string{serverURL.Hostname()},
				},
			},
		})
		logic.testRootCAs = certPool

		_, syncErr := logic.SyncWafSource(&types.WafSourceSyncReq{ID: 1})
		if syncErr == nil || !strings.Contains(syncErr.Error(), "SHA256 不匹配") {
			t.Fatalf("expected SHA256 mismatch error, got %v", syncErr)
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sql expectations not met: %v", err)
		}
	})

	t.Run("checksum redirect to non-https blocked", func(t *testing.T) {
		db, mock, cleanup := newSyncSourceMockDB(t)
		defer cleanup()

		now := time.Now()
		mock.ExpectQuery(`SELECT .* FROM "waf_sources"`).WillReturnRows(
			newMockWafSourceRow(now, server.URL+"/crs-v4.23.0.tar.gz", server.URL+"/redirect-http.sha256"),
		)
		mock.ExpectQuery(`INSERT INTO "waf_update_jobs"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(12))
		mock.ExpectQuery(`SELECT .* FROM "waf_releases"`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectExec(`UPDATE "waf_sources"`).WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectExec(`UPDATE "waf_update_jobs"`).WillReturnResult(sqlmock.NewResult(1, 1))

		logic := NewSyncWafSourceLogic(context.Background(), &svc.ServiceContext{
			DB: db,
			Config: config.Config{
				Waf: config.WafConf{
					WorkDir:        t.TempDir(),
					AllowedDomains: []string{serverURL.Hostname()},
				},
			},
		})
		logic.testRootCAs = certPool

		_, syncErr := logic.SyncWafSource(&types.WafSourceSyncReq{ID: 1})
		if syncErr == nil || !strings.Contains(syncErr.Error(), "HTTPS") {
			t.Fatalf("expected redirect HTTPS error, got %v", syncErr)
		}

		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sql expectations not met: %v", err)
		}
	})
}

func newMockWafSourceRow(now time.Time, downloadURL, checksumURL string) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "created_at", "updated_at",
		"name", "kind", "mode",
		"url", "checksum_url", "proxy_url",
		"auth_type", "auth_secret",
		"schedule",
		"enabled", "auto_check", "auto_download", "auto_activate",
		"last_checked_at", "last_release", "last_error",
		"meta",
	}).AddRow(
		uint(1), now, now,
		"default-source", "crs", "remote",
		downloadURL, checksumURL, "",
		"none", "",
		"",
		true, true, true, false,
		nil, "", "",
		[]byte(`{}`),
	)
}

func buildSyncTestTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, content := range files {
		payload := []byte(content)
		header := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(payload)),
		}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatalf("write tar header failed: %v", err)
		}
		if _, err := tarWriter.Write(payload); err != nil {
			t.Fatalf("write tar payload failed: %v", err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatalf("close tar writer failed: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("close gzip writer failed: %v", err)
	}
	return buffer.Bytes()
}
