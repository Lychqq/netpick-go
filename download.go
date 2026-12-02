package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	_ "image/gif"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/mark3labs/mcp-go/mcp"
	_ "golang.org/x/image/webp"
)

func handleDownload(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	batchURLs := req.GetStringSlice("urls", []string{})
	if single := strings.TrimSpace(req.GetString("url", "")); single != "" {
		batchURLs = append([]string{single}, batchURLs...)
	}
	batchURLs = cleanURLList(batchURLs, maxBatchURLs)
	if len(batchURLs) == 0 {
		return mcp.NewToolResultError("provide 'url' or 'urls'"), nil
	}
	if len(batchURLs) > 1 {
		return handleDownloadBatch(ctx, req, batchURLs)
	}
	rawURL := batchURLs[0]
	baseURL, err := url.Parse(rawURL)
	if err != nil {
		return mcp.NewToolResultError("invalid URL"), nil
	}

	customName := strings.TrimSpace(req.GetString("filename", ""))
	mediaType := strings.ToLower(strings.TrimSpace(req.GetString("media_type", "all")))
	if mediaType != "images" && mediaType != "audio" && mediaType != "docs" {
		mediaType = "all"
	}
	filter := strings.TrimSpace(req.GetString("filter", ""))
	selector := strings.TrimSpace(req.GetString("selector", ""))
	maxFiles := int(req.GetFloat("max_files", 10))
	if maxFiles <= 0 || maxFiles > 40 {
		maxFiles = 10
	}
	convertTo := strings.ToLower(strings.TrimSpace(req.GetString("convert_to", "original")))
	if convertTo != "png" && convertTo != "jpg" {
		convertTo = "original"
	}
	listOnly := req.GetBool("list_only", false)
	forceJS := req.GetBool("render_js", false)

	downloadDir := getDownloadDir()
	if err := os.MkdirAll(downloadDir, 0755); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	var htmlForScrape string
	if !forceJS && !listOnly {
		dlCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()

		accept := ""
		if convertTo != "original" {
			accept = "image/png,image/jpeg,*/*;q=0.8"
		}
		resp, gErr := doDownloadGet(dlCtx, rawURL, accept)
		if gErr == nil {
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			if resp.StatusCode == http.StatusOK && !strings.Contains(ct, "text/html") {
				savedPath, written, converted, sErr := saveResponseToDisk(resp, rawURL, downloadDir, customName, convertTo, 0)
				resp.Body.Close()
				if sErr != nil {
					return mcp.NewToolResultError(sErr.Error()), nil
				}
				convNote := ""
				if converted {
					convNote = fmt.Sprintf(" (converted to %s)", strings.ToUpper(convertTo))
				}
				return mcp.NewToolResultText(fmt.Sprintf(
					"Downloaded file%s:\n- Path: %s\n- Size: %.2f MB\n- Type: %s",
					convNote, savedPath, float64(written)/(1024*1024), ct,
				)), nil
			}
			if resp.StatusCode == http.StatusOK && strings.Contains(ct, "text/html") {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
				resp.Body.Close()
				if !isWAFBlock(resp.StatusCode, string(b)) {
					htmlForScrape = string(b)
				}
			} else {
				resp.Body.Close()
			}
		}
	}

	if htmlForScrape == "" {
		htmlForScrape, _, err = fetchRawHTML(ctx, rawURL, forceJS)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	candidates := collectMediaFromHTML(htmlForScrape, baseURL, selector, mediaType, filter)
	if len(candidates) == 0 {
		return mcp.NewToolResultText(fmt.Sprintf("No matching %s files found on %s (filter=%q, selector=%q).", mediaType, rawURL, filter, selector)), nil
	}

	if listOnly {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("# Found %d matching files on %s\n\n", len(candidates), rawURL))
		limit := len(candidates)
		if limit > 60 {
			limit = 60
		}
		for i := 0; i < limit; i++ {
			c := candidates[i]
			lbl := c.Label
			if lbl == "" {
				lbl = "(no label)"
			}
			sb.WriteString(fmt.Sprintf("%d. **[%s]** %s\n   URL: %s\n", i+1, c.Kind, lbl, c.URL))
		}
		sb.WriteString("\n*Call `web_download` with a specific URL to download just one file, or without `list_only` to batch-download.*")
		return mcp.NewToolResultText(sb.String()), nil
	}

	subFolder := sanitizeFilename(customName)
	if subFolder == "" {
		subFolder = fmt.Sprintf("media_%s_%d", strings.ReplaceAll(baseURL.Host, ":", "_"), time.Now().Unix())
	}
	targetDir := filepath.Join(downloadDir, subFolder)
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	savedList, skipped := downloadMediaCandidates(ctx, candidates, targetDir, convertTo, "", maxFiles)

	if len(savedList) == 0 {
		return mcp.NewToolResultError(fmt.Sprintf("found %d candidates on page, but 0 passed size/download checks (%d skipped)", len(candidates), skipped)), nil
	}

	absDir, _ := filepath.Abs(targetDir)
	return mcp.NewToolResultText(fmt.Sprintf(
		"Downloaded %d files from %s (skipped %d):\n- Folder: %s\n\n%s",
		len(savedList), rawURL, skipped, absDir, strings.Join(savedList, "\n"),
	)), nil
}

type downloadSourceResult struct {
	lines   []string
	skipped int
	err     string
}

func cleanURLList(raw []string, limit int) []string {
	seen := make(map[string]bool, len(raw))
	var out []string
	for _, r := range raw {
		r = strings.TrimSpace(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
		if len(out) >= limit {
			break
		}
	}
	return out
}

func downloadMediaCandidates(ctx context.Context, candidates []mediaCandidate, targetDir, convertTo, prefix string, maxFiles int) ([]string, int) {
	var savedList []string
	skipped := 0
	acceptImg := "image/png,image/jpeg,*/*;q=0.8"

	for idx, c := range candidates {
		if len(savedList) >= maxFiles {
			break
		}
		itemCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		accept := ""
		var minBytes int64
		if c.Kind == "image" {
			accept = acceptImg
			minBytes = minPageImageBytes
		}
		resp, gErr := doDownloadGet(itemCtx, c.URL, accept)
		if gErr != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			cancel()
			skipped++
			continue
		}
		ct := strings.ToLower(resp.Header.Get("Content-Type"))
		if strings.Contains(ct, "text/html") {
			resp.Body.Close()
			cancel()
			skipped++
			continue
		}

		u, _ := url.Parse(c.URL)
		baseName := ""
		if u != nil {
			baseName = sanitizeFilename(path.Base(u.Path))
		}
		if baseName == "" {
			baseName = fmt.Sprintf("%s%s_%02d", prefix, c.Kind, idx+1)
		} else {
			baseName = fmt.Sprintf("%s%02d_%s", prefix, idx+1, baseName)
		}

		savedPath, written, converted, sErr := saveResponseToDisk(resp, c.URL, targetDir, baseName, convertTo, minBytes)
		resp.Body.Close()
		cancel()
		if sErr != nil {
			skipped++
			continue
		}
		tag := ""
		if converted {
			tag = fmt.Sprintf(" -> %s", strings.ToUpper(convertTo))
		}
		savedList = append(savedList, fmt.Sprintf("- [%s] %s (%.1f KB%s)", c.Kind, filepath.Base(savedPath), float64(written)/1024.0, tag))
	}
	return savedList, skipped
}

func downloadBatchSource(ctx context.Context, rawURL string, idx int, targetDir, mediaType, filter, selector, convertTo string, maxFiles int, forceJS bool) downloadSourceResult {
	var res downloadSourceResult
	baseURL, err := url.Parse(rawURL)
	if err != nil {
		res.err = "invalid URL"
		return res
	}
	prefix := fmt.Sprintf("%02d_", idx+1)
	ext := strings.ToLower(path.Ext(baseURL.Path))
	looksLikeFile := docExts[ext] || audioExts[ext] || imageExts[ext]

	var pageHTML string
	fetchNote := ""
	if !forceJS {
		dlCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()

		accept := ""
		if convertTo != "original" {
			accept = "image/png,image/jpeg,*/*;q=0.8"
		}
		resp, gErr := doDownloadGet(dlCtx, rawURL, accept)
		if gErr != nil {
			fetchNote = gErr.Error()
		} else {
			ct := strings.ToLower(resp.Header.Get("Content-Type"))
			switch {
			case resp.StatusCode != http.StatusOK:
				fetchNote = fmt.Sprintf("HTTP status %d", resp.StatusCode)
				resp.Body.Close()
			case !strings.Contains(ct, "text/html"):
				name := prefix + deriveFilename(resp, rawURL, "")
				savedPath, written, converted, sErr := saveResponseToDisk(resp, rawURL, targetDir, name, convertTo, 0)
				resp.Body.Close()
				if sErr != nil {
					res.err = sErr.Error()
					return res
				}
				tag := ""
				if converted {
					tag = fmt.Sprintf(" -> %s", strings.ToUpper(convertTo))
				}
				res.lines = append(res.lines, fmt.Sprintf("- [file] %s (%.1f KB%s)", filepath.Base(savedPath), float64(written)/1024.0, tag))
				return res
			default:
				b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
				resp.Body.Close()
				if isWAFBlock(resp.StatusCode, string(b)) {
					fetchNote = "blocked by WAF"
				} else {
					pageHTML = string(b)
				}
			}
		}
	}

	if pageHTML == "" {
		if fetchNote != "" && looksLikeFile {
			res.err = fetchNote
			return res
		}
		fetched, _, fErr := fetchRawHTML(ctx, rawURL, forceJS)
		if fErr != nil {
			res.err = fErr.Error()
			return res
		}
		pageHTML = fetched
	}

	candidates := collectMediaFromHTML(pageHTML, baseURL, selector, mediaType, filter)
	if len(candidates) == 0 {
		res.err = fmt.Sprintf("no matching %s files found on page", mediaType)
		return res
	}

	res.lines, res.skipped = downloadMediaCandidates(ctx, candidates, targetDir, convertTo, prefix, maxFiles)
	if len(res.lines) == 0 {
		res.err = fmt.Sprintf("found %d candidates on page, but 0 passed size/download checks", len(candidates))
	}
	return res
}

func safeDownloadBatchSource(ctx context.Context, rawURL string, idx int, targetDir, mediaType, filter, selector, convertTo string, maxFiles int, forceJS bool) (res downloadSourceResult) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "recovered panic in batch download: %v\n%s\n", r, debug.Stack())
			res.err = fmt.Sprintf("internal error: %v", r)
		}
	}()
	return downloadBatchSource(ctx, rawURL, idx, targetDir, mediaType, filter, selector, convertTo, maxFiles, forceJS)
}

func handleDownloadBatch(ctx context.Context, req mcp.CallToolRequest, urls []string) (*mcp.CallToolResult, error) {
	if req.GetBool("list_only", false) {
		return mcp.NewToolResultError("list_only works only with a single 'url'"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, batchTimeout())
	defer cancel()

	customName := strings.TrimSpace(req.GetString("filename", ""))
	mediaType := strings.ToLower(strings.TrimSpace(req.GetString("media_type", "all")))
	if mediaType != "images" && mediaType != "audio" && mediaType != "docs" {
		mediaType = "all"
	}
	filter := strings.TrimSpace(req.GetString("filter", ""))
	selector := strings.TrimSpace(req.GetString("selector", ""))
	maxFiles := int(req.GetFloat("max_files", 10))
	if maxFiles <= 0 || maxFiles > 40 {
		maxFiles = 10
	}
	convertTo := strings.ToLower(strings.TrimSpace(req.GetString("convert_to", "original")))
	if convertTo != "png" && convertTo != "jpg" {
		convertTo = "original"
	}
	forceJS := req.GetBool("render_js", false)

	subFolder := sanitizeFilename(customName)
	if subFolder == "" {
		subFolder = fmt.Sprintf("batch_%d", time.Now().Unix())
	}
	targetDir := filepath.Join(getDownloadDir(), subFolder)
	if err := os.MkdirAll(targetDir, 0755); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	workers := appCfg.BatchWorkers
	if convertTo != "original" {
		workers = 1
	}
	if workers > len(urls) {
		workers = len(urls)
	}

	jobs := make(chan int, len(urls))
	for i := range urls {
		jobs <- i
	}
	close(jobs)

	results := make([]downloadSourceResult, len(urls))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer guardPanic()
			for idx := range jobs {
				if ctx.Err() != nil {
					results[idx].err = "not processed: batch time limit reached"
					continue
				}
				results[idx] = safeDownloadBatchSource(ctx, urls[idx], idx, targetDir, mediaType, filter, selector, convertTo, maxFiles, forceJS)
			}
		}()
	}
	wg.Wait()

	var body []string
	totalSaved, totalSkipped, failed := 0, 0, 0
	for i, r := range results {
		totalSaved += len(r.lines)
		totalSkipped += r.skipped
		body = append(body, r.lines...)
		if r.err != "" {
			failed++
			body = append(body, fmt.Sprintf("- FAILED %s: %s", urls[i], r.err))
		}
	}

	if totalSaved == 0 {
		return mcp.NewToolResultError(fmt.Sprintf("0 files downloaded from %d sources:\n%s", len(urls), strings.Join(body, "\n"))), nil
	}

	absDir, _ := filepath.Abs(targetDir)
	return mcp.NewToolResultText(fmt.Sprintf(
		"Downloaded %d files from %d sources (%d sources failed, %d files skipped):\n- Folder: %s\n\n%s",
		totalSaved, len(urls), failed, totalSkipped, absDir, strings.Join(body, "\n"),
	)), nil
}

// --- 12. WEB CLONE PAGE ---
func handleClonePage(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, batchTimeout())
	defer cancel()

	rawURL, err := req.RequireString("url")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	baseURL, err := url.Parse(rawURL)
	if err != nil {
		return mcp.NewToolResultError("invalid URL"), nil
	}

	folder := filepath.Base(req.GetString("folder", ""))
	if folder == "" || folder == "." || folder == "/" {
		folder = fmt.Sprintf("clone_%s_%d", strings.ReplaceAll(baseURL.Host, ":", "_"), time.Now().Unix())
	}

	outDir := filepath.Join(getDownloadDir(), folder)
	for _, sub := range []string{"css", "js", "img"} {
		if err := os.MkdirAll(filepath.Join(outDir, sub), 0755); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
	}

	resp, err := doGet(ctx, rawURL)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return mcp.NewToolResultError(fmt.Sprintf("HTTP status %d", resp.StatusCode)), nil
	}

	doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	downloaded := map[string]string{}
	stats := map[string]int{"css": 0, "js": 0, "img": 0}

	downloadAsset := func(rawRef, subDir, defaultExt string) string {
		rawRef = strings.TrimSpace(rawRef)
		if rawRef == "" || strings.HasPrefix(rawRef, "data:") {
			return ""
		}
		u, err := url.Parse(rawRef)
		if err != nil {
			return ""
		}
		absURL := baseURL.ResolveReference(u).String()
		if localRel, ok := downloaded[absURL]; ok {
			return localRel
		}

		aResp, err := doDownloadGet(ctx, absURL, "")
		if err != nil || aResp.StatusCode != http.StatusOK {
			if aResp != nil {
				aResp.Body.Close()
			}
			return ""
		}
		defer aResp.Body.Close()

		ext := path.Ext(u.Path)
		if ext == "" || len(ext) > 6 {
			ext = defaultExt
		}
		h := sha1.Sum([]byte(absURL))
		fname := hex.EncodeToString(h[:6]) + ext
		localRel := subDir + "/" + fname
		dest := filepath.Join(outDir, subDir, fname)

		f, err := os.Create(dest)
		if err != nil {
			return ""
		}
		_, err = io.Copy(f, io.LimitReader(aResp.Body, 15*1024*1024))
		f.Close()
		if err != nil {
			return ""
		}

		downloaded[absURL] = localRel
		stats[subDir]++
		return localRel
	}

	doc.Find(`link[rel="stylesheet"][href]`).Each(func(_ int, s *goquery.Selection) {
		if href, ok := s.Attr("href"); ok {
			if local := downloadAsset(href, "css", ".css"); local != "" {
				s.SetAttr("href", local)
			}
		}
	})

	doc.Find(`script[src]`).Each(func(_ int, s *goquery.Selection) {
		if src, ok := s.Attr("src"); ok {
			if local := downloadAsset(src, "js", ".js"); local != "" {
				s.SetAttr("src", local)
			}
		}
	})

	doc.Find(`img[src]`).Each(func(_ int, s *goquery.Selection) {
		if stats["img"] >= 40 {
			return
		}
		if src, ok := s.Attr("src"); ok {
			if local := downloadAsset(src, "img", ".png"); local != "" {
				s.SetAttr("src", local)
			}
		}
	})

	htmlStr, err := doc.Html()
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	indexPath := filepath.Join(outDir, "index.html")
	if err := os.WriteFile(indexPath, []byte(htmlStr), 0644); err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	absOut, _ := filepath.Abs(outDir)
	return mcp.NewToolResultText(fmt.Sprintf(
		"Cloned page successfully:\n- Folder: %s\n- Entry: index.html\n- Assets saved: %d CSS, %d JS, %d images",
		absOut, stats["css"], stats["js"], stats["img"],
	)), nil
}
