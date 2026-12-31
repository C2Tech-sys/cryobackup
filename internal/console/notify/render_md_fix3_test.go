package notify

import (
	"regexp"
	"strings"
	"testing"
)

// P20-MD fix batch 3: Word (the engine of classic Outlook) does not inherit font-family from <body>
// into a table cell; a cell that names no family is drawn in Times New Roman. Every cell that holds
// text names its own stack.

// The one stack as the templates write it (ADR 0046: no monospace in mail). It names the console's body face first
// (Open Sans since ADR 0023; mail embeds no font, so a client without it uses the next one).
const sansStack = `'Open Sans','Segoe UI',Arial,sans-serif`

// tdOwnText walks the HTML part and returns, for every td, its opening tag and the text that belongs
// to it: the text inside the td but outside any td nested within it (a cell that only holds a table
// has none). Tags are dropped; character references are counted as text. The head is skipped.
func tdOwnText(h string) (tags []string, texts []string) {
	tagRE := regexp.MustCompile(`<(/?)([a-zA-Z][a-zA-Z0-9]*)\b[^>]*>`)
	var stack []int // indices into tags of the open tds
	var own []string
	body := h
	if i := strings.Index(body, "</head>"); i >= 0 {
		body = body[i:]
	}
	// Outlook reads the markup inside its conditional comments (the ghost table): keep that markup,
	// drop the comment delimiters and any other comment.
	body = strings.NewReplacer("<!--[if mso]>", "", "<![endif]-->", "").Replace(body)
	body = regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(body, "")
	pos := 0
	for _, m := range tagRE.FindAllStringSubmatchIndex(body, -1) {
		if len(stack) > 0 {
			own[stack[len(stack)-1]] += body[pos:m[0]]
		}
		pos = m[1]
		closing := body[m[2]:m[3]] == "/"
		name := strings.ToLower(body[m[4]:m[5]])
		if name != "td" {
			continue
		}
		if closing {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		tags = append(tags, body[m[0]:m[1]])
		own = append(own, "")
		stack = append(stack, len(tags)-1)
	}
	return tags, own
}

// N2: in every rendered message, every td whose own text is not empty names the font stack in
// its inline style.
func TestEveryTextCellNamesItsFont(t *testing.T) {
	famRE := regexp.MustCompile(`style="[^"]*font-family:([^;"]*)`)
	for name, c := range mdRendered(t) {
		tags, texts := tdOwnText(c.HTML)
		if len(tags) < 10 {
			t.Fatalf("%s: only %d cells found", name, len(tags))
		}
		checked := 0
		for i, tag := range tags {
			if strings.TrimSpace(texts[i]) == "" {
				continue
			}
			checked++
			m := famRE.FindStringSubmatch(tag)
			if m == nil {
				t.Errorf("%s: a cell with text %q names no font family: %s", name, strings.Join(strings.Fields(texts[i]), " "), tag)
				continue
			}
			if m[1] != sansStack {
				t.Errorf("%s: a cell names the family %q, not the font stack: %s", name, m[1], tag)
			}
		}
		if checked < 5 {
			t.Errorf("%s: only %d cells with text", name, checked)
		}
	}
}

// N1: the stack is written once (the shell's sans define); every font-family in a message is that
// one, and every a or span that sets a font property of its own names one too.
func TestFontStacksComeFromOnePlace(t *testing.T) {
	if n := strings.Count(shellSource, sansStack); n != 1 {
		t.Errorf("the shell writes the font stack %d times, want once", n)
	}
	for name, src := range map[string]string{"message": htmlSource, "digest": digestHTMLSource, "test": testMailSource} {
		if strings.Contains(src, sansStack) {
			t.Errorf("the %s template writes the font stack itself", name)
		}
	}
	famRE := regexp.MustCompile(`font-family:([^;"]*)`)
	inlineRE := regexp.MustCompile(`<(a|span)\b[^>]*style="([^"]*)"`)
	for name, c := range mdRendered(t) {
		for _, m := range famRE.FindAllStringSubmatch(c.HTML, -1) {
			if m[1] != sansStack {
				t.Errorf("%s: a font-family that is not the stack: %q", name, m[1])
			}
		}
		for _, m := range inlineRE.FindAllStringSubmatch(c.HTML, -1) {
			style := m[2]
			if regexp.MustCompile(`(^|;)font-(size|weight)\s*:`).MatchString(style) && !strings.Contains(style, "font-family:") {
				t.Errorf("%s: an <%s> sets a font property without its family: %s", name, m[1], style)
			}
		}
		if !strings.Contains(c.HTML, `<body bgcolor=`) || !regexp.MustCompile(`<body [^>]*font-family:`+regexp.QuoteMeta(sansStack)).MatchString(c.HTML) {
			t.Errorf("%s: the body lost the sans stack", name)
		}
	}
}
