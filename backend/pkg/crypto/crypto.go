// Package crypto holds password hashing and the audit hash-chain helper.
package crypto

import (
	"crypto/sha256"
	"encoding/hex"

	"golang.org/x/crypto/bcrypt"
)

// HashCost 是新密码哈希的 bcrypt 强度。生产代码不得修改它;只有黑盒测试包在 TestMain 里调成
// bcrypt.MinCost —— 每个用例都要登录好几次,默认强度的比对在一千多个用例里累计好几分钟(#272)。
// 已存的哈希自带强度,比对不受它影响。
var HashCost = bcrypt.DefaultCost

// HashPassword returns a bcrypt hash.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), HashCost)
	return string(b), err
}

// CheckPassword reports whether pw matches the bcrypt hash.
func CheckPassword(hash, pw string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// ChainHash returns SHA256(prevHash + payload) for the tamper-proof audit chain.
func ChainHash(prevHash string, payload []byte) string {
	h := sha256.New()
	h.Write([]byte(prevHash))
	h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}
