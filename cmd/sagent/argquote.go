package main

import "strings"

// quoteWinArg quotes one command-line argument following the rules used by
// Windows CommandLineToArgvW / Go's os/exec (Syscall.EscapeArg):
//   - every argument is wrapped in double quotes
//   - backslashes before a quote are doubled (plus one extra before the quote)
//   - trailing backslashes are doubled before the closing quote
//
// Leading/trailing spaces are preserved (unlike the old TrimSpace version,
// which silently changed paths like `C:\dir ` and broke trailing backslashes
// such as `D:\`).
func quoteWinArg(s string) string {
	if s == "" {
		return `""`
	}
	// Always quote (like Go's os/exec EscapeArg): safe for spaces, tabs,
	// quotes and trailing backslashes alike.
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	flush := func(n int) {
		for i := 0; i < n; i++ {
			b.WriteByte('\\')
		}
	}
	for _, r := range s {
		switch r {
		case '\\':
			backslashes++
		case '"':
			// 2*backslashes + 1 before the quote escapes both the
			// backslashes and the quote itself.
			flush(backslashes*2 + 1)
			b.WriteByte('"')
			backslashes = 0
		default:
			flush(backslashes)
			backslashes = 0
			b.WriteRune(r)
		}
	}
	// Trailing backslashes are doubled so the closing quote stays a quote.
	flush(backslashes * 2)
	b.WriteByte('"')
	return b.String()
}
