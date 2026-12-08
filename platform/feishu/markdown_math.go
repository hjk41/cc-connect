package feishu

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// normalizeFeishuMath converts LaTeX math spans ($...$, $$...$$, \(...\), \[...\])
// outside protected Markdown ranges into readable Unicode text, because Feishu
// Card 2.0 markdown and text messages do not natively render LaTeX formulas.
//
// It is pure, idempotent, and conservative: fenced/inline code, link
// destinations, currency amounts ($100, $10-$20), shell variables ($HOME/$USER),
// escaped brackets (\[TODO\]), and unclosed streaming delimiters are preserved.
func normalizeFeishuMath(md string) string {
	if md == "" || (!strings.Contains(md, "$") && !strings.Contains(md, `\(`) && !strings.Contains(md, `\[`)) {
		return md
	}

	protected := protectedMarkdownRanges(md)
	var b strings.Builder
	b.Grow(len(md))

	changed := false
	last := 0
	for i := 0; i < len(md); {
		if inRanges(i, protected) {
			i = rangeEndAt(i, protected)
			continue
		}

		// 1. Block math: $$ ... $$
		if md[i] == '$' && i+1 < len(md) && md[i+1] == '$' && !isEscapedAt(md, i) {
			// Skip runs of 3+ dollars (not standard TeX math).
			if i+2 < len(md) && md[i+2] == '$' {
				j := i + 3
				for j < len(md) && md[j] == '$' {
					j++
				}
				i = j
				continue
			}
			closeAt := findClosingDoubleDollar(md, i+2, protected)
			if closeAt < 0 {
				i += 2
				continue
			}
			inner := md[i+2 : closeAt]
			if converted, ok := convertMathSpan(inner, true, false); ok {
				b.WriteString(md[last:i])
				b.WriteString(converted)
				last = closeAt + 2
				i = closeAt + 2
				changed = true
				continue
			}
			i = closeAt + 2
			continue
		}

		// 2. Inline math: $ ... $
		if md[i] == '$' && !isEscapedAt(md, i) {
			closeAt := findClosingSingleDollar(md, i+1, protected)
			if closeAt < 0 {
				i++
				continue
			}
			inner := md[i+1 : closeAt]
			if converted, ok := convertMathSpan(inner, false, true); ok {
				b.WriteString(md[last:i])
				b.WriteString(converted)
				last = closeAt + 1
				i = closeAt + 1
				changed = true
				continue
			}
			i++
			continue
		}

		// 3. LaTeX display math: \[ ... \]
		if md[i] == '\\' && i+1 < len(md) && md[i+1] == '[' && !isEscapedAt(md, i) {
			closeAt := findClosingBackslashDelim(md, i+2, ']', true, protected)
			if closeAt < 0 {
				i += 2
				continue
			}
			inner := md[i+2 : closeAt]
			if looksLikeBackslashMath(inner) {
				if converted, ok := convertMathSpan(inner, true, false); ok {
					b.WriteString(md[last:i])
					b.WriteString(converted)
					last = closeAt + 2
					i = closeAt + 2
					changed = true
					continue
				}
			}
			i = closeAt + 2
			continue
		}

		// 4. LaTeX inline math: \( ... \)
		if md[i] == '\\' && i+1 < len(md) && md[i+1] == '(' && !isEscapedAt(md, i) {
			closeAt := findClosingBackslashDelim(md, i+2, ')', false, protected)
			if closeAt < 0 {
				i += 2
				continue
			}
			inner := md[i+2 : closeAt]
			if looksLikeBackslashMath(inner) {
				if converted, ok := convertMathSpan(inner, false, false); ok {
					b.WriteString(md[last:i])
					b.WriteString(converted)
					last = closeAt + 2
					i = closeAt + 2
					changed = true
					continue
				}
			}
			i = closeAt + 2
			continue
		}

		i++
	}

	if !changed {
		return md
	}
	b.WriteString(md[last:])
	return b.String()
}

func findClosingDoubleDollar(md string, from int, protected []mdRange) int {
	for i := from; i+1 < len(md); {
		if inRanges(i, protected) {
			i = rangeEndAt(i, protected)
			continue
		}
		if md[i] == '$' && md[i+1] == '$' && !isEscapedAt(md, i) {
			return i
		}
		i++
	}
	return -1
}

// findClosingSingleDollar locates a Pandoc/KaTeX-compliant closing '$' on the
// same line: opener must not be followed by whitespace, closer must not be
// preceded by whitespace or followed by an ASCII digit or another '$'.
func findClosingSingleDollar(md string, from int, protected []mdRange) int {
	if from >= len(md) {
		return -1
	}
	firstRune, _ := utf8.DecodeRuneInString(md[from:])
	if unicode.IsSpace(firstRune) || firstRune == '$' {
		return -1
	}

	// On a Markdown table row, do not pair a '$' in one cell with a '$' in another.
	lineStart := strings.LastIndexByte(md[:from], '\n') + 1
	inTableRow := strings.HasPrefix(strings.TrimLeft(md[lineStart:from], " \t"), "|")

	for i := from; i < len(md); {
		if inRanges(i, protected) {
			// Inline math must not swallow inline code or links.
			return -1
		}
		ch := md[i]
		if ch == '\n' || ch == '\r' {
			return -1
		}
		if inTableRow && ch == '|' && !isEscapedAt(md, i) {
			return -1
		}
		if ch == '$' && !isEscapedAt(md, i) {
			if i == from {
				return -1
			}
			prevRune, _ := utf8.DecodeLastRuneInString(md[:i])
			if unicode.IsSpace(prevRune) {
				return -1
			}
			if i+1 < len(md) {
				next := md[i+1]
				if (next >= '0' && next <= '9') || next == '$' {
					return -1
				}
			}
			return i
		}
		i++
	}
	return -1
}

func findClosingBackslashDelim(md string, from int, closeChar byte, allowNewline bool, protected []mdRange) int {
	for i := from; i+1 < len(md); {
		if inRanges(i, protected) {
			return -1
		}
		if !allowNewline && (md[i] == '\n' || md[i] == '\r') {
			return -1
		}
		if md[i] == '\\' && md[i+1] == closeChar && !isEscapedAt(md, i) {
			return i
		}
		i++
	}
	return -1
}

// looksLikeBackslashMath guards \(...\) and \[...\] against escaped prose
// brackets like \[TODO\] or \(1\).
func looksLikeBackslashMath(inner string) bool {
	s := strings.TrimSpace(inner)
	if s == "" {
		return false
	}
	if strings.ContainsAny(s, `\^_=<>+*/|`) {
		return true
	}
	// Single-letter variable like \(x\) is common in LaTeX prose.
	if len(s) == 1 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return true
	}
	return false
}

func convertMathSpan(inner string, block bool, strictInlineDollar bool) (string, bool) {
	trimmed := strings.TrimSpace(inner)
	if trimmed == "" {
		return "", false
	}
	if strictInlineDollar && !looksLikeInlineDollarMath(trimmed) {
		return "", false
	}
	converted := convertLatexToUnicode(trimmed, block)
	converted = strings.TrimSpace(converted)
	if converted == "" {
		return "", false
	}
	return converted, true
}

// looksLikeInlineDollarMath filters out non-math dollar pairs such as currency
// spans ($100 ... $200), shell paths ($HOME/$USER), or template tokens ($USD$).
func looksLikeInlineDollarMath(s string) bool {
	if s == "" || strings.ContainsAny(s, "\n\r`") {
		return false
	}
	// Shell brace expansion like ${HOME}/...
	if strings.HasPrefix(s, "{") && strings.Contains(s, "}/") {
		return false
	}
	// Dangling trailing operator/path separator like "$HOME/$USER" -> inner "HOME/".
	lastRune, _ := utf8.DecodeLastRuneInString(s)
	switch lastRune {
	case '/', '\\', '+', '-', '=', ',', ';':
		return false
	}

	// CJK outside \text{...}/\mathrm{...}/\operatorname{...} is almost certainly
	// two separate currency signs in Chinese prose (e.g. "从$10涨到$20").
	if hasUnwrappedCJK(s) {
		return false
	}

	// Explicit LaTeX command or script is a strong math signal.
	if strings.ContainsAny(s, `\^_`) {
		return true
	}

	// Reject obvious currency/prose spans like "100 USD" or "50 per month".
	if isAsciiDigit(s[0]) && strings.ContainsRune(s, ' ') && !strings.ContainsAny(s, `=<>+-*/()[]|`) {
		return false
	}

	// Math operators, relations, or function call notation like O(n), f(x), a+b.
	if strings.ContainsAny(s, `=<>+-*/()[]|!~`) {
		return true
	}

	// Short mathematical variable: single ASCII letter (x, N, t) or letter+digits (L2, x1).
	if len(s) == 1 && isAsciiLetter(s[0]) {
		return true
	}
	if len(s) >= 2 && len(s) <= 3 && isAsciiLetter(s[0]) {
		allDigits := true
		for i := 1; i < len(s); i++ {
			if !isAsciiDigit(s[i]) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}

func hasUnwrappedCJK(s string) bool {
	for i := 0; i < len(s); {
		if s[i] == '\\' {
			cmd, next := readLatexCommandName(s, i+1)
			switch cmd {
			case "text", "textrm", "textbf", "textit", "texttt", "mathrm", "mathbf", "operatorname", "mbox":
				j := skipLatexSpaces(s, next)
				if j < len(s) && s[j] == '{' {
					_, end := readBracedGroup(s, j)
					i = end
					continue
				}
			}
			i = next
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			return true
		}
		i += size
	}
	return false
}

type latexParser struct {
	src   string
	pos   int
	block bool
}

func convertLatexToUnicode(src string, block bool) string {
	p := &latexParser{src: src, block: block}
	raw := p.parseUntil(0)
	return cleanConvertedMath(raw, block)
}

func (p *latexParser) parseUntil(stop byte) string {
	var b strings.Builder
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if stop != 0 && ch == stop {
			p.pos++
			break
		}
		switch ch {
		case ' ', '\t', '\r', '\n':
			hadNewline := false
			for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\r' || p.src[p.pos] == '\n') {
				if p.src[p.pos] == '\n' {
					hadNewline = true
				}
				p.pos++
			}
			// Suppress spaces directly before script operators.
			if p.pos < len(p.src) && (p.src[p.pos] == '^' || p.src[p.pos] == '_') {
				continue
			}
			if hadNewline && p.block {
				writeMathSpace(&b, '\n')
			} else {
				writeMathSpace(&b, ' ')
			}
		case '{':
			p.pos++
			b.WriteString(p.parseUntil('}'))
		case '}':
			// Stray closing brace outside group.
			p.pos++
		case '^':
			p.pos++
			arg := p.parseScriptArg()
			b.WriteString(formatSuperscript(arg))
		case '_':
			p.pos++
			arg := p.parseScriptArg()
			b.WriteString(formatSubscript(arg))
		case '~':
			p.pos++
			writeMathSpace(&b, ' ')
		case '&':
			// Alignment tab inside align/aligned environments.
			p.pos++
			writeMathSpace(&b, ' ')
		case '\'':
			p.pos++
			b.WriteRune('′')
		case '\\':
			p.parseCommand(&b)
		default:
			r, size := utf8.DecodeRuneInString(p.src[p.pos:])
			b.WriteRune(r)
			p.pos += size
		}
	}
	return b.String()
}

func (p *latexParser) parseScriptArg() string {
	p.skipSpaces()
	if p.pos >= len(p.src) {
		return ""
	}
	if p.src[p.pos] == '{' {
		p.pos++
		return strings.TrimSpace(p.parseUntil('}'))
	}
	if p.src[p.pos] == '\\' {
		var b strings.Builder
		p.parseCommand(&b)
		return strings.TrimSpace(b.String())
	}
	r, size := utf8.DecodeRuneInString(p.src[p.pos:])
	p.pos += size
	return string(r)
}

func (p *latexParser) parseGroupArg() string {
	p.skipSpaces()
	if p.pos >= len(p.src) {
		return ""
	}
	if p.src[p.pos] == '{' {
		p.pos++
		return strings.TrimSpace(p.parseUntil('}'))
	}
	if p.src[p.pos] == '\\' {
		var b strings.Builder
		p.parseCommand(&b)
		return strings.TrimSpace(b.String())
	}
	r, size := utf8.DecodeRuneInString(p.src[p.pos:])
	p.pos += size
	return string(r)
}

func (p *latexParser) parseOptionalBracketArg() (string, bool) {
	saved := p.pos
	p.skipSpaces()
	if p.pos >= len(p.src) || p.src[p.pos] != '[' {
		p.pos = saved
		return "", false
	}
	p.pos++
	return strings.TrimSpace(p.parseUntil(']')), true
}

func (p *latexParser) skipSpaces() {
	for p.pos < len(p.src) && (p.src[p.pos] == ' ' || p.src[p.pos] == '\t' || p.src[p.pos] == '\r' || p.src[p.pos] == '\n') {
		p.pos++
	}
}

func (p *latexParser) parseCommand(b *strings.Builder) {
	p.pos++ // skip '\'
	if p.pos >= len(p.src) {
		b.WriteByte('\\')
		return
	}

	// Single non-letter control symbol (e.g. \{, \}, \|, \,, \\, \ )
	if !isAsciiLetter(p.src[p.pos]) {
		sym := p.src[p.pos]
		p.pos++
		switch sym {
		case '{', '}', '%', '$', '_', '&', '#':
			b.WriteByte(sym)
		case '|':
			b.WriteRune('‖')
		case ',', ';', ':', ' ':
			writeMathSpace(b, ' ')
		case '!':
			// Negative thin space: omit.
		case '\\':
			// Optional line break spacing like \\[4pt]
			if p.pos < len(p.src) && p.src[p.pos] == '[' {
				p.pos++
				_ = p.parseUntil(']')
			}
			if p.block {
				writeMathSpace(b, '\n')
			} else {
				b.WriteString("; ")
			}
		default:
			b.WriteByte(sym)
		}
		return
	}

	cmd, next := readLatexCommandName(p.src, p.pos)
	p.pos = next

	switch cmd {
	case "frac", "dfrac", "tfrac", "cfrac":
		num := p.parseGroupArg()
		den := p.parseGroupArg()
		b.WriteString(formatFraction(num, den))
		return

	case "sqrt":
		degree, hasDegree := p.parseOptionalBracketArg()
		radicand := p.parseGroupArg()
		b.WriteString(formatSqrt(degree, hasDegree, radicand))
		return

	case "binom", "dbinom", "tbinom":
		n := p.parseGroupArg()
		k := p.parseGroupArg()
		b.WriteString("C(" + n + ", " + k + ")")
		return

	case "mathbb":
		arg := p.parseGroupArg()
		b.WriteString(convertBlackboardBold(arg))
		return

	case "text", "textrm", "textbf", "textit", "texttt", "mathrm", "mathbf", "mathit", "mathsf", "mathtt",
		"boldsymbol", "bm", "operatorname", "mathcal", "mathfrak", "mathscr", "mbox", "boxed", "underline", "mathclap", "displaystyle":
		if cmd == "displaystyle" {
			return
		}
		b.WriteString(p.parseGroupArg())
		return

	case "hat", "widehat":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u0302', "hat"))
		return
	case "bar", "overline":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u0304', "bar"))
		return
	case "tilde", "widetilde":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u0303', "tilde"))
		return
	case "vec":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u20D7', "vec"))
		return
	case "dot":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u0307', "dot"))
		return
	case "ddot":
		b.WriteString(applyCombiningAccent(p.parseGroupArg(), '\u0308', "ddot"))
		return

	case "left", "right", "middle", "big", "Big", "bigg", "Bigg",
		"bigl", "bigr", "Bigl", "Bigr", "biggl", "biggr", "Biggl", "Biggr",
		"bigm", "Bigm", "biggm", "Biggm":
		p.skipSpaces()
		// Invisible delimiter: \left. or \right.
		if p.pos < len(p.src) && p.src[p.pos] == '.' {
			p.pos++
		}
		return

	case "textstyle", "scriptstyle", "scriptscriptstyle", "limits", "nolimits", "notag", "nonumber":
		return

	case "quad", "qquad", "enspace", "thinspace", "medspace", "thickspace":
		writeMathSpace(b, ' ')
		return

	case "hspace", "vspace", "phantom", "hphantom", "vphantom", "label", "tag":
		arg := p.parseGroupArg()
		if cmd == "tag" && arg != "" {
			b.WriteString(" (" + arg + ")")
		}
		return

	case "color", "textcolor":
		_ = p.parseGroupArg()
		if cmd == "textcolor" {
			b.WriteString(p.parseGroupArg())
		}
		return

	case "begin":
		env := p.parseGroupArg()
		p.parseEnvironment(b, env)
		return

	case "end":
		_ = p.parseGroupArg()
		return
	}

	if sym, ok := latexSymbols[cmd]; ok {
		b.WriteString(sym)
		return
	}
	if fn, ok := latexFunctions[cmd]; ok {
		b.WriteString(fn)
		return
	}

	// Preserve unknown commands verbatim so no information is lost.
	b.WriteByte('\\')
	b.WriteString(cmd)
}

func (p *latexParser) parseEnvironment(b *strings.Builder, env string) {
	endMarker := `\end{` + env + `}`
	endIdx := strings.Index(p.src[p.pos:], endMarker)
	if endIdx < 0 {
		return
	}
	body := p.src[p.pos : p.pos+endIdx]
	p.pos += endIdx + len(endMarker)

	// Optional column spec for array: \begin{array}{cc}
	if env == "array" {
		trimmed := strings.TrimLeft(body, " \t\r\n")
		if strings.HasPrefix(trimmed, "{") {
			_, after := readBracedGroup(trimmed, 0)
			body = trimmed[after:]
		}
	}

	switch env {
	case "pmatrix", "bmatrix", "Bmatrix", "vmatrix", "Vmatrix", "matrix", "smallmatrix":
		openBr, closeBr := "[", "]"
		switch env {
		case "pmatrix":
			openBr, closeBr = "(", ")"
		case "Bmatrix":
			openBr, closeBr = "{", "}"
		case "vmatrix":
			openBr, closeBr = "|", "|"
		case "Vmatrix":
			openBr, closeBr = "‖", "‖"
		}
		rows := splitLatexRows(body)
		formattedRows := make([]string, 0, len(rows))
		for _, row := range rows {
			cols := splitLatexCols(row)
			for i, col := range cols {
				cols[i] = convertLatexToUnicode(strings.TrimSpace(col), false)
			}
			formattedRows = append(formattedRows, strings.Join(cols, ", "))
		}
		b.WriteString(openBr + strings.Join(formattedRows, "; ") + closeBr)

	case "cases", "dcases":
		rows := splitLatexRows(body)
		formattedRows := make([]string, 0, len(rows))
		for _, row := range rows {
			cols := splitLatexCols(row)
			for i, col := range cols {
				cols[i] = convertLatexToUnicode(strings.TrimSpace(col), false)
			}
			formattedRows = append(formattedRows, strings.Join(cols, ", "))
		}
		if p.block && len(formattedRows) > 1 {
			b.WriteString("{\n  " + strings.Join(formattedRows, "\n  ") + "\n}")
		} else {
			b.WriteString("{ " + strings.Join(formattedRows, "; ") + " }")
		}

	default:
		// aligned, align, align*, equation, equation*, gather, split, etc.
		b.WriteString(convertLatexToUnicode(body, p.block))
	}
}

func splitLatexRows(s string) []string {
	var rows []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			if !isEscapedAt(s, i) {
				depth++
			}
		case '}':
			if !isEscapedAt(s, i) && depth > 0 {
				depth--
			}
		case '\\':
			if depth == 0 && i+1 < len(s) && s[i+1] == '\\' && !isEscapedAt(s, i) {
				row := strings.TrimSpace(s[start:i])
				if row != "" {
					rows = append(rows, row)
				}
				i++
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		rows = append(rows, tail)
	}
	return rows
}

func splitLatexCols(s string) []string {
	var cols []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			if !isEscapedAt(s, i) {
				depth++
			}
		case '}':
			if !isEscapedAt(s, i) && depth > 0 {
				depth--
			}
		case '&':
			if depth == 0 && !isEscapedAt(s, i) {
				cols = append(cols, s[start:i])
				start = i + 1
			}
		}
	}
	cols = append(cols, s[start:])
	return cols
}

func formatSuperscript(s string) string {
	if s == "" {
		return ""
	}
	if mapped, ok := mapRunes(s, unicodeSup); ok {
		return mapped
	}
	if isSingleRune(s) || (strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")")) {
		return "^" + s
	}
	return "^(" + s + ")"
}

func formatSubscript(s string) string {
	if s == "" {
		return ""
	}
	if mapped, ok := mapRunes(s, unicodeSub); ok {
		return mapped
	}
	if isSingleRune(s) || (strings.HasPrefix(s, "(") && strings.HasSuffix(s, ")")) {
		return "_" + s
	}
	return "_(" + s + ")"
}

func mapRunes(s string, table map[rune]rune) (string, bool) {
	var b strings.Builder
	b.Grow(len(s) * 2)
	for _, r := range s {
		if r == ' ' {
			return "", false
		}
		mapped, ok := table[r]
		if !ok {
			return "", false
		}
		b.WriteRune(mapped)
	}
	return b.String(), true
}

func isSingleRune(s string) bool {
	return utf8.RuneCountInString(s) == 1
}

func formatFraction(num, den string) string {
	if !isSimpleFractionPart(num) {
		num = "(" + num + ")"
	}
	if !isSimpleFractionPart(den) {
		den = "(" + den + ")"
	}
	return num + "/" + den
}

func isSimpleFractionPart(s string) bool {
	if s == "" {
		return true
	}
	depth := 0
	for i, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '+', '-', ' ', '/', '=', '×', '·':
			if depth == 0 && !(i == 0 && r == '-') {
				return false
			}
		}
	}
	return true
}

func formatSqrt(degree string, hasDegree bool, radicand string) string {
	prefix := "√"
	if hasDegree && degree != "" {
		switch degree {
		case "3":
			prefix = "∛"
		case "4":
			prefix = "∜"
		default:
			if sup, ok := mapRunes(degree, unicodeSup); ok {
				prefix = sup + "√"
			} else {
				prefix = degree + "√"
			}
		}
	}
	if isSimpleRadicand(radicand) {
		return prefix + radicand
	}
	return prefix + "(" + radicand + ")"
}

func isSimpleRadicand(s string) bool {
	if s == "" {
		return true
	}
	depth := 0
	for _, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ' ', '+', '-', '*', '/', '=', '<', '>':
			if depth == 0 {
				return false
			}
		}
	}
	return true
}

func convertBlackboardBold(s string) string {
	var b strings.Builder
	for _, r := range s {
		if mapped, ok := blackboardBold[r]; ok {
			b.WriteRune(mapped)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func applyCombiningAccent(s string, comb rune, fallbackName string) string {
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) == 1 {
		return s + string(comb)
	}
	return fallbackName + "(" + s + ")"
}

func writeMathSpace(b *strings.Builder, sep byte) {
	if b.Len() == 0 {
		return
	}
	str := b.String()
	last := str[len(str)-1]
	if sep == '\n' {
		if last == '\n' {
			return
		}
		if last == ' ' {
			trimmed := strings.TrimRight(str, " ")
			b.Reset()
			b.WriteString(trimmed)
		}
		b.WriteByte('\n')
		return
	}
	if last == ' ' || last == '\n' || last == '(' || last == '[' || last == '{' {
		return
	}
	b.WriteByte(' ')
}

func cleanConvertedMath(s string, block bool) string {
	// Remove stray spaces adjacent to delimiters and punctuation.
	replacer := strings.NewReplacer(
		" )", ")",
		" ]", "]",
		" ⟩", "⟩",
		" ⌋", "⌋",
		" ⌉", "⌉",
		" ,", ",",
		" ;", ";",
		" :", ":",
		"( ", "(",
		"[ ", "[",
		"⟨ ", "⟨",
		"⌊ ", "⌊",
		"⌈ ", "⌈",
	)
	s = replacer.Replace(s)
	if !block {
		return strings.TrimSpace(s)
	}
	rawLines := strings.Split(s, "\n")
	lines := make([]string, 0, len(rawLines))
	minIndent := -1
	for _, line := range rawLines {
		trimmedRight := strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(trimmedRight) == "" {
			continue
		}
		indent := 0
		for indent < len(trimmedRight) && trimmedRight[indent] == ' ' {
			indent++
		}
		if minIndent < 0 || indent < minIndent {
			minIndent = indent
		}
		lines = append(lines, trimmedRight)
	}
	if minIndent > 0 {
		for i, line := range lines {
			lines[i] = line[minIndent:]
		}
	}
	return strings.Join(lines, "\n")
}

func readLatexCommandName(s string, from int) (string, int) {
	i := from
	for i < len(s) && isAsciiLetter(s[i]) {
		i++
	}
	return s[from:i], i
}

func skipLatexSpaces(s string, from int) int {
	i := from
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	return i
}

func readBracedGroup(s string, openPos int) (string, int) {
	if openPos >= len(s) || s[openPos] != '{' {
		return "", openPos
	}
	depth := 0
	for i := openPos; i < len(s); i++ {
		if isEscapedAt(s, i) {
			continue
		}
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[openPos+1 : i], i + 1
			}
		}
	}
	return s[openPos+1:], len(s)
}

func isAsciiLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isAsciiDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

var unicodeSup = map[rune]rune{
	'0': '⁰', '1': '¹', '2': '²', '3': '³', '4': '⁴',
	'5': '⁵', '6': '⁶', '7': '⁷', '8': '⁸', '9': '⁹',
	'+': '⁺', '-': '⁻', '−': '⁻', '=': '⁼', '(': '⁽', ')': '⁾',
	'*': '∗', '′': '′', 'ᵀ': 'ᵀ',
	'a': 'ᵃ', 'b': 'ᵇ', 'c': 'ᶜ', 'd': 'ᵈ', 'e': 'ᵉ', 'f': 'ᶠ', 'g': 'ᵍ',
	'h': 'ʰ', 'i': 'ⁱ', 'j': 'ʲ', 'k': 'ᵏ', 'l': 'ˡ', 'm': 'ᵐ', 'n': 'ⁿ',
	'o': 'ᵒ', 'p': 'ᵖ', 'r': 'ʳ', 's': 'ˢ', 't': 'ᵗ', 'u': 'ᵘ', 'v': 'ᵛ',
	'w': 'ʷ', 'x': 'ˣ', 'y': 'ʸ', 'z': 'ᶻ',
	'A': 'ᴬ', 'B': 'ᴮ', 'D': 'ᴰ', 'E': 'ᴱ', 'G': 'ᴳ', 'H': 'ᴴ', 'I': 'ᴵ',
	'J': 'ᴶ', 'K': 'ᴷ', 'L': 'ᴸ', 'M': 'ᴹ', 'N': 'ᴺ', 'O': 'ᴼ', 'P': 'ᴾ',
	'R': 'ᴿ', 'T': 'ᵀ', 'U': 'ᵁ', 'V': 'ⱽ', 'W': 'ᵂ',
}

var unicodeSub = map[rune]rune{
	'0': '₀', '1': '₁', '2': '₂', '3': '₃', '4': '₄',
	'5': '₅', '6': '₆', '7': '₇', '8': '₈', '9': '₉',
	'+': '₊', '-': '₋', '−': '₋', '=': '₌', '(': '₍', ')': '₎',
	'a': 'ₐ', 'e': 'ₑ', 'h': 'ₕ', 'i': 'ᵢ', 'j': 'ⱼ', 'k': 'ₖ',
	'l': 'ₗ', 'm': 'ₘ', 'n': 'ₙ', 'o': 'ₒ', 'p': 'ₚ', 'r': 'ᵣ',
	's': 'ₛ', 't': 'ₜ', 'u': 'ᵤ', 'v': 'ᵥ', 'x': 'ₓ',
	'β': 'ᵦ', 'γ': 'ᵧ', 'ρ': 'ᵨ', 'φ': 'ᵩ', 'χ': 'ᵪ',
}

var blackboardBold = map[rune]rune{
	'C': 'ℂ', 'E': '𝔼', 'F': '𝔽', 'H': 'ℍ', 'N': 'ℕ',
	'P': 'ℙ', 'Q': 'ℚ', 'R': 'ℝ', 'Z': 'ℤ', '1': '𝟙',
}

var latexFunctions = map[string]string{
	"log": "log", "ln": "ln", "exp": "exp",
	"sin": "sin", "cos": "cos", "tan": "tan", "cot": "cot", "sec": "sec", "csc": "csc",
	"arcsin": "arcsin", "arccos": "arccos", "arctan": "arctan",
	"sinh": "sinh", "cosh": "cosh", "tanh": "tanh", "coth": "coth",
	"lim": "lim", "limsup": "lim sup", "liminf": "lim inf",
	"max": "max", "min": "min", "argmax": "arg max", "argmin": "arg min",
	"sup": "sup", "inf": "inf", "det": "det", "dim": "dim", "ker": "ker",
	"Pr": "Pr", "deg": "deg", "gcd": "gcd", "mod": "mod", "bmod": "mod", "pmod": "mod",
	"softmax": "softmax", "sigmoid": "sigmoid", "diag": "diag", "tr": "tr", "rank": "rank",
}

var latexSymbols = map[string]string{
	// Greek lowercase
	"alpha": "α", "beta": "β", "gamma": "γ", "delta": "δ",
	"epsilon": "ϵ", "varepsilon": "ε", "zeta": "ζ", "eta": "η",
	"theta": "θ", "vartheta": "ϑ", "iota": "ι", "kappa": "κ", "varkappa": "ϰ",
	"lambda": "λ", "mu": "μ", "nu": "ν", "xi": "ξ", "omicron": "ο",
	"pi": "π", "varpi": "ϖ", "rho": "ρ", "varrho": "ϱ",
	"sigma": "σ", "varsigma": "ς", "tau": "τ", "upsilon": "υ",
	"phi": "ϕ", "varphi": "φ", "chi": "χ", "psi": "ψ", "omega": "ω",

	// Greek uppercase
	"Gamma": "Γ", "Delta": "Δ", "Theta": "Θ", "Lambda": "Λ",
	"Xi": "Ξ", "Pi": "Π", "Sigma": "Σ", "Upsilon": "Υ",
	"Phi": "Φ", "Psi": "Ψ", "Omega": "Ω",

	// Binary operators
	"times": "×", "cdot": "·", "div": "÷", "pm": "±", "mp": "∓",
	"circ": "∘", "bullet": "•", "oplus": "⊕", "otimes": "⊗", "odot": "⊙", "ominus": "⊖",
	"ast": "∗", "star": "⋆", "dagger": "†", "ddagger": "‡", "setminus": "∖",
	"wedge": "∧", "land": "∧", "vee": "∨", "lor": "∨", "cup": "∪", "cap": "∩",

	// Relations
	"le": "≤", "leq": "≤", "leqslant": "≤", "ge": "≥", "geq": "≥", "geqslant": "≥",
	"ne": "≠", "neq": "≠", "approx": "≈", "equiv": "≡", "sim": "∼", "simeq": "≃",
	"cong": "≅", "propto": "∝", "ll": "≪", "gg": "≫",
	"in": "∈", "notin": "∉", "ni": "∋",
	"subset": "⊂", "subseteq": "⊆", "supset": "⊃", "supseteq": "⊇",
	"perp": "⊥", "parallel": "∥", "mid": "∣", "vdash": "⊢", "models": "⊨",
	"triangleq": "≜", "coloneqq": "≔",

	// Arrows
	"to": "→", "rightarrow": "→", "longrightarrow": "→",
	"gets": "←", "leftarrow": "←", "longleftarrow": "←",
	"leftrightarrow": "↔", "longleftrightarrow": "↔",
	"Rightarrow": "⇒", "Longrightarrow": "⇒", "implies": "⇒",
	"Leftarrow": "⇐", "Longleftarrow": "⇐", "impliedby": "⇐",
	"Leftrightarrow": "⇔", "Longleftrightarrow": "⇔", "iff": "⇔",
	"mapsto": "↦", "uparrow": "↑", "downarrow": "↓", "nearrow": "↗", "searrow": "↘",

	// Big operators, calculus & logic
	"sum": "∑", "prod": "∏", "coprod": "∐",
	"int": "∫", "iint": "∬", "iiint": "∭", "oint": "∮",
	"partial": "∂", "nabla": "∇", "infty": "∞",
	"forall": "∀", "exists": "∃", "nexists": "∄",
	"emptyset": "∅", "varnothing": "∅",
	"neg": "¬", "lnot": "¬", "therefore": "∴", "because": "∵",

	// Delimiters, dots & misc
	"langle": "⟨", "rangle": "⟩",
	"lfloor": "⌊", "rfloor": "⌋", "lceil": "⌈", "rceil": "⌉",
	"dots": "…", "ldots": "…", "cdots": "⋯", "vdots": "⋮", "ddots": "⋱",
	"prime": "′", "degree": "°", "angle": "∠", "triangle": "△",
	"top": "ᵀ", "bot": "⊥", "ell": "ℓ", "hbar": "ℏ",
	"Re": "ℜ", "Im": "ℑ", "aleph": "ℵ",
}
