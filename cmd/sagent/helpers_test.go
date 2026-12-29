package main

import (
	"errors"
	"testing"
)

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var je *jobError
	if !errors.As(err, &je) || je.Code != code {
		t.Fatalf("jobError %q を期待したが %v", code, err)
	}
}
