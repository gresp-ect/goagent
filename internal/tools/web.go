package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	reScriptStyle = regexp.MustCompile(`(?is)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>`)
	reAnchor      = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	reSnippetTag  = regexp.MustCompile(`(?is)<(?:a|div|span)\b([^>]*)>(.*?)</(?:a|div|span)>`)
	reAttrHref    = regexp.MustCompile(`(?is)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reAttrClass   = regexp.MustCompile(`(?is)\bclass\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	reTags        = regexp.MustCompile(`(?s)<[^>]+>`)
	reWS          = regexp.MustCompile(`[ \t]+`)
	reBlankLines  = regexp.MustCompile(`\n{3,}`)
)

var webHTTPClient = &http.Client{Timeout: 20 * time.Second}

// --- 9. web_fetch ---

type webFetchTool struct{ r *Registry }

func (t webFetchTool) Name() string        { return "web_fetch" }
func (t webFetchTool) Description() string { return "Fetch text content from an HTTP/HTTPS URL (strips HTML tags)." }
func (t webFetchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"url":       map[string]any{"type": "string", "description": "HTTP or HTTPS URL to fetch."},
			"max_chars": map[string]any{"type": "integer", "description": "Max response characters to return (default 24000, max 100000)."},
		},
		"required": []string{"url"},
	}
}

func (t webFetchTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(args.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid http/https url: %q", args.URL)
	}
	maxChars := args.MaxChars
	if maxChars <= 0 {
		maxChars = 24000
	}
	if maxChars > 100000 {
		maxChars = 100000
	}

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Go Code/0.2")
	resp, err := webHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if isBinaryContentType(ct) {
		return "", fmt.Errorf("unsupported binary content-type %q from %s", ct, u.String())
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		errText := strings.TrimSpace(string(body))
		lowerHead := strings.ToLower(errText[:min(len(errText), 300)])
		if strings.Contains(ct, "html") || strings.Contains(lowerHead, "<html") || strings.Contains(lowerHead, "<!doctype") {
			errText = htmlToText(errText)
		}
		errText = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(errText, "\r", " "), "\n", " "))
		if len(errText) > 400 {
			cut := 400
			for cut > 0 && (errText[cut]&0xC0) == 0x80 {
				cut--
			}
			errText = errText[:cut] + "…"
		}
		if errText == "" {
			return "", fmt.Errorf("http %d", resp.StatusCode)
		}
		return "", fmt.Errorf("http %d: %s", resp.StatusCode, errText)
	}
	if bytes.IndexByte(body[:min(len(body), 512)], 0) >= 0 {
		return "", fmt.Errorf("unsupported binary response body from %s", u.String())
	}

	text := string(body)
	if strings.Contains(ct, "html") || strings.Contains(strings.ToLower(text[:min(len(text), 200)]), "<html") {
		text = htmlToText(text)
	}
	text = strings.TrimSpace(text)
	if len(text) > maxChars {
		cut := maxChars
		for cut > 0 && (text[cut]&0xC0) == 0x80 {
			cut--
		}
		text = text[:cut] + fmt.Sprintf("\n\n... [truncated at %d chars]", maxChars)
	}
	return fmt.Sprintf("URL: %s (status %d)\n\n%s", u.String(), resp.StatusCode, text), nil
}

// --- 10. web_search ---

type webSearchTool struct{ r *Registry }

func (t webSearchTool) Name() string        { return "web_search" }
func (t webSearchTool) Description() string { return "Search the web and return titles, URLs, and snippets." }
func (t webSearchTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"query": map[string]any{"type": "string", "description": "Search query."},
			"limit": map[string]any{"type": "integer", "description": "Max results (default 5, max 15)."},
		},
		"required": []string{"query"},
	}
}

func (t webSearchTool) Run(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", fmt.Errorf("query must not be empty")
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 15 {
		limit = 15
	}

	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	endpoint := "https://html.duckduckgo.com/html/?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Go Code/0.2)")
	resp, err := webHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("web_search request failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("web_search HTTP %d", resp.StatusCode)
	}

	results := parseDDGResults(string(body), limit)
	if len(results) == 0 {
		return "no search results returned (endpoint may be blocked or rate-limited)", nil
	}
	var b strings.Builder
	for i, res := range results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n", i+1, res.title, res.url)
		if res.snippet != "" {
			fmt.Fprintf(&b, "   %s\n", res.snippet)
		}
	}
	return strings.TrimSpace(b.String()), nil
}

type searchResult struct {
	title   string
	url     string
	snippet string
}

func parseDDGResults(page string, limit int) []searchResult {
	var results []searchResult
	for _, m := range reAnchor.FindAllStringSubmatch(page, -1) {
		attrs, inner := m[1], m[2]
		if !strings.Contains(extractAttr(reAttrClass, attrs), "result__a") {
			continue
		}
		href := unwrapDDGURL(html.UnescapeString(extractAttr(reAttrHref, attrs)))
		title := strings.TrimSpace(htmlToText(inner))
		if href == "" || title == "" {
			continue
		}
		results = append(results, searchResult{title: title, url: href})
		if len(results) >= limit {
			break
		}
	}
	if len(results) == 0 {
		return nil
	}
	var snippets []string
	for _, m := range reSnippetTag.FindAllStringSubmatch(page, -1) {
		if strings.Contains(extractAttr(reAttrClass, m[1]), "result__snippet") {
			snippets = append(snippets, strings.TrimSpace(htmlToText(m[2])))
			if len(snippets) >= len(results) {
				break
			}
		}
	}
	for i := range results {
		if i < len(snippets) {
			results[i].snippet = snippets[i]
		}
	}
	return results
}

func extractAttr(re *regexp.Regexp, attrs string) string {
	m := re.FindStringSubmatch(attrs)
	if len(m) < 3 {
		return ""
	}
	if m[1] != "" {
		return m[1]
	}
	return m[2]
}

func unwrapDDGURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if strings.Contains(u.Host, "duckduckgo.com") && u.Path == "/l/" {
		if target := u.Query().Get("uddg"); target != "" {
			return target
		}
	}
	return raw
}

func isBinaryContentType(ct string) bool {
	for _, p := range []string{"image/", "audio/", "video/", "application/pdf", "application/zip", "application/octet-stream"} {
		if strings.Contains(ct, p) {
			return true
		}
	}
	return false
}

func htmlToText(s string) string {
	s = reScriptStyle.ReplaceAllString(s, " ")
	for _, tag := range []string{"<br>", "<br/>", "<br />", "</tr>", "</li>"} {
		s = strings.ReplaceAll(s, tag, "\n")
	}
	for _, tag := range []string{"</p>", "</div>", "</h1>", "</h2>", "</h3>", "</h4>", "</h5>", "</h6>", "</pre>"} {
		s = strings.ReplaceAll(s, tag, "\n\n")
	}
	s = strings.ReplaceAll(s, "<li", "\n- <li")
	s = reTags.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(reWS.ReplaceAllString(l, " "))
	}
	return reBlankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n")
}
