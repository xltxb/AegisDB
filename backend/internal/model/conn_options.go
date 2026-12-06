package model

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
)

// ConnOptions 是连接的引擎专属参数(Connection.EngineOptions),存成一个 JSON 对象。
// 没有参数时存 NULL —— 存量连接的那一列本来就是 NULL。
type ConnOptions map[string]string

// Value 实现 driver.Valuer。
func (o ConnOptions) Value() (driver.Value, error) {
	if len(o) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(map[string]string(o))
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// Scan 实现 sql.Scanner。
func (o *ConnOptions) Scan(src any) error {
	var b []byte
	switch v := src.(type) {
	case nil:
		*o = nil
		return nil
	case string:
		b = []byte(v)
	case []byte:
		b = v
	default:
		return fmt.Errorf("engine_options: unexpected %T", src)
	}
	if len(b) == 0 {
		*o = nil
		return nil
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("engine_options: %w", err)
	}
	*o = m
	return nil
}
