package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// KIT-MR15: --hold is repeatable with at most one memory and at most one
// card:N; a second of either kind, or another value, is a usage error.
func TestServeHoldIsMemoryAndOneCard(t *testing.T) {
	for _, row := range []struct {
		holds  []string
		memory bool
		card   string
		ok     bool
	}{
		{nil, false, "", true},
		{[]string{"memory"}, true, "", true},
		{[]string{"memory", "card:0"}, true, "card:0", true},
		{[]string{"card:1"}, false, "card:1", true},
		{[]string{"memory", "memory"}, false, "", false},
		{[]string{"card:0", "card:1"}, false, "", false},
		{[]string{"card:01"}, false, "", false},
		{[]string{"awake"}, false, "", false},
	} {
		memory, card, err := readHolds(row.holds)
		if (err == nil) != row.ok || row.ok && (memory != row.memory || card != row.card) {
			t.Errorf("readHolds(%q) = %v, %q, %v", row.holds, memory, card, err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	code := run(context.Background(), []string{"serve", "--endpoint", filepath.Join(t.TempDir(), "residency.sock"), "--state", t.TempDir(),
		"--borrower-program", self, "--hold", "memory", "--hold", "memory"},
		io.Discard, &stderr, func(string) string { return "" })
	if code != 2 || !strings.Contains(stderr.String(), "--hold memory is named twice") {
		t.Fatalf("two memory holds exited %d: %s", code, stderr.String())
	}
}
