// Windows のパスを厳密に扱うための共通コード(OS非依存。Linuxのテストで検証する)。
//
// Hub から来るパスは "C:/work/a.txt" の形。次のものはすべて拒否する:
//   - ドライブ以外の形式(UNC、相対パス、デバイス名パス)
//   - .. / . の要素、空の要素
//   - 予約名(CON, PRN, AUX, NUL, COM1..9, LPT1..9。拡張子付き・末尾空白付き・小文字も)
//   - 末尾のドットや空白、代替データストリーム(:)、ワイルドカードや制御文字
//
// さらに実ファイルを開いたあと、OS の最終パス(リンク・ジャンクション・8.3形式を解決済み)と
// 大文字小文字を除いて一致しなければ path_mismatch にする(fileops.go)。
package main

import (
	"errors"
	"strings"
	"unicode"
)

const maxPathLen = 4096

var errBadPath = &jobError{Code: "path_mismatch", Message: "パスが不正です"}

// reservedWindowsName は Windows の予約デバイス名かどうかを見る。
func reservedWindowsName(seg string) bool {
	base := seg
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9' {
		return true
	}
	// COM¹ などの上付き数字は Windows では COM1 と同じ扱い (UTF-8 では2バイトなので rune で判定)
	runes := []rune(base)
	if len(runes) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		switch runes[3] {
		case '¹', '²', '³':
			return true
		}
	}
	return false
}

// ValidatePath は Windows のドライブパスを検証し、"/" 区切りの正規形を返す。
func ValidatePath(p string) (string, error) {
	if p == "" || len(p) > maxPathLen {
		return "", errBadPath
	}
	for _, r := range p {
		if r == 0 || r < 0x20 || r == 0x7f {
			return "", errBadPath
		}
		if unicode.IsControl(r) {
			return "", errBadPath
		}
	}
	p = strings.ReplaceAll(p, `\`, "/")
	if len(p) < 3 || !isDriveLetter(p[0]) || p[1] != ':' || p[2] != '/' {
		return "", errBadPath
	}
	rest := p[3:]
	rest = strings.TrimRight(rest, "/")
	norm := strings.ToUpper(p[:1]) + ":/" + rest
	if rest == "" {
		return norm, nil // ドライブのルート
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errBadPath
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", errBadPath
		}
		if strings.ContainsAny(seg, `<>:"|?*`) {
			return "", errBadPath
		}
		if reservedWindowsName(seg) {
			return "", errBadPath
		}
	}
	return norm, nil
}

func isDriveLetter(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

// EqualFoldPath は 2 つのパスを、区切りの向きと大文字小文字を無視して比べる。
func EqualFoldPath(a, b string) bool {
	return strings.EqualFold(strings.ReplaceAll(a, `\`, "/"), strings.ReplaceAll(b, `\`, "/"))
}

// ParentPath は親フォルダを返す。ルート("C:/")の親はない。
func ParentPath(norm string) string {
	if len(norm) <= 3 {
		return ""
	}
	i := strings.LastIndexByte(norm, '/')
	if i <= 2 {
		return norm[:3]
	}
	return norm[:i]
}

// BaseName は最後の要素を返す。
func BaseName(norm string) string {
	if len(norm) <= 3 {
		return ""
	}
	i := strings.LastIndexByte(norm, '/')
	return norm[i+1:]
}

// jobError は Hub に stderr の {code, message} として返すエラー。
type jobError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *jobError) Error() string { return e.Code + ": " + e.Message }

func jobErr(code, msg string) *jobError { return &jobError{Code: code, Message: msg} }

// asJobError は任意のエラーを jobError にそろえる。
func asJobError(err error) *jobError {
	if err == nil {
		return nil
	}
	var je *jobError
	if errors.As(err, &je) {
		return je
	}
	return &jobError{Code: "internal", Message: err.Error()}
}
