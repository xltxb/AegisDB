// Package rollback 是数据变更回滚脚本的快照格式(#367)。
//
// 一份快照是一条 UPDATE / DELETE 执行前锁读出来的行(前像),UPDATE 还有执行后按主键读回的行(后像)。
// 它落在网关磁盘上:压缩、加密,文件 ID 绑进认证数据。这里只管格式与编解码,存放与清理在 service 层。
package rollback

import (
	"aegisdb/internal/apimsg"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"time"

	"aegisdb/pkg/crypto"
)

// FormatVersion 是快照内容的格式版本。
const FormatVersion = 1

// sealPurpose 是加密子密钥的用途名:与连接口令、Cookie 等用的子密钥互不相通。
const sealPurpose = "rollback-snapshot"

// Snapshot 是一份快照的内容。
type Snapshot struct {
	Version  int       `json:"v"`
	Engine   string    `json:"engine"`
	Database string    `json:"database,omitempty"` // 执行时所在的库(PG 的 current_database;MySQL 与 Schema 相同)
	Schema   string    `json:"schema,omitempty"`   // 表所在的库 / schema,执行器总会解析出来,回滚语句一律带限定名
	Table    string    `json:"table"`
	Verb     string    `json:"verb"`    // UPDATE / DELETE
	Columns  []string  `json:"columns"` // 列名,行里的值按这个顺序
	Types    []string  `json:"types"`   // 数据库报的列类型(驱动的 DatabaseTypeName),供生成语句时参考
	PK       []string  `json:"pk"`      // 主键列
	SetCols  []string  `json:"setCols"` // UPDATE 改的列
	Pre      [][]Value `json:"pre"`     // 前像
	Post     [][]Value `json:"post"`    // 后像(UPDATE;与 Pre 按主键一一对应,同序)
	TakenAt  time.Time `json:"takenAt"`
	// TimeZone:MySQL 系做快照时会话的 time_zone。TIMESTAMP 按会话时区读写,回滚时切到同一个时区(#417)。
	TimeZone string `json:"tz,omitempty"`
}

// Value 是一个列值。驱动交回的 Go 类型逐一保留,生成回滚语句时按原类型作参数,不经过文本往返。
type Value struct {
	K string `json:"k"`           // n 空、nb 二进制列的空、i 整数、u 无符号、f 浮点、s 字符串、b 二进制、t 时间、x 布尔、d 十进制文本
	S string `json:"s,omitempty"` // s / d / i / u / f 的文本形式(数字用文本保存,避免 JSON 精度损失)
	B []byte `json:"b,omitempty"`
	T string `json:"t,omitempty"` // RFC3339Nano
	X bool   `json:"x,omitempty"`
}

// Of 把驱动交回的值装进 Value。认不出的类型返回错误:宁可不备份,也不存一个还原不回去的值。
func Of(v any) (Value, error) {
	switch x := v.(type) {
	case nil:
		return Value{K: "n"}, nil
	case int64:
		return Value{K: "i", S: fmt.Sprint(x)}, nil
	case int32:
		return Value{K: "i", S: fmt.Sprint(x)}, nil
	case int16:
		return Value{K: "i", S: fmt.Sprint(x)}, nil
	case int8:
		return Value{K: "i", S: fmt.Sprint(x)}, nil
	case int:
		return Value{K: "i", S: fmt.Sprint(x)}, nil
	case uint64:
		return Value{K: "u", S: fmt.Sprint(x)}, nil
	case uint32:
		return Value{K: "u", S: fmt.Sprint(x)}, nil
	case float64:
		return Value{K: "f", S: fmt.Sprint(x)}, nil
	case float32:
		return Value{K: "f", S: fmt.Sprint(float64(x))}, nil
	case string:
		return Value{K: "s", S: x}, nil
	case []byte:
		return Value{K: "b", B: append([]byte(nil), x...)}, nil
	case time.Time:
		return Value{K: "t", T: x.Format(time.RFC3339Nano)}, nil
	case bool:
		return Value{K: "x", X: x}, nil
	case *big.Float, *big.Rat, *big.Int:
		return Value{K: "d", S: fmt.Sprint(x)}, nil
	}
	return Value{}, apimsg.Errorf("不认识的列值类型 %T", v)
}

// Go 把 Value 还原成可以作为查询参数的值。十进制文本按字符串交回,由数据库按列类型转换。
func (v Value) Go() (any, error) {
	switch v.K {
	case "n":
		return nil, nil
	case "nb":
		return []byte(nil), nil // 二进制列的 NULL:按二进制类型绑定(SQL Server 不许 nvarchar 的 NULL 隐式转成 varbinary)
	case "i":
		var n int64
		_, err := fmt.Sscan(v.S, &n)
		return n, err
	case "u":
		var n uint64
		_, err := fmt.Sscan(v.S, &n)
		return n, err
	case "f":
		var f float64
		_, err := fmt.Sscan(v.S, &f)
		return f, err
	case "s", "d":
		return v.S, nil
	case "b":
		return v.B, nil
	case "t":
		return time.Parse(time.RFC3339Nano, v.T)
	case "x":
		return v.X, nil
	}
	return nil, apimsg.Errorf("不认识的值种类 %q", v.K)
}

// IsNull 报告这个值是不是 NULL。
func (v Value) IsNull() bool { return v.K == "n" || v.K == "nb" }

// Equal 报告两个值是否相同(种类与内容都相同)。
func (v Value) Equal(o Value) bool {
	return v.K == o.K && v.S == o.S && bytes.Equal(v.B, o.B) && v.T == o.T && v.X == o.X
}

// Seal 把快照压缩、加密成落盘的字节;fileID 绑进认证数据。
func Seal(s *Snapshot, fileID string) ([]byte, error) {
	if s.Version == 0 {
		s.Version = FormatVersion
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return crypto.SealBytes(sealPurpose, fileID, buf.Bytes())
}

// ErrTampered:文件解不开(被改过、换过,或密钥不对)。
var ErrTampered = apimsg.Errorf("回滚快照文件校验失败:文件被改动或替换过,或网关密钥已更换")

// Open 解开 Seal 的结果。
func Open(sealed []byte, fileID string) (*Snapshot, error) {
	zipped, err := crypto.OpenBytes(sealPurpose, fileID, sealed)
	if err != nil {
		return nil, ErrTampered
	}
	zr, err := gzip.NewReader(bytes.NewReader(zipped))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return nil, err
	}
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.Version != FormatVersion {
		return nil, apimsg.Errorf("回滚快照的格式版本 %d 不认识", s.Version)
	}
	return &s, nil
}
