package scheduler

import (
	"testing"
	"time"
)

// 包级节奏的**初始值必须来自 config.default.json**（不是散落的字面量）。
func TestPacingDefaultsComeFromDefaultConfig(t *testing.T) {
	d := schedDefaults()
	if d.ManualAccountDelayDur != 15*time.Second {
		t.Errorf("manual_account_delay=%v want 15s（应来自 config.default.json）", d.ManualAccountDelayDur)
	}
	if d.AccountDelayMinDur != 0 || d.AccountDelayMaxDur != 15*time.Second {
		t.Errorf("account_delay_min/max=%v/%v want 0s/15s（应来自 config.default.json）",
			d.AccountDelayMinDur, d.AccountDelayMaxDur)
	}
	if d.CheckinRefreshSkewDur != 10*time.Minute || d.WakeupGraceDur != 5*time.Second {
		t.Errorf("refresh skew / wakeup grace=%v/%v want 10m/5s",
			d.CheckinRefreshSkewDur, d.WakeupGraceDur)
	}
	if d.CatchupWindowDur != 24*time.Hour {
		t.Errorf("catchup_window=%v want 24h", d.CatchupWindowDur)
	}
	if len(d.CheckinRetryDelaysDur) != 3 || d.CheckinRetryDelaysDur[0] != 5*time.Second {
		t.Errorf("checkin_retry_delays=%v want [5s 15s 60s]", d.CheckinRetryDelaysDur)
	}
}

// Configure 逐字段覆盖（含 0 = 关闭），负值忽略，切片为空覆盖为"不重试"。
func TestConfigureOverridesPacing(t *testing.T) {
	oldDelay := manualAccountDelay
	oldSkew, oldGrace, oldCatchUp := checkinRefreshSkew, wakeupGraceDelay, catchupWindow
	oldRetry := checkinRetryDelays
	t.Cleanup(func() {
		manualAccountDelay = oldDelay
		checkinRefreshSkew, wakeupGraceDelay, catchupWindow = oldSkew, oldGrace, oldCatchUp
		checkinRetryDelays = oldRetry
	})

	Configure(Options{
		ManualAccountDelay: 250 * time.Millisecond,
		CheckinRefreshSkew: 3 * time.Minute,
		CheckinRetryDelays: []time.Duration{time.Second, 2 * time.Second},
		WakeupGrace:        0,
		CatchupWindow:      2 * time.Hour,
	})
	if manualAccountDelay != 250*time.Millisecond {
		t.Errorf("manualAccountDelay=%v want 250ms", manualAccountDelay)
	}
	if checkinRefreshSkew != 3*time.Minute || wakeupGraceDelay != 0 {
		t.Errorf("refresh skew / grace=%v/%v want 3m/0", checkinRefreshSkew, wakeupGraceDelay)
	}
	if catchupWindow != 2*time.Hour {
		t.Errorf("catchupWindow=%v want 2h", catchupWindow)
	}
	if len(checkinRetryDelays) != 2 || checkinRetryDelays[1] != 2*time.Second {
		t.Errorf("retry delays=%v want [1s 2s]", checkinRetryDelays)
	}

	// 负值忽略（保守：写错不该变成"负等待"），0 是合法值。
	Configure(Options{ManualAccountDelay: -1 * time.Second})
	if manualAccountDelay != 250*time.Millisecond {
		t.Errorf("负值应被忽略：manualAccountDelay=%v", manualAccountDelay)
	}
	Configure(Options{ManualAccountDelay: 0})
	if manualAccountDelay != 0 {
		t.Errorf("0 应生效（关闭手动间隔）：manualAccountDelay=%v", manualAccountDelay)
	}
}
