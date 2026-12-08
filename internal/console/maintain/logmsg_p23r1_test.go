package maintain

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// P23-R1: every constant log message of this package reaches the journal as written.
// logx replaces a whole message with "<path:hmac8>" when any token is outside its
// accepted shapes (an apostrophe, a hyphenated word, a dotted name), so a WARN read
// "<path:9d0a4bab>" instead of "forget not run: ...". This scans every non-test file
// of the package for X.Debug/Info/Warn/Error, X.DebugContext/InfoContext/WarnContext/ErrorContext
// and X.Log/LogAttrs calls whose message argument is a string constant and asserts logx keeps it
// unchanged.
// Mutant killed: any message with a rejected token (the old "the dry run's answer").

// messageArg is the position of the message among the arguments of each logging method: first for
// Debug, Info, Warn and Error; second for their Context forms (the context comes first); third for
// Log and LogAttrs (context, level, message). PL-C: the scan used to read only the first four
// methods, so a message passed to any of the others escaped it.
var messageArg = map[string]int{
	"Debug": 0, "Info": 0, "Warn": 0, "Error": 0,
	"DebugContext": 1, "InfoContext": 1, "WarnContext": 1, "ErrorContext": 1,
	"Log": 2, "LogAttrs": 2,
}

// logMessage is one constant log message and where it is.
type logMessage struct {
	pos string
	msg string
}

// constantLogMessages returns every logging call (messageArg) whose message argument is a
// string constant, in the non-test .go files of dir. A message that is a literal or a `+` of
// literals counts; anything else (no such call exists today) is reported separately.
func constantLogMessages(t *testing.T, dir string) (msgs []logMessage, dynamic []string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			at, ok := messageArg[sel.Sel.Name]
			if !ok || len(call.Args) <= at {
				return true
			}
			pos := fset.Position(call.Pos())
			where := filepath.Base(pos.Filename) + ":" + strconv.Itoa(pos.Line)
			if s, ok := constString(call.Args[at]); ok {
				msgs = append(msgs, logMessage{where, s})
			} else if isLogger(sel.X) {
				dynamic = append(dynamic, where)
			}
			return true
		})
	}
	return msgs, dynamic
}

// constString folds a string literal or a `+` of string literals.
func constString(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(v.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		if v.Op != token.ADD {
			return "", false
		}
		l, ok1 := constString(v.X)
		r, ok2 := constString(v.Y)
		return l + r, ok1 && ok2
	case *ast.ParenExpr:
		return constString(v.X)
	}
	return "", false
}

// isLogger reports whether the receiver looks like this package's logger (w.log, log, logger).
func isLogger(x ast.Expr) bool {
	switch v := x.(type) {
	case *ast.SelectorExpr:
		return strings.Contains(strings.ToLower(v.Sel.Name), "log")
	case *ast.Ident:
		return strings.Contains(strings.ToLower(v.Name), "log")
	}
	return false
}

func TestLogMessagesSurviveRedaction(t *testing.T) {
	msgs, dynamic := constantLogMessages(t, ".")
	if len(msgs) < 50 {
		// The package has well over a hundred log calls; a scan that finds few is broken.
		t.Fatalf("found only %d constant log messages: the scan is not seeing the package", len(msgs))
	}
	var bad []string
	for _, m := range msgs {
		if !logx.FreeTextKept(m.msg) {
			bad = append(bad, m.pos+": "+strconv.Quote(m.msg))
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Errorf("%d log messages would be redacted to <path:...>:\n%s", len(bad), strings.Join(bad, "\n"))
	}
	if len(dynamic) > 0 {
		t.Errorf("log calls with a non-constant message (cannot be proven readable): %v", dynamic)
	}
}

// The scan itself sees an apostrophe message as redacted: the exact message P23-RET
// shipped, which production logged as "<path:9d0a4bab>".
func TestLogMessageScanCatchesTheOldForgetMessage(t *testing.T) {
	dir := t.TempDir()
	src := "package x\n\nfunc f(w *W) {\n\tw.log.Warn(\"forget not run: the dry run's answer could not be read\", 1)\n\tw.log.Info(\"device retention step\" + \" finished\")\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, dynamic := constantLogMessages(t, dir)
	if len(msgs) != 2 || len(dynamic) != 0 {
		t.Fatalf("msgs %v dynamic %v", msgs, dynamic)
	}
	if logx.FreeTextKept(msgs[0].msg) {
		t.Fatalf("%q is kept by logx; the old message was redacted in production", msgs[0].msg)
	}
	if msgs[1].msg != "device retention step finished" || !logx.FreeTextKept(msgs[1].msg) {
		t.Fatalf("folded message = %q", msgs[1].msg)
	}
}

// PL-C: the scan reads the message where each method keeps it. Context forms take it second, Log and
// LogAttrs third; a call too short to hold one, or a method it does not know, is skipped.
func TestLogMessageScanReadsEveryLoggingMethod(t *testing.T) {
	dir := t.TempDir()
	src := `package x

func f(w *W) {
	w.log.Debug("m debug")
	w.log.DebugContext(ctx, "m debug ctx")
	w.log.InfoContext(ctx, "m info ctx", 1)
	w.log.WarnContext(ctx, "the dry run's answer")
	w.log.ErrorContext(ctx, "m"+" error ctx")
	w.log.Log(ctx, lvl, "m log", 1)
	w.log.LogAttrs(ctx, lvl, "m log attrs")
	w.log.LogAttrs(ctx, lvl, msg)
	w.log.Log(ctx)
	w.log.Other("not a logging method")
}
`
	if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	msgs, dynamic := constantLogMessages(t, dir)
	var got []string
	for _, m := range msgs {
		got = append(got, m.msg)
	}
	want := []string{"m debug", "m debug ctx", "m info ctx", "the dry run's answer", "m error ctx", "m log", "m log attrs"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	if len(dynamic) != 1 {
		t.Fatalf("dynamic = %v, want the one LogAttrs(ctx, lvl, msg)", dynamic)
	}
	redacted := 0
	for _, m := range msgs {
		if !logx.FreeTextKept(m.msg) {
			redacted++
		}
	}
	if redacted != 1 {
		t.Fatalf("%d messages would be redacted, want the apostrophe one only", redacted)
	}
}
