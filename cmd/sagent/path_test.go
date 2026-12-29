package main

import "testing"

func TestValidatePath(t *testing.T) {
	good := map[string]string{
		`C:/work/a.txt`:       "C:/work/a.txt",
		`c:\work\a.txt`:       "C:/work/a.txt",
		`C:/work/a b.txt`:     "C:/work/a b.txt",
		`C:/work/console.txt`: "C:/work/console.txt",
		`C:/work/COM10.log`:   "C:/work/COM10.log",
		`C:/work/`:            "C:/work",
		`C:/`:                 "C:/",
		`D:/資料/メモ.txt`:        "D:/資料/メモ.txt",
	}
	for in, want := range good {
		got, err := ValidatePath(in)
		if err != nil || got != want {
			t.Errorf("ValidatePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"", `work/a.txt`, `/work/a.txt`, `\\server\share\a.txt`, `C:work\a.txt`, `C:/work/../x`, `C:/work/./x`,
		`C:/work/a.`, `C:/work/a `, `C:/work/CON`, `C:/work/con.txt`, `C:/work/COM1`, `C:/work/lpt9.log`, `C:/work/NUL`,
		`C:/work/COM1 .txt`, `C:/work/a:stream`, `C:/work/a*`, `C:/work/a?`, `C:/work/a"b`, `C:/work/a<b`, `C:/work/a|b`,
		"C:/work/a\x01b", "C:/work/a\x7fb", `C:/work//a`, "C:/" + string(make([]byte, 5000)),
	} {
		if _, err := ValidatePath(bad); err == nil {
			t.Errorf("拒否すべき: %q", bad)
		}
	}
}

func TestPathHelpers(t *testing.T) {
	if !EqualFoldPath(`C:/Work/A.TXT`, `c:\work\a.txt`) {
		t.Error("大文字小文字を除いて一致するはず")
	}
	if EqualFoldPath(`C:/work/a.txt`, `C:/work/b.txt`) {
		t.Error("別のファイル")
	}
	if ParentPath("C:/work/a/b.txt") != "C:/work/a" || ParentPath("C:/work") != "C:/" || ParentPath("C:/") != "" {
		t.Error("ParentPath")
	}
	if BaseName("C:/work/a.txt") != "a.txt" || BaseName("C:/") != "" {
		t.Error("BaseName")
	}
}

func TestKeys(t *testing.T) {
	vks, err := parseKeys([]string{"ctrl", "shift", "esc"})
	if err != nil || len(vks) != 3 || vks[0] != 0x11 || vks[1] != 0x10 || vks[2] != 0x1B {
		t.Fatal(vks, err)
	}
	vks, err = parseKeys([]string{"ctrl+c"})
	if err != nil || len(vks) != 2 || vks[0] != 0x11 || vks[1] != 'C' {
		t.Fatal(vks, err)
	}
	if v, ok := resolveKey("f12"); !ok || v != 0x7B {
		t.Fatal("f12")
	}
	if _, err := parseKeys([]string{"nope"}); err == nil {
		t.Fatal("知らないキー名を通した")
	}
	if _, err := parseKeys(nil); err == nil {
		t.Fatal("空の keys を通した")
	}
}
