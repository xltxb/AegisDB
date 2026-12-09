package rollback

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"aegisdb/pkg/crypto"
)

func TestValue_RoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 9, 10, 11, 12, 123456789, time.FixedZone("x", 8*3600))
	for _, v := range []any{nil, int64(-9007199254740993), uint64(18446744073709551615), 3.14, "中文'\"", []byte{0, 1, 255}, ts, true} {
		val, err := Of(v)
		if err != nil {
			t.Fatal(err)
		}
		back, err := val.Go()
		if err != nil {
			t.Fatal(err)
		}
		switch x := v.(type) {
		case []byte:
			if string(back.([]byte)) != string(x) {
				t.Errorf("%v → %v", v, back)
			}
		case time.Time:
			if !back.(time.Time).Equal(x) {
				t.Errorf("%v → %v", v, back)
			}
		default:
			if back != v {
				t.Errorf("%#v → %#v", v, back)
			}
		}
	}
	if d, _ := Of(big.NewRat(1, 4)); d.K != "d" {
		t.Errorf("十进制应按文本存: %+v", d)
	}
	if _, err := Of(struct{}{}); err == nil {
		t.Error("认不出的类型应报错")
	}
	a, _ := Of(int64(1))
	b, _ := Of("1")
	if a.Equal(b) {
		t.Error("种类不同的值不相等")
	}
}

func TestSealOpen(t *testing.T) {
	crypto.SetSecretKey("test-secret")
	v, _ := Of("x")
	s := &Snapshot{Engine: "MySQL", Table: "t", Verb: "DELETE", Columns: []string{"id"}, PK: []string{"id"}, Pre: [][]Value{{v}}}
	sealed, err := Seal(s, "file-a")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(sealed, "file-a")
	if err != nil || got.Table != "t" || got.Version != FormatVersion || !got.Pre[0][0].Equal(v) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := Open(sealed, "file-b"); !errors.Is(err, ErrTampered) {
		t.Error("换了文件 ID 应打不开")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := Open(sealed, "file-a"); !errors.Is(err, ErrTampered) {
		t.Error("改动过的文件应打不开")
	}
}
