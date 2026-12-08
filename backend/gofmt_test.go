// Package backend_test 只放全仓级的检查。
package backend_test

import (
	"bytes"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 后端的 Go 文件都要经过 gofmt(#311)。仓库没有 CI,大家都跑 go test,所以放在这里。
// third_party 是外部代码,不改它的格式。
//
// 以 go.mod 指定的工具链为准:机器上 PATH 里的 gofmt 可能是更老的 Go 带的,格式规则不完全一样。
// 用 $(go env GOROOT)/bin/gofmt,或 go fmt(它用当前工具链的 gofmt)。
func TestGofmt(t *testing.T) {
	var bad []string
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == "third_party" || strings.HasPrefix(d.Name(), ".") && path != "." {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out, err := format.Source(src)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			return nil
		}
		if !bytes.Equal(src, out) {
			bad = append(bad, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Errorf("这些文件没有 gofmt(在 backend 下执行 $(go env GOROOT)/bin/gofmt -w 文件名):\n  %s", strings.Join(bad, "\n  "))
	}
}
