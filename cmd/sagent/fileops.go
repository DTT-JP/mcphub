package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Windows 固有の3つの関数は final_windows.go / final_other.go にある:
//   osPathOf(norm) (OS path)            … 検証済みの Windows パスを OS のパスへ
//   winPathOf(osPath) (Windows path)    … OS の実パスを比較用の Windows パスへ
//   finalPathOf(f *os.File) (OS path)   … 開いたハンドルの最終パス(リンク・ジャンクション・8.3を解決済み)

type fileOps struct{}

type dirEntry struct {
	Name     string `json:"name"`
	Dir      bool   `json:"dir"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

type readResult struct {
	Type       string     `json:"type"`
	Entries    []dirEntry `json:"entries,omitempty"`
	Size       int64      `json:"size,omitempty"`
	SHA256     string     `json:"sha256,omitempty"`
	DataBase64 string     `json:"data_base64,omitempty"`
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func validSHAFormat(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// checkFinal は実パスが要求されたパスと大文字小文字を除いて一致するか確認する。
func checkFinal(norm, finalOS string) error {
	w, err := winPathOf(finalOS)
	if err != nil || !EqualFoldPath(norm, w) {
		return jobErr("path_mismatch", "実パスが指定と一致しません(リンク・ジャンクション・短縮名など)")
	}
	return nil
}

// openVerified は既存のファイルまたはフォルダを開き、実パスを確認して返す。
func (fileOps) openVerified(norm string) (*os.File, string, error) {
	osP, err := osPathOf(norm)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(osP)
	if err != nil {
		switch {
		case os.IsNotExist(err):
			return nil, "", jobErr("not_found", "見つかりません")
		case os.IsPermission(err):
			return nil, "", jobErr("permission_denied", "権限がありません")
		}
		return nil, "", jobErr("io_error", "開けません")
	}
	fp, err := finalPathOf(f)
	if err == nil {
		err = checkFinal(norm, fp)
	}
	if err != nil {
		f.Close()
		if _, ok := err.(*jobError); ok {
			return nil, "", err
		}
		return nil, "", jobErr("io_error", "実パスを確認できません")
	}
	return f, fp, nil
}

// verifiedParent は親フォルダの実パスを確認し、母集団の OS パスを返す。
func (fs fileOps) verifiedParent(norm string) (string, error) {
	parent := ParentPath(norm)
	if parent == "" {
		return "", jobErr("bad_args", "ドライブのルートはファイルにできません")
	}
	f, _, err := fs.openVerified(parent)
	if err != nil {
		return "", err
	}
	f.Close()
	osP, err := osPathOf(norm)
	if err != nil {
		return "", err
	}
	return osP, nil
}

// Read は file_read。フォルダなら一覧、ファイルなら中身(上限 maxBytes)。
func (fs fileOps) Read(rawPath string, maxBytes int64) (*readResult, error) {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return nil, err
	}
	f, _, err := fs.openVerified(norm)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, jobErr("io_error", "情報を取れません")
	}
	if st.IsDir() {
		entries, err := f.ReadDir(2000)
		if err != nil {
			return nil, jobErr("io_error", "一覧を取れません")
		}
		out := &readResult{Type: "dir", Entries: []dirEntry{}}
		for _, e := range entries {
			info, _ := e.Info()
			d := dirEntry{Name: e.Name(), Dir: e.IsDir()}
			if info != nil {
				d.Size = info.Size()
				d.Modified = info.ModTime().UTC().Format(time.RFC3339)
			}
			out.Entries = append(out.Entries, d)
		}
		return out, nil
	}
	if st.Size() > maxBytes {
		return nil, jobErr("too_large", "ファイルが大きすぎます")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, jobErr("io_error", "読めません")
	}
	if int64(len(data)) > maxBytes {
		return nil, jobErr("too_large", "ファイルが大きすぎます")
	}
	return &readResult{Type: "file", Size: int64(len(data)), SHA256: hexSum(data), DataBase64: b64(data)}, nil
}

// Write は file_write。ifMatch が空なら新規作成のみ、あれば今の SHA-256 と一致するときだけアトミックに上書きする。
func (fs fileOps) Write(rawPath string, data []byte, ifMatch string) (string, int64, error) {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return "", 0, err
	}
	ifMatch = strings.ToLower(ifMatch)
	if ifMatch != "" && !validSHAFormat(ifMatch) {
		return "", 0, jobErr("bad_args", "if_match の形式が違います")
	}
	osP, err := fs.verifiedParent(norm)
	if err != nil {
		return "", 0, err
	}
	existed := false
	if _, statErr := os.Lstat(osP); statErr == nil {
		existed = true
	} else if !os.IsNotExist(statErr) {
		return "", 0, jobErr("io_error", "確認できません")
	}
	if existed {
		if ifMatch == "" {
			return "", 0, jobErr("conflict", "既にファイルがあります(新規作成のみ)")
		}
		f, _, err := fs.openVerified(norm)
		if err != nil {
			return "", 0, err
		}
		st, _ := f.Stat()
		if st == nil || st.IsDir() {
			f.Close()
			return "", 0, jobErr("conflict", "フォルダには書けません")
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			f.Close()
			return "", 0, jobErr("io_error", "読めません")
		}
		f.Close()
		if hex.EncodeToString(h.Sum(nil)) != ifMatch {
			return "", 0, jobErr("conflict", "上書き前のSHA-256が一致しません")
		}
		// 同じフォルダに一時ファイルを書いてから置き換える
		tmp, err := os.CreateTemp(filepath.Dir(osP), ".mcphub-*")
		if err != nil {
			return "", 0, jobErr("io_error", "一時ファイルを作れません")
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(data); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return "", 0, jobErr("io_error", "書けません")
		}
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return "", 0, jobErr("io_error", "書けません")
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return "", 0, jobErr("io_error", "書けません")
		}
		if err := os.Rename(tmpName, osP); err != nil {
			os.Remove(tmpName)
			return "", 0, jobErr("io_error", "置き換えできません")
		}
		return hexSum(data), int64(len(data)), nil
	}
	if ifMatch != "" {
		return "", 0, jobErr("conflict", "ファイルがありません")
	}
	f, err := os.OpenFile(osP, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return "", 0, jobErr("conflict", "既にファイルがあります(新規作成のみ)")
		}
		return "", 0, jobErr("io_error", "作れません")
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(osP)
		return "", 0, jobErr("io_error", "書けません")
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(osP)
		return "", 0, jobErr("io_error", "書けません")
	}
	if f.Close() != nil {
		os.Remove(osP)
		return "", 0, jobErr("io_error", "書けません")
	}
	return hexSum(data), int64(len(data)), nil
}

// Delete は file_delete。空でないフォルダは絶対に消さない。
func (fs fileOps) Delete(rawPath string) error {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return err
	}
	if norm == strings.ToUpper(norm[:1])+":/" { // ドライブのルート
		return jobErr("conflict", "ドライブのルートは消せません")
	}
	f, _, err := fs.openVerified(norm)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return jobErr("io_error", "情報を取れません")
	}
	osP, _ := osPathOf(norm)
	if st.IsDir() {
		entries, rerr := f.ReadDir(1)
		f.Close()
		if rerr != nil && rerr != io.EOF { // 空フォルダだと io.EOF が返る
			return jobErr("io_error", "一覧を取れません")
		}
		if len(entries) > 0 {
			return jobErr("conflict", "空でないフォルダは削除しません")
		}
		if err := deleteFileByVerifiedPath(osP); err != nil {
			if _, ok := err.(*jobError); ok {
				return err
			}
			return jobErr("io_error", "削除できません")
		}
		return nil
	}
	f.Close()
	if err := deleteFileByVerifiedPath(osP); err != nil {
		if _, ok := err.(*jobError); ok {
			return err
		}
		return jobErr("io_error", "削除できません")
	}
	return nil
}

// OpenPushSource は file_push で送るファイルを開く(実パス確認済み)。
func (fs fileOps) OpenPushSource(rawPath string, maxBytes int64) (*os.File, int64, error) {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return nil, 0, err
	}
	f, _, err := fs.openVerified(norm)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, jobErr("io_error", "情報を取れません")
	}
	if st.IsDir() {
		f.Close()
		return nil, 0, jobErr("bad_args", "フォルダは送れません")
	}
	if maxBytes > 0 && st.Size() > maxBytes {
		f.Close()
		return nil, 0, jobErr("too_large", "転送の上限を超えます")
	}
	return f, st.Size(), nil
}

// PrecheckPull はダウンロードの前に保存先の条件(実パスの確認と if_match)を確かめる。
func (fs fileOps) PrecheckPull(rawPath, ifMatch string) error {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return err
	}
	ifMatch = strings.ToLower(ifMatch)
	if ifMatch != "" && !validSHAFormat(ifMatch) {
		return jobErr("bad_args", "if_match の形式が違います")
	}
	osP, err := fs.verifiedParent(norm)
	if err != nil {
		return err
	}
	if _, statErr := os.Lstat(osP); statErr != nil {
		if os.IsNotExist(statErr) {
			if ifMatch != "" {
				return jobErr("conflict", "ファイルがありません")
			}
			return nil
		}
		return jobErr("io_error", "確認できません")
	}
	if ifMatch == "" {
		return jobErr("conflict", "既にファイルがあります(新規作成のみ)")
	}
	f, _, err := fs.openVerified(norm)
	if err != nil {
		return err
	}
	defer f.Close()
	st, _ := f.Stat()
	if st == nil || st.IsDir() {
		return jobErr("conflict", "フォルダには書けません")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return jobErr("io_error", "読めません")
	}
	if hex.EncodeToString(h.Sum(nil)) != ifMatch {
		return jobErr("conflict", "上書き前のSHA-256が一致しません")
	}
	return nil
}

// Pull は file_pull。検証した保存先へストリームで書き、サイズと SHA-256 を照合する。
func (fs fileOps) Pull(rawPath, ifMatch string, expectedSize int64, expectedSHA string, r io.Reader) (int64, string, error) {
	norm, err := ValidatePath(rawPath)
	if err != nil {
		return 0, "", err
	}
	ifMatch = strings.ToLower(ifMatch)
	if ifMatch != "" && !validSHAFormat(ifMatch) {
		return 0, "", jobErr("bad_args", "if_match の形式が違います")
	}
	osP, err := fs.verifiedParent(norm)
	if err != nil {
		return 0, "", err
	}
	existed := false
	if _, statErr := os.Lstat(osP); statErr == nil {
		existed = true
	} else if !os.IsNotExist(statErr) {
		return 0, "", jobErr("io_error", "確認できません")
	}
	if existed {
		if ifMatch == "" {
			return 0, "", jobErr("conflict", "既にファイルがあります(新規作成のみ)")
		}
		f, _, err := fs.openVerified(norm)
		if err != nil {
			return 0, "", err
		}
		st, _ := f.Stat()
		if st == nil || st.IsDir() {
			f.Close()
			return 0, "", jobErr("conflict", "フォルダには書けません")
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			f.Close()
			return 0, "", jobErr("io_error", "読めません")
		}
		f.Close()
		if hex.EncodeToString(h.Sum(nil)) != ifMatch {
			return 0, "", jobErr("conflict", "上書き前のSHA-256が一致しません")
		}
	} else if ifMatch != "" {
		return 0, "", jobErr("conflict", "ファイルがありません")
	}
	var dst *os.File
	var tmpName string
	if existed {
		dst, err = os.CreateTemp(filepath.Dir(osP), ".mcphub-*")
		if err == nil {
			tmpName = dst.Name()
		}
	} else {
		dst, err = os.OpenFile(osP, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil && os.IsExist(err) {
			return 0, "", jobErr("conflict", "既にファイルがあります(新規作成のみ)")
		}
	}
	if err != nil {
		return 0, "", jobErr("io_error", "書けません")
	}
	h := sha256.New()
	limit := expectedSize + 1
	if expectedSize < 0 {
		limit = 1 << 62
	}
	n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(r, limit))
	if copyErr == nil {
		copyErr = dst.Sync()
	}
	if closeErr := dst.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		os.Remove(dst.Name())
		return 0, "", jobErr("io_error", "受信に失敗しました")
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if n != expectedSize || (expectedSHA != "" && !strings.EqualFold(sum, expectedSHA)) {
		os.Remove(dst.Name())
		return 0, "", jobErr("conflict", "受信した内容が一致しません")
	}
	if existed {
		if err := os.Rename(tmpName, osP); err != nil {
			os.Remove(tmpName)
			return 0, "", jobErr("io_error", "置き換えできません")
		}
	}
	return n, sum, nil
}
