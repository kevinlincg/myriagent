package syncproto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
)

// 金鑰一律 ECDSA P-256、SHA-256，簽章是 IEEE P1363（r‖s 共 64 位元組）；公鑰以 SPKI（DER）的 base64url 交換。

// MaxSpkiBytes：P-256 的 SPKI 是 91 位元組，留一點餘裕
const MaxSpkiBytes = 200

// GenerateKey 產生一把新的 P-256 私鑰
func GenerateKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// SPKI 是公鑰的 SPKI（DER）base64url
func SPKI(pub *ecdsa.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		panic(err) // P-256 的公鑰一定編得出來
	}
	return B64(der)
}

// ParseSPKI 解析 base64url 的 SPKI，必須是 P-256 的 ECDSA 公鑰、而且是正規編碼
func ParseSPKI(s string) (*ecdsa.PublicKey, error) {
	der, err := UnB64(s, MaxSpkiBytes)
	if err != nil {
		return nil, err
	}
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, err
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("不是 P-256 的公鑰")
	}
	if SPKI(pub) != s {
		return nil, errors.New("SPKI 不是正規編碼")
	}
	return pub, nil
}

// Sign 以 SHA-256 雜湊 data 後簽章，回 P1363（64 位元組）的 base64url
func Sign(priv *ecdsa.PrivateKey, data []byte) string {
	sum := sha256.Sum256(data)
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		panic(err)
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return B64(out)
}

// Verify 驗 P1363 簽章（sig 是 base64url，長度必須正好 64 位元組）
func Verify(pub *ecdsa.PublicKey, data []byte, sig string) bool {
	if pub == nil {
		return false
	}
	raw, err := UnB64(sig, 64)
	if err != nil || len(raw) != 64 {
		return false
	}
	sum := sha256.Sum256(data)
	r := new(big.Int).SetBytes(raw[:32])
	s := new(big.Int).SetBytes(raw[32:])
	return ecdsa.Verify(pub, sum[:], r, s)
}

// VerifySPKI：以 SPKI 字串的公鑰驗章（公鑰不合格一律 false）
func VerifySPKI(spki string, data []byte, sig string) bool {
	pub, err := ParseSPKI(spki)
	if err != nil {
		return false
	}
	return Verify(pub, data, sig)
}

// Fingerprint：裝置指紋（SPKI 的 SHA-256 取 Crockford 前 8 字，XXXX-XXXX）；配對時兩邊對照用
func Fingerprint(spki string) string { return fingerprint(spki, 8) }

// AnchorFingerprint：伺服器身分的指紋（16 字，XXXX-XXXX-XXXX-XXXX）；本機確認新身分時與伺服器主控台比對
func AnchorFingerprint(spki string) string { return fingerprint(spki, 16) }

func fingerprint(spki string, chars int) string {
	der, err := UnB64(spki, MaxSpkiBytes)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(der)
	text := CrockfordEncode(sum[:])
	parts := make([]string, 0, chars/4)
	for i := 0; i < chars; i += 4 {
		parts = append(parts, text[i:i+4])
	}
	return strings.Join(parts, "-")
}

// MarshalPrivateKey 把私鑰存成 PKCS#8 PEM
func MarshalPrivateKey(priv *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// ParsePrivateKey 讀 PKCS#8 PEM 的 P-256 私鑰
func ParsePrivateKey(b []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("不是 PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := k.(*ecdsa.PrivateKey)
	if !ok || priv.Curve != elliptic.P256() {
		return nil, errors.New("不是 P-256 的私鑰")
	}
	return priv, nil
}

// SpkiSHA256 是憑證公鑰（SPKI DER）的 SHA-256 base64url：Hello 的 observedSpkiSha256 與伺服器這條 TLS 連線的葉憑證比對
func SpkiSHA256(spkiDER []byte) string {
	sum := sha256.Sum256(spkiDER)
	return B64(sum[:])
}
