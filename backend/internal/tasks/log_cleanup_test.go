package tasks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"logflux/internal/notification"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type stubNotificationManager struct {
	events []*notification.Event
}

func (m *stubNotificationManager) Notify(_ context.Context, event *notification.Event) error {
	m.events = append(m.events, event)
	return nil
}

func (m *stubNotificationManager) RegisterProvider(notification.NotificationProvider) error {
	return nil
}
func (m *stubNotificationManager) Start(context.Context) error           { return nil }
func (m *stubNotificationManager) Stop() error                           { return nil }
func (m *stubNotificationManager) ReloadChannels() error                 { return nil }
func (m *stubNotificationManager) ReloadRules() error                    { return nil }
func (m *stubNotificationManager) ReloadTemplates() error                { return nil }
func (m *stubNotificationManager) SendToChannel(context.Context, uint, *notification.Event) error {
	return nil
}

func newCleanupTestDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock, func()) {
	t.Helper()

	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("创建 sqlmock 失败: %v", err)
	}

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqldb}), &gorm.Config{SkipDefaultTransaction: true})
	if err != nil {
		sqldb.Close()
		t.Fatalf("打开 gorm 连接失败: %v", err)
	}
	return gdb, mock, func() { _ = sqldb.Close() }
}

func TestLogCleanupTaskRunOnce_CleansLogsWafEventsAndJobs(t *testing.T) {
	gdb, mock, cleanup := newCleanupTestDB(t)
	defer cleanup()

	mock.ExpectQuery(`SELECT \* FROM "system_configs" WHERE key = \$1`).
		WithArgs("caddy_log_retention", 1).
		WillReturnRows(sqlmock.NewRows([]string{"id", "key", "value"}).
			AddRow(1, "caddy_log_retention", `{"enabled":true,"days":7}`))

	// 站点日志分批删除：第一批 120 条，第二批 0 条结束
	mock.ExpectExec(`DELETE FROM caddy_logs WHERE id IN \(SELECT id FROM caddy_logs WHERE log_time < \$1 LIMIT \$2\)`).
		WithArgs(sqlmock.AnyArg(), logCleanupBatchSize).
		WillReturnResult(sqlmock.NewResult(0, 120))
	mock.ExpectExec(`DELETE FROM caddy_logs WHERE id IN \(SELECT id FROM caddy_logs WHERE log_time < \$1 LIMIT \$2\)`).
		WithArgs(sqlmock.AnyArg(), logCleanupBatchSize).
		WillReturnResult(sqlmock.NewResult(0, 0))

	// WAF 事件分批删除：第一批 2000 条，第二批 35 条，第三批 0 条结束
	mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
		WithArgs(sqlmock.AnyArg(), logCleanupBatchSize).
		WillReturnResult(sqlmock.NewResult(0, 2000))
	mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
		WithArgs(sqlmock.AnyArg(), logCleanupBatchSize).
		WillReturnResult(sqlmock.NewResult(0, 35))
	mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
		WithArgs(sqlmock.AnyArg(), logCleanupBatchSize).
		WillReturnResult(sqlmock.NewResult(0, 0))

	// 通知日志与 WAF 更新任务固定保留 30 天
	mock.ExpectExec(`DELETE FROM "notification_logs" WHERE created_at < \$1`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 4))
	mock.ExpectExec(`DELETE FROM "waf_update_jobs" WHERE created_at < \$1`).
		WithArgs(sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 9))

	nm := &stubNotificationManager{}
	task := NewLogCleanupTask(gdb, nm)
	task.runOnce()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
	if len(nm.events) != 1 {
		t.Fatalf("期望发送 1 条完成通知，实际 %d", len(nm.events))
	}
	ev := nm.events[0]
	if ev.Type != notification.EventArchiveCompleted {
		t.Fatalf("期望通知类型 %s，实际 %s", notification.EventArchiveCompleted, ev.Type)
	}
	for _, want := range []string{"120 条", "2035 条 WAF 事件", "9 条"} {
		if !strings.Contains(ev.Message, want) {
			t.Fatalf("完成通知缺少 %q，实际内容: %s", want, ev.Message)
		}
	}
}

func TestLogCleanupTaskRunOnce_SkipsWhenRetentionDisabled(t *testing.T) {
	gdb, mock, cleanup := newCleanupTestDB(t)
	defer cleanup()

	mock.ExpectQuery(`SELECT \* FROM "system_configs" WHERE key = \$1`).
		WithArgs("caddy_log_retention", 1).
		WillReturnRows(sqlmock.NewRows([]string{"id", "key", "value"}).
			AddRow(1, "caddy_log_retention", `{"enabled":false,"days":7}`))

	nm := &stubNotificationManager{}
	task := NewLogCleanupTask(gdb, nm)
	task.runOnce()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
	if len(nm.events) != 0 {
		t.Fatalf("保留策略关闭时不应发送通知，实际 %d 条", len(nm.events))
	}
}

func TestLogCleanupTaskRunOnce_SkipsWhenConfigLoadFails(t *testing.T) {
	gdb, mock, cleanup := newCleanupTestDB(t)
	defer cleanup()

	mock.ExpectQuery(`SELECT \* FROM "system_configs" WHERE key = \$1`).
		WithArgs("caddy_log_retention", 1).
		WillReturnError(errors.New("db unavailable"))

	nm := &stubNotificationManager{}
	task := NewLogCleanupTask(gdb, nm)
	task.runOnce()

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
	if len(nm.events) != 0 {
		t.Fatalf("读取策略失败时不应发送通知，实际 %d 条", len(nm.events))
	}
}

func TestLogCleanupTaskDeleteExpiredWafEvents_PartialErrorAndBatchCap(t *testing.T) {
	t.Run("partial error returns deleted count", func(t *testing.T) {
		gdb, mock, cleanup := newCleanupTestDB(t)
		defer cleanup()

		cutoff := time.Now().AddDate(0, 0, -7)
		mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
			WithArgs(cutoff, logCleanupBatchSize).
			WillReturnResult(sqlmock.NewResult(0, 50))
		mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
			WithArgs(cutoff, logCleanupBatchSize).
			WillReturnError(errors.New("delete timeout"))

		task := NewLogCleanupTask(gdb, nil)
		deleted, err := task.deleteExpiredWafEvents(cutoff)
		if err == nil {
			t.Fatalf("期望返回错误")
		}
		if deleted != 50 {
			t.Fatalf("期望已删计数 50，实际 %d", deleted)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 期望未满足: %v", err)
		}
	})

	t.Run("stops at max batches", func(t *testing.T) {
		gdb, mock, cleanup := newCleanupTestDB(t)
		defer cleanup()

		cutoff := time.Now().AddDate(0, 0, -7)
		for i := 0; i < logCleanupMaxBatches; i++ {
			mock.ExpectExec(`DELETE FROM waf_events WHERE id IN \(SELECT id FROM waf_events WHERE event_time < \$1 LIMIT \$2\)`).
				WithArgs(cutoff, logCleanupBatchSize).
				WillReturnResult(sqlmock.NewResult(0, 1))
		}

		task := NewLogCleanupTask(gdb, nil)
		deleted, err := task.deleteExpiredWafEvents(cutoff)
		if err != nil {
			t.Fatalf("达到批数上限不应报错，实际: %v", err)
		}
		if deleted != logCleanupMaxBatches {
			t.Fatalf("期望删除 %d 条，实际 %d", logCleanupMaxBatches, deleted)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("SQL 期望未满足: %v", err)
		}
	})
}
