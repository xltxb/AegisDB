package service

// 控制台实时推送(.scratch/ai-incident 三期,UI/UX 规范 4.2):进程内的事件总线,由 SSE 接口转给浏览器。
//
// 事件只带"什么变了"(类别、ID、状态),不带内容 —— 页面收到后按自己的权限再取一次。这样推送通道不必
// 重新实现一遍谁能看什么;漏推一条也只是晚几秒,轮询兜底。单进程部署;多副本时各副本只推自己产生的事件。

import (
	"sync"

	"aegisdb/internal/model"
)

// LiveEvent 是一条推送。Kind:incident / alert。
type LiveEvent struct {
	Kind   string `json:"kind"`
	ID     int64  `json:"id"`
	Status string `json:"status,omitempty"`
}

type eventBus struct {
	mu   sync.Mutex
	subs map[chan LiveEvent]struct{}
}

// SubscribeEvents 订阅;返回的取消函数必须调用。慢的订阅者丢事件而不是拖住发布方。
func (s *Services) SubscribeEvents() (<-chan LiveEvent, func()) {
	b := &s.events
	ch := make(chan LiveEvent, 64)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[chan LiveEvent]struct{}{}
	}
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

func (s *Services) publish(e LiveEvent) {
	b := &s.events
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default: // 满了就丢:页面还有轮询兜底
		}
	}
}

func (s *Services) emitIncident(in *model.Incident) {
	if in != nil {
		s.publish(LiveEvent{Kind: "incident", ID: in.ID, Status: in.Status})
	}
}

func (s *Services) emitAlert(a *model.Alert) {
	if a != nil {
		s.publish(LiveEvent{Kind: "alert", ID: a.ID, Status: a.Status})
	}
}

// saveIncident 写回诊断单,写成功后推一条事件(先写后推:页面收到就取,取到的是新的)。
func (s *Services) saveIncident(in *model.Incident) error {
	err := s.Repo.SaveIncident(in)
	if err == nil {
		s.emitIncident(in)
	}
	return err
}
