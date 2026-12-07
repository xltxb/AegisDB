package repository

import (
	"time"

	"aegisdb/internal/model"
)

// 值班排班(#289)。

func (r *Repo) ListOnCallSchedules() ([]model.OnCallSchedule, error) {
	var out []model.OnCallSchedule
	err := r.db.Order("id").Find(&out).Error
	return out, err
}

func (r *Repo) GetOnCallSchedule(id int64) (*model.OnCallSchedule, error) {
	var s model.OnCallSchedule
	if err := r.db.First(&s, id).Error; err != nil {
		return nil, err
	}
	return &s, nil
}

func (r *Repo) SaveOnCallSchedule(s *model.OnCallSchedule) error { return r.db.Save(s).Error }

// DeleteOnCallSchedule 连同它的换班一起删。
func (r *Repo) DeleteOnCallSchedule(id int64) error {
	if err := r.db.Where("schedule_id = ?", id).Delete(&model.OnCallOverride{}).Error; err != nil {
		return err
	}
	return r.db.Delete(&model.OnCallSchedule{}, id).Error
}

// OnCallOverrides:还没结束(或结束于 since 之后)的换班,按开始时间排。
func (r *Repo) OnCallOverrides(scheduleID int64, since time.Time) ([]model.OnCallOverride, error) {
	var out []model.OnCallOverride
	err := r.db.Where("schedule_id = ? AND ends_at > ?", scheduleID, since).Order("starts_at").Find(&out).Error
	return out, err
}

func (r *Repo) AddOnCallOverride(o *model.OnCallOverride) error { return r.db.Create(o).Error }

func (r *Repo) GetOnCallOverride(id int64) (*model.OnCallOverride, error) {
	var o model.OnCallOverride
	if err := r.db.First(&o, id).Error; err != nil {
		return nil, err
	}
	return &o, nil
}

func (r *Repo) DeleteOnCallOverride(id int64) error {
	return r.db.Delete(&model.OnCallOverride{}, id).Error
}
