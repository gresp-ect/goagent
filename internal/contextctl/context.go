// Package contextctl manages long-context accounting (provider usage + tail
// estimate with dynamic calibration), multi-tier prune compaction, boundary-safe
// context folding (with optional LLM summarization), project instruction loading,
// and large tool output head+tail offloading outside the prompt context.
package contextctl

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gocode/internal/llm"
)

// Stats describes the current context window utilization for UI badges.
type Stats struct {
	UsedTokens int
	Budget     int
	Percent    int
	Source     string // "usage+tail" | "estimate"
}

// SummarizeFunc optionally produces an LLM-generated summary of older messages
// during context folding. Returning an empty string falls back to fallback.
type SummarizeFunc func(old []llm.Message, structuralFallback string) string

// Controller tracks token usage and performs compaction / offloading.
type Controller struct {
	Budget            int
	MicrocompactRatio float64 // default 0.50 (clears only superseded duplicate/pre-edit reads)
	PruneRatio        float64 // default 0.82 (high watermark to preserve prefix cache)
	PruneTargetRatio  float64 // default 0.48 (batch target after pruning)
	FoldRatio         float64 // default 0.88
	KeepRecent        int     // default 16 messages
	MinKeepRecent     int     // default 4 messages under critical pressure
	KeepLatestImages  int     // default 1 screenshot retained after pruning
	ImagePruneBatch   int     // default 2 accumulated screenshots before batch eviction
	MaxToolOutBytes   int     // default 12288
	MaxBatchToolBytes int     // default 32768 (caps combined single-step tool results)
	OffloadDir        string

	lastServerPrompt int
	lastMsgCount     int
	hasServerUsage   bool
	calibratedFactor float64
}

// New creates a Controller with sensible defaults.
func New(budget int, offloadDir string) *Controller {
	if budget <= 0 {
		budget = 60000
	}
	return &Controller{
		Budget:            budget,
		MicrocompactRatio: 0.50,
		PruneRatio:        0.82,
		PruneTargetRatio:  0.48,
		FoldRatio:         0.88,
		KeepRecent:        16,
		MinKeepRecent:     4,
		KeepLatestImages:  1,
		ImagePruneBatch:   2,
		MaxToolOutBytes:   12 * 1024,
		MaxBatchToolBytes: 32 * 1024,
		OffloadDir:        offloadDir,
		calibratedFactor:  1.0,
	}
}

// RecordUsage records authoritative prompt token usage reported by the provider.
// InputTokens already includes CacheReadTokens and CacheWriteTokens.
func (c *Controller) RecordUsage(u llm.Usage, msgCount int) {
	prompt := u.InputTokens
	if prompt <= 0 {
		prompt = u.CacheReadTokens + u.CacheWriteTokens
	}
	if prompt > 0 {
		c.lastServerPrompt = prompt
		c.lastMsgCount = msgCount
		c.hasServerUsage = true
	}
}

// RecordCalibration updates the local token-estimation multiplier using an
// authoritative prompt token count vs the local Request estimate.
func (c *Controller) RecordCalibration(estimatedPrompt, actualPrompt int) {
	if estimatedPrompt <= 200 || actualPrompt <= 0 {
		return
	}
	ratio := float64(actualPrompt) / float64(estimatedPrompt)
	if ratio < 0.5 {
		ratio = 0.5
	} else if ratio > 2.5 {
		ratio = 2.5
	}
	if c.calibratedFactor <= 0 {
		c.calibratedFactor = ratio
		return
	}
	// Smooth EMA so single spikes don't distort budgeting.
	c.calibratedFactor = c.calibratedFactor*0.6 + ratio*0.4
}

// Stats computes current context usage from provider usage + tail estimate.
func (c *Controller) Stats(system string, msgs []llm.Message, tools []llm.ToolSpec) Stats {
	used := 0
	source := "estimate"
	if c.hasServerUsage && c.lastMsgCount <= len(msgs) {
		tail := 0
		for _, m := range msgs[c.lastMsgCount:] {
			tail += estimateMessage(m)
		}
		used = c.lastServerPrompt + tail
		source = "usage+tail"
	} else {
		raw := llm.EstimateRequest(llm.Request{SystemPrefix: system, Messages: msgs, Tools: tools})
		factor := c.calibratedFactor
		if factor <= 0 {
			factor = 1.0
		}
		used = int(float64(raw) * factor)
	}
	pct := 0
	if c.Budget > 0 {
		pct = (used * 100) / c.Budget
	}
	return Stats{
		UsedTokens: used,
		Budget:     c.Budget,
		Percent:    pct,
		Source:     source,
	}
}

// ShouldMicrocompact reports whether lightweight superseded-read cleanup should run.
func (c *Controller) ShouldMicrocompact(st Stats) bool {
	ratio := c.MicrocompactRatio
	if ratio <= 0 {
		ratio = 0.50
	}
	return c.Budget > 0 && float64(st.UsedTokens) >= float64(c.Budget)*ratio
}

// Microcompact clears only already-superseded duplicate reads and pre-edit stale
// reads before the most recent exchange, keeping all other messages untouched.
func (c *Controller) Microcompact(msgs []llm.Message) ([]llm.Message, int) {
	if len(msgs) <= 4 {
		return msgs, 0
	}
	callInputs, latestReadBySig, latestMutByPath := indexToolCallMeta(msgs)
	cutoff := len(msgs) - 2
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	saved := 0

	for i := 0; i < cutoff; i++ {
		if len(out[i].ToolResults) == 0 {
			continue
		}
		var trs []llm.ToolResult
		cloned := false
		for j, tr := range out[i].ToolResults {
			if tr.IsError || len(tr.Content) <= 400 || strings.HasPrefix(tr.Content, "[pruned ") {
				continue
			}
			if replacement := staleReadReplacement(i, tr, callInputs[tr.ToolCallID], latestReadBySig, latestMutByPath); replacement != "" {
				if !cloned {
					trs = make([]llm.ToolResult, len(out[i].ToolResults))
					copy(trs, out[i].ToolResults)
					cloned = true
				}
				saved += len(tr.Content)
				trs[j].Images = nil
				trs[j].Content = replacement
			}
		}
		if cloned {
			out[i].ToolResults = trs
		}
	}
	if saved > 0 {
		c.hasServerUsage = false
	}
	return out, saved
}

func indexToolCallMeta(msgs []llm.Message) (callInputs map[string]toolCallMeta, latestReadBySig, latestMutByPath map[string]int) {
	callInputs = make(map[string]toolCallMeta)
	latestReadBySig = make(map[string]int)
	latestMutByPath = make(map[string]int)
	for i, m := range msgs {
		for _, tc := range m.ToolCalls {
			sig, path := canonicalToolMeta(tc.Name, tc.Input)
			callInputs[tc.ID] = toolCallMeta{name: tc.Name, sig: sig, path: path}
			if isReadInspectionTool(tc.Name) && sig != "" {
				latestReadBySig[sig] = i
			}
			if isFileMutationTool(tc.Name) && path != "" {
				latestMutByPath[path] = i
			}
		}
	}
	return callInputs, latestReadBySig, latestMutByPath
}

func staleReadReplacement(idx int, tr llm.ToolResult, meta toolCallMeta, latestReadBySig, latestMutByPath map[string]int) string {
	if meta.sig != "" {
		if latestIdx, ok := latestReadBySig[meta.sig]; ok && latestIdx > idx {
			return fmt.Sprintf("[pruned %d chars: superseded by newer identical %s call]", len(tr.Content), tr.Name)
		}
	}
	if tr.Name == "read_file" && meta.path != "" {
		if mutIdx, ok := latestMutByPath[meta.path]; ok && mutIdx > idx {
			return fmt.Sprintf("[pruned %d chars: stale pre-edit read_file for %s; file was later modified]", len(tr.Content), meta.path)
		}
	}
	return ""
}

// ClipBatchToolResults enforces an aggregate byte cap across one step's tool
// results by clipping the largest non-error, non-mutation entries first.
func ClipBatchToolResults(results []llm.ToolResult, maxBatchBytes int) int {
	if maxBatchBytes <= 0 || len(results) <= 1 {
		return 0
	}
	total := 0
	for _, r := range results {
		total += len(r.Content)
	}
	if total <= maxBatchBytes {
		return 0
	}
	saved := 0
	for total > maxBatchBytes {
		maxIdx := -1
		maxLen := 0
		for i, r := range results {
			if r.IsError || isFileMutationTool(r.Name) || len(r.Content) <= 2048 {
				continue
			}
			if len(r.Content) > maxLen {
				maxLen = len(r.Content)
				maxIdx = i
			}
		}
		if maxIdx < 0 {
			break
		}
		head := 700
		tail := 700
		marker := fmt.Sprintf("\n\n... [batch budget clipped %d bytes; re-run targeted read/grep if needed] ...\n\n", maxLen)
		clipped := ClipHeadTailUTF8(results[maxIdx].Content, head, tail, marker)
		if len(clipped) >= maxLen {
			break
		}
		diff := maxLen - len(clipped)
		results[maxIdx].Content = clipped
		total -= diff
		saved += diff
	}
	return saved
}

// ShouldPrune reports whether prune compaction should run.
func (c *Controller) ShouldPrune(st Stats) bool {
	return c.Budget > 0 && float64(st.UsedTokens) >= float64(c.Budget)*c.PruneRatio
}

// ShouldFold reports whether context folding should run.
func (c *Controller) ShouldFold(st Stats) bool {
	return c.Budget > 0 && float64(st.UsedTokens) >= float64(c.Budget)*c.FoldRatio
}

// CountActiveImages returns the total count of attached images across messages.
func CountActiveImages(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, tr := range m.ToolResults {
			n += len(tr.Images)
		}
	}
	return n
}

// ShouldPruneImages reports whether accumulated screenshots reached the batch
// eviction threshold (avoiding per-step mutation on normal turns).
func (c *Controller) ShouldPruneImages(msgs []llm.Message) bool {
	batch := c.ImagePruneBatch
	if batch <= 0 {
		batch = 2
	}
	return CountActiveImages(msgs) >= batch
}

// PruneOldImages strips older screenshots in one batch while retaining only the
// most recent KeepLatestImages (default 1) image-bearing messages.
func (c *Controller) PruneOldImages(msgs []llm.Message) ([]llm.Message, int) {
	keepImgs := c.KeepLatestImages
	if keepImgs <= 0 {
		keepImgs = 1
	}
	imgCutoff := findKeepImageCutoff(msgs, keepImgs)
	if imgCutoff <= 0 {
		return msgs, 0
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	saved := 0
	for i := 0; i < imgCutoff; i++ {
		if len(out[i].ToolResults) == 0 {
			continue
		}
		var trs []llm.ToolResult
		cloned := false
		for j, tr := range out[i].ToolResults {
			if len(tr.Images) == 0 {
				continue
			}
			if !cloned {
				trs = make([]llm.ToolResult, len(out[i].ToolResults))
				copy(trs, out[i].ToolResults)
				cloned = true
			}
			saved += len(tr.Images) * llm.EstimatedImageTokens
			trs[j].Images = nil
		}
		if cloned {
			out[i].ToolResults = trs
		}
	}
	if saved > 0 {
		c.hasServerUsage = false
	}
	return out, saved
}

func findKeepImageCutoff(msgs []llm.Message, keepMsgs int) int {
	if keepMsgs <= 0 {
		return len(msgs)
	}
	seen := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		hasImg := false
		for _, tr := range msgs[i].ToolResults {
			if len(tr.Images) > 0 {
				hasImg = true
				break
			}
		}
		if hasImg {
			seen++
			if seen == keepMsgs {
				return i
			}
		}
	}
	return 0
}

// OffloadToolOutput writes oversized tool output to disk outside the prompt
// context and returns a UTF-8 safe head+tail preview + file reference.
// Even when OffloadDir is empty, outputs exceeding MaxToolOutBytes are
// head+tail clipped so prompt context remains bounded.
func (c *Controller) OffloadToolOutput(sessionID, callID, toolName, output string) (shown string, offloadedPath string, err error) {
	if c.MaxToolOutBytes <= 0 || len(output) <= c.MaxToolOutBytes {
		return output, "", nil
	}

	previewBudget := min(6000, max(120, c.MaxToolOutBytes/2))
	headBytes := max(40, (previewBudget*35)/100)
	tailBytes := max(40, previewBudget-headBytes)

	if c.OffloadDir == "" {
		marker := fmt.Sprintf("\n\n... [truncated %d bytes; showing head+tail] ...\n\n", len(output))
		return ClipHeadTailUTF8(output, headBytes, tailBytes, marker), "", nil
	}

	if sessionID == "" {
		sessionID = "default"
	}
	if callID == "" {
		callID = "call"
	}
	dir := filepath.Join(c.OffloadDir, sanitize(sessionID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		marker := fmt.Sprintf("\n\n... [truncated %d bytes; offload unavailable] ...\n\n", len(output))
		return ClipHeadTailUTF8(output, headBytes, tailBytes, marker), "", err
	}
	safeCall := sanitize(callID)
	fullPath := filepath.Join(dir, fmt.Sprintf("%s-%s.txt", sanitize(toolName), safeCall))
	if err := os.WriteFile(fullPath, []byte(output), 0o644); err != nil {
		marker := fmt.Sprintf("\n\n... [truncated %d bytes; offload failed] ...\n\n", len(output))
		return ClipHeadTailUTF8(output, headBytes, tailBytes, marker), "", err
	}
	marker := fmt.Sprintf("\n\n... [%d bytes saved to %s; use read_file if you need more] ...\n\n", len(output), fullPath)
	return ClipHeadTailUTF8(output, headBytes, tailBytes, marker), fullPath, nil
}

// Prune safely shrinks superseded and bulky older tool outputs while preserving
// message ordering and tool_use/tool_result pairing. Returns pruned char count.
func (c *Controller) Prune(msgs []llm.Message) ([]llm.Message, int) {
	return c.pruneWithKeep(msgs, c.KeepRecent, 400)
}

// PruneToFit runs hysteresis-batched pruning once context pressure exceeds
// thresholds: first standard pruning, and if still above PruneTargetRatio (or
// FoldRatio), progressive tail pressure pruning down to MinKeepRecent so we
// reset well below PruneRatio in one shot instead of churning prefix cache.
func (c *Controller) PruneToFit(system string, msgs []llm.Message, tools []llm.ToolSpec) ([]llm.Message, int) {
	cur, totalSaved := c.pruneWithKeep(msgs, c.KeepRecent, 400)
	st := c.Stats(system, cur, tools)
	targetRatio := c.PruneTargetRatio
	if targetRatio <= 0 {
		targetRatio = 0.48
	}
	if !c.ShouldFold(st) && (c.Budget <= 0 || float64(st.UsedTokens) <= float64(c.Budget)*targetRatio) {
		return cur, totalSaved
	}

	minKeep := c.MinKeepRecent
	if minKeep <= 0 {
		minKeep = 4
	}
	if minKeep < c.KeepRecent {
		more, saved2 := c.pruneWithKeep(cur, minKeep, 500)
		cur = more
		totalSaved += saved2
	}
	return cur, totalSaved
}

func (c *Controller) pruneWithKeep(msgs []llm.Message, keepRecent, minLen int) ([]llm.Message, int) {
	if len(msgs) <= 2 {
		return msgs, 0
	}
	if keepRecent < 0 {
		keepRecent = 0
	}
	cutoff := max(0, len(msgs)-keepRecent)
	callInputs, latestReadBySig, latestMutByPath := indexToolCallMeta(msgs)

	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	saved := 0

	// Keep only the latest KeepLatestImages (default 1) image-bearing messages
	// when pruning runs, rather than stripping len-5 on every single step.
	keepImgs := c.KeepLatestImages
	if keepImgs <= 0 {
		keepImgs = 1
	}
	imgCutoff := findKeepImageCutoff(out, keepImgs)

	// Always preserve the very last exchange (last 2 messages) from dedup pruning.
	dedupCutoff := max(cutoff, len(msgs)-2)

	for i := 0; i < len(out); i++ {
		if len(out[i].ToolResults) == 0 {
			continue
		}
		var trs []llm.ToolResult
		cloned := false
		ensureClone := func() {
			if !cloned {
				trs = make([]llm.ToolResult, len(out[i].ToolResults))
				copy(trs, out[i].ToolResults)
				cloned = true
			}
		}

		for j, tr := range out[i].ToolResults {
			if len(tr.Images) > 0 && i < imgCutoff {
				ensureClone()
				saved += len(tr.Images) * llm.EstimatedImageTokens
				trs[j].Images = nil
			}
			if len(tr.Content) <= minLen || strings.HasPrefix(tr.Content, "[pruned ") {
				continue
			}
			meta := callInputs[tr.ToolCallID]

			// Tier A: Superseded duplicate read or pre-edit stale read anywhere before dedupCutoff.
			if i < dedupCutoff && !tr.IsError {
				if replacement := staleReadReplacement(i, tr, meta, latestReadBySig, latestMutByPath); replacement != "" {
					ensureClone()
					saved += len(tr.Content)
					trs[j].Images = nil
					trs[j].Content = replacement
					continue
				}
			}

			// Tier B: Age-based pruning before cutoff, protecting compact mutation
			// confirmations so the model retains awareness of modified files.
			if i < cutoff {
				if isFileMutationTool(meta.name) && !tr.IsError {
					continue
				}
				ensureClone()
				origLen := len(tr.Content)
				saved += origLen
				trs[j].Images = nil
				if tr.IsError {
					trs[j].Content = fmt.Sprintf("[pruned %d chars from earlier %s error: %s]", origLen, tr.Name, clipErrorSummary(tr.Content))
				} else {
					trs[j].Content = fmt.Sprintf("[pruned %d chars from earlier %s result (%s); already inspected — avoid re-reading unmodified files]", origLen, tr.Name, oneLine(tr.Content, 72))
				}
			}
		}

		if cloned {
			out[i].ToolResults = trs
		}
	}

	if saved > 0 {
		c.hasServerUsage = false
	}
	return out, saved
}

// Fold summarizes older complete turns into a single compact memory pair,
// keeping the most recent KeepRecent messages intact at a safe message boundary.
func (c *Controller) Fold(msgs []llm.Message) (summary string, folded []llm.Message, dropped int) {
	return c.FoldWithSummarizer(msgs, nil)
}

// FoldWithSummarizer behaves like Fold, optionally invoking summarize to produce
// a semantic handoff summary with structural fallback.
func (c *Controller) FoldWithSummarizer(msgs []llm.Message, summarize SummarizeFunc) (summary string, folded []llm.Message, dropped int) {
	return c.foldWithKeep(msgs, c.KeepRecent, summarize)
}

// AdaptiveFold tries standard FoldWithSummarizer first, and if nothing can be
// folded because len(msgs) <= KeepRecent+2 while context is still overloaded,
// retries with MinKeepRecent.
func (c *Controller) AdaptiveFold(msgs []llm.Message, summarize SummarizeFunc) (summary string, folded []llm.Message, dropped int) {
	summary, folded, dropped = c.foldWithKeep(msgs, c.KeepRecent, summarize)
	if dropped > 0 {
		return summary, folded, dropped
	}
	minKeep := c.MinKeepRecent
	if minKeep <= 0 {
		minKeep = 4
	}
	if minKeep < c.KeepRecent {
		return c.foldWithKeep(msgs, minKeep, summarize)
	}
	return "", msgs, 0
}

func (c *Controller) foldWithKeep(msgs []llm.Message, keepRecent int, summarize SummarizeFunc) (summary string, folded []llm.Message, dropped int) {
	if len(msgs) <= keepRecent+2 {
		return "", msgs, 0
	}
	cut := findSafeFoldCut(msgs, keepRecent)
	if cut <= 1 || cut >= len(msgs) {
		return "", msgs, 0
	}

	fallback := buildStructuralSummary(msgs[:cut])
	summary = fallback
	if summarize != nil {
		if llmSummary := strings.TrimSpace(summarize(msgs[:cut], fallback)); llmSummary != "" {
			summary = llmSummary
		}
	}

	var checkpoint []llm.Message
	if msgs[cut].Role == llm.RoleAssistant {
		checkpoint = []llm.Message{
			{Role: llm.RoleUser, Content: "[Compacted conversation summary]\n" + summary},
		}
	} else {
		checkpoint = []llm.Message{
			{Role: llm.RoleUser, Content: "[Compacted conversation summary]\n" + summary},
			{Role: llm.RoleAssistant, Content: "Understood. I have the compacted context and will continue from here."},
		}
	}
	folded = append(checkpoint, msgs[cut:]...)
	c.hasServerUsage = false
	return summary, folded, cut
}

// findSafeFoldCut locates a split point near len(msgs)-keepRecent that never
// separates an assistant tool_call message from its following user tool_result.
func findSafeFoldCut(msgs []llm.Message, keepRecent int) int {
	n := len(msgs)
	target := n - keepRecent
	if target < 1 {
		target = 1
	}
	isSafe := func(idx int) bool {
		if idx <= 0 || idx >= n {
			return false
		}
		m := msgs[idx]
		prev := msgs[idx-1]
		if len(prev.ToolCalls) > 0 {
			return false
		}
		return (m.Role == llm.RoleUser && len(m.ToolResults) == 0) || m.Role == llm.RoleAssistant
	}

	for idx := target; idx < n-1; idx++ {
		if isSafe(idx) {
			return idx
		}
	}
	for idx := target - 1; idx >= 2; idx-- {
		if isSafe(idx) {
			return idx
		}
	}
	return 0
}

// WorkingSet summarizes files touched/inspected and failed commands across messages.
type WorkingSet struct {
	Inspected []string
	Modified  []string
}

// ExtractWorkingSet scans history to collect unique inspected and modified file paths.
func ExtractWorkingSet(msgs []llm.Message) WorkingSet {
	var ws WorkingSet
	seenInspected := make(map[string]bool)
	seenModified := make(map[string]bool)
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			_, path := canonicalToolMeta(tc.Name, tc.Input)
			if path == "" {
				continue
			}
			switch tc.Name {
			case "read_file":
				if !seenInspected[path] {
					seenInspected[path] = true
					ws.Inspected = append(ws.Inspected, path)
				}
			case "write_file", "edit_file", "delete_file", "move_file":
				if !seenModified[path] {
					seenModified[path] = true
					ws.Modified = append(ws.Modified, path)
				}
			}
		}
	}
	return ws
}

func buildStructuralSummary(old []llm.Message) string {
	var b strings.Builder
	b.WriteString("Earlier turns folded to fit context budget:\n")

	// Pin critical invariants at the top so 4KB clipping never drops them:
	// initial user goal, touched files, and tool errors.
	for _, m := range old {
		if m.Role == llm.RoleUser && len(m.ToolResults) == 0 && strings.TrimSpace(m.Content) != "" {
			fmt.Fprintf(&b, "- Primary goal: %s\n", oneLine(m.Content, 240))
			break
		}
	}
	ws := ExtractWorkingSet(old)
	if len(ws.Modified) > 0 {
		fmt.Fprintf(&b, "- Files modified: %s\n", strings.Join(ws.Modified, ", "))
	}
	if len(ws.Inspected) > 0 {
		limit := min(len(ws.Inspected), 16)
		fmt.Fprintf(&b, "- Files inspected: %s", strings.Join(ws.Inspected[:limit], ", "))
		if len(ws.Inspected) > limit {
			fmt.Fprintf(&b, " (+%d more)", len(ws.Inspected)-limit)
		}
		b.WriteByte('\n')
	}

	var errLines []string
	for _, m := range old {
		for _, tr := range m.ToolResults {
			if tr.IsError {
				errLines = append(errLines, fmt.Sprintf("  * Error %s: %s", tr.Name, clipErrorSummary(tr.Content)))
			}
		}
	}
	if len(errLines) > 0 {
		b.WriteString("- Earlier errors:\n")
		startErr := max(0, len(errLines)-6)
		for _, el := range errLines[startErr:] {
			b.WriteString(el)
			b.WriteByte('\n')
		}
	}

	for _, m := range old {
		switch {
		case m.Role == llm.RoleUser && len(m.ToolResults) == 0 && strings.TrimSpace(m.Content) != "":
			fmt.Fprintf(&b, "- User: %s\n", oneLine(m.Content, 180))
		case m.Role == llm.RoleAssistant:
			if strings.TrimSpace(m.Content) != "" {
				fmt.Fprintf(&b, "- Assistant: %s\n", oneLine(m.Content, 160))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "  * Called %s(%s)\n", tc.Name, oneLine(string(tc.Input), 90))
			}
		case len(m.ToolResults) > 0:
			for _, tr := range m.ToolResults {
				if tr.IsError {
					continue // already pinned above
				}
				fmt.Fprintf(&b, "  * Result %s [ok]: %s\n", tr.Name, oneLine(tr.Content, 90))
			}
		}
	}
	res := strings.TrimSpace(b.String())
	if len(res) > 4000 {
		res = ClipPrefixUTF8(res, 4000) + "\n... [summary truncated]"
	}
	return res
}

type toolCallMeta struct {
	name string
	sig  string
	path string
}

func canonicalToolMeta(name string, raw json.RawMessage) (sig string, path string) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return name + ":" + strings.TrimSpace(string(raw)), ""
	}
	if p, ok := m["path"].(string); ok {
		path = filepath.ToSlash(strings.TrimSpace(p))
	} else if src, ok := m["source"].(string); ok {
		path = filepath.ToSlash(strings.TrimSpace(src))
	}
	canon, err := json.Marshal(m)
	if err != nil {
		return name + ":" + strings.TrimSpace(string(raw)), path
	}
	return name + ":" + string(canon), path
}

func isReadInspectionTool(name string) bool {
	switch name {
	case "read_file", "grep_files", "list_files":
		return true
	}
	return false
}

func isFileMutationTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "delete_file", "move_file":
		return true
	}
	return false
}

func clipErrorSummary(s string) string {
	flat := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " | "))
	if len(flat) <= 240 {
		return flat
	}
	return ClipHeadTailUTF8(flat, 90, 140, " … ")
}

// ClipPrefixUTF8 returns a prefix of s of at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune.
func ClipPrefixUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ClipSuffixUTF8 returns a suffix of s of at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune.
func ClipSuffixUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// ClipHeadTailUTF8 retains headBytes from the start and tailBytes from the end,
// joined by marker, aligning all cuts to valid UTF-8 boundaries.
func ClipHeadTailUTF8(s string, headBytes, tailBytes int, marker string) string {
	if len(s) <= headBytes+tailBytes {
		return s
	}
	head := ClipPrefixUTF8(s, headBytes)
	tail := ClipSuffixUTF8(s, tailBytes)
	return head + marker + tail
}

func estimateMessage(m llm.Message) int {
	n := llm.EstimateTokens(m.Content) + 4
	for _, tc := range m.ToolCalls {
		n += llm.EstimateTokens(tc.Name) + llm.EstimateTokens(string(tc.Input)) + 8
	}
	for _, tr := range m.ToolResults {
		n += llm.EstimateTokens(tr.Content) + 8 + len(tr.Images)*llm.EstimatedImageTokens
	}
	return n
}

func oneLine(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if len(s) <= maxLen {
		return s
	}
	return ClipPrefixUTF8(s, maxLen) + "…"
}

func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}
