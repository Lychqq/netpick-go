package main

import (
	"context"
	"encoding/json"
	"fmt"
	_ "image/gif"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	readability "codeberg.org/readeck/go-readability"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/PuerkitoBio/goquery"
	"github.com/mark3labs/mcp-go/mcp"
	_ "golang.org/x/image/webp"
)

func searchDDG(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	results, err := searchDDGHTML(ctx, query, limit, opts)
	if err == nil && len(results) > 0 {
		return results, nil
	}
	return searchDDGLite(ctx, query, limit, opts)
}

func ddgForm(query string, opts searchOptions) map[string]string {
	form := map[string]string{"q": query}
	if df := freshnessToDDG(opts.Freshness); df != "" {
		form["df"] = df
	}
	if appCfg.SearchRegion != "" {
		form["kl"] = appCfg.SearchRegion
	}
	return form
}

func searchDDGHTML(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetFormData(ddgForm(query, opts)).
		SetHeader("Accept-Language", appCfg.AcceptLanguage).
		DisableAutoReadResponse().
		Post(ddgHTMLEndpoint)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Provider: "ddg", Code: resp.StatusCode}
	}

	doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}

	var results []ddgResult
	doc.Find(".result").EachWithBreak(func(i int, s *goquery.Selection) bool {
		if len(results) >= limit {
			return false
		}
		link := s.Find(".result__a")
		title := strings.TrimSpace(link.Text())
		href, _ := link.Attr("href")
		href = cleanDDGURL(href)
		snippet := strings.TrimSpace(s.Find(".result__snippet").Text())
		if title != "" && strings.HasPrefix(href, "http") {
			year := yearRegex.FindString(snippet + " " + title + " " + href)
			results = append(results, ddgResult{Title: title, URL: href, Snippet: snippet, Year: year})
		}
		return true
	})
	return results, nil
}

func searchDDGLite(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetFormData(ddgForm(query, opts)).
		SetHeader("Accept-Language", appCfg.AcceptLanguage).
		DisableAutoReadResponse().
		Post(ddgLiteEndpoint)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Provider: "ddg", Code: resp.StatusCode}
	}

	doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}

	var links []struct{ title, href string }
	doc.Find("a.result-link").Each(func(_ int, s *goquery.Selection) {
		title := strings.TrimSpace(s.Text())
		href, _ := s.Attr("href")
		href = cleanDDGURL(href)
		if title != "" && strings.HasPrefix(href, "http") {
			links = append(links, struct{ title, href string }{title, href})
		}
	})

	var snippets []string
	doc.Find("td.result-snippet").Each(func(_ int, s *goquery.Selection) {
		snippets = append(snippets, strings.TrimSpace(s.Text()))
	})

	var results []ddgResult
	for i, l := range links {
		if len(results) >= limit {
			break
		}
		snip := ""
		if i < len(snippets) {
			snip = snippets[i]
		}
		year := yearRegex.FindString(snip + " " + l.title + " " + l.href)
		results = append(results, ddgResult{Title: l.title, URL: l.href, Snippet: snip, Year: year})
	}
	return results, nil
}

func searchSearxng(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	base := strings.TrimRight(strings.TrimSpace(appCfg.SearxngURL), "/")
	if base == "" {
		return nil, errProviderUnconfigured
	}
	params := url.Values{}
	params.Set("q", query)
	params.Set("format", "json")
	if opts.Freshness != "" {
		params.Set("time_range", opts.Freshness)
	}
	if _, lang := regionParts(appCfg.SearchRegion); lang != "" {
		params.Set("language", lang)
	}
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		DisableAutoReadResponse().
		Get(base + "/search?" + params.Encode())
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var data struct {
				Results []struct {
					Title         string `json:"title"`
					URL           string `json:"url"`
					Content       string `json:"content"`
					PublishedDate string `json:"publishedDate"`
				} `json:"results"`
			}
			if decErr := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&data); decErr == nil && len(data.Results) > 0 {
				var results []ddgResult
				for _, r := range data.Results {
					if len(results) >= limit {
						break
					}
					title := strings.TrimSpace(r.Title)
					if title == "" || !strings.HasPrefix(r.URL, "http") {
						continue
					}
					snippet := strings.TrimSpace(r.Content)
					year := yearRegex.FindString(snippet + " " + title + " " + r.URL)
					results = append(results, ddgResult{Title: title, URL: r.URL, Snippet: snippet, Year: year, Date: shortDate(r.PublishedDate)})
				}
				return results, nil
			}
		}
	}
	return searchSearxngHTML(ctx, base, query, limit, opts)
}

func searchSearxngHTML(ctx context.Context, base, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	params := url.Values{}
	params.Set("q", query)
	if opts.Freshness != "" {
		params.Set("time_range", opts.Freshness)
	}
	if _, lang := regionParts(appCfg.SearchRegion); lang != "" {
		params.Set("language", lang)
	}
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept", "text/html,application/xhtml+xml").
		DisableAutoReadResponse().
		Get(base + "/search?" + params.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Provider: "searxng", Code: resp.StatusCode}
	}
	doc, err := goquery.NewDocumentFromReader(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, err
	}
	var results []ddgResult
	doc.Find("article.result").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		a := s.Find("h3 a").First()
		href, _ := a.Attr("href")
		title := strings.TrimSpace(a.Text())
		if title == "" || !strings.HasPrefix(href, "http") {
			return true
		}
		snippet := strings.TrimSpace(s.Find("p.content").First().Text())
		year := yearRegex.FindString(snippet + " " + title + " " + href)
		results = append(results, ddgResult{Title: title, URL: href, Snippet: snippet, Year: year})
		return len(results) < limit
	})
	return results, nil
}

func searchBrave(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	key := strings.TrimSpace(appCfg.BraveAPIKey)
	if key == "" {
		return nil, errProviderUnconfigured
	}
	if limit > 20 {
		limit = 20
	}
	params := url.Values{}
	params.Set("q", query)
	params.Set("count", strconv.Itoa(limit))
	if fr := freshnessToBrave(opts.Freshness); fr != "" {
		params.Set("freshness", fr)
	}
	if country, lang := regionParts(appCfg.SearchRegion); country != "" {
		params.Set("country", strings.ToUpper(country))
		params.Set("search_lang", lang)
	}
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetHeader("X-Subscription-Token", key).
		DisableAutoReadResponse().
		Get(braveEndpoint + "?" + params.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Provider: "brave", Code: resp.StatusCode}
	}

	var data struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				PageAge     string `json:"page_age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&data); err != nil {
		return nil, err
	}

	var results []ddgResult
	for _, r := range data.Web.Results {
		if len(results) >= limit {
			break
		}
		title := stripHTMLText(r.Title)
		if title == "" || !strings.HasPrefix(r.URL, "http") {
			continue
		}
		snippet := stripHTMLText(r.Description)
		year := yearRegex.FindString(snippet + " " + title + " " + r.URL)
		results = append(results, ddgResult{Title: title, URL: r.URL, Snippet: snippet, Year: year, Date: shortDate(r.PageAge)})
	}
	return results, nil
}

func isRetryableSearchErr(err error) bool {
	if se, ok := err.(*httpStatusError); ok {
		return se.Code >= 500 && se.Code != 503
	}
	return err != errProviderUnconfigured
}

func shouldCooldown(err error) bool {
	if se, ok := err.(*httpStatusError); ok {
		return se.Code == 202 || se.Code == 403 || se.Code == 429 || se.Code == 503
	}
	return false
}

func searchWeb(ctx context.Context, query string, limit int, opts searchOptions) ([]ddgResult, error) {
	q := applyDomainOps(query, opts.Include, opts.Exclude)
	var lastErr error
	tried := 0
	for _, p := range appCfg.SearchProviders {
		if providerCoolingDown(p) {
			lastErr = fmt.Errorf("%s is temporarily rate-limited, skipped", p)
			continue
		}
		var res []ddgResult
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			switch p {
			case "ddg":
				res, err = searchDDG(ctx, q, limit, opts)
			case "searxng":
				res, err = searchSearxng(ctx, q, limit, opts)
			case "brave":
				res, err = searchBrave(ctx, q, limit, opts)
			default:
				err = errProviderUnconfigured
			}
			if err == nil || ctx.Err() != nil || !isRetryableSearchErr(err) {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(250+rand.Intn(350)) * time.Millisecond):
			}
		}
		if err == errProviderUnconfigured {
			continue
		}
		tried++
		if err == nil && len(res) > 0 {
			return res, nil
		}
		if err != nil {
			lastErr = err
			if shouldCooldown(err) {
				setProviderCooldown(p, 60*time.Second)
			}
		}
	}
	if tried == 0 && lastErr == nil {
		return nil, fmt.Errorf("no configured search provider (check search_providers, searxng_url, brave_api_key)")
	}
	return nil, lastErr
}

var trackingParams = map[string]bool{
	"fbclid": true, "gclid": true, "yclid": true, "mc_cid": true, "mc_eid": true,
	"igshid": true, "ref_src": true, "_hsenc": true, "_hsmi": true, "msclkid": true,
}

func isTrackingParam(k string) bool {
	k = strings.ToLower(k)
	return strings.HasPrefix(k, "utm_") || trackingParams[k]
}

func cleanTrackingParams(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	q := u.Query()
	removed := false
	for k := range q {
		if isTrackingParam(k) {
			q.Del(k)
			removed = true
		}
	}
	if !removed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

func canonicalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	q := u.Query()
	for k := range q {
		if isTrackingParam(k) {
			q.Del(k)
		}
	}
	key := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.") + strings.TrimRight(u.Path, "/")
	if enc := q.Encode(); enc != "" {
		key += "?" + enc
	}
	return key
}

func mergeSearchResults(lists [][]ddgResult, maxResults, maxPerDomain int) []ddgResult {
	longest := 0
	for _, l := range lists {
		if len(l) > longest {
			longest = len(l)
		}
	}
	type candidate struct {
		r     ddgResult
		score float64
	}
	seen := make(map[string]bool)
	perHost := make(map[string]int)
	var pool []candidate
	for i := 0; i < longest; i++ {
		for _, l := range lists {
			if i >= len(l) {
				continue
			}
			r := l[i]
			r.URL = cleanTrackingParams(r.URL)
			key := canonicalURL(r.URL)
			if key == "" || seen[key] {
				continue
			}
			host := hostOf(r.URL)
			if perHost[host] >= maxPerDomain {
				continue
			}
			seen[key] = true
			perHost[host]++
			score := float64(len(pool))
			if isPrimaryDomain(host) {
				score -= 3
			}
			pool = append(pool, candidate{r: r, score: score})
		}
	}
	sort.SliceStable(pool, func(a, b int) bool { return pool[a].score < pool[b].score })
	if len(pool) > maxResults {
		pool = pool[:maxResults]
	}
	merged := make([]ddgResult, 0, len(pool))
	for _, c := range pool {
		merged = append(merged, c.r)
	}
	return merged
}

var excerptStopwords = func() map[string]bool {
	words := strings.Fields(`the and for with that this from are was were what which who how why when where can you your not but have has had will would should could about into than then them they their there also site http https www com org net vs or
что как для это при или чем его она они так все мне про под над без чтобы если быть есть был была были также который которые какой какие где когда почему зачем надо нужно можно`)
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}()

func termStem(t string) string {
	r := []rune(t)
	n := len(r)
	switch {
	case n >= 9:
		n -= 3
	case n >= 6:
		n -= 2
	case n >= 5:
		n--
	}
	return string(r[:n])
}

func queryTerms(texts ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, t := range texts {
		words := strings.FieldsFunc(strings.ToLower(t), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		for _, w := range words {
			if excerptStopwords[w] {
				continue
			}
			hasDigit := false
			for _, r := range w {
				if unicode.IsDigit(r) {
					hasDigit = true
					break
				}
			}
			if utf8.RuneCountInString(w) < 3 && !hasDigit {
				continue
			}
			stem := termStem(w)
			if !seen[stem] {
				seen[stem] = true
				out = append(out, stem)
			}
		}
	}
	return out
}

var extractDateRegex = regexp.MustCompile(`^\*\*Published/Updated:\*\*\s*(.+)$`)

func splitExtractHeader(md string) (title, date, body string) {
	rest := strings.TrimLeft(md, "\n ")
	if strings.HasPrefix(rest, "# ") {
		line, after, _ := strings.Cut(rest, "\n")
		title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
		rest = after
		next, afterNext, _ := strings.Cut(rest, "\n")
		if m := extractDateRegex.FindStringSubmatch(strings.TrimSpace(next)); m != nil {
			date = strings.TrimSpace(m[1])
			rest = afterNext
		}
	}
	return title, date, strings.TrimSpace(rest)
}

func pickExcerpt(body string, terms []string, maxChars int) string {
	body = strings.TrimSpace(body)
	if body == "" || maxChars <= 0 {
		return ""
	}
	if utf8.RuneCountInString(body) <= maxChars {
		return body
	}
	if len(terms) == 0 {
		return truncateRunes(body, maxChars)
	}

	rawBlocks := strings.Split(body, "\n\n")
	type scoredBlock struct {
		idx   int
		text  string
		score float64
	}
	var scored []scoredBlock
	for i, b := range rawBlocks {
		t := strings.TrimSpace(b)
		length := utf8.RuneCountInString(t)
		if length < 25 {
			continue
		}
		lower := strings.ToLower(t)
		score := 0.0
		for _, term := range terms {
			c := strings.Count(lower, term)
			if c > 3 {
				c = 3
			}
			if c > 0 {
				score += 1.0 + 0.3*float64(c-1)
			}
		}
		if score == 0 {
			continue
		}
		if length > 1200 {
			score *= 0.8
		}
		if strings.HasPrefix(t, "#") {
			score *= 0.5
		}
		scored = append(scored, scoredBlock{idx: i, text: t, score: score})
	}
	if len(scored) == 0 {
		return truncateRunes(body, maxChars)
	}
	sort.SliceStable(scored, func(a, b int) bool { return scored[a].score > scored[b].score })

	budget := maxChars
	chosen := make(map[int]string)
	for _, sb := range scored {
		text := truncateRunes(sb.text, 700)
		n := utf8.RuneCountInString(text) + 2
		if n > budget {
			if len(chosen) == 0 {
				chosen[sb.idx] = truncateRunes(text, budget)
				budget = 0
			}
			continue
		}
		chosen[sb.idx] = text
		budget -= n
		if budget < 80 {
			break
		}
	}

	for idx := range chosen {
		if budget < 60 {
			break
		}
		for back := idx - 1; back >= 0 && back >= idx-6; back-- {
			h := strings.TrimSpace(rawBlocks[back])
			if h == "" {
				continue
			}
			if strings.HasPrefix(h, "#") {
				if _, taken := chosen[back]; !taken {
					hn := utf8.RuneCountInString(h) + 2
					if hn <= 160 && hn <= budget {
						chosen[back] = h
						budget -= hn
					}
				}
			}
			break
		}
	}

	order := make([]int, 0, len(chosen))
	for idx := range chosen {
		order = append(order, idx)
	}
	sort.Ints(order)

	var sb strings.Builder
	for i, idx := range order {
		if i > 0 {
			if idx == order[i-1]+1 {
				sb.WriteString("\n\n")
			} else {
				sb.WriteString("\n\n[…]\n\n")
			}
		}
		sb.WriteString(chosen[idx])
	}
	return sb.String()
}

func capMarkdown(md string, maxChars int) string {
	total := utf8.RuneCountInString(md)
	if maxChars <= 0 || total <= maxChars {
		return md
	}
	cut := truncateRunes(md, maxChars)
	if i := strings.LastIndex(cut, "\n\n"); i > len(cut)*6/10 {
		cut = cut[:i]
	}
	return fmt.Sprintf("%s\n\n*[truncated: showing %d of %d chars; narrow with focus, objective or outline_only]*", strings.TrimRight(cut, "\n "), utf8.RuneCountInString(cut), total)
}

var localExtract = tryLocalExtract

func attachExcerpts(ctx context.Context, targets []*ddgResult, terms []string, workers, perExcerpt int) {
	if len(targets) == 0 {
		return
	}
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, t := range targets {
		wg.Add(1)
		go func(r *ddgResult) {
			defer wg.Done()
			defer guardPanic()
			sem <- struct{}{}
			defer func() { <-sem }()
			exCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			md, _, _, ok := localExtract(exCtx, r.URL)
			if !ok {
				return
			}
			_, date, body := splitExtractHeader(md)
			if date != "" && r.Date == "" {
				r.Date = date
			}
			r.Excerpt = pickExcerpt(body, terms, perExcerpt)
		}(t)
	}
	wg.Wait()
}

func renderSearchResults(merged []ddgResult) string {
	budget := appCfg.MaxOutputChars
	var sb strings.Builder
	for i, r := range merged {
		yearTag := ""
		if r.Year != "" {
			yearTag = fmt.Sprintf(" [%s]", r.Year)
		}
		head := fmt.Sprintf("%d. **%s**%s\nURL: %s\nSnippet: %s\n", i+1, r.Title, yearTag, r.URL, r.Snippet)
		if r.Date != "" {
			head += fmt.Sprintf("Published: %s\n", r.Date)
		}
		sb.WriteString(head)
		budget -= utf8.RuneCountInString(head)
		if r.Excerpt != "" {
			allowance := budget / (len(merged) - i)
			if allowance < 300 {
				allowance = 300
			}
			ex := truncateRunes(r.Excerpt, allowance)
			sb.WriteString(fmt.Sprintf("\n**Extracted Excerpt:**\n%s\n", ex))
			budget -= utf8.RuneCountInString(ex)
		}
		sb.WriteString("\n---\n\n")
	}
	return sb.String()
}

func handleSearch(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	queries := req.GetStringSlice("queries", []string{})
	if single := strings.TrimSpace(req.GetString("query", "")); single != "" {
		queries = append([]string{single}, queries...)
	}

	var cleanQueries []string
	for _, q := range queries {
		q = strings.TrimSpace(q)
		if q != "" {
			cleanQueries = append(cleanQueries, q)
			if len(cleanQueries) >= 4 {
				break
			}
		}
	}
	if len(cleanQueries) == 0 {
		return mcp.NewToolResultError("provide at least one query in 'query' or 'queries'"), nil
	}

	deep := req.GetBool("deep", true)
	noCache := req.GetBool("no_cache", false)
	objective := strings.TrimSpace(req.GetString("objective", ""))
	opts := searchOptions{Freshness: normalizeFreshness(req.GetString("freshness", ""))}
	opts.Include, opts.Exclude = parseDomainList(req.GetStringSlice("domains", []string{}))

	cacheKey := fmt.Sprintf("search:%v:%s:%s:%s:%s/%s:%s:%s", deep, strings.Join(cleanQueries, "|"), objective, opts.Freshness,
		strings.Join(opts.Include, ","), strings.Join(opts.Exclude, ","), appCfg.SearchRegion, strings.Join(appCfg.SearchProviders, ","))
	if !noCache {
		if cached, ok := memCache.Get(cacheKey); ok {
			return mcp.NewToolResultText(cached + fmt.Sprintf("\n*(from %dm memory cache)*", int(cacheTTL/time.Minute))), nil
		}
	}

	maxResults := appCfg.SearchMaxResults
	perQueryLimit := maxResults + 2
	if n := len(cleanQueries); n > 1 {
		perQueryLimit = (maxResults+n-1)/n + 2
	}
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	allLists := make([][]ddgResult, len(cleanQueries))
	errs := make([]error, len(cleanQueries))
	var wg sync.WaitGroup
	for i, q := range cleanQueries {
		wg.Add(1)
		go func(idx int, queryStr string) {
			defer wg.Done()
			defer guardPanic()
			res, qErr := searchWeb(ctx, queryStr, perQueryLimit, opts)
			allLists[idx] = res
			errs[idx] = qErr
		}(i, q)
	}
	wg.Wait()

	hasPartialErr := false
	var firstErr error
	for _, e := range errs {
		if e != nil {
			hasPartialErr = true
			if firstErr == nil {
				firstErr = e
			}
		}
	}

	merged := mergeSearchResults(allLists, maxResults, appCfg.MaxPerDomain)
	if len(merged) == 0 {
		if firstErr != nil {
			return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", firstErr)), nil
		}
		return mcp.NewToolResultText("No results found."), nil
	}

	if deep {
		topN := appCfg.DeepTopN
		if len(merged) < topN {
			topN = len(merged)
		}
		targets := make([]*ddgResult, 0, topN)
		for i := 0; i < topN; i++ {
			targets = append(targets, &merged[i])
		}
		terms := queryTerms(append([]string{objective}, cleanQueries...)...)
		attachExcerpts(ctx, targets, terms, appCfg.DeepWorkers, appCfg.ExcerptChars)
	}

	out := renderSearchResults(merged)
	if !hasPartialErr {
		memCache.Set(cacheKey, out)
	}
	return mcp.NewToolResultText(out), nil
}

type extractOpts struct {
	outlineOnly bool
	forceJS     bool
	useCache    bool
	focus       string
	objective   string
	maxChars    int
}

func extractForOutput(ctx context.Context, rawURL string, o extractOpts) (string, error) {
	md, source, rawBytes, err := extractURLContent(ctx, rawURL, o.forceJS, o.useCache)
	if err != nil {
		return "", err
	}

	warning := detectGarbageWarning(md)

	if o.outlineOnly {
		outline := buildMarkdownOutline(md)
		return outline + formatQualityMeta(source+"+outline", rawBytes, outline, warning), nil
	}

	if o.focus != "" {
		md = filterMarkdownByFocus(md, o.focus)
		source += "+focus"
	}

	if o.objective != "" {
		title, date, body := splitExtractHeader(md)
		picked := pickExcerpt(body, queryTerms(o.objective), o.maxChars)
		var sb strings.Builder
		if title != "" {
			sb.WriteString("# " + title + "\n")
		}
		if date != "" {
			sb.WriteString("**Published/Updated:** " + date + "\n")
		}
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(picked)
		md = sb.String()
		source += "+objective"
	}

	md = capMarkdown(md, o.maxChars)
	return md + formatQualityMeta(source, rawBytes, md, warning), nil
}

func safeExtractForOutput(ctx context.Context, rawURL string, o extractOpts) (out string, err error) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "recovered panic in batch extract: %v\n%s\n", r, debug.Stack())
			err = fmt.Errorf("internal error: %v", r)
		}
	}()
	return extractForOutput(ctx, rawURL, o)
}

func handleResearch(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout())
	defer cancel()

	topic, err := req.RequireString("topic")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	includeAcademic := req.GetBool("academic", true)
	deep := req.GetBool("deep", true)

	year := time.Now().Year()
	proQuery := fmt.Sprintf("%s evidence OR study OR benefits OR %d OR %d", topic, year-1, year)
	conQuery := topic + " debunked OR myth OR criticism OR limitations OR \"better alternative\""

	var (
		wg          sync.WaitGroup
		proResults  []ddgResult
		conResults  []ddgResult
		academicOut string
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		defer guardPanic()
		proResults, _ = searchWeb(ctx, proQuery, 7, searchOptions{})
	}()
	go func() {
		defer wg.Done()
		defer guardPanic()
		conResults, _ = searchWeb(ctx, conQuery, 7, searchOptions{})
	}()

	if includeAcademic {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer guardPanic()
			if out, err := searchOpenAlex(ctx, topic); err == nil {
				academicOut = out
			}
		}()
	}

	wg.Wait()

	proResults = mergeSearchResults([][]ddgResult{proResults}, 5, appCfg.MaxPerDomain)
	conResults = mergeSearchResults([][]ddgResult{conResults}, 5, appCfg.MaxPerDomain)

	if deep {
		perAngle := 2
		if appCfg.DeepTopN < perAngle {
			perAngle = appCfg.DeepTopN
		}
		var targets []*ddgResult
		for i := 0; i < len(proResults) && i < perAngle; i++ {
			targets = append(targets, &proResults[i])
		}
		for i := 0; i < len(conResults) && i < perAngle; i++ {
			targets = append(targets, &conResults[i])
		}
		attachExcerpts(ctx, targets, queryTerms(topic), appCfg.DeepWorkers, appCfg.ExcerptChars/2)
	}

	formatDDG := func(list []ddgResult) string {
		if len(list) == 0 {
			return "(no results)\n"
		}
		var b strings.Builder
		for i, r := range list {
			y := "date unknown"
			if r.Date != "" {
				y = r.Date
			} else if r.Year != "" {
				y = r.Year
			}
			b.WriteString(fmt.Sprintf("%d. **%s** [%s]\n   URL: %s\n   %s\n", i+1, r.Title, y, r.URL, r.Snippet))
			if r.Excerpt != "" {
				b.WriteString("\n   Excerpt:\n" + r.Excerpt + "\n\n")
			}
		}
		return b.String()
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Research Dossier: %s\n\n", topic))
	sb.WriteString("## 1. Supporting Evidence & Recent Info (ЗА)\n")
	sb.WriteString(formatDDG(proResults))
	sb.WriteString("\n## 2. Criticism, Debunking & Alternatives (ПРОТИВ / АЛЬТЕРНАТИВЫ)\n")
	sb.WriteString(formatDDG(conResults))
	if includeAcademic {
		sb.WriteString("\n## 3. Peer-Reviewed Academic Papers (OpenAlex)\n")
		if academicOut == "" {
			sb.WriteString("(failed to query OpenAlex)\n")
		} else {
			sb.WriteString(academicOut)
		}
	}
	return mcp.NewToolResultText(capMarkdown(sb.String(), appCfg.MaxOutputChars)), nil
}

// Внутренняя функция извлечения контента (Fast-Tracks -> Domain Intelligence -> HTTP -> Jina -> CDP)
func extractURLContent(ctx context.Context, rawURL string, forceJS, useCache bool) (md string, source string, rawBytes int, err error) {
	cacheKey := fmt.Sprintf("extract:%v:%s", forceJS, rawURL)
	if useCache {
		if cached, ok := memCache.Get(cacheKey); ok {
			return cached, fmt.Sprintf("cache(%dm)", int(cacheTTL/time.Minute)), 0, nil
		}
	}

	// Уровень 0: Нативные быстрые дорожки (Reddit, GitHub, ArXiv, YouTube, RSS/Atom)
	if !forceJS {
		if ftMD, ftSrc, ok := tryNativeFastTrack(ctx, rawURL); ok {
			if useCache {
				memCache.Set(cacheKey, ftMD)
			}
			return ftMD, ftSrc, 0, nil
		}
	}

	// Проверяем Domain Intelligence (.domains.json)
	prof, hasProf := getDomainProfile(rawURL)
	skipHTTP := forceJS || (hasProf && (prof.Strategy == "jina" || prof.Strategy == "cdp"))
	skipJina := forceJS || (hasProf && prof.Strategy == "cdp")

	var hitStrictWAF bool

	// Уровень 1: Stealth HTTP
	if !skipHTTP {
		m, rBytes, wafBlocked, ok := tryLocalExtract(ctx, rawURL)
		if ok {
			recordDomainStrategy(rawURL, "http", 0)
			if useCache {
				memCache.Set(cacheKey, m)
			}
			return m, "http", rBytes, nil
		}
		hitStrictWAF = wafBlocked
	}

	// Уровень 2: Jina Reader
	if !skipJina {
		if m, jErr := fetchViaJina(ctx, rawURL); jErr == nil && !isWAFBlock(http.StatusOK, m) && len(strings.TrimSpace(m)) >= 200 {
			recordDomainStrategy(rawURL, "jina", 0)
			if useCache {
				memCache.Set(cacheKey, m)
			}
			return m, "jina", 0, nil
		}
		if hasProf && prof.Strategy == "jina" {
			resetDomainStrategy(rawURL)
			if m, rBytes, _, ok := tryLocalExtract(ctx, rawURL); ok {
				recordDomainStrategy(rawURL, "http", 0)
				if useCache {
					memCache.Set(cacheKey, m)
				}
				return m, "http", rBytes, nil
			}
		}
		hitStrictWAF = true
	}

	// Уровень 3: Локальный Chrome CDP (с запомненным временем ожидания WAF)
	if hitStrictWAF || forceJS || skipJina {
		cdpURL := resolveCDPURL()
		if cdpURL != "" {
			parsedURL, pErr := url.Parse(rawURL)
			if pErr != nil {
				return "", "", 0, pErr
			}
			initWait := 3
			if hasProf && prof.CDPWaitSec >= 6 && prof.CDPWaitSec <= 10 {
				initWait = prof.CDPWaitSec
			}
			htmlStr, waitedSec, cErr := fetchHTMLViaLocalChromeCDP(ctx, cdpURL, rawURL, 0, initWait)
			if cErr != nil {
				if hasProf && prof.Strategy == "cdp" && !forceJS {
					resetDomainStrategy(rawURL)
					if m, rBytes, _, ok := tryLocalExtract(ctx, rawURL); ok {
						recordDomainStrategy(rawURL, "http", 0)
						if useCache {
							memCache.Set(cacheKey, m)
						}
						return m, "http", rBytes, nil
					}
					if m, jErr := fetchViaJina(ctx, rawURL); jErr == nil && !isWAFBlock(http.StatusOK, m) && len(strings.TrimSpace(m)) >= 200 {
						recordDomainStrategy(rawURL, "jina", 0)
						if useCache {
							memCache.Set(cacheKey, m)
						}
						return m, "jina", 0, nil
					}
				}
				return "", "", 0, fmt.Errorf("strict WAF detected; local Chrome CDP fallback failed: %v", cErr)
			}
			if out, ok := extractFromHTML(htmlStr, parsedURL); ok {
				recordDomainStrategy(rawURL, "cdp", waitedSec)
				if useCache {
					memCache.Set(cacheKey, out)
				}
				return out, fmt.Sprintf("cdp(%ds)", waitedSec), len(htmlStr), nil
			}
			return "", "", 0, fmt.Errorf("page rendered via CDP but contained no extractable content")
		}
		if hasProf {
			resetDomainStrategy(rawURL)
		}
		return "", "", 0, fmt.Errorf("blocked by strict WAF (local stealth HTTP and Jina Reader failed). Enable chrome://inspect/#remote-debugging or set CDP_URL")
	}

	return "", "", 0, fmt.Errorf("failed to extract readable content from URL")
}

// --- 2. WEB EXTRACT (+ OUTLINE_ONLY + FOCUS + ANTI-GARBAGE GUARD) ---
func extractFromHTML(htmlStr string, parsedURL *url.URL) (string, bool) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(htmlStr))
	if err != nil {
		return "", false
	}

	pubDate := ""
	for _, sel := range []string{
		`meta[property="article:published_time"]`,
		`meta[name="publish-date"]`,
		`meta[name="date"]`,
		`meta[property="og:updated_time"]`,
	} {
		if val, exists := doc.Find(sel).First().Attr("content"); exists && val != "" {
			pubDate = strings.TrimSpace(val)
			break
		}
	}
	if pubDate == "" {
		if dt, exists := doc.Find("time[datetime]").First().Attr("datetime"); exists && dt != "" {
			pubDate = strings.TrimSpace(dt)
		}
	}

	var jsonLDBlocks []string
	doc.Find(`script[type="application/ld+json"]`).Each(func(_ int, s *goquery.Selection) {
		txt := strings.TrimSpace(s.Text())
		if txt != "" && len(txt) < 15000 {
			jsonLDBlocks = append(jsonLDBlocks, txt)
		}
	})

	if article, err := readability.FromReader(strings.NewReader(htmlStr), parsedURL); err == nil {
		if md, err := htmltomarkdown.ConvertString(article.Content); err == nil && len(strings.TrimSpace(md)) >= 300 {
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("# %s\n", article.Title))
			if pubDate != "" {
				sb.WriteString(fmt.Sprintf("**Published/Updated:** %s\n", pubDate))
			}
			sb.WriteString("\n" + md)
			if len(jsonLDBlocks) > 0 {
				sb.WriteString("\n\n## Structured Data (JSON-LD)\n```json\n" + strings.Join(jsonLDBlocks, "\n") + "\n```")
			}
			return sb.String(), true
		}
	}

	title := strings.TrimSpace(doc.Find("title").First().Text())
	doc.Find("script, style, noscript, svg, nav, footer, header").Remove()
	bodyText := strings.Join(strings.Fields(doc.Find("body").Text()), " ")

	if len(jsonLDBlocks) > 0 || utf8.RuneCountInString(bodyText) >= 200 {
		var sb strings.Builder
		if title != "" {
			sb.WriteString(fmt.Sprintf("# %s\n\n", title))
		}
		if len(jsonLDBlocks) > 0 {
			sb.WriteString("## Structured Data (JSON-LD)\n```json\n" + strings.Join(jsonLDBlocks, "\n") + "\n```\n\n")
		}
		if len(bodyText) > 0 {
			sb.WriteString("## Page Content\n" + truncateRunes(bodyText, 12000))
		}
		return sb.String(), true
	}

	return "", false
}

func tryLocalExtract(ctx context.Context, rawURL string) (md string, rawBytes int, wafBlocked bool, ok bool) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return "", 0, false, false
	}
	resp, err := doGet(ctx, rawURL)
	if err != nil {
		return "", 0, false, false
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", 0, false, false
	}
	htmlStr := string(bodyBytes)

	if isWAFBlock(resp.StatusCode, htmlStr) {
		return "", len(bodyBytes), true, false
	}
	if resp.StatusCode != http.StatusOK {
		return "", len(bodyBytes), false, false
	}

	out, ok := extractFromHTML(htmlStr, parsedURL)
	return out, len(bodyBytes), false, ok
}

func fetchViaJina(ctx context.Context, rawURL string) (string, error) {
	if appCfg.DisableJina {
		return "", fmt.Errorf("jina reader disabled in config")
	}
	if err := validateURL(rawURL); err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "GET", "https://r.jina.ai/"+rawURL, nil)
	if err != nil {
		return "", err
	}
	if apiKey := appCfg.JinaAPIKey; apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := renderClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("jina status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// --- 3. WEB EXTRACT FIELDS (+ СОХРАНЁННЫЕ РЕЦЕПТЫ + ANTI-GARBAGE GUARD) ---
func extractBySelectors(doc *goquery.Document, selectors map[string]string) map[string]any {
	result := make(map[string]any, len(selectors))
	for field, rawSel := range selectors {
		cssSel := rawSel
		attrName := ""
		if idx := strings.LastIndex(rawSel, "@"); idx > 0 {
			cssSel = strings.TrimSpace(rawSel[:idx])
			attrName = strings.TrimSpace(rawSel[idx+1:])
		}

		var vals []string
		seen := make(map[string]bool)
		doc.Find(cssSel).Each(func(_ int, s *goquery.Selection) {
			var v string
			if attrName != "" {
				if a, exists := s.Attr(attrName); exists {
					v = strings.TrimSpace(a)
				}
			} else {
				v = strings.Join(strings.Fields(s.Text()), " ")
			}
			if v != "" && !seen[v] && len(vals) < 50 {
				seen[v] = true
				vals = append(vals, truncateRunes(v, 500))
			}
		})

		switch len(vals) {
		case 0:
			result[field] = nil
		case 1:
			result[field] = vals[0]
		default:
			result[field] = vals
		}
	}
	return result
}

func searchOpenAlex(ctx context.Context, topic string) (string, error) {
	apiURL := "https://api.openalex.org/works?search=" + url.QueryEscape(topic) + "&per-page=5&sort=relevance_score:desc"
	resp, err := doGet(ctx, apiURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("openalex status %d", resp.StatusCode)
	}

	var data openAlexResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&data); err != nil {
		return "", err
	}
	if len(data.Results) == 0 {
		return "(no peer-reviewed papers found)\n", nil
	}

	var sb strings.Builder
	for i, w := range data.Results {
		link := w.DOI
		if link == "" {
			link = w.PrimaryLocation.LandingPageURL
		}
		sb.WriteString(fmt.Sprintf("%d. **%s** (%d) — Citations: %d\n   URL: %s\n", i+1, w.Title, w.PublicationYear, w.CitedByCount, link))
	}
	return sb.String(), nil
}

// --- 9. WEB MAP ---
