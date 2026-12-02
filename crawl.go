package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mark3labs/mcp-go/mcp"
	_ "golang.org/x/image/webp"
)

func handleCrawlPaginated(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, crawlTimeout())
	defer cancel()

	startURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	maxPages := int(req.GetFloat("max_pages", 3))
	if maxPages <= 0 || maxPages > 10 {
		maxPages = 3
	}
	itemSelector := strings.TrimSpace(req.GetString("item_selector", ""))
	forceJS := req.GetBool("render_js", false)

	var items []string
	seenItems := make(map[string]bool)
	visitedPages := make(map[string]bool)
	var pagesLog []string

	collectFromDoc := func(doc *goquery.Document, pageURL *url.URL) int {
		added := 0
		if itemSelector != "" {
			doc.Find(itemSelector).Each(func(_ int, s *goquery.Selection) {
				txt := strings.Join(strings.Fields(s.Text()), " ")
				if txt == "" {
					return
				}
				link := ""
				if href, ok := s.Find("a[href]").First().Attr("href"); ok {
					if u, err := url.Parse(strings.TrimSpace(href)); err == nil {
						link = pageURL.ResolveReference(u).String()
					}
				} else if href, ok := s.Attr("href"); ok {
					if u, err := url.Parse(strings.TrimSpace(href)); err == nil {
						link = pageURL.ResolveReference(u).String()
					}
				}
				entry := truncateRunes(txt, 400)
				if link != "" {
					entry += " | " + link
				}
				if !seenItems[entry] && len(items) < 200 {
					seenItems[entry] = true
					items = append(items, entry)
					added++
				}
			})
		} else {
			if md, ok := extractFromHTML(mustDocHTML(doc), pageURL); ok {
				items = append(items, fmt.Sprintf("## Page: %s\n\n%s", pageURL.String(), truncateRunes(md, 4000)))
				added = 1
			}
		}
		return added
	}

	currURLStr := startURL
	for page := 1; page <= maxPages; page++ {
		if visitedPages[currURLStr] {
			break
		}
		visitedPages[currURLStr] = true

		currParsed, err := url.Parse(currURLStr)
		if err != nil {
			break
		}

		htmlStr, _, err := fetchRawHTML(ctx, currURLStr, forceJS)
		if err != nil {
			if page == 1 {
				return mcp.NewToolResultError(err.Error()), nil
			}
			break
		}

		doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
		if err != nil {
			break
		}

		added := collectFromDoc(doc, currParsed)
		pagesLog = append(pagesLog, fmt.Sprintf("Page %d (%s): +%d", page, currURLStr, added))

		nextURL := findNextPageURL(doc, currParsed)
		if nextURL == "" {
			if page == 1 && forceJS && maxPages > 1 {
				if cdpURL := resolveCDPURL(); cdpURL != "" {
					if scrolledHTML, _, sErr := fetchHTMLViaLocalChromeCDP(ctx, cdpURL, startURL, maxPages-1, 3); sErr == nil {
						if sDoc, dErr := goquery.NewDocumentFromReader(strings.NewReader(scrolledHTML)); dErr == nil {
							sAdded := collectFromDoc(sDoc, currParsed)
							pagesLog = append(pagesLog, fmt.Sprintf("CDP Infinite Scroll (%d steps): +%d new", maxPages-1, sAdded))
						}
					}
				}
			}
			break
		}
		currURLStr = nextURL
	}

	if len(items) == 0 {
		return mcp.NewToolResultText("No items or content extracted across paginated pages."), nil
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Paginated Crawl Results (%d items)\n", len(items)))
	sb.WriteString("**Pages processed:** " + strings.Join(pagesLog, "; ") + "\n\n")
	if itemSelector != "" {
		for i, it := range items {
			sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, it))
		}
	} else {
		sb.WriteString(strings.Join(items, "\n\n---\n\n"))
	}
	return mcp.NewToolResultText(truncateRunes(sb.String(), 20000)), nil
}

func mustDocHTML(doc *goquery.Document) string {
	h, _ := doc.Html()
	return h
}

// --- 6. WEB DIFF (ОТСЛЕЖИВАНИЕ ИЗМЕНЕНИЙ + ПОДДЕРЖКА РЕЦЕПТОВ + АВТОЧИСТКА СНАПШОТОВ) ---
func computeLineDiff(oldText, newText string) (added []string, removed []string) {
	normalize := func(s string) []string {
		rawLines := strings.Split(s, "\n")
		var out []string
		for _, l := range rawLines {
			t := strings.TrimSpace(l)
			if t != "" {
				out = append(out, t)
			}
		}
		return out
	}

	oldLines := normalize(oldText)
	newLines := normalize(newText)

	oldCounts := make(map[string]int, len(oldLines))
	for _, l := range oldLines {
		oldCounts[l]++
	}
	newCounts := make(map[string]int, len(newLines))
	for _, l := range newLines {
		newCounts[l]++
	}

	for _, l := range newLines {
		if oldCounts[l] > 0 {
			oldCounts[l]--
		} else {
			added = append(added, l)
		}
	}
	for _, l := range oldLines {
		if newCounts[l] > 0 {
			newCounts[l]--
		} else {
			removed = append(removed, l)
		}
	}
	return added, removed
}

func handleMap(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, crawlTimeout())
	defer cancel()

	startURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	keyword := strings.ToLower(req.GetString("keyword", ""))
	maxPages := int(req.GetFloat("max_pages", 25))
	if maxPages <= 0 || maxPages > 80 {
		maxPages = 25
	}

	base, err := url.Parse(startURL)
	if err != nil {
		return mcp.NewToolResultError("invalid URL"), nil
	}

	visited := map[string]bool{startURL: true}
	queue := []string{startURL}
	var results []string

	for len(queue) > 0 && len(results) < maxPages {
		curr := queue[0]
		queue = queue[1:]

		resp, err := doGet(ctx, curr)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			resp.Body.Close()
			continue
		}

		doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, maxBodyBytes))
		resp.Body.Close()
		if err != nil {
			continue
		}

		title := strings.TrimSpace(doc.Find("title").First().Text())
		if keyword == "" || strings.Contains(strings.ToLower(curr), keyword) || strings.Contains(strings.ToLower(title), keyword) {
			results = append(results, fmt.Sprintf("- [%s](%s)", title, curr))
		}

		currParsed, _ := url.Parse(curr)
		doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
			href, _ := s.Attr("href")
			if u, err := url.Parse(strings.TrimSpace(href)); err == nil {
				abs := currParsed.ResolveReference(u)
				abs.Fragment = ""
				if abs.Host == base.Host && (abs.Scheme == "http" || abs.Scheme == "https") {
					absStr := abs.String()
					if !visited[absStr] && len(visited) < maxPages*3 {
						visited[absStr] = true
						queue = append(queue, absStr)
					}
				}
			}
		})
	}

	if len(results) == 0 {
		return mcp.NewToolResultText("No matching URLs found."), nil
	}
	return mcp.NewToolResultText(strings.Join(results, "\n")), nil
}

// --- 10. WEB CRAWL ---
func handleCrawl(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, crawlTimeout())
	defer cancel()

	startURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	keyword := strings.ToLower(req.GetString("keyword", ""))
	maxPages := int(req.GetFloat("max_pages", 5))
	if maxPages <= 0 || maxPages > 15 {
		maxPages = 5
	}

	base, err := url.Parse(startURL)
	if err != nil {
		return mcp.NewToolResultError("invalid URL"), nil
	}

	visited := map[string]bool{startURL: true}
	queue := []string{startURL}
	var sb strings.Builder
	extracted := 0

	for len(queue) > 0 && extracted < maxPages {
		curr := queue[0]
		queue = queue[1:]

		resp, err := doGet(ctx, curr)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			resp.Body.Close()
			continue
		}

		bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		resp.Body.Close()
		if err != nil {
			continue
		}

		currParsed, _ := url.Parse(curr)
		if doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(bodyBytes))); err == nil {
			doc.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
				href, _ := s.Attr("href")
				if u, err := url.Parse(strings.TrimSpace(href)); err == nil {
					abs := currParsed.ResolveReference(u)
					abs.Fragment = ""
					if abs.Host == base.Host && (abs.Scheme == "http" || abs.Scheme == "https") {
						absStr := abs.String()
						if !visited[absStr] && len(visited) < maxPages*4 {
							visited[absStr] = true
							queue = append(queue, absStr)
						}
					}
				}
			})
		}

		if md, ok := extractFromHTML(string(bodyBytes), currParsed); ok {
			if keyword == "" || strings.Contains(strings.ToLower(md), keyword) {
				sb.WriteString(fmt.Sprintf("URL: %s\n\n%s\n\n---\n\n", curr, md))
				extracted++
			}
		}
	}

	if extracted == 0 {
		return mcp.NewToolResultText("No matching pages extracted."), nil
	}
	return mcp.NewToolResultText(sb.String()), nil
}

// --- 11. ЕДИНЫЙ УМНЫЙ WEB DOWNLOAD ---
func isBlockedFilename(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return blockedDownloadExts[ext]
}

func sanitizeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = filenameSanitizeRegex.ReplaceAllString(name, "_")
	// Блокируем имена, начинающиеся с точки (защита .domains.json, .recipes.json, .snapshots)
	name = strings.TrimLeft(name, ".")
	if name == "" || name == "." || name == ".." {
		return ""
	}
	return name
}

func replaceExt(filename, newExt string) string {
	ext := filepath.Ext(filename)
	if ext != "" {
		return strings.TrimSuffix(filename, ext) + newExt
	}
	return filename + newExt
}

func pickBestSrcset(srcset string) string {
	bestURL := ""
	bestScore := -1.0
	for _, part := range strings.Split(srcset, ",") {
		fields := strings.Fields(strings.TrimSpace(part))
		if len(fields) == 0 {
			continue
		}
		u := fields[0]
		score := 1.0
		if len(fields) >= 2 {
			desc := strings.ToLower(fields[1])
			if strings.HasSuffix(desc, "w") {
				if v, err := strconv.ParseFloat(strings.TrimSuffix(desc, "w"), 64); err == nil {
					score = v
				}
			} else if strings.HasSuffix(desc, "x") {
				if v, err := strconv.ParseFloat(strings.TrimSuffix(desc, "x"), 64); err == nil {
					score = v * 1000
				}
			}
		}
		if score > bestScore {
			bestScore = score
			bestURL = u
		}
	}
	return bestURL
}

func deriveFilename(resp *http.Response, rawURL, customName string) string {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))

	filename := sanitizeFilename(customName)
	if filename == "" {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
				filename = sanitizeFilename(params["filename"])
			}
		}
	}
	if filename == "" {
		if u, err := url.Parse(rawURL); err == nil {
			filename = sanitizeFilename(path.Base(u.Path))
		}
	}
	if filename == "" {
		filename = fmt.Sprintf("file_%d", time.Now().UnixNano()%1000000)
	}

	if filepath.Ext(filename) == "" {
		if exts, _ := mime.ExtensionsByType(ct); len(exts) > 0 {
			filename += exts[0]
		}
	}
	return filename
}

func saveResponseToDisk(resp *http.Response, rawURL, destDir, customName, convertTo string, minBytes int64) (savedPath string, sizeBytes int64, converted bool, err error) {
	ct := strings.ToLower(resp.Header.Get("Content-Type"))

	filename := deriveFilename(resp, rawURL, customName)

	if isBlockedFilename(filename) {
		return "", 0, false, fmt.Errorf("blocked dangerous executable file type: %s", filepath.Ext(filename))
	}

	isImage := strings.HasPrefix(ct, "image/") || imageExts[strings.ToLower(filepath.Ext(filename))]
	wantConvert := isImage && (convertTo == "png" || convertTo == "jpg") && !strings.Contains(ct, "svg")

	if wantConvert {
		data, rErr := io.ReadAll(io.LimitReader(resp.Body, maxImageConvertBytes+1))
		if rErr != nil {
			return "", 0, false, rErr
		}
		if int64(len(data)) > maxImageConvertBytes {
			return "", 0, false, fmt.Errorf("image larger than %d MB, download it without convert_to", maxImageConvertBytes/(1024*1024))
		}
		if int64(len(data)) < minBytes {
			return "", int64(len(data)), false, fmt.Errorf("skipped small image (%d bytes < %d)", len(data), minBytes)
		}

		cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(data))
		oversized := cfgErr == nil && (cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels)
		var img image.Image
		var decErr error
		if oversized {
			decErr = fmt.Errorf("image too large to convert in memory")
		} else {
			img, _, decErr = image.Decode(bytes.NewReader(data))
		}
		if decErr == nil {
			var outBuf bytes.Buffer
			targetExt := ".png"
			if convertTo == "jpg" {
				targetExt = ".jpg"
				if encErr := jpeg.Encode(&outBuf, img, &jpeg.Options{Quality: 92}); encErr != nil {
					return "", 0, false, encErr
				}
			} else {
				if encErr := png.Encode(&outBuf, img); encErr != nil {
					return "", 0, false, encErr
				}
			}
			filename = replaceExt(filename, targetExt)
			destPath := filepath.Join(destDir, filename)
			if wErr := os.WriteFile(destPath, outBuf.Bytes(), 0644); wErr != nil {
				return "", 0, false, wErr
			}
			absPath, _ := filepath.Abs(destPath)
			return absPath, int64(outBuf.Len()), true, nil
		}

		destPath := filepath.Join(destDir, filename)
		if wErr := os.WriteFile(destPath, data, 0644); wErr != nil {
			return "", 0, false, wErr
		}
		absPath, _ := filepath.Abs(destPath)
		return absPath, int64(len(data)), false, nil
	}

	if resp.ContentLength > maxDownloadBytes {
		return "", 0, false, fmt.Errorf("file exceeds %d MB limit", maxDownloadBytes/(1024*1024))
	}

	destPath := filepath.Join(destDir, filename)
	outFile, cErr := os.Create(destPath)
	if cErr != nil {
		return "", 0, false, cErr
	}
	written, cpErr := io.Copy(outFile, io.LimitReader(resp.Body, maxDownloadBytes+1))
	outFile.Close()
	if cpErr != nil {
		_ = os.Remove(destPath)
		return "", 0, false, cpErr
	}
	if written > maxDownloadBytes {
		_ = os.Remove(destPath)
		return "", written, false, fmt.Errorf("file exceeds %d MB limit", maxDownloadBytes/(1024*1024))
	}
	if written < minBytes {
		_ = os.Remove(destPath)
		return "", written, false, fmt.Errorf("skipped small file (%d bytes < %d)", written, minBytes)
	}

	absPath, _ := filepath.Abs(destPath)
	return absPath, written, false, nil
}

type mediaCandidate struct {
	URL   string
	Kind  string
	Label string
}

func collectMediaFromHTML(htmlStr string, baseURL *url.URL, selector, mediaType, filter string) []mediaCandidate {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		return nil
	}

	scope := doc.Selection
	if selector != "" {
		if sel := doc.Find(selector); sel.Length() > 0 {
			scope = sel
		}
	}

	seen := make(map[string]bool)
	var list []mediaCandidate
	filterLower := strings.ToLower(strings.TrimSpace(filter))

	addCandidate := func(rawRef, kind, label string) {
		rawRef = strings.TrimSpace(rawRef)
		if rawRef == "" || strings.HasPrefix(rawRef, "data:") || strings.HasPrefix(strings.ToLower(rawRef), "javascript:") {
			return
		}
		u, err := url.Parse(rawRef)
		if err != nil {
			return
		}
		abs := baseURL.ResolveReference(u)
		if abs.Scheme != "http" && abs.Scheme != "https" {
			return
		}
		absStr := abs.String()
		if seen[absStr] {
			return
		}
		ext := strings.ToLower(path.Ext(abs.Path))
		if blockedDownloadExts[ext] {
			return
		}

		label = strings.Join(strings.Fields(label), " ")
		if filterLower != "" {
			haystack := strings.ToLower(absStr + " " + label)
			if !strings.Contains(haystack, filterLower) {
				return
			}
		}

		seen[absStr] = true
		list = append(list, mediaCandidate{URL: absStr, Kind: kind, Label: truncateRunes(label, 80)})
	}

	wantImages := mediaType == "images" || mediaType == "all"
	wantAudio := mediaType == "audio" || mediaType == "all"
	wantDocs := mediaType == "docs" || mediaType == "all"

	if wantImages {
		scope.Find("picture source[srcset]").Each(func(_ int, s *goquery.Selection) {
			if ss, ok := s.Attr("srcset"); ok {
				if best := pickBestSrcset(ss); best != "" {
					addCandidate(best, "image", "picture-source")
				}
			}
		})
		scope.Find("img").Each(func(_ int, s *goquery.Selection) {
			alt, _ := s.Attr("alt")
			if alt == "" {
				alt, _ = s.Attr("title")
			}
			if ss, ok := s.Attr("srcset"); ok && strings.TrimSpace(ss) != "" {
				if best := pickBestSrcset(ss); best != "" {
					addCandidate(best, "image", alt)
					return
				}
			}
			for _, attr := range []string{"data-src", "data-original", "data-lazy-src", "src"} {
				if v, ok := s.Attr(attr); ok && strings.TrimSpace(v) != "" {
					addCandidate(v, "image", alt)
					return
				}
			}
		})
		if selector == "" {
			if ogImg, ok := doc.Find(`meta[property="og:image"]`).First().Attr("content"); ok && ogImg != "" {
				addCandidate(ogImg, "image", "og:image")
			}
		}
	}

	if wantAudio {
		scope.Find("audio[src], audio source[src]").Each(func(_ int, s *goquery.Selection) {
			if src, ok := s.Attr("src"); ok {
				addCandidate(src, "audio", "audio-element")
			}
		})
	}

	if wantAudio || wantDocs {
		scope.Find("a[href]").Each(func(_ int, s *goquery.Selection) {
			href, _ := s.Attr("href")
			u, err := url.Parse(strings.TrimSpace(href))
			if err != nil {
				return
			}
			ext := strings.ToLower(path.Ext(u.Path))
			lbl := strings.TrimSpace(s.Text())
			if wantAudio && audioExts[ext] {
				addCandidate(href, "audio", lbl)
			} else if wantDocs && docExts[ext] {
				addCandidate(href, "doc", lbl)
			}
		})
	}

	return list
}
