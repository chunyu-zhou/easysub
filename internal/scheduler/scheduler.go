// Package scheduler 定时任务：到期提醒、试用 / 取消 / 卡到期提醒、每周汇总、汇率刷新与自动备份。
package scheduler

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/robfig/cron/v3"
	"gorm.io/gorm"

	"easysub/internal/backup"
	"easysub/internal/billing"
	"easysub/internal/config"
	"easysub/internal/exchange"
	"easysub/internal/notify"
	"easysub/internal/store"
)

var (
	once sync.Once
	cr   *cron.Cron
	// scanMu 防止定时任务与手动触发的扫描并发执行，导致重复发送
	scanMu sync.Mutex
)

// Start 启动定时任务（幂等）。
func Start() {
	once.Do(func() {
		hour, minute := 9, 0
		if h, m, ok := strings.Cut(config.C.ReminderScanTime, ":"); ok {
			if hv, err := strconv.Atoi(h); err == nil {
				hour = hv
			}
			if mv, err := strconv.Atoi(m); err == nil {
				minute = mv
			}
		}
		cr = cron.New(cron.WithLocation(config.C.Location))
		add := func(spec, name string, fn func()) {
			if _, err := cr.AddFunc(spec, func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[scheduler] %s panic: %v", name, r)
					}
				}()
				fn()
			}); err != nil {
				log.Printf("[scheduler] 注册 %s 失败：%v", name, err)
			}
		}
		add(fmt.Sprintf("%d %d * * *", minute, hour), "reminder", func() { RunReminderScan(context.Background()) })
		add(fmt.Sprintf("%d %d * * *", minute, hour), "date-reminder", func() { RunDateReminders(context.Background()) })
		// 自动续费顺延每 5 分钟扫一次：开启自动续费后最迟 5 分钟即生效，
		// 而不是等到次日。推进后的日期已 >= 今天，重复扫描是幂等的。
		add("*/5 * * * *", "auto-renew", func() { RunAutoRenew(context.Background()) })
		add("0 8 * * *", "digest", func() { RunWeeklyDigest(context.Background()) })
		add("0 4 * * *", "rates", func() {
			if db := store.DB(); db != nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if _, err := exchange.Refresh(ctx, db); err != nil {
					log.Printf("[scheduler] 汇率刷新失败：%v", err)
				}
			}
		})
		add("30 3 * * *", "local-backup", func() {
			if db := store.DB(); db != nil {
				if _, err := backup.RunLocalBackup(db); err != nil {
					log.Printf("[scheduler] 本地自动备份失败：%v", err)
				}
			}
		})
		add("45 3 * * *", "webdav-backup", func() {
			if db := store.DB(); db != nil {
				ok, failed := backup.RunAutoWebDAV(db)
				if ok+failed > 0 {
					log.Printf("[scheduler] WebDAV 自动备份：成功 %d，失败 %d", ok, failed)
				}
			}
		})
		cr.Start()
		log.Printf("[scheduler] 定时任务已启动（提醒扫描 %02d:%02d，时区 %s）", hour, minute, config.C.TZ)
		// 启动补偿：不等第一个 5 分钟窗口，起来后立刻补跑一次。
		go func() {
			time.Sleep(30 * time.Second)
			if r := RunAutoRenew(context.Background()); r["renewed"] != 0 {
				log.Printf("[scheduler] 启动补偿：自动续费顺延 %v 项", r["renewed"])
			}
		}()
	})
}

// Stop 停止定时任务。
func Stop() {
	if cr != nil {
		<-cr.Stop().Done()
	}
}

func parseDays(raw string) []int {
	var out []int
	for _, p := range strings.Split(raw, ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func alreadySent(db *gorm.DB, subID, daysBefore int, today store.Date) bool {
	var n int64
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, config.C.Location)
	db.Model(&store.NotificationLog{}).
		Where("subscription_id = ? AND days_before = ? AND status = ? AND sent_at >= ? AND sent_at < ?",
			subID, daysBefore, "sent", start, start.Add(24*time.Hour)).Count(&n)
	return n > 0
}

func channelLabel(ok []string) string {
	switch len(ok) {
	case 0:
		return "none"
	case 1:
		return ok[0]
	}
	return fmt.Sprintf("multi:%d", len(ok))
}

func splitResults(rs []notify.Result) (ok, errs []string) {
	for _, r := range rs {
		if r.OK {
			ok = append(ok, r.Channel)
		} else {
			errs = append(errs, r.Channel+": "+r.Error)
		}
	}
	return
}

type userCache struct {
	db    *gorm.DB
	users map[int]*store.User
	cfgs  map[int]notify.Config
}

func newUserCache(db *gorm.DB) *userCache {
	return &userCache{db: db, users: map[int]*store.User{}, cfgs: map[int]notify.Config{}}
}

// get 返回启用了任一通知渠道的用户；否则返回 nil。
func (c *userCache) get(id int) *store.User {
	if u, ok := c.users[id]; ok {
		return u
	}
	var u store.User
	if err := c.db.First(&u, id).Error; err != nil {
		c.users[id] = nil
		return nil
	}
	cfg := notify.LoadConfig(&u)
	if !notify.AnyEnabled(cfg) {
		c.users[id] = nil
		return nil
	}
	c.users[id] = &u
	c.cfgs[id] = cfg
	return &u
}

// RunReminderScan 扫描即将续费的订阅并推送提醒。
func RunReminderScan(ctx context.Context) map[string]any {
	db := store.DB()
	if db == nil {
		return map[string]any{"sent": 0, "failed": 0, "skipped": "数据库未配置"}
	}
	scanMu.Lock()
	defer scanMu.Unlock()
	today := store.NewDate(config.Now())
	var subs []store.Subscription
	db.Where("is_active = ? AND billing_type = ? AND next_renewal_date IS NOT NULL", true, "recurring").Find(&subs)
	users := newUserCache(db)
	sent, failed := 0, 0
	for _, sub := range subs {
		u := users.get(sub.UserID)
		if u == nil {
			continue
		}
		daysLeft := sub.NextRenewalDate.DaysUntil(today)
		// 免打扰时段：非紧急（>=2 天）提醒暂缓，次日再评估
		if daysLeft >= 2 && notify.InQuietHours(u) {
			continue
		}
		for _, n := range parseDays(sub.RemindDaysBefore) {
			if daysLeft != n || alreadySent(db, sub.ID, n, today) {
				continue
			}
			textMD := BuildReminderText(db, &sub, u, daysLeft)
			results := notify.Dispatch(ctx, u, "续费提醒："+sub.Name, notify.StripMD(textMD), textMD, "reminder")
			ok, errs := splitResults(results)
			msg := textMD
			status := "sent"
			if len(ok) == 0 {
				status = "failed"
				msg = strings.Join(errs, "; ")
				if msg == "" {
					msg = "无可用渠道"
				}
			}
			db.Create(&store.NotificationLog{SubscriptionID: sub.ID, UserID: u.ID, DaysBefore: n,
				Channel: channelLabel(ok), Status: status, Message: &msg, SentAt: time.Now()})
			if len(ok) > 0 {
				sent++
				store.Log("notify.reminder", fmt.Sprintf("已提醒「%s」（提前 %d 天，渠道：%s）", sub.Name, n, strings.Join(ok, ", ")), u, "info")
			}
			if len(errs) > 0 {
				failed++
				level := "warn"
				if len(ok) == 0 {
					level = "error"
				}
				store.Log("notify.reminder", fmt.Sprintf("提醒「%s」部分渠道失败：%s", sub.Name, strings.Join(errs, "; ")), u, level)
			}
		}
	}
	return map[string]any{"sent": sent, "failed": failed}
}

// renewChange 是一次自动顺延产生的变更，用于拼装通知正文。
type renewChange struct {
	name, plan, category          string
	payment, account, paymentNote string
	remark, notes                 string
	from, to, money, cycle        string
}

// cycleText 把 cycle/count 转成「每月」「每 3 个月」这类描述。
func cycleText(cycle string, count int) string {
	unit := cycleCN[cycle]
	if unit == "" {
		unit = cycle
	}
	if count > 1 {
		return fmt.Sprintf("每 %d %s", count, unit)
	}
	if cycle == "month" {
		return "每月"
	}
	return "每" + unit
}

var renewalEmail = regexp.MustCompile("[A-Za-z0-9.!#$%&'*+/=?^_{|}~-]+@[A-Za-z0-9-]+(?:\\.[A-Za-z0-9-]+)+")

// renewalMarkdown 仅将邮箱标记为行内代码，其余文字按现有 Markdown 模式转义。
func renewalMarkdown(text string) string {
	var b strings.Builder
	start := 0
	for _, match := range renewalEmail.FindAllStringIndex(text, -1) {
		b.WriteString(escapeMD(text[start:match[0]]))
		b.WriteString("`" + text[match[0]:match[1]] + "`")
		start = match[1]
	}
	b.WriteString(escapeMD(text[start:]))
	return b.String()
}

func buildRenewalBody(items []renewChange, md bool) string {
	var b strings.Builder
	format := func(s string) string { return s }
	heading, tail := "自动续费", "如实际未扣款成功，请手动修正下次续费日。"
	if md {
		format = renewalMarkdown
		heading, tail = "*"+heading+"*", "_"+tail+"_"
	}
	fmt.Fprintf(&b, "🔁 %s · %d 项已顺延\n", heading, len(items))
	for i, it := range items {
		name := fmt.Sprintf("%d. %s", i+1, it.name)
		from, to, money := it.from, it.to, it.money
		if md {
			// legacy Markdown 不支持嵌套，标题中含邮箱时保留邮箱的可复制格式。
			if renewalEmail.MatchString(name) {
				name = format(name)
			} else {
				name = "*" + escapeMD(name) + "*"
			}
			from, to = "`"+from+"`", "`"+to+"`"
			money = "*" + escapeMD(money) + "*"
		}
		if it.plan != "" {
			name += "（" + format(it.plan) + "）"
		}
		fmt.Fprintf(&b, "\n%s\n", name)
		if it.category != "" {
			fmt.Fprintf(&b, "🗂️ 分类： %s\n", format(it.category))
		}
		fmt.Fprintf(&b, "📅 顺延： %s → %s\n💰 金额： %s · %s\n", from, to, money, format(it.cycle))
		if it.payment != "" {
			payment := format(it.payment)
			if it.account != "" {
				payment += "（" + format(it.account) + "）"
			}
			if it.paymentNote != "" {
				payment += " · " + format(it.paymentNote)
			}
			fmt.Fprintf(&b, "💳 付款： %s\n", payment)
		}
		if it.remark != "" {
			fmt.Fprintf(&b, "🏷️ 个性化备注： %s\n", format(it.remark))
		}
		if it.notes != "" {
			fmt.Fprintf(&b, "📝 备注： %s\n", format(it.notes))
		}
	}
	b.WriteString("\n" + tail)
	return b.String()
}

func renewalField(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

var renewalCardNumber = regexp.MustCompile(`^[0-9]{12,19}$`)

func renewalDetails(db *gorm.DB, sub *store.Subscription, from, to store.Date) renewChange {
	it := renewChange{
		name: sub.Name, plan: renewalField(sub.Plan), remark: renewalField(sub.Remark),
		from: from.String(), to: to.String(), cycle: cycleText(sub.Cycle, sub.CycleCount),
		money: fmt.Sprintf("%.2f %s", sub.Amount, sub.Currency),
	}
	notes := []rune(renewalField(sub.Notes))
	if len(notes) > 200 {
		notes = append(notes[:200], '…')
	}
	it.notes = string(notes)
	if sub.CategoryID != nil {
		var cat store.Category
		if db.Where("user_id = ? OR user_id IS NULL", sub.UserID).First(&cat, *sub.CategoryID).Error == nil {
			it.category = cat.Name
			if icon := renewalField(cat.Icon); icon != "" && !strings.HasPrefix(icon, "/") && !strings.Contains(icon, ":") {
				it.category = icon + " " + it.category
			}
		}
	}
	if sub.PaymentMethodID != nil {
		var pm store.PaymentMethod
		if db.Where("user_id = ?", sub.UserID).First(&pm, *sub.PaymentMethodID).Error == nil {
			it.payment = pm.Name
			if sub.PaymentAccountID != nil {
				var acc store.PaymentAccount
				if db.Where("user_id = ? AND payment_method_id = ?", sub.UserID, pm.ID).First(&acc, *sub.PaymentAccountID).Error == nil {
					it.account, it.paymentNote = strings.TrimSpace(acc.Account), strings.TrimSpace(acc.Note)
				}
			} else {
				it.account, it.paymentNote = renewalField(pm.Account), renewalField(pm.Note)
			}
			// 付款卡只用末四位辨识，避免把完整卡号写入聊天记录。
			digits := strings.NewReplacer(" ", "", "-", "").Replace(it.account)
			if renewalCardNumber.MatchString(digits) {
				it.account = "尾号 " + digits[len(digits)-4:]
			}
		}
	}
	return it
}

// RunAutoRenew 已开启自动续费的周期订阅，到期后按周期顺延到未来（到期直接顺延策略）。
//
// 顺延依据只有本地周期，不校验对方是否真的扣款成功；因此把被覆盖的到期日写入
// last_renewed_at 留审计痕迹，并按用户每天汇总一条通知，提示必要时手动修正。
func RunAutoRenew(ctx context.Context) map[string]any {
	db := store.DB()
	if db == nil {
		return map[string]any{"renewed": 0, "skipped": "数据库未配置"}
	}
	scanMu.Lock()
	defer scanMu.Unlock()

	today := store.NewDate(config.Now())
	var subs []store.Subscription
	db.Where("auto_renew = ? AND is_active = ? AND billing_type = ? AND next_renewal_date IS NOT NULL AND next_renewal_date < ?",
		true, true, "recurring", today).Find(&subs)
	if len(subs) == 0 {
		return map[string]any{"renewed": 0}
	}

	byUser := map[int][]renewChange{}
	renewed := 0
	for i := range subs {
		sub := &subs[i]
		from := *sub.NextRenewalDate
		next := billing.NextRenewal(from, sub.Cycle, sub.CycleCount, today)
		if !next.After(from.Time) {
			continue // 周期异常（如 cycle 为空）导致无法推进时不写入，避免死循环覆盖
		}
		if err := db.Model(&store.Subscription{}).Where("id = ?", sub.ID).
			Updates(map[string]any{"next_renewal_date": next, "last_renewed_at": from}).Error; err != nil {
			log.Printf("[scheduler] 自动续费「%s」顺延失败：%v", sub.Name, err)
			continue
		}
		renewed++
		byUser[sub.UserID] = append(byUser[sub.UserID], renewalDetails(db, sub, from, next))
	}

	users := newUserCache(db)
	for uid, items := range byUser {
		u := users.get(uid)
		if u == nil {
			continue
		}
		for _, it := range items {
			store.Log("subscription.auto_renew",
				fmt.Sprintf("「%s」自动续费已顺延：%s → %s", it.name, it.from, it.to), u, "info")
		}
		for len(items) > 0 {
			// 按整条订阅分批，避免截断 Markdown 或超过 Telegram 消息长度。
			end := 1
			md := buildRenewalBody(items[:end], true)
			for end < len(items) {
				candidate := buildRenewalBody(items[:end+1], true)
				if len(utf16.Encode([]rune(candidate))) > 4096 {
					break
				}
				end++
				md = candidate
			}
			title := fmt.Sprintf("自动续费 · %d 项已顺延", end)
			plain := buildRenewalBody(items[:end], false)
			results := notify.Dispatch(ctx, u, title, plain, md, "auto_renew")
			if ok, errs := splitResults(results); len(errs) > 0 && len(ok) == 0 {
				store.Log("notify.auto_renew", "自动续费通知发送失败："+strings.Join(errs, "; "), u, "warn")
			}
			items = items[end:]
		}
	}
	return map[string]any{"renewed": renewed}
}

// RunDateReminders 试用结束 / 取消截止 / 付款卡到期提醒（哨兵 days_before：-1 / -2 / -3）。
func RunDateReminders(ctx context.Context) map[string]any {
	db := store.DB()
	if db == nil {
		return map[string]any{"sent": 0, "skipped": "数据库未配置"}
	}
	scanMu.Lock()
	defer scanMu.Unlock()
	today := store.NewDate(config.Now())
	var subs []store.Subscription
	db.Where("is_active = ?", true).Find(&subs)
	users := newUserCache(db)
	sent := 0
	for _, sub := range subs {
		u := users.get(sub.UserID)
		if u == nil {
			continue
		}
		type event struct {
			code          int
			subject, body string
		}
		var events []event
		when := func(d int) string {
			if d == 0 {
				return "今天"
			}
			return fmt.Sprintf("还有 %d 天", d)
		}
		if sub.TrialEnd != nil {
			if d := sub.TrialEnd.DaysUntil(today); d == 3 || d == 1 || d == 0 {
				events = append(events, event{-1, "试用将结束：" + sub.Name,
					fmt.Sprintf("「%s」的免费试用%s结束（%s）。如不想被自动扣费，请及时取消或确认转正。", sub.Name, when(d), sub.TrialEnd)})
			}
		}
		if sub.CancelBy != nil {
			if d := sub.CancelBy.DaysUntil(today); d == 3 || d == 1 || d == 0 {
				events = append(events, event{-2, "取消截止：" + sub.Name,
					fmt.Sprintf("「%s」的取消截止日%s到（%s）。若要取消请在此之前操作。", sub.Name, when(d), sub.CancelBy)})
			}
		}
		if sub.CardExpiry != nil && cardExpiring(*sub.CardExpiry, today) {
			tail := ""
			if sub.CardLast4 != nil && *sub.CardLast4 != "" {
				tail = "（尾号 " + *sub.CardLast4 + "）"
			}
			events = append(events, event{-3, "付款卡将到期：" + sub.Name,
				fmt.Sprintf("「%s」绑定的付款卡%s将于 %s 到期，请及时更换，避免自动续费失败。", sub.Name, tail, *sub.CardExpiry)})
		}
		for _, ev := range events {
			if alreadySent(db, sub.ID, ev.code, today) {
				continue
			}
			ok, _ := splitResults(notify.Dispatch(ctx, u, ev.subject, ev.body, "", "reminder"))
			status := "failed"
			if len(ok) > 0 {
				status = "sent"
				sent++
			}
			body := ev.body
			db.Create(&store.NotificationLog{SubscriptionID: sub.ID, UserID: u.ID, DaysBefore: ev.code,
				Channel: channelLabel(ok), Status: status, Message: &body, SentAt: time.Now()})
		}
	}
	return map[string]any{"sent": sent}
}

// cardExpiring 卡有效期 MM/YY 在 45 天内到期则返回 true。
func cardExpiring(mmyy string, today store.Date) bool {
	mm, yy, ok := strings.Cut(strings.ReplaceAll(mmyy, " ", ""), "/")
	if !ok {
		return false
	}
	m, err1 := strconv.Atoi(mm)
	y, err2 := strconv.Atoi(yy)
	if err1 != nil || err2 != nil || m < 1 || m > 12 {
		return false
	}
	if len(yy) == 2 {
		y += 2000
	}
	lastDay := time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC)
	days := store.NewDate(lastDay).DaysUntil(today)
	return days >= 0 && days <= 45
}

// RunWeeklyDigest 每周汇总（按用户设定的星期几，0=周一）。
func RunWeeklyDigest(ctx context.Context) map[string]any {
	db := store.DB()
	if db == nil {
		return map[string]any{"sent": 0, "skipped": "数据库未配置"}
	}
	today := store.NewDate(config.Now())
	weekday := (int(today.Weekday()) + 6) % 7
	var users []store.User
	db.Where("is_active = ?", true).Find(&users)
	sent := 0
	for i := range users {
		u := &users[i]
		st := u.NotifySettings.V
		if enabled, _ := st["digest_enabled"].(bool); !enabled {
			continue
		}
		if toInt(st["digest_weekday"]) != weekday {
			continue
		}
		if !notify.AnyEnabled(notify.LoadConfig(u)) {
			continue
		}
		var subs []store.Subscription
		db.Where("user_id = ? AND is_active = ? AND billing_type = ? AND next_renewal_date IS NOT NULL", u.ID, true, "recurring").
			Order("next_renewal_date").Find(&subs)
		var upcoming, overdue []store.Subscription
		for _, s := range subs {
			d := s.NextRenewalDate.DaysUntil(today)
			if d < 0 {
				overdue = append(overdue, s)
			} else if d <= 30 {
				upcoming = append(upcoming, s)
			}
		}
		if len(upcoming) == 0 && len(overdue) == 0 {
			continue
		}
		lines := []string{"📅 *本周订阅汇总*", ""}
		if len(overdue) > 0 {
			lines = append(lines, fmt.Sprintf("⚠️ 已过期 %d 项：", len(overdue)))
			for _, s := range head(overdue, 10) {
				lines = append(lines, fmt.Sprintf("· %s（%s）", escapeMD(s.Name), s.NextRenewalDate))
			}
			lines = append(lines, "")
		}
		if len(upcoming) > 0 {
			lines = append(lines, fmt.Sprintf("🔔 未来 30 天将续费 %d 项：", len(upcoming)))
			for _, s := range head(upcoming, 15) {
				lines = append(lines, fmt.Sprintf("· %s — %s（%d 天，%.2f %s）", escapeMD(s.Name), s.NextRenewalDate,
					s.NextRenewalDate.DaysUntil(today), s.Amount, s.Currency))
			}
		}
		textMD := strings.Join(lines, "\n")
		notify.Dispatch(ctx, u, "本周订阅汇总", notify.StripMD(textMD), textMD, "digest")
		sent++
	}
	return map[string]any{"sent": sent}
}

func head(s []store.Subscription, n int) []store.Subscription {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func toInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}

var cycleCN = map[string]string{"day": "天", "week": "周", "month": "个月", "year": "年"}

func escapeMD(s string) string {
	return strings.NewReplacer("_", `\_`, "*", `\*`, "`", "\\`", "[", `\[`).Replace(s)
}

// BuildReminderText 构造一条信息完整的续费提醒（Markdown）。
func BuildReminderText(db *gorm.DB, sub *store.Subscription, u *store.User, daysLeft int) string {
	amount := fmt.Sprintf("%.2f %s", sub.Amount, sub.Currency)
	conv := exchange.NewConverter(db, u.ID)
	baseStr := ""
	if !strings.EqualFold(sub.Currency, u.BaseCurrency) {
		baseStr = fmt.Sprintf("（≈ %.2f %s）", conv.Convert(sub.Amount, sub.Currency, u.BaseCurrency), u.BaseCurrency)
	}
	var head, when string
	if daysLeft <= 0 {
		when, head = "⚠️ *今天到期*", "🔔 *续费提醒*｜今天就到期啦"
	} else {
		when, head = fmt.Sprintf("还有 *%d* 天", daysLeft), fmt.Sprintf("🔔 *续费提醒*｜还有 %d 天到期", daysLeft)
	}
	unit := cycleCN[sub.Cycle]
	if unit == "" {
		unit = sub.Cycle
	}
	cycleStr := "每" + unit
	if sub.CycleCount > 1 {
		cycleStr = fmt.Sprintf("每 %d %s", sub.CycleCount, unit)
	}
	title := escapeMD(sub.Name)
	if sub.Plan != nil && *sub.Plan != "" {
		title += "（" + escapeMD(*sub.Plan) + "）"
	}
	lines := []string{head, "", "📦 项目：*" + title + "*"}
	if sub.CategoryID != nil {
		var cat store.Category
		if db.First(&cat, *sub.CategoryID).Error == nil {
			lines = append(lines, "🗂️ 分类："+escapeMD(cat.Name))
		}
	}
	lines = append(lines, fmt.Sprintf("📅 到期：*%s*（%s）", sub.NextRenewalDate, when))
	lines = append(lines, fmt.Sprintf("💰 金额：*%s*%s · %s", amount, baseStr, cycleStr))
	if sub.PaymentMethodID != nil {
		var pm store.PaymentMethod
		if db.First(&pm, *sub.PaymentMethodID).Error == nil {
			line := "💳 付款：" + escapeMD(pm.Name)
			var acc store.PaymentAccount
			if sub.PaymentAccountID != nil && db.First(&acc, *sub.PaymentAccountID).Error == nil && acc.Account != "" {
				line += "（" + escapeMD(acc.Account) + "）"
			} else if pm.Account != nil && *pm.Account != "" {
				line += "（" + escapeMD(*pm.Account) + "）"
			}
			lines = append(lines, line)
		}
	}
	autoRenew := "关"
	if sub.AutoRenew {
		autoRenew = "开"
	}
	lines = append(lines, "🔁 自动续费："+autoRenew)
	if sub.FamilyMembers.Valid && len(sub.FamilyMembers.V) > 0 {
		lines = append(lines, "👨‍👩‍👧 家庭成员："+escapeMD(strings.Join(sub.FamilyMembers.V, "、")))
	}
	if sub.Remark != nil && *sub.Remark != "" {
		lines = append(lines, "📝 备注："+escapeMD(*sub.Remark))
	}
	if sub.URL != nil && *sub.URL != "" {
		lines = append(lines, "🔗 官网："+*sub.URL)
	}
	lines = append(lines, "")
	if daysLeft <= 0 {
		lines = append(lines, "👉 别忘了今天处理一下，保号 / 续费就万无一失～")
	} else {
		lines = append(lines, "👉 早点安排续费，省心又安心，避免到期失效～")
	}
	return strings.Join(lines, "\n")
}
