package logx

import (
	"bytes"
	"encoding/json"
	"testing"
)

// P23-R1: FreeTextKept agrees with what the handler really does to a message.
// Mutants killed: FreeTextKept always true (the apostrophe case passes), always
// false (the plain sentence fails), or checking only the first token.
func TestFreeTextKeptMatchesTheHandler(t *testing.T) {
	cases := []struct {
		msg  string
		kept bool
	}{
		{"forget not run: the dry run answer could not be read", true},
		{"device retention step finished", true},
		{"retention took 1.2s - 38.5% (timeout)", true},
		{"forget not run: the dry run's answer could not be read", false},
		{"nothing to read in C:\\Users\\x", false},
		{"step 0 failed; re-read", false},
		{"", true},
	}
	for _, c := range cases {
		if got := FreeTextKept(c.msg); got != c.kept {
			t.Errorf("FreeTextKept(%q) = %v, want %v", c.msg, got, c.kept)
		}
		var buf bytes.Buffer
		New(&buf, LevelInfo).Info(c.msg)
		var line map[string]any
		if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
			t.Fatalf("log line %q: %v", buf.String(), err)
		}
		if same := line["msg"] == c.msg; same != c.kept {
			t.Errorf("handler kept %q = %v (logged %v), FreeTextKept says %v", c.msg, same, line["msg"], c.kept)
		}
	}
}
