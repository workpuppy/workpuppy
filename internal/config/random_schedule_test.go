package config

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRandomScheduleConfigDefaultAndBounds(t *testing.T) {
	for _, minutes := range []int{0, 1, 30, 60} {
		s := DefaultSchedule()
		s.RandomDelayMinutes = minutes
		if err := s.Normalize(); err != nil {
			t.Fatalf("valid delay %d: %v", minutes, err)
		}
	}
	for _, minutes := range []int{-1, 61} {
		s := DefaultSchedule()
		s.RandomDelayMinutes = minutes
		if err := s.Normalize(); err == nil {
			t.Fatalf("invalid delay %d accepted", minutes)
		}
	}
	s := DefaultSchedule()
	if err := json.Unmarshal([]byte(`{"checkin_time":["09:00","21:00"]}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.RandomDelayMinutes != 0 {
		t.Fatal("old config unexpectedly enabled jitter")
	}
	if err := json.Unmarshal([]byte(`{"random_delay_minutes":60}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.RandomDelayMinutes != 60 {
		t.Fatal("delay config was not loaded")
	}
}

// 手动抖动区间是时长字符串（account_delay_min/max，秒数后缀已去掉）：
// 解析成 time.Duration、校验 0 <= min <= max，且默认 0s~15s。
func TestAccountDelayConfigBoundsAndCompatibility(t *testing.T) {
	for _, pair := range [][2]string{
		{"0s", "0s"}, {"0s", "120s"}, {"30s", "120s"}, {"10m", "20m"},
	} {
		s := DefaultSchedule()
		s.AccountDelayMin, s.AccountDelayMax = pair[0], pair[1]
		if err := s.Normalize(); err != nil {
			t.Fatalf("valid range %v: %v", pair, err)
		}
	}
	for _, pair := range [][2]string{
		{"-1s", "120s"}, {"30s", "29s"}, {"0s", "-1s"}, {"abc", "15s"}, {"0s", "xyz"},
	} {
		s := DefaultSchedule()
		s.AccountDelayMin, s.AccountDelayMax = pair[0], pair[1]
		if err := s.Normalize(); err == nil {
			t.Fatalf("invalid range accepted: %v", pair)
		}
	}
	s := DefaultSchedule()
	if err := s.Normalize(); err != nil {
		t.Fatalf("normalize defaults: %v", err)
	}
	if s.AccountDelayMinDur != 0 || s.AccountDelayMaxDur != 15*time.Second {
		t.Fatalf("默认手动抖动应为 0s~15s（config.default.json），实际 %v~%v",
			s.AccountDelayMinDur, s.AccountDelayMaxDur)
	}
	if s.ManualAccountDelayDur != 15*time.Second {
		t.Fatalf("默认 manual_account_delay 应为 15s，实际 %v", s.ManualAccountDelayDur)
	}
}
