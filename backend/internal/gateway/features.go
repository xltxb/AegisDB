package gateway

import (
	"errors"
	"strings"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/pkg/resp"
)

// 功能矩阵的服务端一侧(#226,ADR 0028)。各功能的入口在动手之前先问 RequireFeature;
// 矩阵说不支持就拒绝,错误码统一是 resp.CodeEngineUnsupported —— 界面按矩阵把入口藏起来了,
// 走到这里的是旧页面、直接调接口的人或开放接口,他们要的是一个能认出来的码,而不是各功能
// 各说各的"暂不支持"。

// FeatureError 是"这个引擎不支持这项功能"。RespCode 让 resp.FailErr 统一报 CodeEngineUnsupported。
type FeatureError struct {
	Engine  string
	Feature engines.Feature
	err     error
}

func (e *FeatureError) Error() string { return e.err.Error() }
func (e *FeatureError) Unwrap() error { return e.err }

// RespCode implements resp.Coder.
func (e *FeatureError) RespCode() int { return resp.CodeEngineUnsupported }

// FeatureErr 是 engine 不支持 f 时的错误(engine 是连接上存的引擎名)。
func FeatureErr(engine string, f engines.Feature) error {
	return &FeatureError{Engine: engine, Feature: f, err: featureMsg(engine, f)}
}

func featureMsg(engine string, f engines.Feature) error {
	switch f {
	case engines.FeatExec:
		return apimsg.Errorf("%s 不支持执行命令", engine)
	case engines.FeatCancel:
		return apimsg.Errorf("%s 不支持取消执行", engine)
	case engines.FeatBrowse:
		return apimsg.Errorf("%s 不支持浏览库表结构", engine)
	case engines.FeatExplain:
		return apimsg.Errorf("%s 不支持只取执行计划:网关无法保证 EXPLAIN 不真实执行语句", engine)
	case engines.FeatPrecheck:
		return apimsg.Errorf("%s 不支持发布前的语法与对象检查", engine)
	case engines.FeatExport:
		return apimsg.Errorf("%s 不支持数据导出", engine)
	case engines.FeatBizQuery:
		return apimsg.Errorf("%s 不支持业务查询", engine)
	case engines.FeatSchemaDiff:
		return apimsg.Errorf("%s 不支持结构对比", engine)
	case engines.FeatReview:
		return apimsg.Errorf("%s 不支持 SQL 审核", engine)
	case engines.FeatExecWindow:
		return apimsg.Errorf("%s 不支持执行窗口", engine)
	case engines.FeatReadOnly:
		return apimsg.Errorf("%s 不支持只读用户执行:网关无法在数据库层保证只读", engine)
	case engines.FeatOSC:
		return apimsg.Errorf("%s 不支持在线变更", engine)
	case engines.FeatInspect:
		return apimsg.Errorf("%s 暂不支持巡检与智能诊断", engine)
	}
	return apimsg.Errorf("%s 暂不支持这项功能(目前只支持执行命令)", engine) // 未知的功能:不该发生
}

// SupportsFeature 报告连接的引擎是否支持 f。
//
// 只对网关能驱动的引擎做主:没填引擎的老连接、驱动不了的引擎(由 UnsupportedEngineErr 明说
// "不支持的数据库引擎")不在矩阵的管辖里,按原来的路走 —— 矩阵不改变它们今天的行为。
func SupportsFeature(conn *model.Connection, f engines.Feature) bool {
	if conn == nil || strings.TrimSpace(conn.Engine) == "" {
		return true
	}
	e := engines.Resolve(conn.Engine)
	return !e.Drivable() || e.Supports(f)
}

// RequireFeature 是入口处的闸:连接的引擎不支持 f 就返回 FeatureError。
func RequireFeature(conn *model.Connection, f engines.Feature) error {
	if SupportsFeature(conn, f) {
		return nil
	}
	return FeatureErr(conn.Engine, f)
}

// IsFeatureErr reports whether err is (or wraps) a FeatureError.
func IsFeatureErr(err error) bool {
	var fe *FeatureError
	return errors.As(err, &fe)
}

// runFeatures 是执行路径上的闸(RealRun、RealRunAsyncGuarded):执行本身、EXPLAIN、只读执行。
//
// EXPLAIN(含 MySQL 的 DESC <语句>,见 isExplain):网关保证终端里的 EXPLAIN 只取执行计划(explain_plan.go 把 EXPLAIN ANALYZE 改写掉)。
// 矩阵说这个引擎没有这层保证,就不能让 EXPLAIN 下去 —— 有的引擎的 EXPLAIN ANALYZE 会真跑语句。
//
// 只读:只读用户的执行要在数据库层保证不写(readonly_guard.go)。矩阵说做不到就拒绝,不静默放开。
// Runner 引擎在此之外还要 Caps().ReadOnly 为真(runner.go)。
func runFeatures(conn *model.Connection, query string, readOnly bool) error {
	if err := RequireFeature(conn, engines.FeatExec); err != nil {
		return err
	}
	if isExplain(query) {
		if err := RequireFeature(conn, engines.FeatExplain); err != nil {
			return err
		}
	}
	if readOnly {
		return RequireFeature(conn, engines.FeatReadOnly)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}
