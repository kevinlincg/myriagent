package hubserver

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// identity 是伺服器身分金鑰（ECDSA P-256）：Hello 的 hubSig 與遠端指令的信封都用它簽；電腦配對時釘選它的公鑰。
// 存在 <資料夾>/identity/hub-identity.pem（0600）；輪換時舊的留成 hub-identity.prev.pem，輪換聲明存在 rotation.json。
type identity struct {
	mu       sync.RWMutex
	dir      string
	priv     *ecdsa.PrivateKey
	spki     string
	rotation *syncproto.Rotation
}

func identityDir(data string) string { return filepath.Join(data, "identity") }

func loadIdentity(data string, create bool) (*identity, error) {
	dir := identityDir(data)
	file := filepath.Join(dir, "hub-identity.pem")
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) && create {
		priv, err := syncproto.GenerateKey()
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(file, syncproto.MarshalPrivateKey(priv), 0o600); err != nil {
			return nil, err
		}
		b = syncproto.MarshalPrivateKey(priv)
	} else if err != nil {
		return nil, err
	}
	priv, err := syncproto.ParsePrivateKey(b)
	if err != nil {
		return nil, err
	}
	id := &identity{dir: dir, priv: priv, spki: syncproto.SPKI(&priv.PublicKey)}
	if rb, err := os.ReadFile(filepath.Join(dir, "rotation.json")); err == nil {
		var r syncproto.Rotation
		if json.Unmarshal(rb, &r) == nil && r.NewSpki == id.spki {
			id.rotation = &r
		}
	}
	return id, nil
}

func (id *identity) Sign(data []byte) string {
	id.mu.RLock()
	defer id.mu.RUnlock()
	return syncproto.Sign(id.priv, data)
}

func (id *identity) SPKI() string {
	id.mu.RLock()
	defer id.mu.RUnlock()
	return id.spki
}

func (id *identity) Key() *ecdsa.PrivateKey {
	id.mu.RLock()
	defer id.mu.RUnlock()
	return id.priv
}

func (id *identity) Rotation() *syncproto.Rotation {
	id.mu.RLock()
	defer id.mu.RUnlock()
	return id.rotation
}

// Fingerprint 是給人在主控台比對的 16 字指紋
func (id *identity) Fingerprint() string { return syncproto.AnchorFingerprint(id.SPKI()) }

// rotateIdentity 產生新的身分金鑰與輪換聲明（舊私鑰簽）；之後的 Hello 都附上這份聲明，電腦重連時自動改釘
func rotateIdentity(data string) (oldFP, newFP string, err error) {
	old, err := loadIdentity(data, false)
	if err != nil {
		return "", "", err
	}
	priv, err := syncproto.GenerateKey()
	if err != nil {
		return "", "", err
	}
	newSpki := syncproto.SPKI(&priv.PublicKey)
	rot := syncproto.Rotation{OldSpki: old.spki, NewSpki: newSpki, Sig: syncproto.Sign(old.priv, syncproto.RotationPayload(old.spki, newSpki))}
	dir := identityDir(data)
	if err := writeFileAtomic(filepath.Join(dir, "hub-identity.prev."+time.Now().Format("20060102-150405")+".pem"), syncproto.MarshalPrivateKey(old.priv), 0o600); err != nil {
		return "", "", err
	}
	rb, _ := json.MarshalIndent(rot, "", "  ")
	if err := writeFileAtomic(filepath.Join(dir, "rotation.json"), rb, 0o600); err != nil {
		return "", "", err
	}
	if err := writeFileAtomic(filepath.Join(dir, "hub-identity.pem"), syncproto.MarshalPrivateKey(priv), 0o600); err != nil {
		return "", "", err
	}
	return syncproto.AnchorFingerprint(old.spki), syncproto.AnchorFingerprint(newSpki), nil
}

// writeFileAtomic 先寫暫存檔再改名（當機時不會留下寫一半的檔）
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	_ = tmp.Close()
	if err := os.Chmod(name, perm); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}
