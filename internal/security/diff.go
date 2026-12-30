// Package security provides Unified Diff generation/patching and whitelist
// based path/command review executed inline inside the agent tool pipeline.
package security

import (
	"fmt"
	"strconv"
	"strings"
)

type diffOp struct {
	kind byte // ' ', '-', '+'
	line string
}

// UnifiedDiff generates a standard unified diff between oldText and newText.
func UnifiedDiff(path, oldText, newText string) string {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	ops := diffLines(oldLines, newLines)

	hasChange := false
	for _, op := range ops {
		if op.kind != ' ' {
			hasChange = true
			break
		}
	}
	if !hasChange {
		return ""
	}

	const ctxLines = 3
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", path, path)

	i := 0
	for i < len(ops) {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		hunkStart := max(0, i-ctxLines)
		hunkEnd := i
		for hunkEnd < len(ops) {
			if ops[hunkEnd].kind != ' ' {
				hunkEnd++
				continue
			}
			// Look ahead to see if another change is within 2*ctxLines.
			next := hunkEnd
			for next < len(ops) && ops[next].kind == ' ' && next-hunkEnd <= ctxLines*2 {
				next++
			}
			if next < len(ops) && ops[next].kind != ' ' {
				hunkEnd = next
				continue
			}
			hunkEnd = min(len(ops), hunkEnd+ctxLines)
			break
		}

		oldStart, newStart := 1, 1
		for k := 0; k < hunkStart; k++ {
			if ops[k].kind != '+' {
				oldStart++
			}
			if ops[k].kind != '-' {
				newStart++
			}
		}
		oldCount, newCount := 0, 0
		for k := hunkStart; k < hunkEnd; k++ {
			if ops[k].kind != '+' {
				oldCount++
			}
			if ops[k].kind != '-' {
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart = max(0, oldStart-1)
		}
		if newCount == 0 {
			newStart = max(0, newStart-1)
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for k := hunkStart; k < hunkEnd; k++ {
			b.WriteByte(ops[k].kind)
			b.WriteString(ops[k].line)
			b.WriteByte('\n')
		}
		i = hunkEnd
	}
	return b.String()
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// diffLines computes a minimal line diff using LCS (falls back to simple
// replace for very large files to keep memory bounded).
func diffLines(a, b []string) []diffOp {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	if len(a)*len(b) > 250000 {
		// Trim common prefix/suffix and emit single changed region.
		p := 0
		for p < len(a) && p < len(b) && a[p] == b[p] {
			p++
		}
		s := 0
		for s < len(a)-p && s < len(b)-p && a[len(a)-1-s] == b[len(b)-1-s] {
			s++
		}
		ops := make([]diffOp, 0, len(a)+len(b))
		for i := 0; i < p; i++ {
			ops = append(ops, diffOp{' ', a[i]})
		}
		for i := p; i < len(a)-s; i++ {
			ops = append(ops, diffOp{'-', a[i]})
		}
		for i := p; i < len(b)-s; i++ {
			ops = append(ops, diffOp{'+', b[i]})
		}
		for i := len(a) - s; i < len(a); i++ {
			ops = append(ops, diffOp{' ', a[i]})
		}
		return ops
	}

	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, m+n)
	i, j := 0, 0
	for i < m && j < n {
		if a[i] == b[j] {
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			ops = append(ops, diffOp{'-', a[i]})
			i++
		} else {
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for i < m {
		ops = append(ops, diffOp{'-', a[i]})
		i++
	}
	for j < n {
		ops = append(ops, diffOp{'+', b[j]})
		j++
	}
	return ops
}

// ApplyUnifiedPatch applies a unified diff patch with one or more @@ hunks to
// original content and returns the patched text.
func ApplyUnifiedPatch(original, patch string) (string, error) {
	patch = strings.ReplaceAll(patch, "\r\n", "\n")
	lines := strings.Split(patch, "\n")

	orig := strings.ReplaceAll(original, "\r\n", "\n")
	hadTrailingNL := orig == "" || strings.HasSuffix(orig, "\n")
	var src []string
	if orig != "" {
		src = strings.Split(strings.TrimSuffix(orig, "\n"), "\n")
	}

	var out []string
	srcIdx := 0
	hunks := 0

	for i := 0; i < len(lines); {
		line := lines[i]
		if !strings.HasPrefix(line, "@@") {
			i++
			continue
		}
		oldStart, err := parseHunkHeader(line)
		if err != nil {
			return "", err
		}
		hunks++
		i++

		targetIdx := oldStart - 1
		if targetIdx < 0 {
			targetIdx = 0
		}
		if targetIdx > len(src) {
			return "", fmt.Errorf("hunk %d starts at line %d past end of file (%d lines)", hunks, oldStart, len(src))
		}
		if targetIdx < srcIdx {
			return "", fmt.Errorf("hunk %d overlaps previous hunk", hunks)
		}
		out = append(out, src[srcIdx:targetIdx]...)
		srcIdx = targetIdx

		for i < len(lines) {
			hl := lines[i]
			if strings.HasPrefix(hl, "@@") || strings.HasPrefix(hl, "diff ") || strings.HasPrefix(hl, "--- ") || strings.HasPrefix(hl, "+++ ") {
				break
			}
			if strings.HasPrefix(hl, `\ No newline`) {
				hadTrailingNL = false
				i++
				continue
			}
			if hl == "" {
				// Trailing blank line at end of patch string.
				if i == len(lines)-1 {
					i++
					continue
				}
				hl = " "
			}
			prefix := hl[0]
			content := hl[1:]
			switch prefix {
			case ' ':
				if srcIdx >= len(src) || src[srcIdx] != content {
					got := "<EOF>"
					if srcIdx < len(src) {
						got = src[srcIdx]
					}
					return "", fmt.Errorf("hunk %d context mismatch at line %d: expected %q, got %q", hunks, srcIdx+1, content, got)
				}
				out = append(out, content)
				srcIdx++
			case '-':
				if srcIdx >= len(src) || src[srcIdx] != content {
					got := "<EOF>"
					if srcIdx < len(src) {
						got = src[srcIdx]
					}
					return "", fmt.Errorf("hunk %d delete mismatch at line %d: expected %q, got %q", hunks, srcIdx+1, content, got)
				}
				srcIdx++
			case '+':
				out = append(out, content)
			default:
				return "", fmt.Errorf("hunk %d invalid prefix %q in line %q", hunks, string(prefix), hl)
			}
			i++
		}
	}

	if hunks == 0 {
		return "", fmt.Errorf("no unified diff hunks (@@ ... @@) found in patch")
	}
	out = append(out, src[srcIdx:]...)
	res := strings.Join(out, "\n")
	if hadTrailingNL && len(out) > 0 {
		res += "\n"
	}
	return res, nil
}

func parseHunkHeader(line string) (int, error) {
	// Format: @@ -start[,count] +start[,count] @@
	rest := strings.TrimPrefix(line, "@@ ")
	idx := strings.Index(rest, " ")
	if idx < 0 || !strings.HasPrefix(rest, "-") {
		return 0, fmt.Errorf("invalid hunk header: %q", line)
	}
	oldPart := rest[1:idx]
	if comma := strings.IndexByte(oldPart, ','); comma >= 0 {
		oldPart = oldPart[:comma]
	}
	n, err := strconv.Atoi(oldPart)
	if err != nil {
		return 0, fmt.Errorf("invalid hunk line number in %q: %w", line, err)
	}
	return n, nil
}
