package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	_ "image/gif"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"github.com/mark3labs/mcp-go/mcp"
	_ "golang.org/x/image/webp"
)

func handleExtract(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	targets := req.GetStringSlice("urls", []string{})
	if single := strings.TrimSpace(req.GetString("url", "")); single != "" {
		targets = append([]string{single}, targets...)
	}
	targets = cleanURLList(targets, maxBatchURLs)
	if len(targets) == 0 {
		return mcp.NewToolResultError("provide 'url' or 'urls'"), nil
	}

	maxChars := int(req.GetFloat("max_chars", float64(appCfg.MaxOutputChars)))
	if maxChars < 500 {
		maxChars = 500
	}
	if maxChars > 400000 {
		maxChars = 400000
	}
	o := extractOpts{
		outlineOnly: req.GetBool("outline_only", false),
		forceJS:     req.GetBool("render_js", false),
		useCache:    !req.GetBool("no_cache", false),
		focus:       strings.TrimSpace(req.GetString("focus", "")),
		objective:   strings.TrimSpace(req.GetString("objective", "")),
		maxChars:    maxChars,
	}

	if len(targets) == 1 {
		out, err := extractForOutput(ctx, targets[0], o)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(out), nil
	}

	o.maxChars = maxChars / len(targets)
	if o.maxChars < 1500 {
		o.maxChars = 1500
	}

	type extractResult struct {
		text string
		err  string
	}
	results := make([]extractResult, len(targets))
	workers := appCfg.BatchWorkers
	if workers > len(targets) {
		workers = len(targets)
	}
	jobs := make(chan int, len(targets))
	for i := range targets {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer guardPanic()
			for idx := range jobs {
				if ctx.Err() != nil {
					results[idx].err = "not processed: time limit reached"
					continue
				}
				uctx, ucancel := context.WithTimeout(ctx, 45*time.Second)
				text, err := safeExtractForOutput(uctx, targets[idx], o)
				ucancel()
				if err != nil {
					results[idx].err = err.Error()
					continue
				}
				results[idx].text = text
			}
		}()
	}
	wg.Wait()

	failed := 0
	var body strings.Builder
	for i, r := range results {
		body.WriteString(fmt.Sprintf("## %d. %s\n\n", i+1, targets[i]))
		if r.err != "" {
			failed++
			body.WriteString("FAILED: " + r.err + "\n\n---\n\n")
			continue
		}
		body.WriteString(r.text + "\n\n---\n\n")
	}
	if failed == len(targets) {
		return mcp.NewToolResultError(fmt.Sprintf("0 of %d pages extracted:\n%s", len(targets), body.String())), nil
	}
	head := fmt.Sprintf("# Batch extract: %d URLs (%d ok, %d failed)\n\n", len(targets), len(targets)-failed, failed)
	return mcp.NewToolResultText(head + body.String()), nil
}

func searchJSONFields(node any, keywords []string, currentPath string, hits map[string]any, maxHits int) {
	if len(hits) >= maxHits {
		return
	}
	switch v := node.(type) {
	case map[string]any:
		for k, val := range v {
			if len(hits) >= maxHits {
				return
			}
			nextPath := k
			if currentPath != "" {
				nextPath = currentPath + "." + k
			}
			lk := strings.ToLower(k)
			matched := false
			for _, kw := range keywords {
				if strings.Contains(lk, kw) {
					matched = true
					break
				}
			}
			if matched {
				if b, err := json.Marshal(val); err == nil && len(b) <= 1500 {
					hits[nextPath] = val
					continue
				}
			}
			searchJSONFields(val, keywords, nextPath, hits, maxHits)
		}
	case []any:
		for i, item := range v {
			if len(hits) >= maxHits || i >= 20 {
				return
			}
			searchJSONFields(item, keywords, fmt.Sprintf("%s[%d]", currentPath, i), hits, maxHits)
		}
	}
}

func buildDOMSkeleton(doc *goquery.Document) string {
	clone := doc.Clone()
	clone.Find("script, style, noscript, svg, path, iframe, link, meta, template").Remove()

	var sb strings.Builder
	maxRunes := 4200
	written := 0

	var walk func(s *goquery.Selection, depth int)
	walk = func(s *goquery.Selection, depth int) {
		if written >= maxRunes || depth > 8 {
			return
		}
		s.Children().EachWithBreak(func(_ int, child *goquery.Selection) bool {
			if written >= maxRunes {
				return false
			}
			if len(child.Nodes) == 0 {
				return true
			}
			node := child.Nodes[0]
			tag := node.Data

			var attrs []string
			for _, a := range node.Attr {
				if a.Key == "id" || a.Key == "class" || a.Key == "itemprop" || a.Key == "data-testid" || a.Key == "data-qa" || a.Key == "role" {
					val := strings.Join(strings.Fields(a.Val), " ")
					if val != "" {
						attrs = append(attrs, fmt.Sprintf(`%s="%s"`, a.Key, truncateRunes(val, 60)))
					}
				}
			}

			ownText := strings.Join(strings.Fields(child.Clone().Children().Remove().End().Text()), " ")
			ownText = truncateRunes(ownText, 80)

			if len(attrs) > 0 || ownText != "" || tag == "h1" || tag == "h2" || tag == "h3" || tag == "table" || tag == "ul" || tag == "ol" {
				indent := strings.Repeat("  ", depth)
				line := fmt.Sprintf("%s<%s", indent, tag)
				if len(attrs) > 0 {
					line += " " + strings.Join(attrs, " ")
				}
				line += ">"
				if ownText != "" {
					line += " " + ownText
				}
				line += "\n"
				sb.WriteString(line)
				written += utf8.RuneCountInString(line)
			}

			walk(child, depth+1)
			return true
		})
	}

	body := clone.Find("body")
	if body.Length() > 0 {
		walk(body, 0)
	} else {
		walk(clone, 0)
	}

	if written >= maxRunes {
		sb.WriteString("\n... (DOM skeleton truncated at ~4KB)\n")
	}
	return sb.String()
}

func handleExtractFields(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	if req.GetBool("list_recipes", false) {
		return mcp.NewToolResultText(listAllRecipes()), nil
	}

	rawURL := strings.TrimSpace(req.GetString("url", ""))
	if rawURL == "" {
		return mcp.NewToolResultError("parameter 'url' is required unless list_recipes=true"), nil
	}

	selectors := parseSelectorsArg(req)
	recipeName := strings.TrimSpace(req.GetString("recipe", ""))
	saveRecipeName := strings.TrimSpace(req.GetString("save_recipe", ""))
	fields := req.GetStringSlice("fields", []string{})
	inspectDOM := req.GetBool("inspect_dom", false)
	forceJS := req.GetBool("render_js", false)

	mode := "css_selectors"
	if len(selectors) == 0 && recipeName != "" {
		loaded, ok := loadRecipe(recipeName)
		if !ok {
			return mcp.NewToolResultError(fmt.Sprintf("recipe %q not found. Call web_extract_fields with list_recipes=true to see saved recipes.", recipeName)), nil
		}
		selectors = loaded
		mode = "recipe:" + recipeName
	}

	if len(selectors) > 0 && saveRecipeName != "" {
		saveRecipe(saveRecipeName, rawURL, selectors)
	}

	htmlStr, source, err := fetchRawHTML(ctx, rawURL, forceJS)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	if len(selectors) > 0 {
		extracted := extractBySelectors(doc, selectors)
		nullCount := 0
		for _, v := range extracted {
			if v == nil {
				nullCount++
			}
		}
		warning := ""
		if len(extracted) > 0 && nullCount*2 > len(extracted) {
			warning = fmt.Sprintf("%d/%d fields returned null (layout may have changed or render_js=true needed)", nullCount, len(extracted))
		}
		payload := map[string]any{
			"url":    rawURL,
			"mode":   mode,
			"fields": extracted,
		}
		if saveRecipeName != "" {
			payload["saved_recipe"] = sanitizeFilename(saveRecipeName)
		}
		outBytes, _ := json.MarshalIndent(payload, "", "  ")
		outStr := string(outBytes)
		return mcp.NewToolResultText(outStr + formatQualityMeta(source, len(htmlStr), outStr, warning)), nil
	}

	if inspectDOM {
		title := strings.TrimSpace(doc.Find("title").First().Text())
		skeleton := buildDOMSkeleton(doc)
		out := fmt.Sprintf("# DOM Skeleton: %s\nURL: %s\n\n```html\n%s```\n\n*Pick CSS selectors (use `selector@attr` for attributes like `href`/`src`) and call `web_extract_fields` with `selectors` (and optional `save_recipe`).*", title, rawURL, skeleton)
		return mcp.NewToolResultText(out + formatQualityMeta(source+"+dom_skeleton", len(htmlStr), out, "")), nil
	}

	var cleanKeywords []string
	for _, f := range fields {
		f = strings.ToLower(strings.TrimSpace(f))
		if f != "" {
			cleanKeywords = append(cleanKeywords, f)
		}
	}

	hits := make(map[string]any)
	if len(cleanKeywords) > 0 {
		doc.Find(`script[type="application/ld+json"], script#__NEXT_DATA__`).Each(func(i int, s *goquery.Selection) {
			rawJSON := strings.TrimSpace(s.Text())
			if rawJSON == "" {
				return
			}
			var parsed any
			if err := json.Unmarshal([]byte(rawJSON), &parsed); err == nil {
				prefix := fmt.Sprintf("json[%d]", i)
				if id, _ := s.Attr("id"); id != "" {
					prefix = id
				}
				searchJSONFields(parsed, cleanKeywords, prefix, hits, 35)
			}
		})

		doc.Find("meta[content]").Each(func(_ int, s *goquery.Selection) {
			key, _ := s.Attr("property")
			if key == "" {
				key, _ = s.Attr("name")
			}
			content, _ := s.Attr("content")
			lk := strings.ToLower(key)
			for _, kw := range cleanKeywords {
				if lk != "" && strings.Contains(lk, kw) && content != "" {
					hits["meta."+key] = strings.TrimSpace(content)
					break
				}
			}
		})
	}

	if len(hits) > 0 {
		outBytes, _ := json.MarshalIndent(map[string]any{
			"url":            rawURL,
			"mode":           "auto_embedded_json",
			"matched_fields": hits,
			"next_step_hint": "If any field is missing, call web_extract_fields with inspect_dom=true to inspect CSS selectors.",
		}, "", "  ")
		outStr := string(outBytes)
		return mcp.NewToolResultText(outStr + formatQualityMeta(source, len(htmlStr), outStr, "")), nil
	}

	title := strings.TrimSpace(doc.Find("title").First().Text())
	skeleton := buildDOMSkeleton(doc)
	out := fmt.Sprintf(
		"No matching embedded JSON/meta fields found for %v on %s (%s).\nReturning compact DOM skeleton so you can pick exact CSS selectors and re-run `web_extract_fields` with `selectors`:\n\n```html\n%s```",
		fields, rawURL, title, skeleton,
	)
	return mcp.NewToolResultText(out + formatQualityMeta(source+"+dom_skeleton", len(htmlStr), out, "no embedded JSON matched")), nil
}

// --- 4. WEB EXTRACT TABLES (JSON / CSV) ---
type extractedTable struct {
	Index   int                 `json:"table_index"`
	Caption string              `json:"caption,omitempty"`
	Headers []string            `json:"headers"`
	Rows    [][]string          `json:"-"`
	Records []map[string]string `json:"rows"`
}

func handleExtractTables(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	rawURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	format := strings.ToLower(strings.TrimSpace(req.GetString("format", "json")))
	if format != "csv" {
		format = "json"
	}
	keyword := strings.ToLower(strings.TrimSpace(req.GetString("keyword", "")))
	saveCSV := req.GetBool("save_csv", false)
	forceJS := req.GetBool("render_js", false)

	htmlStr, _, err := fetchRawHTML(ctx, rawURL, forceJS)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	var tables []extractedTable
	doc.Find("table").Each(func(idx int, t *goquery.Selection) {
		caption := strings.Join(strings.Fields(t.Find("caption").First().Text()), " ")

		var headers []string
		var rawRows [][]string
		var allText strings.Builder
		allText.WriteString(caption + " ")

		t.Find("tr").Each(func(rIdx int, tr *goquery.Selection) {
			var cells []string
			hasTH := false
			tr.Find("th, td").Each(func(_ int, cell *goquery.Selection) {
				if cell.Is("th") {
					hasTH = true
				}
				txt := strings.Join(strings.Fields(cell.Text()), " ")
				cells = append(cells, txt)
				allText.WriteString(txt + " ")
			})
			if len(cells) == 0 {
				return
			}
			if len(headers) == 0 && (hasTH || rIdx == 0) {
				headers = cells
			} else {
				rawRows = append(rawRows, cells)
			}
		})

		if len(rawRows) == 0 {
			return
		}
		if keyword != "" && !strings.Contains(strings.ToLower(allText.String()), keyword) {
			return
		}

		maxCols := len(headers)
		for _, r := range rawRows {
			if len(r) > maxCols {
				maxCols = len(r)
			}
		}
		for len(headers) < maxCols {
			headers = append(headers, fmt.Sprintf("col_%d", len(headers)+1))
		}
		for i, h := range headers {
			if h == "" {
				headers[i] = fmt.Sprintf("col_%d", i+1)
			}
		}

		var records []map[string]string
		for _, r := range rawRows {
			rec := make(map[string]string, len(headers))
			for i, h := range headers {
				if i < len(r) {
					rec[h] = r[i]
				} else {
					rec[h] = ""
				}
			}
			records = append(records, rec)
		}

		tables = append(tables, extractedTable{
			Index:   idx + 1,
			Caption: caption,
			Headers: headers,
			Rows:    rawRows,
			Records: records,
		})
	})

	if len(tables) == 0 {
		return mcp.NewToolResultText("No matching HTML <table> elements found on the page."), nil
	}

	buildCSV := func() string {
		var buf bytes.Buffer
		w := csv.NewWriter(&buf)
		for i, tbl := range tables {
			if i > 0 {
				_ = w.Write([]string{})
			}
			if len(tables) > 1 {
				_ = w.Write([]string{fmt.Sprintf("# Table %d %s", tbl.Index, tbl.Caption)})
			}
			_ = w.Write(tbl.Headers)
			for _, r := range tbl.Rows {
				_ = w.Write(r)
			}
		}
		w.Flush()
		return buf.String()
	}

	savedNote := ""
	if saveCSV {
		csvData := buildCSV()
		downloadDir := getDownloadDir()
		_ = os.MkdirAll(downloadDir, 0755)
		host := "page"
		if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
			host = strings.ReplaceAll(u.Host, ":", "_")
		}
		dest := filepath.Join(downloadDir, fmt.Sprintf("tables_%s_%d.csv", host, time.Now().Unix()))
		if wErr := os.WriteFile(dest, []byte(csvData), 0644); wErr == nil {
			absPath, _ := filepath.Abs(dest)
			savedNote = fmt.Sprintf("\n\n*(Saved CSV to: %s)*", absPath)
		}
	}

	if format == "csv" {
		return mcp.NewToolResultText(truncateRunes(buildCSV(), 18000) + savedNote), nil
	}

	outBytes, _ := json.MarshalIndent(map[string]any{
		"url":          rawURL,
		"tables_count": len(tables),
		"tables":       tables,
	}, "", "  ")
	return mcp.NewToolResultText(truncateRunes(string(outBytes), 18000) + savedNote), nil
}

// --- 5. WEB CRAWL PAGINATED (АВТО-ПАГИНАЦИЯ + БЕСКОНЕЧНЫЙ СКРОЛЛ) ---
func findNextPageURL(doc *goquery.Document, currURL *url.URL) string {
	resolve := func(href string) string {
		href = strings.TrimSpace(href)
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(strings.ToLower(href), "javascript:") {
			return ""
		}
		u, err := url.Parse(href)
		if err != nil {
			return ""
		}
		abs := currURL.ResolveReference(u)
		abs.Fragment = ""
		if abs.Host == currURL.Host && abs.String() != currURL.String() {
			return abs.String()
		}
		return ""
	}

	for _, sel := range []string{`link[rel="next"][href]`, `a[rel="next"][href]`} {
		if href, ok := doc.Find(sel).First().Attr("href"); ok {
			if next := resolve(href); next != "" {
				return next
			}
		}
	}

	nextMarkers := []string{"next", "далее", "следующая", "следующая страница", "вперед", "вперёд", "»", "›", "→"}
	var found string
	doc.Find("a[href]").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		txt := strings.ToLower(strings.TrimSpace(s.Text()))
		if txt == "" || utf8.RuneCountInString(txt) > 22 {
			return true
		}
		for _, m := range nextMarkers {
			if txt == m || strings.HasPrefix(txt, m+" ") || strings.HasSuffix(txt, " "+m) {
				if href, ok := s.Attr("href"); ok {
					if next := resolve(href); next != "" {
						found = next
						return false
					}
				}
			}
		}
		return true
	})
	if found != "" {
		return found
	}

	q := currURL.Query()
	for _, param := range []string{"page", "p", "PAGEN_1"} {
		if val := q.Get(param); val != "" {
			if n, err := strconv.Atoi(val); err == nil && n >= 1 {
				nextURL := *currURL
				nq := nextURL.Query()
				nq.Set(param, strconv.Itoa(n+1))
				nextURL.RawQuery = nq.Encode()
				return nextURL.String()
			}
		}
	}
	if loc := pagePathRegex.FindStringSubmatch(currURL.Path); len(loc) == 4 {
		if n, err := strconv.Atoi(loc[2]); err == nil && n >= 1 {
			nextURL := *currURL
			nextURL.Path = pagePathRegex.ReplaceAllString(currURL.Path, fmt.Sprintf("${1}%d${3}", n+1))
			return nextURL.String()
		}
	}
	return ""
}

func handleDiff(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	rawURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	forceJS := req.GetBool("render_js", false)
	selectors := parseSelectorsArg(req)
	recipeName := strings.TrimSpace(req.GetString("recipe", ""))

	if len(selectors) == 0 && recipeName != "" {
		loaded, ok := loadRecipe(recipeName)
		if !ok {
			return mcp.NewToolResultError(fmt.Sprintf("recipe %q not found", recipeName)), nil
		}
		selectors = loaded
	}

	var currentText string
	snapKey := rawURL

	if len(selectors) > 0 {
		htmlStr, _, err := fetchRawHTML(ctx, rawURL, forceJS)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		extracted := extractBySelectors(doc, selectors)

		keys := make([]string, 0, len(extracted))
		for k := range extracted {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		var sb strings.Builder
		var keySig strings.Builder
		for _, k := range keys {
			keySig.WriteString(k + "=" + selectors[k] + ";")
			valJSON, _ := json.Marshal(extracted[k])
			sb.WriteString(fmt.Sprintf("%s: %s\n", k, string(valJSON)))
		}
		currentText = sb.String()
		snapKey = rawURL + "|sel|" + keySig.String()
	} else {
		currentText, _, _, err = extractURLContent(ctx, rawURL, forceJS, false)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	snapDir := filepath.Join(getDownloadDir(), ".snapshots")
	if err := os.MkdirAll(snapDir, 0755); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	h := sha1.Sum([]byte(snapKey))
	snapPath := filepath.Join(snapDir, hex.EncodeToString(h[:8])+".txt")

	prevBytes, err := os.ReadFile(snapPath)
	if os.IsNotExist(err) {
		if wErr := os.WriteFile(snapPath, []byte(currentText), 0644); wErr != nil {
			return mcp.NewToolResultError(wErr.Error()), nil
		}
		pruneSnapshots(snapDir)
		if len(selectors) > 0 {
			return mcp.NewToolResultText(fmt.Sprintf(
				"Initial targeted snapshot saved for %s:\n\n%s\nRun `web_diff` again later with the same selectors/recipe to track changes.",
				rawURL, currentText,
			)), nil
		}
		return mcp.NewToolResultText(fmt.Sprintf(
			"Initial snapshot saved for %s (%d chars).\nRun `web_diff` again later to see what changed.",
			rawURL, utf8.RuneCountInString(currentText),
		)), nil
	}
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	added, removed := computeLineDiff(string(prevBytes), currentText)

	if len(added) == 0 && len(removed) == 0 {
		now := time.Now()
		_ = os.Chtimes(snapPath, now, now)
		pruneSnapshots(snapDir)
		return mcp.NewToolResultText(fmt.Sprintf("No changes detected on %s since the last snapshot.", rawURL)), nil
	}

	_ = os.WriteFile(snapPath, []byte(currentText), 0644)
	pruneSnapshots(snapDir)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Changes Detected: %s\n\n", rawURL))
	sb.WriteString(fmt.Sprintf("- **Added lines:** %d\n- **Removed lines:** %d\n\n", len(added), len(removed)))

	if len(added) > 0 {
		sb.WriteString("## + Added\n")
		for i, l := range added {
			if i >= 40 {
				sb.WriteString(fmt.Sprintf("... and %d more added lines\n", len(added)-40))
				break
			}
			sb.WriteString("+ " + truncateRunes(l, 300) + "\n")
		}
		sb.WriteString("\n")
	}

	if len(removed) > 0 {
		sb.WriteString("## - Removed\n")
		for i, l := range removed {
			if i >= 40 {
				sb.WriteString(fmt.Sprintf("... and %d more removed lines\n", len(removed)-40))
				break
			}
			sb.WriteString("- " + truncateRunes(l, 300) + "\n")
		}
	}

	return mcp.NewToolResultText(sb.String()), nil
}

// --- 7. WEB FIND SOURCE (ПОИСК ПЕРВОИСТОЧНИКА) ---
func isPrimaryDomain(host string) bool {
	h := strings.ToLower(host)
	primaryMarkers := []string{
		"arxiv.org", "doi.org", "nature.com", "science.org", "ncbi.nlm.nih.gov", "pubmed",
		"github.com", "gitlab.com", ".gov", ".edu", "europa.eu", "who.int", "rfc-editor.org",
		"pravo.gov.ru", "consultant.ru", "garant.ru", "cbr.ru", "kremlin.ru", "duma.gov.ru",
		"blog.", "docs.", "research.", "openai.com", "anthropic.com", "deepmind.google",
	}
	for _, m := range primaryMarkers {
		if strings.Contains(h, m) {
			return true
		}
	}
	return false
}

func handleFindSource(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	rawURL := strings.TrimSpace(req.GetString("url", ""))
	claim := strings.TrimSpace(req.GetString("claim", ""))
	if rawURL == "" && claim == "" {
		return mcp.NewToolResultError("provide 'url', 'claim', or both"), nil
	}

	var sb strings.Builder
	sb.WriteString("# Primary Source Investigation\n\n")

	if rawURL != "" {
		baseURL, err := url.Parse(rawURL)
		if err == nil {
			if resp, err := doGet(ctx, rawURL); err == nil {
				bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
				resp.Body.Close()
				htmlStr := string(bodyBytes)

				if doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr)); err == nil {
					title := strings.TrimSpace(doc.Find("title").First().Text())
					if claim == "" && title != "" {
						claim = title
					}

					var primaryLinks []string
					var otherExternal []string
					seen := map[string]bool{}

					doc.Find("article a[href], main a[href], p a[href]").Each(func(_ int, s *goquery.Selection) {
						href, _ := s.Attr("href")
						u, err := url.Parse(strings.TrimSpace(href))
						if err != nil {
							return
						}
						abs := baseURL.ResolveReference(u)
						if (abs.Scheme != "http" && abs.Scheme != "https") || abs.Host == baseURL.Host {
							return
						}
						absStr := abs.String()
						if seen[absStr] {
							return
						}
						seen[absStr] = true
						anchor := strings.TrimSpace(s.Text())
						if anchor == "" {
							anchor = abs.Host
						}
						entry := fmt.Sprintf("- [%s](%s)", truncateRunes(anchor, 80), absStr)
						if isPrimaryDomain(abs.Host) {
							primaryLinks = append(primaryLinks, entry)
						} else if len(otherExternal) < 8 {
							otherExternal = append(otherExternal, entry)
						}
					})

					dois := doiRegex.FindAllString(htmlStr, 5)
					sb.WriteString(fmt.Sprintf("## 1. Outbound Citations from Article (%s)\n", baseURL.Host))
					if len(primaryLinks) > 0 {
						sb.WriteString("**High-priority primary domains (papers/official/docs/gov):**\n")
						for i, l := range primaryLinks {
							if i >= 10 {
								break
							}
							sb.WriteString(l + "\n")
						}
					}
					if len(dois) > 0 {
						sb.WriteString("\n**Detected DOIs:**\n")
						for _, d := range dois {
							sb.WriteString(fmt.Sprintf("- https://doi.org/%s\n", d))
						}
					}
					if len(primaryLinks) == 0 && len(otherExternal) > 0 {
						sb.WriteString("**Other external references:**\n")
						sb.WriteString(strings.Join(otherExternal, "\n") + "\n")
					}
					if len(primaryLinks) == 0 && len(otherExternal) == 0 && len(dois) == 0 {
						sb.WriteString("(no outbound citations found in static HTML)\n")
					}
					sb.WriteString("\n")
				}
			}
		}
	}

	if claim != "" {
		var wg sync.WaitGroup
		var webRes []ddgResult
		var acadRes string

		wg.Add(2)
		go func() {
			defer wg.Done()
			defer guardPanic()
			webRes, _ = searchWeb(ctx, claim+" original study OR official announcement OR press release OR github OR pdf", 5, searchOptions{})
		}()
		go func() {
			defer wg.Done()
			defer guardPanic()
			if out, err := searchOpenAlex(ctx, claim); err == nil {
				acadRes = out
			}
		}()
		wg.Wait()

		sb.WriteString("## 2. Web Search for Original Source\n")
		if len(webRes) == 0 {
			sb.WriteString("(no web results)\n")
		} else {
			for i, r := range webRes {
				tag := ""
				if u, err := url.Parse(r.URL); err == nil && isPrimaryDomain(u.Host) {
					tag = " **[PRIMARY DOMAIN]**"
				}
				sb.WriteString(fmt.Sprintf("%d. **%s**%s\n   URL: %s\n   %s\n", i+1, r.Title, tag, r.URL, r.Snippet))
			}
		}

		sb.WriteString("\n## 3. Academic Primary Papers (OpenAlex)\n")
		if acadRes != "" {
			sb.WriteString(acadRes)
		} else {
			sb.WriteString("(no papers found)\n")
		}
	}

	return mcp.NewToolResultText(sb.String()), nil
}

// --- 8. WEB RESEARCH ---
type openAlexResponse struct {
	Results []struct {
		Title           string `json:"title"`
		PublicationYear int    `json:"publication_year"`
		CitedByCount    int    `json:"cited_by_count"`
		DOI             string `json:"doi"`
		PrimaryLocation struct {
			LandingPageURL string `json:"landing_page_url"`
		} `json:"primary_location"`
	} `json:"results"`
}
