package main

import (
	"errors"
	"os"
	"path/filepath"
)

// tokenStore は端末トークンを暗号化して保存する。Windows では DPAPI、
// それ以外(テスト)では差し替えた関数を使う。トークンはログにもエラーにも出さない。
type tokenStore struct {
	path string
	seal func([]byte) ([]byte, error)
	open func([]byte) ([]byte, error)
}

func (s tokenStore) save(token string) error {
	if token == "" {
		return errors.New("空のトークンは保存しません")
	}
	sealed, err := s.seal([]byte(token))
	if err != nil {
		return errors.New("トークンを暗号化できません")
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("保存先フォルダを作れません")
	}
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return errors.New("一時ファイルを作れません")
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return errors.New("トークンを書けません")
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	// 一時ファイルはフォルダの Users:(RX) を継承するので、暗号文を書く前に
	// 管理者/SYSTEM 限定 ACL にする (rename 後もその ACL が残る)。
	if err := restrictSecretFile(tmpName); err != nil {
		return errors.New("トークンを保護できません")
	}
	f, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return errors.New("トークンを書けません")
	}
	if _, err := f.Write(sealed); err != nil {
		_ = f.Close()
		return errors.New("トークンを書けません")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return errors.New("トークンを書けません")
	}
	if err := f.Close(); err != nil {
		return errors.New("トークンを書けません")
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, s.path); err != nil {
		return errors.New("トークンを置き換えられません")
	}
	ok = true
	return nil
}

func (s tokenStore) load() (string, error) {
	b, err := os.ReadFile(s.path)
	if err != nil {
		return "", err
	}
	plain, err := s.open(b)
	if err != nil || len(plain) == 0 {
		return "", errors.New("端末トークンを復号できません")
	}
	return string(plain), nil
}

func (s tokenStore) remove() error {
	err := os.Remove(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
