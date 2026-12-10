package gateway

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"aegisdb/internal/apimsg"
	"aegisdb/pkg/sqlutil"
)

// 解析器里每一种"认不出"的原因都映射成了走文案表的句子(#387)。
func TestDMLReason_EveryFormatMapped(t *testing.T) {
	var src []byte
	for _, f := range []string{"../../pkg/sqlutil/dml.go", "../../pkg/sqlutil/dml_insert.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src = append(src, b...)
	}
	for _, m := range regexp.MustCompile(`unsupported\("([^"]*)"`).FindAllStringSubmatch(string(src), -1) {
		f := m[1]
		args := make([]any, strings.Count(f, "%s"))
		for i := range args {
			args[i] = "x"
		}
		u := &sqlutil.ErrDMLUnsupported{Format: f, Args: args}
		err := dmlReason(u)
		ref := apimsg.RefOf(err)
		if ref == nil || ref.Code == apimsg.Code("%s") {
			t.Errorf("原因没有映射到文案表: %q", f)
		}
	}
	// 外层句子带上里层的 ref:英文界面整句可译
	_, err := RollbackPlan("MySQL 8.0", "UPDATE a, b SET a.x = 1")
	if ref := apimsg.RefOf(err); ref == nil || len(ref.Parts) == 0 || ref.Parts[0].Code == apimsg.Raw {
		t.Errorf("认不出的写法应整句可译: %+v", ref)
	}
}
