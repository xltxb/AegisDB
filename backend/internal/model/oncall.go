package model

import "time"

// OnCallSchedule 是一份值班排班(#289)。TierCodes 逗号分隔(空 = 全部分层);PrimaryMembers / SecondaryMembers
// 是按轮值顺序的用户 ID(逗号分隔);Rotation:daily / weekly;HandoffTime "HH:MM"(服务器本地时间);
// StartDate "YYYY-MM-DD":这一天的交班时刻由第一个人接班。PD*ID 是 PagerDuty 排班 ID,配了就以它为准。
type OnCallSchedule struct {
	ID               int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	Name             string    `gorm:"size:64;not null;uniqueIndex:uk_oncall_schedule_name" json:"name"`
	TierCodes        string    `gorm:"size:255;not null;default:''" json:"tierCodes"`
	Rotation         string    `gorm:"size:16;not null;default:'weekly'" json:"rotation"`
	HandoffTime      string    `gorm:"size:5;not null;default:'09:00'" json:"handoffTime"`
	StartDate        string    `gorm:"size:10;not null" json:"startDate"`
	PrimaryMembers   string    `gorm:"size:1024;not null;default:''" json:"-"`
	SecondaryMembers string    `gorm:"size:1024;not null;default:''" json:"-"`
	PDPrimaryID      string    `gorm:"column:pd_primary_id;size:64;not null;default:''" json:"pdPrimaryId"`
	PDSecondaryID    string    `gorm:"column:pd_secondary_id;size:64;not null;default:''" json:"pdSecondaryId"`
	Enabled          bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

func (OnCallSchedule) TableName() string { return "tbl_oncall_schedule" }

// OnCallOverride 是一次临时换班:[StartsAt, EndsAt) 这段时间该层由 UserID 顶替。Layer:primary / secondary。
type OnCallOverride struct {
	ID         int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	ScheduleID int64     `gorm:"not null;index:idx_oncall_override_sched,priority:1" json:"scheduleId"`
	Layer      string    `gorm:"size:16;not null" json:"layer"`
	UserID     int64     `gorm:"not null" json:"userId"`
	StartsAt   time.Time `gorm:"not null" json:"startsAt"`
	EndsAt     time.Time `gorm:"not null;index:idx_oncall_override_sched,priority:2" json:"endsAt"`
	Note       string    `gorm:"size:200;not null;default:''" json:"note"`
	CreatedBy  string    `gorm:"size:64;not null;default:''" json:"createdBy"`
	CreatedAt  time.Time `json:"createdAt"`
}

func (OnCallOverride) TableName() string { return "tbl_oncall_override" }
