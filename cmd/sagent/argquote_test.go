package main

import "testing"

// P2-4: quoteWinArg follows the CommandLineToArgvW quoting rules
// (backslashes before quotes are doubled, trailing backslashes are doubled,
// spaces are preserved instead of being trimmed).
func TestQuoteWinArg(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", `""`},
		{"simple", `"simple"`},
		{`C:\Program Files\sMCPHub`, `"C:\Program Files\sMCPHub"`},
		{`D:\`, `"D:\\"`},
		{`C:\dir with space\`, `"C:\dir with space\\"`},
		{`a"b`, `"a\"b"`},
		{`a\"b`, `"a\\\"b"`},
		{` spaced `, `" spaced "`},
		{"tab\there", "\"tab\there\""},
		{`https://hub.example.com`, `"https://hub.example.com"`},
	}
	for _, c := range cases {
		if got := quoteWinArg(c.in); got != c.want {
			t.Errorf("quoteWinArg(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
