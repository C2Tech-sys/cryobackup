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
// of the package for X.Debug/Info/Warn/Error calls whose first argument is a string
// constant and asserts logx keeps it unchanged.
// Mutant killed: any message with a rejected token (the old "the dry run's answer").

// logMessage is one constant log message and where it is.
type logMessage struct {
	pos string
	msg string
}

// constantLogMessages returns every X.Debug/Info/Warn/Error(<string constant>, ...) call
// in the non-test .go files of dir. A first argument that is a literal or a `+` of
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
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Debug", "Info", "Warn", "Error":
			default:
				return true
			}
			pos := fset.Position(call.Pos())
			where := filepath.Base(pos.Filename) + ":" + strconv.Itoa(pos.Line)
			if s, ok := constString(call.Args[0]); ok {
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
