//go:build !windows

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupRoot(t *testing.T) string {
	t.Helper()
	clearTestRoots()
	root := t.TempDir()
	setTestRoot('C', root)
	t.Cleanup(clearTestRoots)
	if err := os.MkdirAll(filepath.Join(root, "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestFileOpsReadWrite(t *testing.T) {
	root := setupRoot(t)
	fs := fileOps{}
	if err := os.WriteFile(filepath.Join(root, "work", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := fs.Read("C:/work/a.txt", 1024)
	if err != nil || res.Type != "file" || res.Size != 5 || res.SHA256 != hexSum([]byte("hello")) {
		t.Fatal(res, err)
	}
	if err := os.WriteFile(filepath.Join(root, "work", "big.bin"), bytes.Repeat([]byte("x"), 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Read("C:/work/big.bin", 50); err == nil {
		t.Fatal("上限超えを読めた")
	} else {
		wantCode(t, err, "too_large")
	}
	// フォルダ一覧
	dir, err := fs.Read("C:/work", 1024)
	if err != nil || dir.Type != "dir" || len(dir.Entries) != 2 {
		t.Fatal(dir, err)
	}

	// 新規作成(if_match 空)
	sha, n, err := fs.Write("C:/work/new.txt", []byte("one"), "")
	if err != nil || n != 3 || sha != hexSum([]byte("one")) {
		t.Fatal(err, sha, n)
	}
	// 既存に if_match 空 → conflict
	if _, _, err := fs.Write("C:/work/new.txt", []byte("two"), ""); err == nil {
		t.Fatal("既存を上書きできた")
	} else {
		wantCode(t, err, "conflict")
	}
	// 間違った if_match → conflict (中身は変わらない)
	if _, _, err := fs.Write("C:/work/new.txt", []byte("two"), strings.Repeat("0", 64)); err == nil {
		t.Fatal("古いハッシュで上書きできた")
	} else {
		wantCode(t, err, "conflict")
	}
	b, _ := os.ReadFile(filepath.Join(root, "work", "new.txt"))
	if string(b) != "one" {
		t.Fatal("失敗したのに中身が変わった")
	}
	// 正しい if_match → 上書き
	if _, _, err := fs.Write("C:/work/new.txt", []byte("two"), sha); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(root, "work", "new.txt"))
	if string(b) != "two" {
		t.Fatal("上書きされていない")
	}
	// 無いファイルに if_match あり → conflict
	if _, _, err := fs.Write("C:/work/none.txt", []byte("x"), sha); err == nil {
		t.Fatal("無いファイルを if_match で書けた")
	} else {
		wantCode(t, err, "conflict")
	}
	// 変な if_match 形式
	if _, _, err := fs.Write("C:/work/new.txt", []byte("x"), "zz"); err == nil {
		t.Fatal("変な if_match を通した")
	} else {
		wantCode(t, err, "bad_args")
	}
	// 変なパス
	if _, _, err := fs.Write("C:/work/CON", []byte("x"), ""); err == nil {
		wantCode(t, err, "path_mismatch")
	}
}

func TestFileOpsLinksAndMismatch(t *testing.T) {
	root := setupRoot(t)
	fs := fileOps{}
	os.WriteFile(filepath.Join(root, "work", "a.txt"), []byte("real"), 0o644)
	// フォルダへのシンボリックリンク(ジャンクション相当)
	os.Symlink(filepath.Join(root, "work"), filepath.Join(root, "link"))
	// ファイルへのシンボリックリンク
	os.Symlink(filepath.Join(root, "work", "a.txt"), filepath.Join(root, "work", "l.txt"))

	_, err := fs.Read("C:/link/a.txt", 1024)
	wantCode(t, err, "path_mismatch")
	_, err = fs.Read("C:/work/l.txt", 1024)
	wantCode(t, err, "path_mismatch")
	// 親がリンクなら書き込みも拒否(ファイルが作られないこと)
	_, _, err = fs.Write("C:/link/evil.txt", []byte("x"), "")
	wantCode(t, err, "path_mismatch")
	if _, statErr := os.Stat(filepath.Join(root, "work", "evil.txt")); statErr == nil {
		t.Fatal("リンク経由でファイルが作られた")
	}
	// 削除も拒否
	wantCode(t, fs.Delete("C:/link/a.txt"), "path_mismatch")
	// リンク自体は実パスが一致しないので消せない
	wantCode(t, fs.Delete("C:/work/l.txt"), "path_mismatch")
	// 通常のファイルは消せる
	if err := fs.Delete("C:/work/a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Read("C:/work/a.txt", 1024); err == nil {
		t.Fatal("消えていない")
	} else {
		wantCode(t, err, "not_found")
	}
}

func TestFileOpsDeleteDirectory(t *testing.T) {
	root := setupRoot(t)
	fs := fileOps{}
	os.MkdirAll(filepath.Join(root, "work", "empty"), 0o755)
	os.MkdirAll(filepath.Join(root, "work", "full"), 0o755)
	os.WriteFile(filepath.Join(root, "work", "full", "child.txt"), []byte("x"), 0o644)
	// 空でないフォルダは絶対に消さない
	err := fs.Delete("C:/work/full")
	wantCode(t, err, "conflict")
	if _, statErr := os.Stat(filepath.Join(root, "work", "full", "child.txt")); statErr != nil {
		t.Fatal("子ファイルが消えた")
	}
	if err := fs.Delete("C:/work/empty"); err != nil {
		t.Fatal(err)
	}
}

func TestFileOpsPushPull(t *testing.T) {
	root := setupRoot(t)
	fs := fileOps{}
	data := []byte("push-pull-data")
	os.WriteFile(filepath.Join(root, "work", "src.bin"), data, 0o644)
	f, size, err := fs.OpenPushSource("C:/work/src.bin", 1024)
	if err != nil || size != int64(len(data)) {
		t.Fatal(err, size)
	}
	got := make([]byte, size)
	if _, err := f.Read(got); err != nil || !bytes.Equal(got, data) {
		t.Fatal(err)
	}
	f.Close()
	if _, _, err := fs.OpenPushSource("C:/work/src.bin", 3); err == nil {
		t.Fatal("上限超え")
	} else {
		wantCode(t, err, "too_large")
	}
	if _, _, err := fs.OpenPushSource("C:/work", 1024); err == nil {
		t.Fatal("フォルダを送れた")
	} else {
		wantCode(t, err, "bad_args")
	}

	// Pull: 新規作成
	if err := fs.PrecheckPull("C:/work/out.bin", ""); err != nil {
		t.Fatal(err)
	}
	n, sha, err := fs.Pull("C:/work/out.bin", "", int64(len(data)), hexSum(data), bytes.NewReader(data))
	if err != nil || n != int64(len(data)) || sha != hexSum(data) {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "work", "out.bin"))
	if !bytes.Equal(b, data) {
		t.Fatal("中身が違う")
	}
	// 既存に if_match 空は拒否
	if err := fs.PrecheckPull("C:/work/out.bin", ""); err == nil {
		t.Fatal("PrecheckPull が既存を許した")
	} else {
		wantCode(t, err, "conflict")
	}
	// if_match が違うと拒否
	if err := fs.PrecheckPull("C:/work/out.bin", strings.Repeat("f", 64)); err == nil {
		wantCode(t, err, "conflict")
	}
	// 正しい if_match で置き換え
	newData := []byte("replaced")
	if err := fs.PrecheckPull("C:/work/out.bin", hexSum(data)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fs.Pull("C:/work/out.bin", hexSum(data), int64(len(newData)), hexSum(newData), bytes.NewReader(newData)); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(root, "work", "out.bin"))
	if string(b) != "replaced" {
		t.Fatal("置き換わっていない")
	}
	// 中身が壊れていたら書かずに失敗(新規ファイルは残らない)
	bad := bytes.Repeat([]byte("z"), 10)
	if _, _, err := fs.Pull("C:/work/bad.bin", "", 10, hexSum([]byte("different!")), bytes.NewReader(bad)); err == nil {
		t.Fatal("ハッシュ不一致を通した")
	} else {
		wantCode(t, err, "conflict")
	}
	if _, statErr := os.Stat(filepath.Join(root, "work", "bad.bin")); statErr == nil {
		t.Fatal("失敗したのにファイルが残った")
	}
	// 長さが足りない
	if _, _, err := fs.Pull("C:/work/short.bin", "", 100, "", bytes.NewReader([]byte("abc"))); err == nil {
		wantCode(t, err, "conflict")
	}
}
