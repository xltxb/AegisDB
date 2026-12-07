package service

import (
	"testing"
	"time"

	"aegisdb/internal/model"
)

func ocAt(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local)
	if err != nil {
		panic(err)
	}
	return t
}

// #289:按周轮换,周一 09:00 交班;起始日之前的时刻也按环绕算。
func TestOnCall_WeeklyRotation(t *testing.T) {
	sc := &model.OnCallSchedule{Rotation: "weekly", HandoffTime: "09:00", StartDate: "2026-12-07", PrimaryMembers: "1,2,3", SecondaryMembers: "7,8"}
	for _, c := range []struct {
		when      string
		primary   int64
		secondary int64
	}{
		{"2026-12-07 09:00", 1, 7},
		{"2026-12-14 08:59", 1, 7}, // 交班前一分钟仍是上一位
		{"2026-12-14 09:00", 2, 8},
		{"2026-12-21 10:00", 3, 7},
		{"2026-12-28 09:00", 1, 8},
		{"2026-12-07 08:59", 3, 8}, // 起始前一刻:上一个班次(第 -1 个)
		{"2026-11-30 09:00", 3, 8},
	} {
		p, _ := builtinOnCall(sc, OnCallPrimary, ocAt(c.when), nil)
		q, _ := builtinOnCall(sc, OnCallSecondary, ocAt(c.when), nil)
		if p != c.primary || q != c.secondary {
			t.Errorf("%s: 主 %d 二线 %d,应为 %d / %d", c.when, p, q, c.primary, c.secondary)
		}
	}
	_, start, end, _ := onCallShiftAt(sc, ocAt("2026-12-16 12:00"))
	if !start.Equal(ocAt("2026-12-14 09:00")) || !end.Equal(ocAt("2026-12-21 09:00")) {
		t.Errorf("班次起止: %v – %v", start, end)
	}
}

func TestOnCall_DailyAndOverride(t *testing.T) {
	sc := &model.OnCallSchedule{Rotation: "daily", HandoffTime: "20:30", StartDate: "2026-12-07", PrimaryMembers: "1,2"}
	if p, src := builtinOnCall(sc, OnCallPrimary, ocAt("2026-12-08 20:29"), nil); p != 1 || src != "rotation" {
		t.Errorf("按天:%d %s", p, src)
	}
	if p, _ := builtinOnCall(sc, OnCallPrimary, ocAt("2026-12-08 20:30"), nil); p != 2 {
		t.Errorf("按天交班后:%d", p)
	}
	ov := []model.OnCallOverride{{Layer: OnCallPrimary, UserID: 9, StartsAt: ocAt("2026-12-08 12:00"), EndsAt: ocAt("2026-12-08 18:00")}}
	if p, src := builtinOnCall(sc, OnCallPrimary, ocAt("2026-12-08 13:00"), ov); p != 9 || src != "override" {
		t.Errorf("换班时段内由顶替的人值班:%d %s", p, src)
	}
	if p, _ := builtinOnCall(sc, OnCallPrimary, ocAt("2026-12-08 18:00"), ov); p != 1 {
		t.Errorf("换班结束(不含结束时刻)回到轮值:%d", p)
	}
	if p, _ := builtinOnCall(sc, OnCallSecondary, ocAt("2026-12-08 13:00"), ov); p != 0 {
		t.Errorf("没排二线就是没人:%d", p)
	}
}
