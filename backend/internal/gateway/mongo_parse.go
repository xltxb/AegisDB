package gateway

// MongoDB 终端命令的解析(#257,ADR 0042):mongosh 的常用子集,不执行任意 JavaScript。
//
// 判定(mongo 方言)与执行(mongo Runner)用同一份解析结果:判定看到的就是要执行的。解析不了的命令
// 判定读不出动词(按最严),Runner 也不执行。
//
// 认的写法:
//
//	show dbs | show databases | show collections | show tables
//	use 库名
//	db.集合.方法(参数…)[.游标方法(参数…)…]
//	db["集合"] / db.getCollection("集合") / db.getSiblingDB("库").集合 …
//	db.方法(参数…)                      (库级:getCollectionNames、createCollection、runCommand …)
//
// 参数是 JavaScript 字面量的子集(扩展 JSON 的写法):对象(键可以不加引号)、数组、'…' / "…" 字符串、数字、
// true / false / null / undefined、NaN / Infinity、/正则/标志,以及构造函数 ObjectId、ISODate / Date、
// NumberLong / Long、NumberInt / Int32、NumberDecimal / Decimal128、UUID、BinData、Timestamp、MinKey、
// MaxKey、RegExp(前面可以带 new)。注释 // 与 /* */ 忽略。

import (
	"encoding/base64"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"

	"aegisdb/internal/apimsg"
)

// mongoCall 是一次方法调用。
type mongoCall struct {
	Name string
	Args []any // bson.D、bson.A、字符串、数字…
}

// mongoCmd 是一条解析好的命令。
type mongoCmd struct {
	Shell    string // "show" / "use";否则为空
	ShellArg string
	DB       string // getSiblingDB 指定的库;空 = 连接的库
	Coll     string // 集合;空 = 库级方法
	Calls    []mongoCall
}

// Method 是主调用的方法名(库级或集合级);shell 命令返回 shell 词。
func (c *mongoCmd) Method() string {
	if c.Shell != "" {
		return c.Shell
	}
	if len(c.Calls) == 0 {
		return ""
	}
	return c.Calls[0].Name
}

type mongoParser struct {
	s   string
	pos int
}

func mongoParseErr(p *mongoParser, what string) error {
	near := p.s[p.pos:]
	if len(near) > 24 {
		near = near[:24] + "…"
	}
	return apimsg.Errorf("MongoDB 命令写法认不出(位置 %d,%s):%s", p.pos, what, near)
}

// mongoParse 解析一条命令(结尾的分号可有可无)。
func mongoParse(src string) (*mongoCmd, error) {
	p := &mongoParser{s: src}
	p.skip()
	cmd := &mongoCmd{}
	word := p.ident()
	switch word {
	case "show", "use":
		p.skip()
		arg := p.ident()
		if arg == "" {
			return nil, mongoParseErr(p, "缺少名字")
		}
		cmd.Shell, cmd.ShellArg = word, arg
	case "db":
		if err := p.chain(cmd); err != nil {
			return nil, err
		}
	default:
		return nil, mongoParseErr(p, "命令要以 db.、show 或 use 开头")
	}
	p.skip()
	for p.pos < len(p.s) && p.s[p.pos] == ';' {
		p.pos++
		p.skip()
	}
	if p.pos != len(p.s) {
		return nil, mongoParseErr(p, "一次只能执行一条命令")
	}
	if cmd.Shell == "" && len(cmd.Calls) == 0 {
		return nil, mongoParseErr(p, "没有调用方法")
	}
	return cmd, nil
}

// chain 读 db 之后的 .名字 / ["名字"] / .方法(…) 链。
func (p *mongoParser) chain(cmd *mongoCmd) error {
	for {
		p.skip()
		if p.pos >= len(p.s) {
			return nil
		}
		var name string
		switch p.s[p.pos] {
		case '.':
			p.pos++
			p.skip()
			if name = p.ident(); name == "" {
				return mongoParseErr(p, "点后面要有名字")
			}
		case '[':
			if len(cmd.Calls) > 0 {
				return mongoParseErr(p, "方法调用之后不能再取集合")
			}
			p.pos++
			v, err := p.value()
			if err != nil {
				return err
			}
			s, ok := v.(string)
			p.skip()
			if !ok || s == "" || !p.eat(']') {
				return mongoParseErr(p, `db["集合"] 里要写集合名`)
			}
			cmd.Coll = mongoJoin(cmd.Coll, s)
			continue
		default:
			return nil
		}
		p.skip()
		if p.pos >= len(p.s) || p.s[p.pos] != '(' {
			// 属性:集合名(可以带点,例如 system.profile)
			if len(cmd.Calls) > 0 {
				return mongoParseErr(p, "方法调用之后只能接方法")
			}
			cmd.Coll = mongoJoin(cmd.Coll, name)
			continue
		}
		p.pos++
		args, err := p.args(')')
		if err != nil {
			return err
		}
		if len(cmd.Calls) == 0 {
			switch {
			case name == "getSiblingDB" && cmd.Coll == "" && cmd.DB == "":
				s, ok := mongoOneString(args)
				if !ok {
					return mongoParseErr(p, "getSiblingDB 要一个库名")
				}
				cmd.DB = s
				continue
			case name == "getCollection":
				s, ok := mongoOneString(args)
				if !ok {
					return mongoParseErr(p, "getCollection 要一个集合名")
				}
				cmd.Coll = mongoJoin(cmd.Coll, s)
				continue
			}
		}
		cmd.Calls = append(cmd.Calls, mongoCall{Name: name, Args: args})
	}
}

func mongoJoin(a, b string) string {
	if a == "" {
		return b
	}
	return a + "." + b
}

func mongoOneString(args []any) (string, bool) {
	if len(args) != 1 {
		return "", false
	}
	s, ok := args[0].(string)
	return s, ok && s != ""
}

// skip 跳过空白与注释。
func (p *mongoParser) skip() {
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			p.pos++
		case c == '/' && p.pos+1 < len(p.s) && p.s[p.pos+1] == '/':
			if i := strings.IndexByte(p.s[p.pos:], '\n'); i >= 0 {
				p.pos += i
			} else {
				p.pos = len(p.s)
			}
		case c == '/' && p.pos+1 < len(p.s) && p.s[p.pos+1] == '*':
			if i := strings.Index(p.s[p.pos+2:], "*/"); i >= 0 {
				p.pos += i + 4
			} else {
				p.pos = len(p.s)
			}
		default:
			return
		}
	}
}

func (p *mongoParser) eat(c byte) bool {
	p.skip()
	if p.pos < len(p.s) && p.s[p.pos] == c {
		p.pos++
		return true
	}
	return false
}

func mongoIdentByte(c byte, first bool) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || !first && c >= '0' && c <= '9'
}

func (p *mongoParser) ident() string {
	start := p.pos
	for p.pos < len(p.s) && mongoIdentByte(p.s[p.pos], p.pos == start) {
		p.pos++
	}
	return p.s[start:p.pos]
}

// args 读到 close 为止的逗号分隔的值(允许结尾逗号)。
func (p *mongoParser) args(close byte) ([]any, error) {
	var out []any
	for {
		if p.eat(close) {
			return out, nil
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		if p.eat(',') {
			continue
		}
		if p.eat(close) {
			return out, nil
		}
		return nil, mongoParseErr(p, "缺少逗号或右括号")
	}
}

func (p *mongoParser) value() (any, error) {
	p.skip()
	if p.pos >= len(p.s) {
		return nil, mongoParseErr(p, "缺少值")
	}
	switch c := p.s[p.pos]; {
	case c == '{':
		p.pos++
		return p.object()
	case c == '[':
		p.pos++
		vs, err := p.args(']')
		if err != nil {
			return nil, err
		}
		if vs == nil {
			return bson.A{}, nil // 空数组:nil 会被编码成 null
		}
		return bson.A(vs), nil
	case c == '\'' || c == '"':
		return p.str()
	case c == '/':
		return p.regex()
	case c == '-' || c == '+' || c == '.' || c >= '0' && c <= '9':
		return p.number()
	case mongoIdentByte(c, true):
		return p.word()
	}
	return nil, mongoParseErr(p, "认不出的值")
}

func (p *mongoParser) object() (any, error) {
	d := bson.D{}
	for {
		if p.eat('}') {
			return d, nil
		}
		p.skip()
		var key string
		if p.pos < len(p.s) && (p.s[p.pos] == '\'' || p.s[p.pos] == '"') {
			k, err := p.str()
			if err != nil {
				return nil, err
			}
			key = k.(string)
		} else if key = p.ident(); key == "" {
			// 数字键({0: …})也是合法的 JavaScript
			start := p.pos
			for p.pos < len(p.s) && p.s[p.pos] >= '0' && p.s[p.pos] <= '9' {
				p.pos++
			}
			if key = p.s[start:p.pos]; key == "" {
				return nil, mongoParseErr(p, "对象的键认不出")
			}
		}
		// 同一个键写两次:JavaScript 取后一个,服务器有的取前一个、有的报错。判定看的和服务器用的可能不是
		// 同一个值,一律不收。
		for _, e := range d {
			if e.Key == key {
				return nil, mongoParseErr(p, "对象里的键重复了")
			}
		}
		if !p.eat(':') {
			return nil, mongoParseErr(p, "键后面要有冒号")
		}
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		d = append(d, bson.E{Key: key, Value: v})
		if p.eat(',') {
			continue
		}
		if p.eat('}') {
			return d, nil
		}
		return nil, mongoParseErr(p, "缺少逗号或右花括号")
	}
}

func (p *mongoParser) str() (any, error) {
	q := p.s[p.pos]
	p.pos++
	var b strings.Builder
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		switch {
		case c == q:
			p.pos++
			return b.String(), nil
		case c == '\n':
			return nil, mongoParseErr(p, "字符串没有结束")
		case c == '\\' && p.pos+1 < len(p.s):
			p.pos++
			e := p.s[p.pos]
			p.pos++
			switch e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'v':
				b.WriteByte('\v')
			case '0':
				b.WriteByte(0)
			case 'u':
				if p.pos+4 > len(p.s) {
					return nil, mongoParseErr(p, `\u 后面要有 4 位十六进制`)
				}
				n, err := strconv.ParseUint(p.s[p.pos:p.pos+4], 16, 32)
				if err != nil {
					return nil, mongoParseErr(p, `\u 后面要有 4 位十六进制`)
				}
				p.pos += 4
				b.WriteRune(rune(n))
			case 'x':
				if p.pos+2 > len(p.s) {
					return nil, mongoParseErr(p, `\x 后面要有 2 位十六进制`)
				}
				n, err := strconv.ParseUint(p.s[p.pos:p.pos+2], 16, 8)
				if err != nil {
					return nil, mongoParseErr(p, `\x 后面要有 2 位十六进制`)
				}
				p.pos += 2
				b.WriteRune(rune(n))
			case '\n':
				// 续行
			default:
				b.WriteByte(e)
			}
		default:
			_, n := utf8.DecodeRuneInString(p.s[p.pos:])
			b.WriteString(p.s[p.pos : p.pos+n])
			p.pos += n
		}
	}
	return nil, mongoParseErr(p, "字符串没有结束")
}

func (p *mongoParser) regex() (any, error) {
	start := p.pos
	p.pos++
	var pat strings.Builder
	inClass := false
	for {
		if p.pos >= len(p.s) || p.s[p.pos] == '\n' {
			p.pos = start
			return nil, mongoParseErr(p, "正则没有结束")
		}
		c := p.s[p.pos]
		if c == '\\' && p.pos+1 < len(p.s) {
			pat.WriteString(p.s[p.pos : p.pos+2])
			p.pos += 2
			continue
		}
		p.pos++
		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		} else if c == '/' && !inClass {
			break
		}
		pat.WriteByte(c)
	}
	fl := p.pos
	for p.pos < len(p.s) && strings.IndexByte("gimsuy", p.s[p.pos]) >= 0 {
		p.pos++
	}
	return bson.Regex{Pattern: pat.String(), Options: strings.ReplaceAll(strings.ReplaceAll(p.s[fl:p.pos], "g", ""), "y", "")}, nil
}

func (p *mongoParser) number() (any, error) {
	start := p.pos
	if p.s[p.pos] == '-' || p.s[p.pos] == '+' {
		p.pos++
		p.skip()
		if w := p.ident(); w == "Infinity" {
			if p.s[start] == '-' {
				return math.Inf(-1), nil
			}
			return math.Inf(1), nil
		} else if w != "" {
			p.pos = start
			return nil, mongoParseErr(p, "认不出的数字")
		}
	}
	numStart := p.pos
	if strings.HasPrefix(p.s[p.pos:], "0x") || strings.HasPrefix(p.s[p.pos:], "0X") {
		p.pos += 2
		for p.pos < len(p.s) && strings.IndexByte("0123456789abcdefABCDEF", p.s[p.pos]) >= 0 {
			p.pos++
		}
		n, err := strconv.ParseInt(p.s[numStart+2:p.pos], 16, 64)
		if err != nil {
			return nil, mongoParseErr(p, "认不出的数字")
		}
		if p.s[start] == '-' {
			n = -n
		}
		return mongoInt(n), nil
	}
	for p.pos < len(p.s) && strings.IndexByte("0123456789.eE_", p.s[p.pos]) >= 0 ||
		p.pos > numStart && (p.s[p.pos] == '-' || p.s[p.pos] == '+') && (p.s[p.pos-1] == 'e' || p.s[p.pos-1] == 'E') {
		p.pos++
	}
	text := strings.ReplaceAll(p.s[numStart:p.pos], "_", "")
	if p.s[start] == '-' {
		text = "-" + text
	}
	if !strings.ContainsAny(text, ".eE") {
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return mongoInt(n), nil
		}
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil {
		p.pos = start
		return nil, mongoParseErr(p, "认不出的数字")
	}
	return f, nil
}

// mongoInt:整数字面量放得下 32 位就是 Int32(与 mongosh 一致),否则 Int64。
func mongoInt(n int64) any {
	if n >= math.MinInt32 && n <= math.MaxInt32 {
		return int32(n)
	}
	return n
}

// word:true / false / null 等,以及构造函数。
func (p *mongoParser) word() (any, error) {
	start := p.pos
	w := p.ident()
	switch w {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null", "undefined":
		return nil, nil
	case "NaN":
		return math.NaN(), nil
	case "Infinity":
		return math.Inf(1), nil
	case "new":
		p.skip()
		start = p.pos
		w = p.ident()
	}
	p.skip()
	if !p.eat('(') {
		p.pos = start
		return nil, mongoParseErr(p, "认不出的名字(不执行 JavaScript 表达式)")
	}
	args, err := p.args(')')
	if err != nil {
		return nil, err
	}
	v, ok := mongoConstruct(w, args)
	if !ok {
		p.pos = start
		return nil, mongoParseErr(p, w+"(…) 的写法认不出")
	}
	return v, nil
}

func mongoStrArg(args []any, i int) (string, bool) {
	if i >= len(args) {
		return "", false
	}
	s, ok := args[i].(string)
	return s, ok
}

func mongoNumArg(args []any, i int) (float64, bool) {
	if i >= len(args) {
		return 0, false
	}
	switch x := args[i].(type) {
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

func mongoConstruct(name string, args []any) (any, bool) {
	switch name {
	case "ObjectId":
		if len(args) == 0 {
			return bson.NewObjectID(), true
		}
		s, ok := mongoStrArg(args, 0)
		if !ok || len(args) != 1 {
			return nil, false
		}
		id, err := bson.ObjectIDFromHex(s)
		return id, err == nil
	case "ISODate", "Date":
		if len(args) == 0 {
			return bson.NewDateTimeFromTime(time.Now()), true
		}
		if f, ok := mongoNumArg(args, 0); ok && len(args) == 1 {
			return bson.DateTime(int64(f)), true
		}
		s, ok := mongoStrArg(args, 0)
		if !ok || len(args) != 1 {
			return nil, false
		}
		t, ok := mongoParseTime(s)
		return bson.NewDateTimeFromTime(t), ok
	case "NumberLong", "Long":
		if s, ok := mongoStrArg(args, 0); ok && len(args) == 1 {
			n, err := strconv.ParseInt(s, 10, 64)
			return n, err == nil
		}
		if f, ok := mongoNumArg(args, 0); ok && len(args) == 1 && f == math.Trunc(f) {
			return int64(f), true
		}
	case "NumberInt", "Int32":
		if s, ok := mongoStrArg(args, 0); ok && len(args) == 1 {
			n, err := strconv.ParseInt(s, 10, 32)
			return int32(n), err == nil
		}
		if f, ok := mongoNumArg(args, 0); ok && len(args) == 1 && f == math.Trunc(f) && f >= math.MinInt32 && f <= math.MaxInt32 {
			return int32(f), true
		}
	case "NumberDecimal", "Decimal128":
		s, ok := mongoStrArg(args, 0)
		if !ok {
			if f, isNum := mongoNumArg(args, 0); isNum {
				s, ok = strconv.FormatFloat(f, 'g', -1, 64), true
			}
		}
		if !ok || len(args) != 1 {
			return nil, false
		}
		d, err := bson.ParseDecimal128(s)
		return d, err == nil
	case "UUID":
		s, ok := mongoStrArg(args, 0)
		if !ok || len(args) != 1 {
			return nil, false
		}
		b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
		if err != nil || len(b) != 16 {
			return nil, false
		}
		return bson.Binary{Subtype: 4, Data: b}, true
	case "BinData":
		sub, ok1 := mongoNumArg(args, 0)
		s, ok2 := mongoStrArg(args, 1)
		if !ok1 || !ok2 || len(args) != 2 || sub < 0 || sub > 255 {
			return nil, false
		}
		b, err := base64.StdEncoding.DecodeString(s)
		return bson.Binary{Subtype: byte(sub), Data: b}, err == nil
	case "Timestamp":
		if len(args) == 1 {
			if d, ok := args[0].(bson.D); ok {
				var t, i float64
				for _, e := range d {
					f, _ := mongoNumArg([]any{e.Value}, 0)
					switch e.Key {
					case "t":
						t = f
					case "i":
						i = f
					}
				}
				return bson.Timestamp{T: uint32(t), I: uint32(i)}, true
			}
		}
		t, ok1 := mongoNumArg(args, 0)
		i, ok2 := mongoNumArg(args, 1)
		if len(args) == 0 {
			return bson.Timestamp{}, true
		}
		return bson.Timestamp{T: uint32(t), I: uint32(i)}, ok1 && ok2 && len(args) == 2
	case "MinKey":
		return bson.MinKey{}, len(args) == 0
	case "MaxKey":
		return bson.MaxKey{}, len(args) == 0
	case "RegExp":
		s, ok := mongoStrArg(args, 0)
		if !ok || len(args) > 2 {
			return nil, false
		}
		fl, _ := mongoStrArg(args, 1)
		return bson.Regex{Pattern: s, Options: strings.ReplaceAll(fl, "g", "")}, true
	}
	return nil, false
}

func mongoParseTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05Z0700",
		"2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ---------------------------------------------------------------- 取参数

// mongoDoc:参数是对象时返回它;没有参数时返回空对象;不是对象时 ok = false。
func mongoDocArg(args []any, i int) (bson.D, bool) {
	if i >= len(args) || args[i] == nil {
		return bson.D{}, true
	}
	d, ok := args[i].(bson.D)
	return d, ok
}

func mongoArrArg(args []any, i int) (bson.A, bool) {
	if i >= len(args) {
		return nil, false
	}
	a, ok := args[i].(bson.A)
	return a, ok
}

// mongoLookup:对象里某个键的值。
func mongoLookup(d bson.D, key string) (any, bool) {
	for _, e := range d {
		if e.Key == key {
			return e.Value, true
		}
	}
	return nil, false
}

// mongoWalk 遍历一个值里的所有键(深度优先)。fn 返回 false 时停止。
func mongoWalk(v any, fn func(key string, val any) bool) bool {
	switch x := v.(type) {
	case bson.D:
		for _, e := range x {
			if !fn(e.Key, e.Value) || !mongoWalk(e.Value, fn) {
				return false
			}
		}
	case bson.A:
		for _, e := range x {
			if !mongoWalk(e, fn) {
				return false
			}
		}
	}
	return true
}
