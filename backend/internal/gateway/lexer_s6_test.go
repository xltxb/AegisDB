package gateway

import "testing"

// Cosmos DB 查询的词法认反斜杠转义(#357):与 cosmosDialect.Split 的口径一致。
func TestCosmos_QueryLexBackslash(t *testing.T) {
	toks, err := lexTokens(`x.note = 'a\'b' AND x.k = "c\"d"`, true)
	if err != nil {
		t.Fatal(err)
	}
	var strs []string
	for _, tk := range toks {
		if tk.kind == 's' || tk.kind == 'i' {
			strs = append(strs, tk.text)
		}
	}
	if len(strs) != 2 || strs[0] != `a'b` || strs[1] != `c"d` {
		t.Fatalf("字符串应按反斜杠转义读出: %q", strs)
	}
	// 反斜杠转义的引号不结束字符串:后面的 x.userId = … 在字符串里,不是过滤条件。
	q, err := cosmosParseQuery(`SELECT * FROM c x WHERE x.note = 'a\' AND x.userId = \'u1'`)
	if err != nil {
		t.Fatal(err)
	}
	if cosmosKeyed(q, []string{"/userId"}) {
		t.Error("字符串里的 x.userId 不应算按分区键过滤")
	}
}

// 按分区键过滤只认 别名.路径 = 字面量或参数 / IN (字面量或参数…),且处在最外层 AND 链里(#357)。
func TestCosmos_KeyedStrict(t *testing.T) {
	for _, c := range []struct {
		q    string
		want bool
	}{
		{`SELECT * FROM c x WHERE x.userId = 'u1'`, true},
		{`SELECT * FROM c x WHERE x.userId = @u`, true},
		{`SELECT * FROM c x WHERE x.userId = -3 AND x.b > 1`, true},
		{`SELECT * FROM c x WHERE x.b > 1 AND x.userId IN ('a', @b, 3) ORDER BY x.b`, true},
		{`SELECT * FROM c x WHERE x.userId = x.userId`, false},
		{`SELECT * FROM c x WHERE x.userId IN (x.userId)`, false},
		{`SELECT * FROM c x WHERE x.userId IN ('a', x.userId)`, false},
		{`SELECT * FROM c x WHERE x.userId = 'u1' ?? true`, false},
		{`SELECT * FROM c x WHERE x.userId = 'u1' ? true : true`, false},
		{`SELECT * FROM c x WHERE x.userId = 'u1' = false`, false},
		{`SELECT * FROM c x WHERE true ?? x.userId = 'u1'`, false},
		{`SELECT * FROM c x WHERE (x.userId = 'u1' OR true)`, false},
	} {
		q, err := cosmosParseQuery(c.q)
		if err != nil {
			t.Fatal(c.q, err)
		}
		if got := cosmosKeyed(q, []string{"/userId"}); got != c.want {
			t.Errorf("%s: 应为 %v,实际 %v", c.q, c.want, got)
		}
	}
}

// Cassandra 的数字词法不吞 -(#357):1--注释 里的注释不是数字的一部分;UUID 与指数照旧是一个词。
func TestCQL_NumberLexer(t *testing.T) {
	for in, want := range map[string][]string{
		"1--x = 2\n":                           {"1"},
		"123e4567-e89b-12d3-a456-426614174000": {"123e4567-e89b-12d3-a456-426614174000"},
		"1e-5":                                 {"1e-5"},
		"2.5E+3":                               {"2.5E+3"},
		"3-1":                                  {"3", "-", "1"},
	} {
		toks, err := cqlTokens(in)
		if err != nil {
			t.Fatal(in, err)
		}
		var got []string
		for _, tk := range toks {
			got = append(got, tk.text)
		}
		if len(got) != len(want) {
			t.Errorf("%q: 应为 %q,实际 %q", in, want, got)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%q: 应为 %q,实际 %q", in, want, got)
				break
			}
		}
	}
}
