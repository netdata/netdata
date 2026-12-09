package main

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWaitForStdinStop(t *testing.T) {
	// Limit reads to one byte so the buffered reader cannot prefetch beyond QUIT.
	stdin := iotest.OneByteReader(strings.NewReader(
		"FUNCTION_PAYLOAD ignored\nQUIT\nFUNCTION_PAYLOAD_END\nQUIT\nunread\n"))
	waitForStdinStop(stdin)
	remaining, err := io.ReadAll(stdin)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(remaining), "unread\n"; got != want {
		t.Fatalf("remaining input = %q, want %q", got, want)
	}
}
