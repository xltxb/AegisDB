package service

import (
	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// ConnFeature 是 /connections/:id/… 这类路由的功能闸(功能矩阵,ADR 0028):连接的引擎不支持 f
// 时返回 gateway.FeatureError。
//
// 连接不存在、无权访问时返回 nil —— 让路由自己的处理去报"不存在 / 无权",那些话各接口
// 一直是这么说的;闸不能抢在访问校验前面,把一台看不到的连接是什么引擎说出去。
func (s *Services) ConnFeature(u *model.User, connID int64, f engines.Feature) error {
	conn, err := s.Repo.GetConnection(connID)
	if err != nil || !s.canAccessConn(u, conn) {
		return nil
	}
	return gateway.RequireFeature(conn, f)
}
