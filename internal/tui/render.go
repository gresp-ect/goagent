package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"gocode/internal/contextctl"
	"gocode/internal/security"
	"gocode/internal/tools"
)

const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiBlink   = "\x1b[5m"
	ansiStrike  = "\x1b[9m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiCyan    = "\x1b[36m"
	ansiGray    = "\x1b[90m"
	ansiBRed    = "\x1b[91m"
	ansiBGreen  = "\x1b[92m"
	ansiBYellow = "\x1b[93m"
	ansiBCyan   = "\x1b[96m"
	ansiBWhite  = "\x1b[97m"
	ansiBlack   = "\x1b[30m"
	ansiBgCyan  = "\x1b[46m"
	ansiBgYel   = "\x1b[43m"
	ansiBgRed   = "\x1b[41m"
)

type rgbColor struct{ r, g, b uint8 }

func fgRGB(c rgbColor) string { return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.r, c.g, c.b) }
func bgRGB(c rgbColor) string { return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c.r, c.g, c.b) }

var (
	thinkingBodyStyle = ansiDim + fgRGB(rgbColor{134, 142, 156})
	thinkingMetaStyle = ansiDim + fgRGB(rgbColor{104, 112, 126})

	mdCodeFG       = fgRGB(rgbColor{198, 222, 245})
	mdInlineCodeFG = fgRGB(rgbColor{125, 211, 252})

	pillModelBG  = rgbColor{126, 196, 212}
	pillModelFG  = rgbColor{20, 26, 32}
	pillBranchBG = rgbColor{72, 79, 92}
	pillBranchFG = rgbColor{232, 236, 244}
	pillCtxBG    = rgbColor{62, 114, 166}
	pillCtxFG    = rgbColor{245, 248, 252}
	pillOutBG    = rgbColor{182, 140, 174}
	pillOutFG    = rgbColor{26, 22, 32}

	welcomeBoxStyle = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("242")).
			Padding(0, 1)
)

func paint(s string, codes ...string) string {
	if s == "" || len(codes) == 0 {
		return s
	}
	return strings.Join(codes, "") + s + ansiReset
}

func paintThinking(s, style string) string {
	if s == "" {
		return ""
	}
	return style + s + ansiReset
}

func modeBadge(m security.Mode) string {
	switch m {
	case security.ModePlan:
		return paint(" PLAN ", ansiBold, ansiBlack, ansiBgCyan)
	case security.ModeAutoEdit:
		return paint("AUTO-EDIT", ansiBold, ansiBGreen)
	case security.ModeAuto:
		return paint("AUTO", ansiBold, ansiBYellow)
	case security.ModeYolo:
		return paint(" YOLO ", ansiBold, ansiBWhite, ansiBgRed)
	default:
		return paint("ASK", ansiGray)
	}
}

// gopherMascot returns a slanted ANSI-colored GO wordmark for the welcome banner.
// Solid block glyphs with a wide gap: G has an open right side plus a clear inner
// crossbar, while O is a closed ring, so the two letters read distinctly.
func gopherMascot() []string {
	goBlue := fgRGB(rgbColor{0, 173, 216})
	gRows := []string{
		" ██████ ",
		"██      ",
		"██      ",
		"██  ████",
		"██    ██",
		" ██████ ",
	}
	oRows := []string{
		" ██████ ",
		"██    ██",
		"██    ██",
		"██    ██",
		"██    ██",
		" ██████ ",
	}
	out := make([]string, len(gRows))
	for i := range gRows {
		// Italic shear: each row shifts left as it goes down.
		row := gRows[i] + "   " + oRows[i]
		out[i] = strings.Repeat(" ", len(gRows)-1-i) + paint(row, ansiBold, goBlue)
	}
	return out
}

func welcomeLines(m *model, width int) []string {
	innerW := min(max(16, width-6), 78)
	// welcomeBoxStyle adds 2 border cols + 2 padding cols; content area is innerW-2.
	contentW := max(12, innerW-2)
	titleLine := paint("✻", ansiBCyan, ansiBold) + " " + paint("Welcome to Go Code!", ansiBold, ansiBWhite)
	if m.title != "" && m.title != "New session" {
		titleLine += paint(" · "+truncateWidth(m.title, max(8, contentW-24)), ansiGray)
	}
	rows := []string{
		titleLine,
		"",
		paint("  model: ", ansiGray) + m.model + paint(" ("+m.provider+")", ansiGray),
		paint("  mode:  ", ansiGray) + modeBadge(m.mode) + paint(" · Shift+Tab to cycle", ansiGray),
		paint("  cwd:   ", ansiGray) + m.workdir,
	}
	if m.skillsCount > 0 || m.mcpCount > 0 {
		var ext []string
		if m.skillsCount > 0 {
			ext = append(ext, fmt.Sprintf("skills: %d", m.skillsCount))
		}
		if m.mcpCount > 0 {
			ext = append(ext, fmt.Sprintf("mcp: %d", m.mcpCount))
		}
		rows = append(rows, paint("  ext:   "+strings.Join(ext, " · "), ansiGray))
	}
	helpRow := paint("  /help · /mode · /resume · Ctrl+T · PgUp/PgDn · Ctrl+L", ansiGray)

	mascot := gopherMascot()
	mascotW := 0
	for _, l := range mascot {
		if w := displayWidth(l); w > mascotW {
			mascotW = w
		}
	}
	const gap = 3
	sideBySide := contentW >= mascotW+gap+24
	infoW := contentW
	if sideBySide {
		infoW = contentW - mascotW - gap
	}
	for i := range rows {
		rows[i] = truncateWidth(rows[i], infoW)
	}

	var body string
	if sideBySide {
		padded := make([]string, len(mascot))
		for i, l := range mascot {
			padded[i] = l + strings.Repeat(" ", mascotW-displayWidth(l)+gap)
		}
		body = lipgloss.JoinHorizontal(lipgloss.Top, strings.Join(padded, "\n"), strings.Join(rows, "\n"))
	} else {
		stack := make([]string, 0, len(mascot)+len(rows))
		for _, l := range mascot {
			stack = append(stack, truncateWidth(l, contentW))
		}
		stack = append(stack, rows...)
		body = strings.Join(stack, "\n")
	}
	// Help/shortcut hints span the full box width so they are never clipped by
	// the narrower info column.
	body += "\n" + truncateWidth(helpRow, contentW)
	rendered := welcomeBoxStyle.Width(innerW + 2).Render(body)
	out := strings.Split(rendered, "\n")
	out = append(out, "")
	return out
}

func formatThinkingEntry(thinking string, expanded bool, width int) []string {
	clean := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(thinking), "\r\n", "\n"), "\t", "    ")
	rawLines := strings.Split(clean, "\n")
	lineCount := len(rawLines)
	charCount := utf8.RuneCountInString(thinking)
	lineWord := "lines"
	if lineCount == 1 {
		lineWord = "line"
	}
	meta := fmt.Sprintf("(%d %s · %d chars)", lineCount, lineWord, charCount)

	if !expanded {
		preview := ""
		for _, l := range rawLines {
			if t := strings.TrimSpace(l); t != "" {
				preview = t
				break
			}
		}
		head := paintThinking("  ▸ Thinking ", thinkingBodyStyle) + paintThinking(meta, thinkingMetaStyle)
		hint := paintThinking(" [Ctrl+T 展开]", thinkingMetaStyle)
		avail := width - displayWidth(head) - displayWidth(hint)
		if preview != "" && avail >= 10 {
			snip := truncateWidth(preview, avail-6)
			head += paintThinking(" · \""+snip+"\"", thinkingMetaStyle)
		}
		return []string{truncateWidth(head+hint, width)}
	}

	bodyW := max(12, width-4)
	wrapped := wrapANSI(rawLines, bodyW)
	out := make([]string, 0, len(wrapped)+1)
	out = append(out, truncateWidth(paintThinking("  ▾ Thinking ", thinkingBodyStyle)+paintThinking(meta+" [Ctrl+T 折叠]", thinkingMetaStyle), width))
	bar := paintThinking("  │ ", thinkingMetaStyle)
	for _, l := range wrapped {
		out = append(out, bar+paintThinking(l, thinkingBodyStyle))
	}
	return out
}

// formatLiveThinkingPreview renders a compact streaming tail of the active
// thinking block (at most maxTailLines lines) so users immediately see live
// reasoning even when committed thinking entries stay collapsed.
func formatLiveThinkingPreview(thinking string, width, maxTailLines int) []string {
	clean := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(thinking), "\r\n", "\n"), "\t", "    ")
	if clean == "" {
		return nil
	}
	rawLines := strings.Split(clean, "\n")
	charCount := utf8.RuneCountInString(thinking)
	meta := fmt.Sprintf("(%d lines · %d chars)", len(rawLines), charCount)
	if len(rawLines) == 1 {
		meta = fmt.Sprintf("(1 line · %d chars)", charCount)
	}
	bodyW := max(12, width-4)
	wrapped := wrapANSI(rawLines, bodyW)
	if maxTailLines <= 0 {
		maxTailLines = 4
	}
	omitted := 0
	if len(wrapped) > maxTailLines {
		omitted = len(wrapped) - maxTailLines
		wrapped = wrapped[omitted:]
	}
	out := make([]string, 0, len(wrapped)+2)
	out = append(out, truncateWidth(paintThinking("  ▸ Thinking ", thinkingBodyStyle)+paintThinking(meta+" [Ctrl+T 展开全部]", thinkingMetaStyle), width))
	bar := paintThinking("  │ ", thinkingMetaStyle)
	if omitted > 0 {
		out = append(out, truncateWidth(bar+paintThinking(fmt.Sprintf("... (%d earlier lines)", omitted), thinkingMetaStyle), width))
	}
	for _, l := range wrapped {
		out = append(out, truncateWidth(bar+paintThinking(l, thinkingBodyStyle), width))
	}
	return out
}

func indexFoldASCII(s, sub string, start int) int {
	if start < 0 {
		start = 0
	}
	if len(sub) == 0 {
		return start
	}
	for i := start; i+len(sub) <= len(s); i++ {
		match := true
		for j := 0; j < len(sub); j++ {
			a, b := s[i+j], sub[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func splitThinkingTags(text string) (thinking, answer string) {
	var thinkParts []string
	var answerBuf strings.Builder
	pos := 0
	for pos < len(text) {
		i1 := indexFoldASCII(text, "<think>", pos)
		i2 := indexFoldASCII(text, "<thinking>", pos)
		openIdx := -1
		openLen := 0
		closeTag := ""
		switch {
		case i1 >= 0 && (i2 < 0 || i1 <= i2):
			openIdx, openLen, closeTag = i1, len("<think>"), "</think>"
		case i2 >= 0:
			openIdx, openLen, closeTag = i2, len("<thinking>"), "</thinking>"
		}
		if openIdx < 0 {
			answerBuf.WriteString(text[pos:])
			break
		}
		openEnd := openIdx + openLen
		closeIdx := indexFoldASCII(text, closeTag, openEnd)
		if closeIdx < 0 {
			if pos == 0 && strings.TrimSpace(text[:openIdx]) == "" {
				if inner := strings.TrimSpace(text[openEnd:]); inner != "" {
					thinkParts = append(thinkParts, inner)
				}
			} else {
				answerBuf.WriteString(text[pos:])
			}
			break
		}
		answerBuf.WriteString(text[pos:openIdx])
		if inner := strings.TrimSpace(text[openEnd:closeIdx]); inner != "" {
			thinkParts = append(thinkParts, inner)
		}
		pos = closeIdx + len(closeTag)
	}
	return strings.Join(thinkParts, "\n\n"), strings.TrimSpace(answerBuf.String())
}

func formatTodoRow(it tools.TodoItem, maxW int, blinkOn bool) string {
	var icon string
	var text string
	switch it.Status {
	case "completed":
		icon = paint("○ ", ansiBGreen)
		text = paint(it.Content, ansiDim, ansiStrike, ansiGray)
	case "cancelled":
		icon = paint("✕ ", ansiDim, ansiGray)
		text = paint(it.Content, ansiDim, ansiStrike, ansiGray)
	case "in_progress":
		if blinkOn {
			icon = paint("● ", ansiBold, ansiBCyan, ansiBlink)
		} else {
			icon = paint("● ", ansiDim, ansiCyan)
		}
		text = paint(it.Content, ansiBold, ansiBWhite)
	default:
		icon = paint("○ ", ansiGray)
		text = fgRGB(rgbColor{203, 213, 225}) + it.Content + ansiReset
	}
	return truncateWidth(icon+text, maxW)
}

func formatTodoStreamEntry(todos []tools.TodoItem, blinkOn bool, width int) []string {
	done := 0
	for _, it := range todos {
		if it.Status == "completed" || it.Status == "cancelled" {
			done++
		}
	}
	header := paint("● ", ansiBCyan) + paint("Update Todos", ansiBold, ansiBWhite)
	if len(todos) > 0 {
		header += paint(fmt.Sprintf(" (%d/%d)", done, len(todos)), ansiGray)
	}
	if len(todos) == 0 {
		return []string{
			header,
			paint("  ⎿  ", ansiGray) + paint("(cleared)", ansiDim, ansiGray),
			"",
		}
	}
	out := make([]string, 0, len(todos)+2)
	out = append(out, truncateWidth(header, width))
	rowW := max(4, width-5)
	for i, it := range todos {
		pfx := "     "
		if i == 0 {
			pfx = paint("  ⎿  ", ansiGray)
		}
		out = append(out, pfx+formatTodoRow(it, rowW, blinkOn))
	}
	out = append(out, "")
	return out
}

func renderTodoMiniBar(done, total int) string {
	const barW = 8
	if total <= 0 {
		return ""
	}
	filled := (done*barW + total/2) / total
	if done > 0 && filled == 0 {
		filled = 1
	}
	if filled > barW {
		filled = barW
	}
	return paint(strings.Repeat("━", filled), ansiGreen) + paint(strings.Repeat("─", barW-filled), ansiDim, ansiGray)
}

func renderTodoDrawer(todos []tools.TodoItem, collapsed, blinkOn bool, width, maxOverlayH int) []string {
	if len(todos) == 0 {
		return nil
	}
	done := 0
	var active string
	for _, td := range todos {
		switch td.Status {
		case "completed", "cancelled":
			done++
		case "in_progress":
			if active == "" {
				active = td.Content
			}
		case "pending":
			if active == "" {
				active = td.Content
			}
		}
	}
	if done == len(todos) {
		return []string{truncateWidth(paint(fmt.Sprintf("  ✓ %d/%d tasks completed", done, len(todos)), ansiBGreen), width)}
	}
	if collapsed {
		summary := paint(fmt.Sprintf("  ○ %d/%d tasks", done, len(todos)), ansiBGreen)
		if active != "" {
			summary += paint(" · ● ", ansiBCyan) + paint(active, ansiBWhite)
		}
		summary += paint("  (/tasks)", ansiDim, ansiGray)
		return []string{truncateWidth(summary, width)}
	}

	capItems := min(5, max(1, maxOverlayH-2))
	chosen := selectVisibleTodos(todos, capItems)
	left := paint("  Tasks ", ansiBold, ansiBWhite) +
		paint(fmt.Sprintf("%d/%d", done, len(todos)), ansiBGreen) + " " +
		renderTodoMiniBar(done, len(todos))
	right := "/tasks 折叠"
	if len(todos) > len(chosen) {
		right = fmt.Sprintf("+%d more · %s", len(todos)-len(chosen), right)
	}
	header := joinLR(left, paint(right, ansiDim, ansiGray), width)

	out := make([]string, 0, len(chosen)+2)
	out = append(out, paint(strings.Repeat("─", width), ansiDim, ansiGray))
	out = append(out, header)
	rowW := max(4, width-4)
	for _, it := range chosen {
		out = append(out, "  "+formatTodoRow(it, rowW, blinkOn))
	}
	return out
}

func selectVisibleTodos(todos []tools.TodoItem, capItems int) []tools.TodoItem {
	if len(todos) <= capItems {
		return todos
	}
	pick := make([]bool, len(todos))
	count := 0
	for i, it := range todos {
		if it.Status == "in_progress" && count < capItems {
			pick[i] = true
			count++
		}
	}
	for i, it := range todos {
		if it.Status == "pending" && !pick[i] && count < capItems {
			pick[i] = true
			count++
		}
	}
	for i := len(todos) - 1; i >= 0 && count < capItems; i-- {
		if !pick[i] {
			pick[i] = true
			count++
		}
	}
	out := make([]tools.TodoItem, 0, count)
	for i, it := range todos {
		if pick[i] {
			out = append(out, it)
		}
	}
	return out
}

func formatMarkdownEntry(text string, width int) []string {
	clean := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(text), "\r\n", "\n"), "\t", "    ")
	raw := strings.Split(clean, "\n")
	bodyW := max(4, width-4)
	var out []string
	first := true
	prefix := func() string {
		if first {
			first = false
			return paint("● ", ansiBWhite)
		}
		return "  "
	}

	inCode := false
	for i := 0; i < len(raw); i++ {
		line := raw[i]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !inCode {
				lang := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
				if lang == "" {
					lang = "code"
				}
				out = append(out, prefix()+paint("┌─ "+lang, ansiDim, ansiCyan))
				inCode = true
			} else {
				out = append(out, prefix()+paint("└─", ansiDim, ansiGray))
				inCode = false
			}
			continue
		}
		if inCode {
			// Indent code without left guide bars so mouse-selecting code copies cleanly.
			for _, wl := range wrapANSI([]string{paint(line, mdCodeFG)}, max(12, bodyW-2)) {
				out = append(out, prefix()+"  "+wl)
			}
			continue
		}
		if tableLines, nextIdx, ok := parseMarkdownTable(raw, i, bodyW); ok {
			for _, tl := range tableLines {
				out = append(out, prefix()+tl)
			}
			i = nextIdx
			continue
		}
		if trimmed == "---" || trimmed == "***" || trimmed == "___" {
			out = append(out, prefix()+paint(strings.Repeat("─", min(28, max(8, width-6))), ansiDim, ansiGray))
			continue
		}
		if lvl, hText, ok := parseMarkdownHeading(trimmed); ok {
			style := []string{ansiBold, ansiBWhite}
			if lvl >= 3 {
				style = []string{ansiBold, ansiBCyan}
			}
			for _, wl := range wrapANSI([]string{paint(formatInlineMarkdown(hText), style...)}, bodyW) {
				out = append(out, prefix()+wl)
			}
			continue
		}
		if strings.HasPrefix(trimmed, "> ") || trimmed == ">" {
			q := strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))
			for _, wl := range wrapANSI([]string{paint(formatInlineMarkdown(q), ansiGray)}, bodyW) {
				out = append(out, prefix()+paint("┃ ", ansiDim, ansiCyan)+wl)
			}
			continue
		}
		if indent, item, ok := parseMarkdownBullet(line); ok {
			bPrefix := indent + paint("• ", ansiBCyan)
			bW := max(10, bodyW-displayWidth(indent)-2)
			wrapped := wrapANSI([]string{formatInlineMarkdown(item)}, bW)
			for j, wl := range wrapped {
				if j == 0 {
					out = append(out, prefix()+bPrefix+wl)
				} else {
					out = append(out, prefix()+indent+"  "+wl)
				}
			}
			continue
		}
		for _, wl := range wrapANSI([]string{formatInlineMarkdown(line)}, bodyW) {
			out = append(out, prefix()+wl)
		}
	}
	out = append(out, "")
	return out
}

type tableAlign int

const (
	alignLeft tableAlign = iota
	alignCenter
	alignRight
)

func parseMarkdownTable(lines []string, start int, maxW int) ([]string, int, bool) {
	if start+1 >= len(lines) {
		return nil, start, false
	}
	headRow, ok1 := splitTableRow(lines[start])
	aligns, ok2 := parseTableSeparator(lines[start+1])
	if !ok1 || !ok2 || len(headRow) == 0 || len(aligns) != len(headRow) {
		return nil, start, false
	}

	cols := len(headRow)
	rows := [][]string{headRow}
	end := start + 1
	for i := start + 2; i < len(lines); i++ {
		cells, ok := splitTableRow(lines[i])
		if !ok {
			break
		}
		row := make([]string, cols)
		for c := 0; c < cols && c < len(cells); c++ {
			row[c] = cells[c]
		}
		rows = append(rows, row)
		end = i
	}

	// Render inline formatting per cell once so displayWidth measures visible chars.
	styledRows := make([][]string, len(rows))
	colW := make([]int, cols)
	for r, row := range rows {
		styledRows[r] = make([]string, cols)
		for c, cell := range row {
			styled := formatInlineMarkdown(strings.TrimSpace(cell))
			styledRows[r][c] = styled
			if w := displayWidth(styled); w > colW[c] {
				colW[c] = w
			}
		}
		for c := range colW {
			if colW[c] < 1 {
				colW[c] = 1
			}
		}
	}

	// Shrink widest columns proportionally if the table exceeds available width.
	overhead := 3*cols + 1
	availCols := max(cols*3, maxW-overhead)
	sumW := 0
	for _, w := range colW {
		sumW += w
	}
	for sumW > availCols {
		maxIdx := -1
		for c, w := range colW {
			if w > 3 && (maxIdx < 0 || w > colW[maxIdx]) {
				maxIdx = c
			}
		}
		if maxIdx < 0 {
			break
		}
		colW[maxIdx]--
		sumW--
	}

	border := func(left, mid, right string) string {
		var b strings.Builder
		b.WriteString(left)
		for c, w := range colW {
			b.WriteString(strings.Repeat("─", w+2))
			if c < cols-1 {
				b.WriteString(mid)
			}
		}
		b.WriteString(right)
		return paint(b.String(), ansiDim, ansiGray)
	}

	var out []string
	out = append(out, border("┌", "┬", "┐"))
	for r, row := range styledRows {
		wrappedCells := make([][]string, cols)
		rowHeight := 1
		for c, cell := range row {
			lines := wrapANSI([]string{cell}, colW[c])
			if len(lines) == 0 {
				lines = []string{""}
			}
			wrappedCells[c] = lines
			if len(lines) > rowHeight {
				rowHeight = len(lines)
			}
		}
		for ln := 0; ln < rowHeight; ln++ {
			var b strings.Builder
			b.WriteString(paint("│", ansiDim, ansiGray))
			for c := 0; c < cols; c++ {
				cellText := ""
				if ln < len(wrappedCells[c]) {
					cellText = wrappedCells[c][ln]
				}
				padded := alignTableCell(cellText, colW[c], aligns[c])
				if r == 0 {
					padded = paint(padded, ansiBold, ansiBCyan)
				}
				b.WriteByte(' ')
				b.WriteString(padded)
				b.WriteByte(' ')
				b.WriteString(paint("│", ansiDim, ansiGray))
			}
			out = append(out, b.String())
		}
		if r == 0 {
			out = append(out, border("├", "┼", "┤"))
		}
	}
	out = append(out, border("└", "┴", "┘"))
	return out, end, true
}

func splitTableRow(line string) ([]string, bool) {
	t := strings.TrimSpace(line)
	if !strings.Contains(t, "|") {
		return nil, false
	}
	t = strings.TrimPrefix(t, "|")
	t = strings.TrimSuffix(t, "|")
	parts := strings.Split(t, "|")
	if len(parts) < 2 {
		return nil, false
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts, true
}

func parseTableSeparator(line string) ([]tableAlign, bool) {
	parts, ok := splitTableRow(line)
	if !ok {
		return nil, false
	}
	aligns := make([]tableAlign, len(parts))
	for i, p := range parts {
		if len(p) < 3 {
			return nil, false
		}
		leftColon := strings.HasPrefix(p, ":")
		rightColon := strings.HasSuffix(p, ":")
		core := strings.TrimSuffix(strings.TrimPrefix(p, ":"), ":")
		if len(core) == 0 || strings.Trim(core, "-") != "" {
			return nil, false
		}
		switch {
		case leftColon && rightColon:
			aligns[i] = alignCenter
		case rightColon:
			aligns[i] = alignRight
		default:
			aligns[i] = alignLeft
		}
	}
	return aligns, true
}

func alignTableCell(s string, w int, align tableAlign) string {
	cur := displayWidth(s)
	if cur >= w {
		return truncateWidth(s, w)
	}
	pad := w - cur
	switch align {
	case alignRight:
		return strings.Repeat(" ", pad) + s
	case alignCenter:
		l := pad / 2
		r := pad - l
		return strings.Repeat(" ", l) + s + strings.Repeat(" ", r)
	default:
		return s + strings.Repeat(" ", pad)
	}
}

func parseMarkdownHeading(trimmed string) (int, string, bool) {
	lvl := 0
	for lvl < len(trimmed) && trimmed[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl > 6 || lvl >= len(trimmed) || trimmed[lvl] != ' ' {
		return 0, "", false
	}
	return lvl, strings.TrimSpace(trimmed[lvl+1:]), true
}

func parseMarkdownBullet(line string) (indent, item string, ok bool) {
	trimmedLeft := strings.TrimLeft(line, " ")
	indentLen := len(line) - len(trimmedLeft)
	if len(trimmedLeft) < 2 {
		return "", "", false
	}
	if (trimmedLeft[0] == '-' || trimmedLeft[0] == '*' || trimmedLeft[0] == '+') && trimmedLeft[1] == ' ' {
		return strings.Repeat(" ", min(indentLen, 6)), trimmedLeft[2:], true
	}
	return "", "", false
}

func formatInlineMarkdown(s string) string {
	if !strings.ContainsAny(s, "`*") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				code := s[i+1 : i+1+end]
				b.WriteString(mdInlineCodeFG)
				b.WriteString(code)
				b.WriteString(ansiReset)
				i += end + 2
				continue
			}
		}
		if i+1 < len(s) && s[i] == '*' && s[i+1] == '*' {
			if end := strings.Index(s[i+2:], "**"); end > 0 {
				bold := s[i+2 : i+2+end]
				b.WriteString(ansiBold)
				b.WriteString(ansiBWhite)
				b.WriteString(bold)
				b.WriteString(ansiReset)
				i += end + 4
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

type statusSeg struct {
	bg      rgbColor
	fg      rgbColor
	content string
}

func (m *model) renderStatusLine(width int) string {
	modelName := strings.TrimSpace(m.model)
	if modelName == "" {
		modelName = "default"
	}
	outText := "Out: -- t/s"
	if m.outTPS > 0 {
		if m.outTPS >= 1000 {
			outText = fmt.Sprintf("Out: %.1fk t/s", m.outTPS/1000.0)
		} else {
			outText = fmt.Sprintf("Out: %.1f t/s", m.outTPS)
		}
	}

	build := func(barW int, ctxLabel, mName, branch string) string {
		segs := []statusSeg{
			{bg: pillModelBG, fg: pillModelFG, content: "Model: " + mName},
		}
		if branch != "" {
			segs = append(segs, statusSeg{bg: pillBranchBG, fg: pillBranchFG, content: "⎇ " + branch})
		}
		ctxText := "--"
		if m.ctxStats.Budget > 0 {
			ctxText = fmt.Sprintf("%s/%s (%d%%)", fmtContextTokens(m.ctxStats.UsedTokens), fmtContextTokens(m.ctxStats.Budget), m.ctxStats.Percent)
		}
		bar := buildContextBar(m.ctxStats, barW, pillCtxBG, pillCtxFG)
		segs = append(segs, statusSeg{bg: pillCtxBG, fg: pillCtxFG, content: ctxLabel + bar + " " + ctxText})
		segs = append(segs, statusSeg{bg: pillOutBG, fg: pillOutFG, content: outText})
		return "  " + renderPowerline(segs)
	}

	for _, barW := range []int{20, 14, 8, 4} {
		line := build(barW, "Context: ", modelName, m.gitBranch)
		if displayWidth(line) <= width {
			return line
		}
	}
	shortModel := truncateWidth(modelName, 18)
	shortBranch := truncateWidth(m.gitBranch, 14)
	line := build(4, "Ctx: ", shortModel, shortBranch)
	return truncateWidth(line, width)
}

func (m *model) renderModeHintLine(width int) string {
	if m.notice != "" {
		c := ansiGreen
		if m.noticeErr {
			c = ansiBRed
		}
		return "  " + paint(truncateWidth(m.notice, max(10, width-2)), c)
	}
	var label string
	switch m.mode {
	case security.ModeYolo:
		label = ansiBold + fgRGB(rgbColor{251, 113, 133}) + "▸▸ bypass permissions on" + ansiReset
	case security.ModeAuto:
		label = ansiBold + fgRGB(rgbColor{251, 191, 36}) + "▸▸ auto permissions on" + ansiReset
	case security.ModeAutoEdit:
		label = ansiBold + fgRGB(rgbColor{74, 222, 128}) + "▸▸ accept edits on" + ansiReset
	case security.ModePlan:
		label = ansiBold + fgRGB(rgbColor{103, 232, 249}) + "⏸ plan mode on (read-only)" + ansiReset
	default:
		label = fgRGB(rgbColor{203, 213, 225}) + "▸ ask permissions on" + ansiReset
	}
	line := "  " + label + fgRGB(rgbColor{133, 142, 158}) + " (shift+tab to cycle)" + ansiReset
	if m.scrollOffset > 0 {
		line += paint(fmt.Sprintf(" · ↕ history +%d lines (PgDn / wheel down)", m.scrollOffset), ansiBYellow)
	} else if m.running {
		line += paint(" · enter to queue · ctrl+c to cancel", ansiDim)
	} else {
		line += paint(" · ctrl+t thinking · /copy (ctrl+y)", ansiDim)
	}
	return truncateWidth(line, width)
}

func oneLinePreview(s string) string {
	clean := sanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\t", " "))
	return strings.TrimSpace(strings.ReplaceAll(clean, "\n", " "))
}

func renderPowerline(segs []statusSeg) string {
	if len(segs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(fgRGB(segs[0].bg))
	b.WriteString("\uE0B6")
	for i, seg := range segs {
		b.WriteString(bgRGB(seg.bg))
		b.WriteString(fgRGB(seg.fg))
		b.WriteByte(' ')
		b.WriteString(seg.content)
		b.WriteByte(' ')
		if i < len(segs)-1 {
			b.WriteString(fgRGB(seg.bg))
			b.WriteString(bgRGB(segs[i+1].bg))
			b.WriteString("\uE0B0")
		} else {
			b.WriteString("\x1b[49m")
			b.WriteString(fgRGB(seg.bg))
			b.WriteString("\uE0B4")
			b.WriteString(ansiReset)
		}
	}
	return b.String()
}

func buildContextBar(st contextctl.Stats, barW int, pillBG, pillFG rgbColor) string {
	if barW <= 0 {
		return "[]"
	}
	pct := min(100, max(0, st.Percent))
	filled := (pct*barW + 50) / 100
	if st.UsedTokens > 0 && filled == 0 {
		filled = 1
	}
	empty := max(0, barW-filled)

	fillColor := rgbColor{245, 235, 198}
	if st.Percent >= 86 {
		fillColor = rgbColor{252, 165, 165}
	} else if st.Percent >= 72 {
		fillColor = rgbColor{250, 204, 21}
	}
	bracketColor := rgbColor{210, 226, 242}
	emptyColor := rgbColor{150, 184, 216}

	var b strings.Builder
	b.WriteString(fgRGB(bracketColor))
	b.WriteByte('[')
	if filled > 0 {
		b.WriteString(fgRGB(fillColor))
		b.WriteString(strings.Repeat("█", filled))
	}
	if empty > 0 {
		b.WriteString(fgRGB(emptyColor))
		b.WriteString(strings.Repeat("▒", empty))
	}
	b.WriteString(fgRGB(bracketColor))
	b.WriteByte(']')
	b.WriteString(bgRGB(pillBG))
	b.WriteString(fgRGB(pillFG))
	return b.String()
}

// FormatToolCall renders a tool call concisely: ● Tool(arg).
func FormatToolCall(name string, raw json.RawMessage) string {
	target := extractToolTarget(raw)
	return paint("● ", ansiBCyan) + paint(name, ansiBold, ansiBWhite) + paint("("+truncateWidth(target, 48)+")", ansiGray)
}

func sanitizeTerminalText(s string) string {
	stripped := ansi.Strip(s)
	var b strings.Builder
	b.Grow(len(stripped))
	for _, r := range stripped {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			// Drop raw terminal control bytes so untrusted output cannot move the cursor.
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func extractToolTarget(raw json.RawMessage) string {
	var args map[string]any
	_ = json.Unmarshal(raw, &args)
	str := func(k string) string {
		if v, ok := args[k].(string); ok {
			return strings.TrimSpace(sanitizeTerminalText(strings.ReplaceAll(v, "\n", " ")))
		}
		return ""
	}
	target := str("path")
	if target == "" {
		if src, dst := str("source"), str("destination"); src != "" || dst != "" {
			target = src + " -> " + dst
		}
	}
	if target == "" {
		target = str("command")
	}
	if target == "" {
		target = str("pattern")
	}
	if target == "" {
		target = str("url")
	}
	if target == "" {
		target = str("query")
	}
	if target == "" {
		target = str("action")
		if srv := str("server"); srv != "" {
			target += " " + srv
		} else if id := str("id"); id != "" {
			target += " " + id
		}
	}
	if target == "" {
		role := str("role")
		iso := str("isolation")
		task := str("task")
		switch {
		case role != "" && iso != "":
			target = iso + ": " + role
		case role != "":
			target = role
		case iso != "" && task != "":
			target = iso + ": " + task
		case task != "":
			target = task
		}
	}
	if target == "" {
		target = str("question")
	}
	if target == "" {
		target = str("name")
	}
	if target == "" {
		if todos, ok := args["todos"].([]any); ok {
			target = fmt.Sprintf("%d items", len(todos))
		}
	}
	return target
}

// FormatToolResult renders a concise indented result line.
func FormatToolResult(output string, isErr bool, elapsed time.Duration) string {
	clean := sanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(output, "\r\n", "\n"), "\t", " "))
	lines := strings.Split(strings.TrimSpace(clean), "\n")
	head := ""
	extraLines := max(0, len(lines)-1)
	if len(lines) > 0 {
		head = strings.TrimSpace(lines[0])
	}
	// Skip redundant "URL: <url> (status N)" line so web_fetch shows actual content preview.
	if !isErr && strings.HasPrefix(head, "URL: ") && len(lines) > 1 {
		status := ""
		if idx := strings.LastIndex(head, "(status "); idx >= 0 {
			status = strings.TrimSuffix(head[idx+1:], ")")
		}
		for i := 1; i < len(lines); i++ {
			if t := strings.TrimSpace(lines[i]); t != "" {
				if status != "" {
					head = status + " · " + t
				} else {
					head = t
				}
				extraLines = len(lines) - 1 - i
				break
			}
		}
	}
	if extraLines > 0 {
		head = fmt.Sprintf("%s (+%d lines)", truncateWidth(head, 44), extraLines)
	} else {
		head = truncateWidth(head, 56)
	}
	if elapsed >= 50*time.Millisecond {
		head += fmt.Sprintf(" · %dms", elapsed.Milliseconds())
	}
	c := ansiDim
	if isErr {
		c = ansiRed
	}
	return paint("  └ "+head, c)
}

func colorDiff(diff string) []string {
	clean := sanitizeTerminalText(strings.ReplaceAll(strings.ReplaceAll(diff, "\r\n", "\n"), "\t", "    "))
	raw := strings.Split(strings.TrimRight(clean, "\n"), "\n")
	out := make([]string, 0, len(raw))
	for _, l := range raw {
		switch {
		case strings.HasPrefix(l, "---"), strings.HasPrefix(l, "+++"):
			out = append(out, paint("  "+l, ansiBold, ansiBWhite))
		case strings.HasPrefix(l, "@@"):
			out = append(out, paint("  "+l, ansiCyan))
		case strings.HasPrefix(l, "+"):
			out = append(out, paint("  "+l, ansiGreen))
		case strings.HasPrefix(l, "-"):
			out = append(out, paint("  "+l, ansiRed))
		default:
			out = append(out, "  "+l)
		}
	}
	return out
}

func wrapANSI(lines []string, maxW int) []string {
	if maxW < 8 {
		return lines
	}
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if ansi.StringWidth(l) <= maxW {
			out = append(out, l)
			continue
		}
		out = append(out, strings.Split(ansi.Hardwrap(l, maxW, true), "\n")...)
	}
	return out
}

func displayWidth(s string) int {
	return ansi.StringWidth(s)
}

func truncateWidth(s string, maxW int) string {
	if maxW <= 0 || ansi.StringWidth(s) <= maxW {
		return s
	}
	if maxW == 1 {
		return ansi.Truncate(s, 1, "")
	}
	return ansi.Truncate(s, maxW, "…")
}

func tailWidth(s string, maxW int) string {
	if maxW <= 0 || ansi.StringWidth(s) <= maxW {
		return s
	}
	runes := []rune(s)
	w, start := 0, len(runes)
	for start > 0 {
		rw := ansi.StringWidth(string(runes[start-1]))
		if w+rw > maxW {
			break
		}
		w += rw
		start--
	}
	return string(runes[start:])
}

func popRune(s string) string {
	if s == "" {
		return ""
	}
	_, sz := utf8.DecodeLastRuneInString(s)
	return s[:len(s)-sz]
}

func joinLR(left, right string, width int) string {
	lw := displayWidth(left)
	rw := displayWidth(right)
	if lw+rw+1 >= width {
		return truncateWidth(left+" "+right, width)
	}
	return left + strings.Repeat(" ", width-lw-rw) + right
}

func padRight(s string, w int) string {
	s = truncateWidth(s, w)
	if cur := displayWidth(s); cur < w {
		return s + strings.Repeat(" ", w-cur)
	}
	return s
}

func fmtTokens(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func fmtContextTokens(n int) string {
	if n >= 1000000 {
		if n%1000000 == 0 {
			return fmt.Sprintf("%dM", n/1000000)
		}
		return fmt.Sprintf("%.1fM", float64(n)/1000000.0)
	}
	if n >= 1000 {
		if n%1000 == 0 {
			return fmt.Sprintf("%dk", n/1000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1000.0)
	}
	return fmt.Sprintf("%d", n)
}

func fmtDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func fmtRelativeTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return t.Format("01-02 15:04")
	}
}

func detectGitBranch(workdir string) string {
	if strings.TrimSpace(workdir) == "" {
		return ""
	}
	dir, err := filepath.Abs(workdir)
	if err != nil {
		return ""
	}
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			headPath := filepath.Join(dotGit, "HEAD")
			if !info.IsDir() {
				raw, rerr := os.ReadFile(dotGit)
				if rerr != nil {
					return ""
				}
				line := strings.TrimSpace(string(raw))
				if !strings.HasPrefix(line, "gitdir:") {
					return ""
				}
				gd := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
				if !filepath.IsAbs(gd) {
					gd = filepath.Join(dir, gd)
				}
				headPath = filepath.Join(gd, "HEAD")
			}
			headBytes, herr := os.ReadFile(headPath)
			if herr != nil {
				return ""
			}
			head := strings.TrimSpace(string(headBytes))
			if strings.HasPrefix(head, "ref:") {
				ref := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
				return strings.TrimPrefix(ref, "refs/heads/")
			}
			if len(head) >= 7 {
				return head[:7]
			}
			return head
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
