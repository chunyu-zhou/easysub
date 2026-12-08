package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"easysub/internal/config"
	"easysub/internal/store"
)

func TestBuildRenewalBody(t *testing.T) {
	items := []renewChange{{
		name: "Claude", plan: "FREE", category: "🤖 AI 服务",
		payment: "Google Play", account: "billing_account@example.com",
		remark: "账号 owner@example.com", notes: "备用 backup@example.org\n第二行",
		from: "2026-11-22", to: "2026-12-22", money: "0.00 JPY", cycle: cycleText("month", 1),
	}}
	md := buildRenewalBody(items, true)
	for _, want := range []string{
		"*1. Claude*（FREE）", "分类： 🤖 AI 服务", "顺延： `2026-11-22` → `2026-12-22`",
		"金额： *0.00 JPY* · 每月", "付款： Google Play（`billing_account@example.com`）",
		"个性化备注： 账号 `owner@example.com`", "备注： 备用 `backup@example.org`\n第二行",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("Markdown missing %q", want)
		}
	}
	plain := buildRenewalBody(items, false)
	if strings.ContainsAny(plain, "`*") || !strings.Contains(plain, "金额： 0.00 JPY · 每月") {
		t.Errorf("unexpected plain notification: %q", plain)
	}
}

// TestRunAutoRenew 覆盖自动续费顺延的筛选条件与幂等性。
func TestRunAutoRenew(t *testing.T) {
	old := config.C
	t.Cleanup(func() { config.C = old })
	config.C = &config.Config{DataDir: t.TempDir(), SQLitePath: "easysub.db", Location: time.UTC}

	if err := store.Initialize(store.DBConfig{Path: "easysub.db"}); err != nil {
		t.Fatalf("Initialize(): %v", err)
	}
	db := store.DB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	today := store.NewDate(config.Today())

	past := today.AddDays(-40)
	near := today.AddDays(5)

	mk := func(name, billing, cycle string, next store.Date, autoRenew, active bool) store.Subscription {
		s := store.Subscription{
			UserID: 1, Name: name, Amount: 20, Currency: "USD",
			BillingType: billing, Cycle: cycle, CycleCount: 1,
			StartDate: today.AddDays(-200), NextRenewalDate: &next,
		}
		if err := db.Create(&s).Error; err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		// 显式写入布尔值：AutoRenew/IsActive 带 gorm:"default:true"，直接 Create 传 false
		// 会被判为零值而落回默认 true。
		if err := db.Model(&store.Subscription{}).Where("id = ?", s.ID).
			Updates(map[string]any{"auto_renew": autoRenew, "is_active": active}).Error; err != nil {
			t.Fatalf("set flags %s: %v", name, err)
		}
		return s
	}

	expired := mk("expired-auto", "recurring", "month", past, true, true)   // 应顺延
	noAuto := mk("expired-manual", "recurring", "month", past, false, true) // 不动
	inactive := mk("expired-inactive", "recurring", "month", past, true, false)
	future := mk("future-auto", "recurring", "month", near, true, true) // 未到期
	oneTime := mk("one-time", "one_time", "month", past, true, true)    // 买断

	res := RunAutoRenew(context.Background())
	if got := res["renewed"]; got != 1 {
		t.Fatalf("renewed = %v, want 1", got)
	}

	var after store.Subscription
	db.First(&after, expired.ID)
	if after.NextRenewalDate == nil || after.NextRenewalDate.Before(today.Time) {
		t.Fatalf("顺延后仍过期：%v", after.NextRenewalDate)
	}
	if after.LastRenewedAt == nil || after.LastRenewedAt.String() != past.String() {
		t.Fatalf("last_renewed_at = %v, want %s", after.LastRenewedAt, past.String())
	}

	for _, tc := range []struct {
		name string
		id   int
		want string
	}{
		{"auto_renew=false", noAuto.ID, past.String()},
		{"is_active=false", inactive.ID, past.String()},
		{"未到期", future.ID, near.String()},
		{"买断", oneTime.ID, past.String()},
	} {
		var s store.Subscription
		db.First(&s, tc.id)
		if s.NextRenewalDate == nil || s.NextRenewalDate.String() != tc.want {
			t.Errorf("%s: next_renewal_date = %v, want %s", tc.name, s.NextRenewalDate, tc.want)
		}
	}

	// 幂等：再跑一次不应重复推进
	if got := RunAutoRenew(context.Background())["renewed"]; got != 0 {
		t.Fatalf("second run renewed = %v, want 0", got)
	}
}

// TestRunAutoRenewCatchesUp 验证长期停机后能一次推进到未来，而不是只加一个周期。
func TestRunAutoRenewCatchesUp(t *testing.T) {
	old := config.C
	t.Cleanup(func() { config.C = old })
	config.C = &config.Config{DataDir: t.TempDir(), SQLitePath: "easysub.db", Location: time.UTC}

	if err := store.Initialize(store.DBConfig{Path: "easysub.db"}); err != nil {
		t.Fatalf("Initialize(): %v", err)
	}
	db := store.DB()
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	today := store.NewDate(config.Today())

	stale := today.AddDays(-400) // 月付，约 13 个周期前
	s := store.Subscription{
		UserID: 1, Name: "stale", Amount: 10, Currency: "USD",
		BillingType: "recurring", Cycle: "month", CycleCount: 1,
		StartDate: today.AddDays(-800), NextRenewalDate: &stale,
		AutoRenew: true, IsActive: true,
	}
	db.Create(&s)

	if got := RunAutoRenew(context.Background())["renewed"]; got != 1 {
		t.Fatalf("renewed = %v, want 1", got)
	}
	var after store.Subscription
	db.First(&after, s.ID)
	if after.NextRenewalDate == nil || after.NextRenewalDate.Before(today.Time) {
		t.Fatalf("未推进到未来：%v", after.NextRenewalDate)
	}
	// 不应无限推进：与今天的距离应小于一个周期
	if after.NextRenewalDate.Sub(today.Time).Hours() > 31*24 {
		t.Fatalf("推进过头：%v", after.NextRenewalDate)
	}
}
