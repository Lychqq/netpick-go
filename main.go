package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	_ "image/gif"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/chromedp"
	"github.com/imroc/req/v3"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	_ "golang.org/x/image/webp"
)

const (
	minPageImageBytes = 5 * 1024 // 5 KB минимум для картинок со страницы (отсекает пиксели/иконки)
)

var (
	maxBodyBytes         int64         = 1 * 1024 * 1024   // 1 MB лимит на HTML/текст для экономии ОЗУ
	maxDownloadBytes     int64         = 150 * 1024 * 1024 // 150 MB лимит на скачивание файла
	maxImageConvertBytes int64         = 25 * 1024 * 1024  // 25 MB лимит на декодирование/конвертацию картинки в памяти
	maxImagePixels       int64         = 8_000_000         // 8 МП потолок конвертации (защита от декомпрессионной бомбы и пиков ОЗУ)
	cacheTTL             time.Duration = 15 * time.Minute  // TTL лёгкого кэша в ОЗУ
	maxCacheEntries      int           = 40                // Максимум записей в памяти (~1–2 МБ ОЗУ)

	// Жёсткие потолки дисковой памяти (не раздувается никогда)
	maxDomainEntries int   = 150            // ~15 КБ на диске
	maxRecipeEntries int   = 50             // ~10–15 КБ на диске
	maxSnapshotFiles int   = 30             // Лимит файлов снапшотов web_diff
	diskEntryTTLSec  int64 = 30 * 24 * 3600 // 30 дней TTL для доменов, рецептов и снапшотов
	maxBatchURLs     int   = 15             // Максимум URL в одном пакетном вызове

	appCfg           = defaultConfig()
	cliOut io.Writer = os.Stdout
	cliIn  io.Reader = os.Stdin
)

var (
	// Единый Stealth HTTP-клиент с эмуляцией TLS/HTTP2 и заголовков Chrome + CookieJar + защита от SSRF-редиректов
	stealthClient = req.C().ImpersonateChrome().SetTimeout(12 * time.Second).SetRedirectPolicy(ssrfRedirectPolicy())
	renderClient  = &http.Client{
		Timeout: 25 * time.Second,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			return validateURL(r.URL.String())
		},
	}

	downloadClientOnce sync.Once
	downloadClientInst *req.Client

	yearRegex             = regexp.MustCompile(`\b(201[5-9]|202[0-9])\b`)
	doiRegex              = regexp.MustCompile(`\b10\.\d{4,9}/[-._;()/:A-Za-z0-9]+\b`)
	pagePathRegex         = regexp.MustCompile(`(/page/)(\d+)(/?)`)
	arxivIDRegex          = regexp.MustCompile(`(\d{4}\.\d{4,5}(?:v\d+)?)`)
	filenameSanitizeRegex = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)
	memCache              = newLightCache(maxCacheEntries, cacheTTL)

	domainsMu     sync.Mutex
	domainsCache  map[string]domainProfile
	domainsLoaded bool

	recipesMu     sync.Mutex
	recipesCache  map[string]recipeEntry
	recipesLoaded bool

	// Ограничение параллелизма CDP (не более 2 вкладок одновременно) и переиспользование allocator
	cdpSem         = make(chan struct{}, 2)
	cdpAllocMu     sync.Mutex
	cdpAllocURL    string
	cdpAllocCtx    context.Context
	cdpAllocCancel context.CancelFunc

	// Блок-лист опасных исполняемых расширений Windows (защита от Prompt Injection; .js оставлен разрешённым)
	blockedDownloadExts = map[string]bool{
		".exe": true, ".msi": true, ".bat": true, ".cmd": true,
		".ps1": true, ".vbs": true, ".jse": true, ".scr": true,
		".lnk": true, ".hta": true, ".pif": true, ".com": true,
		".dll": true,
	}

	audioExts = map[string]bool{
		".mp3": true, ".wav": true, ".ogg": true, ".m4a": true,
		".flac": true, ".opus": true, ".aac": true,
	}

	docExts = map[string]bool{
		".pdf": true, ".docx": true, ".doc": true, ".xlsx": true,
		".xls": true, ".pptx": true, ".ppt": true, ".csv": true,
		".epub": true, ".zip": true, ".rar": true, ".7z": true,
		".txt": true, ".md": true,
	}

	imageExts = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
		".gif": true, ".avif": true, ".bmp": true, ".svg": true,
	}
)

// --- СУПЕР-ЛЁГКИЙ TTL-КЭШ В ПАМЯТИ ---
type cacheItem struct {
	value     string
	expiresAt time.Time
}

type lightCache struct {
	mu      sync.Mutex
	items   map[string]cacheItem
	maxSize int
	ttl     time.Duration
}

func newLightCache(maxSize int, ttl time.Duration) *lightCache {
	return &lightCache{
		items:   make(map[string]cacheItem, maxSize),
		maxSize: maxSize,
		ttl:     ttl,
	}
}

func (c *lightCache) Get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return "", false
	}
	if time.Now().After(it.expiresAt) {
		delete(c.items, key)
		return "", false
	}
	return it.value, true
}

func (c *lightCache) Set(key, val string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.items) >= c.maxSize {
		for k, v := range c.items {
			if now.After(v.expiresAt) {
				delete(c.items, k)
			}
		}
		if len(c.items) >= c.maxSize {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range c.items {
				if oldestKey == "" || v.expiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.expiresAt
				}
			}
			if oldestKey != "" {
				delete(c.items, oldestKey)
			}
		}
	}
	c.items[key] = cacheItem{value: val, expiresAt: now.Add(c.ttl)}
}

// --- ПАМЯТЬ ДОМЕНОВ (DOMAIN INTELLIGENCE) — ОДИН КОМПАКТНЫЙ .domains.json (<= 150 ЗАПИСЕЙ, 30 ДНЕЙ TTL) ---
type domainProfile struct {
	Strategy   string `json:"s"`           // "http", "jina", "cdp"
	CDPWaitSec int    `json:"w,omitempty"` // сколько секунд потребовалось CDP на прохождение WAF
	LastUsed   int64  `json:"t"`
}

func domainsFilePath() string {
	return filepath.Join(getDownloadDir(), ".domains.json")
}

func atomicWriteFile(destPath string, data []byte) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp_*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		// На Windows Rename поверх существующего файла иногда требует предварительного удаления
		_ = os.Remove(destPath)
		if err2 := os.Rename(tmpName, destPath); err2 != nil {
			_ = os.Remove(tmpName)
			return err2
		}
	}
	return nil
}

func loadDomainsLocked() map[string]domainProfile {
	if domainsLoaded {
		return domainsCache
	}
	domainsCache = make(map[string]domainProfile)
	if data, err := os.ReadFile(domainsFilePath()); err == nil {
		_ = json.Unmarshal(data, &domainsCache)
	}
	domainsLoaded = true
	return domainsCache
}

func saveDomainsLocked(m map[string]domainProfile) {
	now := time.Now().Unix()
	for k, v := range m {
		if now-v.LastUsed > diskEntryTTLSec {
			delete(m, k)
		}
	}
	for len(m) > maxDomainEntries {
		var oldestKey string
		var oldestTS int64
		for k, v := range m {
			if oldestKey == "" || v.LastUsed < oldestTS {
				oldestKey = k
				oldestTS = v.LastUsed
			}
		}
		if oldestKey != "" {
			delete(m, oldestKey)
		} else {
			break
		}
	}
	if b, err := json.Marshal(m); err == nil {
		_ = atomicWriteFile(domainsFilePath(), b)
	}
}

func normalizeHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	return strings.TrimPrefix(h, "www.")
}

func getDomainProfile(rawURL string) (domainProfile, bool) {
	host := normalizeHost(rawURL)
	if host == "" {
		return domainProfile{}, false
	}
	domainsMu.Lock()
	defer domainsMu.Unlock()
	m := loadDomainsLocked()
	p, ok := m[host]
	if !ok {
		return domainProfile{}, false
	}
	if time.Now().Unix()-p.LastUsed > diskEntryTTLSec {
		return domainProfile{}, false
	}
	return p, true
}

func recordDomainStrategy(rawURL, strategy string, cdpWaitSec int) {
	host := normalizeHost(rawURL)
	if host == "" {
		return
	}
	domainsMu.Lock()
	defer domainsMu.Unlock()
	m := loadDomainsLocked()
	now := time.Now().Unix()
	// Пишем на диск только если стратегия изменилась или прошло > 1 часа с прошлого обновления
	if prev, ok := m[host]; ok && prev.Strategy == strategy && prev.CDPWaitSec == cdpWaitSec && now-prev.LastUsed < 3600 {
		return
	}
	m[host] = domainProfile{
		Strategy:   strategy,
		CDPWaitSec: cdpWaitSec,
		LastUsed:   now,
	}
	saveDomainsLocked(m)
}

func resetDomainStrategy(rawURL string) {
	host := normalizeHost(rawURL)
	if host == "" {
		return
	}
	domainsMu.Lock()
	defer domainsMu.Unlock()
	m := loadDomainsLocked()
	if _, ok := m[host]; ok {
		delete(m, host)
		saveDomainsLocked(m)
	}
}

// --- СОХРАНЁННЫЕ РЕЦЕПТЫ (RECIPES) — ОДИН КОМПАКТНЫЙ .recipes.json (<= 50 РЕЦЕПТОВ, 30 ДНЕЙ TTL, 0 БАЙТ В ОЗУ) ---
type recipeEntry struct {
	Selectors map[string]string `json:"s"`
	Host      string            `json:"h,omitempty"`
	LastUsed  int64             `json:"t"`
}

func recipesFilePath() string {
	return filepath.Join(getDownloadDir(), ".recipes.json")
}

func loadRecipesLocked() map[string]recipeEntry {
	if recipesLoaded {
		return recipesCache
	}
	recipesCache = make(map[string]recipeEntry)
	if data, err := os.ReadFile(recipesFilePath()); err == nil {
		_ = json.Unmarshal(data, &recipesCache)
	}
	recipesLoaded = true
	return recipesCache
}

func saveRecipesLocked(m map[string]recipeEntry) {
	now := time.Now().Unix()
	for k, v := range m {
		if now-v.LastUsed > diskEntryTTLSec {
			delete(m, k)
		}
	}
	for len(m) > maxRecipeEntries {
		var oldestKey string
		var oldestTS int64
		for k, v := range m {
			if oldestKey == "" || v.LastUsed < oldestTS {
				oldestKey = k
				oldestTS = v.LastUsed
			}
		}
		if oldestKey != "" {
			delete(m, oldestKey)
		} else {
			break
		}
	}
	if b, err := json.Marshal(m); err == nil {
		_ = atomicWriteFile(recipesFilePath(), b)
	}
}

func saveRecipe(name, rawURL string, selectors map[string]string) {
	name = sanitizeFilename(name)
	if name == "" || len(selectors) == 0 {
		return
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	m := loadRecipesLocked()
	m[name] = recipeEntry{
		Selectors: selectors,
		Host:      normalizeHost(rawURL),
		LastUsed:  time.Now().Unix(),
	}
	saveRecipesLocked(m)
}

func loadRecipe(name string) (map[string]string, bool) {
	name = sanitizeFilename(name)
	if name == "" {
		return nil, false
	}
	recipesMu.Lock()
	defer recipesMu.Unlock()
	m := loadRecipesLocked()
	entry, ok := m[name]
	if !ok || len(entry.Selectors) == 0 {
		return nil, false
	}
	entry.LastUsed = time.Now().Unix()
	m[name] = entry
	saveRecipesLocked(m)
	return entry.Selectors, true
}

func listAllRecipes() string {
	recipesMu.Lock()
	defer recipesMu.Unlock()
	m := loadRecipesLocked()
	if len(m) == 0 {
		return "No saved recipes yet. Use `web_extract_fields` with `selectors` and `save_recipe` to create one."
	}
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Saved Extraction Recipes (%d/%d)\n\n", len(names), maxRecipeEntries))
	for _, name := range names {
		r := m[name]
		fields := make([]string, 0, len(r.Selectors))
		for f := range r.Selectors {
			fields = append(fields, f)
		}
		sort.Strings(fields)
		hostNote := ""
		if r.Host != "" {
			hostNote = " (" + r.Host + ")"
		}
		sb.WriteString(fmt.Sprintf("- **%s**%s: fields `[%s]`\n", name, hostNote, strings.Join(fields, ", ")))
	}
	return sb.String()
}

// Авточистка старых снапшотов web_diff (старше 30 дней или сверх лимита 30 штук)
func pruneSnapshots(snapDir string) {
	entries, err := os.ReadDir(snapDir)
	if err != nil {
		return
	}
	type snapFile struct {
		path    string
		modTime time.Time
	}
	var kept []snapFile
	cutoff := time.Now().Add(-time.Duration(diskEntryTTLSec) * time.Second)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(snapDir, e.Name())
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(full)
			continue
		}
		kept = append(kept, snapFile{path: full, modTime: info.ModTime()})
	}
	if len(kept) > maxSnapshotFiles {
		sort.Slice(kept, func(i, j int) bool {
			return kept[i].modTime.Before(kept[j].modTime)
		})
		for i := 0; i < len(kept)-maxSnapshotFiles; i++ {
			_ = os.Remove(kept[i].path)
		}
	}
}

func main() {
	if len(os.Args) > 1 {
		switch strings.ToLower(os.Args[1]) {
		case "config":
			os.Exit(runConfigCLI(os.Args[2:]))
		case "help", "-h", "--help":
			printConfigHelp()
			return
		}
	}

	loadedCfg, cfgErr := loadConfig()
	if cfgErr != nil {
		fmt.Fprintf(os.Stderr, "config: %v (using defaults)\n", cfgErr)
	}
	applyConfig(loadedCfg)

	// Сбалансированная экономия ОЗУ без «задыхания» GC на пиках (значения берутся из настроек)
	debug.SetGCPercent(appCfg.GCPercent)
	debug.SetMemoryLimit(int64(appCfg.MemoryLimitMB) * 1024 * 1024)

	s := server.NewMCPServer("netpick-go", "10.2.0", server.WithRecovery())

	// 1. Поиск (пакетный + deep + кэш)
	s.AddTool(mcp.NewTool("web_search",
		mcp.WithDescription("Web search through a provider chain (DuckDuckGo by default; optional SearXNG/Brave) with a short in-memory cache. Batch queries (up to 4); deep=true adds excerpts from the top results, picked for relevance to 'objective'. Use 'freshness' to limit by age and 'domains' to include/exclude sites."),
		mcp.WithString("query", mcp.Description("Single search query (use either query or queries)")),
		mcp.WithArray("queries", mcp.Description("Batch of up to 4 search queries to run in parallel"), mcp.WithStringItems()),
		mcp.WithString("objective", mcp.Description("What you are trying to find out, in free text. Excerpts are selected for relevance to it")),
		mcp.WithString("freshness", mcp.Description("Limit by age: day, week, month or year")),
		mcp.WithArray("domains", mcp.Description("Only these sites; prefix with '-' to exclude, e.g. [\"arxiv.org\", \"-pinterest.com\"]"), mcp.WithStringItems()),
		mcp.WithBoolean("deep", mcp.Description("Add relevant excerpts from the top results (default true)")),
		mcp.WithBoolean("no_cache", mcp.Description("Bypass in-memory cache (default false)")),
	), handleSearch)

	// 2. Извлечение контента (+ Native Fast-Tracks: Reddit/GitHub/ArXiv/YouTube/RSS + Domain Intelligence + outline_only + focus + Anti-Garbage Guard)
	s.AddTool(mcp.NewTool("web_extract",
		mcp.WithDescription("Fetch a URL and return clean Markdown with Domain Intelligence (remembers per-host WAF strategy), Native Fast-Tracks (Reddit .json, GitHub raw/API, ArXiv API, YouTube oEmbed, RSS/Atom), and Anti-Garbage Guard quality metadata. Use outline_only=true to get a tiny H1-H3 map (~80 tokens), focus='keywords' to keep only matching blocks, or objective='what you need' to get the most relevant excerpts. Pass 'urls' to read several pages in one call. Output is capped by max_chars."),
		mcp.WithString("url", mcp.Description("Target URL (use either url or urls)")),
		mcp.WithArray("urls", mcp.Description("Several URLs to read in one call (output budget is shared between them)"), mcp.WithStringItems()),
		mcp.WithString("objective", mcp.Description("What you need from the page, in free text; returns only the most relevant excerpts")),
		mcp.WithNumber("max_chars", mcp.Description("Output budget in characters for the whole call (default from config)")),
		mcp.WithBoolean("outline_only", mcp.Description("Return ONLY heading outline (H1-H3) with section sizes (~80 tokens) so you can pick a section for 'focus' (default false)")),
		mcp.WithString("focus", mcp.Description("Optional comma-separated keywords to filter Markdown and keep only relevant blocks + headings (e.g. \"IFRA, allergens, limit\")")),
		mcp.WithBoolean("render_js", mcp.Description("Force remote/CDP JS rendering (default false)")),
		mcp.WithBoolean("no_cache", mcp.Description("Bypass in-memory cache (default false)")),
	), handleExtract)

	// 3. Универсальный структурированный парсер (+ Сохранённые рецепты + Anti-Garbage Guard)
	s.AddTool(mcp.NewTool("web_extract_fields",
		mcp.WithDescription("Universal structured data extractor with Saved Recipes (0 DOM tokens on repeat URLs) and Anti-Garbage Guard. Modes: (1) pass 'recipe' name to reuse saved selectors; (2) pass 'selectors' map (supports 'selector@attr') + optional 'save_recipe' name; (3) pass 'fields' keywords to auto-search JSON-LD/__NEXT_DATA__/meta; (4) pass inspect_dom=true for compact DOM skeleton; (5) pass list_recipes=true to see saved recipes."),
		mcp.WithString("url", mcp.Description("Target URL (required unless list_recipes=true)")),
		mcp.WithObject("selectors", mcp.Description("Map of field_name -> CSS selector (e.g. {\"price\": \".price\", \"img\": \"img.hero@src\"})")),
		mcp.WithString("recipe", mcp.Description("Name of a previously saved recipe to apply (0 DOM inspection tokens)")),
		mcp.WithString("save_recipe", mcp.Description("Save the provided 'selectors' under this reusable name (stored in compact .recipes.json)")),
		mcp.WithBoolean("list_recipes", mcp.Description("List all saved recipes and exit (default false)")),
		mcp.WithArray("fields", mcp.Description("Field keywords to auto-find in embedded JSON/meta (e.g. [\"price\", \"size\", \"availability\", \"brand\"])"), mcp.WithStringItems()),
		mcp.WithBoolean("inspect_dom", mcp.Description("Return a compact DOM skeleton (~4KB) for selector discovery (default false)")),
		mcp.WithBoolean("render_js", mcp.Description("Use local Chrome CDP rendering (default false)")),
	), handleExtractFields)

	// 4. Прямой экстракт таблиц в JSON или CSV
	s.AddTool(mcp.NewTool("web_extract_tables",
		mcp.WithDescription("Extract HTML <table> elements (price lists, IFRA tables, specs) into clean JSON or CSV. Supports keyword filtering and optional saving to DOWNLOAD_DIR."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Target URL")),
		mcp.WithString("format", mcp.Description("Output format: 'json' (default) or 'csv'")),
		mcp.WithString("keyword", mcp.Description("Optional keyword to keep only tables containing this word")),
		mcp.WithBoolean("save_csv", mcp.Description("Save extracted tables as a .csv file in DOWNLOAD_DIR (default false)")),
		mcp.WithBoolean("render_js", mcp.Description("Use local Chrome CDP rendering (default false)")),
	), handleExtractTables)

	// 5. Авто-пагинация и бесконечный скролл каталогов/отзывов
	s.AddTool(mcp.NewTool("web_crawl_paginated",
		mcp.WithDescription("Crawl multi-page catalogs, search listings, or reviews by auto-following Next/?page=N links (or infinite-scrolling via Chrome CDP when render_js=true). Pass optional 'item_selector' to extract only clean cards/items without duplicating menus."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Starting catalog/listing URL")),
		mcp.WithNumber("max_pages", mcp.Description("Max pages or scroll steps to collect (default 3, max 10)")),
		mcp.WithString("item_selector", mcp.Description("Optional CSS selector for individual cards/items (e.g. '.product-card', '.review-item')")),
		mcp.WithBoolean("render_js", mcp.Description("Use Chrome CDP (also enables infinite-scroll fallback if no Next link is found)")),
	), handleCrawlPaginated)

	// 6. Отслеживание изменений на странице или конкретных полях (Diff с авточисткой снапшотов)
	s.AddTool(mcp.NewTool("web_diff",
		mcp.WithDescription("Track changes on a webpage (prices, stock status, law amendments, docs). Saves a local snapshot on first run and returns only added/removed lines on subsequent runs. Pass optional 'selectors' map or 'recipe' name to monitor ONLY specific fields."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Target URL to monitor")),
		mcp.WithObject("selectors", mcp.Description("Optional map of field_name -> CSS selector to monitor only specific fields")),
		mcp.WithString("recipe", mcp.Description("Optional saved recipe name to monitor only its fields")),
		mcp.WithBoolean("render_js", mcp.Description("Use JS/CDP rendering if needed (default false)")),
	), handleDiff)

	// 7. Поиск первоисточника статьи или утверждения
	s.AddTool(mcp.NewTool("web_find_source",
		mcp.WithDescription("Find the original primary source (official docs, press release, GitHub repo, DOI/arXiv paper, or cited origin) for a given article URL and/or claim."),
		mcp.WithString("url", mcp.Description("Article URL to inspect for outbound primary citations (optional)")),
		mcp.WithString("claim", mcp.Description("Specific quote, stat, or claim to trace to its primary source (optional)")),
	), handleFindSource)

	// 8. Ресёрч и фактчекинг (ЗА / ПРОТИВ / OpenAlex)
	s.AddTool(mcp.NewTool("web_research",
		mcp.WithDescription("Fact-check and research a topic by running parallel searches: supporting evidence, criticism/debunking/alternatives, and peer-reviewed academic papers (OpenAlex)."),
		mcp.WithString("topic", mcp.Required(), mcp.Description("Claim, technology, or topic to research")),
		mcp.WithBoolean("academic", mcp.Description("Include peer-reviewed papers from OpenAlex (default true)")),
		mcp.WithBoolean("deep", mcp.Description("Add relevant excerpts from the top sources of each angle (default true)")),
	), handleResearch)

	// 9. Карта сайта
	s.AddTool(mcp.NewTool("web_map",
		mcp.WithDescription("Map internal URLs of a website starting from a base URL, optionally filtering by keyword."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL")),
		mcp.WithString("keyword", mcp.Description("Optional keyword to filter URLs or page titles")),
		mcp.WithNumber("max_pages", mcp.Description("Max pages to discover (default 25, max 80)")),
	), handleMap)

	// 10. Краулинг сайта
	s.AddTool(mcp.NewTool("web_crawl",
		mcp.WithDescription("Crawl internal pages of a site and extract clean Markdown from pages matching an optional keyword."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Starting URL")),
		mcp.WithString("keyword", mcp.Description("Optional keyword to match inside page content")),
		mcp.WithNumber("max_pages", mcp.Description("Max pages to extract (default 5, max 15)")),
	), handleCrawl)

	// 11. Единый умный загрузчик
	s.AddTool(mcp.NewTool("web_download",
		mcp.WithDescription("Smart downloader for direct files of any type (PDF, docs, MP3, ZIP, images up to 150MB) AND webpage media extraction (images with srcset/data-src, audio, docs). Pass 'urls' (up to 15 files and/or pages) to download many sources in one call into a single folder. Blocks dangerous Windows executables (.exe/.bat/.ps1). Supports WebP->PNG/JPG conversion, keyword/CSS filtering, and list_only preview mode."),
		mcp.WithString("url", mcp.Description("Direct file URL or webpage URL to extract media/files from (use either url or urls)")),
		mcp.WithArray("urls", mcp.Description("Batch of up to 15 direct file URLs and/or webpage URLs, downloaded 2 at a time into one folder"), mcp.WithStringItems()),
		mcp.WithString("filename", mcp.Description("Optional custom filename (single direct file) or subfolder name (webpage extraction / batch)")),
		mcp.WithString("media_type", mcp.Description("When URL is a webpage: 'images', 'audio', 'docs', or 'all' (default 'all')")),
		mcp.WithString("filter", mcp.Description("Optional keyword to match URL, filename, link text, or image alt")),
		mcp.WithString("selector", mcp.Description("Optional CSS selector to scope webpage extraction (e.g. '.product-gallery', 'article')")),
		mcp.WithNumber("max_files", mcp.Description("Max files to download from a webpage (default 10, max 40)")),
		mcp.WithString("convert_to", mcp.Description("Optional image conversion: 'original' (default), 'png', or 'jpg' (auto-decodes WebP & requests non-AVIF)")),
		mcp.WithBoolean("list_only", mcp.Description("For webpage URLs: list matching files with labels/URLs without downloading (default false)")),
		mcp.WithBoolean("render_js", mcp.Description("Use local Chrome CDP to render webpage before collecting media (default false)")),
	), handleDownload)

	// 12. Клонирование фронтенда страницы
	s.AddTool(mcp.NewTool("web_clone_page",
		mcp.WithDescription("Clone a webpage's frontend (HTML, CSS, JS, images) into a local folder with rewritten local paths."),
		mcp.WithString("url", mcp.Required(), mcp.Description("Webpage URL to clone")),
		mcp.WithString("folder", mcp.Description("Optional subfolder name inside DOWNLOAD_DIR")),
	), handleClonePage)

	if err := server.ServeStdio(s); err != nil {
		fmt.Fprintf(os.Stderr, "Server error: %v\n", err)
		os.Exit(1)
	}
}

func getDownloadDir() string {
	if d := strings.TrimSpace(appCfg.DownloadDir); d != "" {
		return d
	}
	return "./downloads"
}

func isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	return false
}

// Защита от SSRF и file:// — разрешены только публичные http/https адреса
func validateURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid URL: %v", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q (only http/https allowed)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("URL missing host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || host == "metadata.google.internal" {
		return fmt.Errorf("access to local/internal host %q is blocked", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("access to private/loopback IP %q is blocked", host)
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err == nil {
		for _, ip := range ips {
			if isBlockedIP(ip) {
				return fmt.Errorf("host %q resolves to blocked private/loopback IP %s", host, ip.String())
			}
		}
	}
	return nil
}

func ssrfRedirectPolicy() req.RedirectPolicy {
	return func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("too many redirects")
		}
		return validateURL(r.URL.String())
	}
}

// Ленивый клиент для скачивания больших файлов (без 12s таймаута — управляется только контекстом)
func getDownloadClient() *req.Client {
	downloadClientOnce.Do(func() {
		downloadClientInst = req.C().ImpersonateChrome().SetTimeout(0).SetRedirectPolicy(ssrfRedirectPolicy())
	})
	return downloadClientInst
}

func doGet(ctx context.Context, rawURL string) (*http.Response, error) {
	if err := validateURL(rawURL); err != nil {
		return nil, err
	}
	resp, err := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept-Language", appCfg.AcceptLanguage).
		DisableAutoReadResponse().
		Get(rawURL)
	if err != nil {
		return nil, err
	}
	return resp.Response, nil
}

func doGetWithAccept(ctx context.Context, rawURL, acceptHeader string) (*http.Response, error) {
	if err := validateURL(rawURL); err != nil {
		return nil, err
	}
	r := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept-Language", appCfg.AcceptLanguage).
		DisableAutoReadResponse()
	if acceptHeader != "" {
		r.SetHeader("Accept", acceptHeader)
	}
	resp, err := r.Get(rawURL)
	if err != nil {
		return nil, err
	}
	return resp.Response, nil
}

func doDownloadGet(ctx context.Context, rawURL, acceptHeader string) (*http.Response, error) {
	if err := validateURL(rawURL); err != nil {
		return nil, err
	}
	r := getDownloadClient().R().
		SetContext(ctx).
		SetHeader("Accept-Language", appCfg.AcceptLanguage).
		DisableAutoReadResponse()
	if acceptHeader != "" {
		r.SetHeader("Accept", acceptHeader)
	}
	resp, err := r.Get(rawURL)
	if err != nil {
		return nil, err
	}
	return resp.Response, nil
}

func guardPanic() {
	if r := recover(); r != nil {
		fmt.Fprintf(os.Stderr, "recovered panic in goroutine: %v\n%s\n", r, debug.Stack())
	}
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func cleanDDGURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if uddg := u.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	return raw
}

func isWAFBlock(statusCode int, body string) bool {
	if statusCode == http.StatusForbidden || statusCode == http.StatusTooManyRequests || statusCode == http.StatusServiceUnavailable {
		return true
	}
	lower := strings.ToLower(body)
	if len(lower) < 20000 {
		wafMarkers := []string{
			"just a moment...",
			"cf-browser-verification",
			"challenge-platform",
			"ddos-guard",
			"qrator",
			"verify you are human",
			"enable javascript and cookies",
			"smartcaptcha",
			"пожалуйста, подождите",
			"проверка браузера",
		}
		for _, m := range wafMarkers {
			if strings.Contains(lower, m) {
				return true
			}
		}
	}
	if len(lower) < 8000 {
		for _, m := range []string{"access denied", "g-recaptcha", "hcaptcha"} {
			if strings.Contains(lower, m) {
				return true
			}
		}
	}
	return false
}

// --- ANTI-GARBAGE GUARD (ОЦЕНКА КАЧЕСТВА ОТВЕТА) ---
func detectGarbageWarning(text string) string {
	trimmed := strings.TrimSpace(text)
	rLen := utf8.RuneCountInString(trimmed)
	if rLen < 220 {
		return fmt.Sprintf("suspiciously short content (%d chars)", rLen)
	}
	lower := strings.ToLower(trimmed)
	if rLen < 2500 {
		softBlocks := []struct {
			marker string
			reason string
		}{
			{"page not found", "looks like a 404 page"},
			{"404 not found", "looks like a 404 page"},
			{"страница не найдена", "looks like a 404 page"},
			{"sign in to continue", "login wall detected"},
			{"log in to continue", "login wall detected"},
			{"войдите, чтобы продолжить", "login wall detected"},
			{"subscribe to read", "paywall detected"},
			{"enable javascript", "JS-required placeholder"},
			{"включите javascript", "JS-required placeholder"},
			{"accept all cookies", "cookie wall only"},
		}
		for _, sb := range softBlocks {
			if strings.Contains(lower, sb.marker) {
				return sb.reason
			}
		}
	}
	return ""
}

func formatQualityMeta(source string, rawBytes int, outText string, warning string) string {
	outChars := utf8.RuneCountInString(outText)
	noisePart := ""
	if rawBytes > 0 && len(outText) < rawBytes {
		cutPct := int(float64(rawBytes-len(outText)) / float64(rawBytes) * 100)
		noisePart = fmt.Sprintf(" | noise_cut: %d%%", cutPct)
	}
	warnPart := ""
	if warning != "" {
		warnPart = fmt.Sprintf(" | WARNING: %s", warning)
	}
	return fmt.Sprintf("\n\n---\n`[meta: source=%s | chars=%d%s%s]`", source, outChars, noisePart, warnPart)
}

// Автопоиск прямого ws:// адреса из DevToolsActivePort (для chrome://inspect/#remote-debugging)
func resolveCDPURL() string {
	if appCfg.DisableCDP {
		return ""
	}
	envURL := strings.TrimSpace(appCfg.CDPURL)
	if strings.HasPrefix(envURL, "ws://") || strings.HasPrefix(envURL, "wss://") {
		return envURL
	}

	var candidates []string
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		candidates = append(candidates, filepath.Join(localAppData, "Google", "Chrome", "User Data", "DevToolsActivePort"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, "Library", "Application Support", "Google", "Chrome", "DevToolsActivePort"),
			filepath.Join(home, ".config", "google-chrome", "DevToolsActivePort"),
		)
	}

	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) >= 2 {
			port := strings.TrimSpace(lines[0])
			wsPath := strings.TrimSpace(lines[1])
			if port != "" && strings.HasPrefix(wsPath, "/") {
				return fmt.Sprintf("ws://127.0.0.1:%s%s", port, wsPath)
			}
		}
	}
	return envURL
}

// Получение сырого HTML с учётом Domain Intelligence (если домен помечен как "cdp", сразу идём в Chrome CDP)
func fetchRawHTML(ctx context.Context, rawURL string, forceJS bool) (htmlStr string, source string, err error) {
	prof, hasProf := getDomainProfile(rawURL)
	useCDPDirectly := forceJS || (hasProf && prof.Strategy == "cdp")

	if !useCDPDirectly {
		resp, gErr := doGet(ctx, rawURL)
		if gErr == nil {
			bodyBytes, rErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
			resp.Body.Close()
			if rErr == nil {
				s := string(bodyBytes)
				if resp.StatusCode == http.StatusOK && !isWAFBlock(resp.StatusCode, s) {
					recordDomainStrategy(rawURL, "http", 0)
					return s, "http", nil
				}
			}
		}
	}

	cdpURL := resolveCDPURL()
	if cdpURL == "" {
		return "", "", fmt.Errorf("blocked by WAF or JS required, and no local Chrome CDP found (enable chrome://inspect/#remote-debugging or set CDP_URL)")
	}
	initialWait := 3
	if hasProf && prof.CDPWaitSec >= 6 && prof.CDPWaitSec <= 10 {
		initialWait = prof.CDPWaitSec
	}
	s, waitedSec, cErr := fetchHTMLViaLocalChromeCDP(ctx, cdpURL, rawURL, 0, initialWait)
	if cErr != nil {
		// Сброс устаревшей стратегии и попытка понижения до обычного HTTP, если мы его пропустили
		if useCDPDirectly && !forceJS {
			resetDomainStrategy(rawURL)
			if resp, gErr := doGet(ctx, rawURL); gErr == nil {
				bodyBytes, rErr := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
				resp.Body.Close()
				if rErr == nil && resp.StatusCode == http.StatusOK && !isWAFBlock(resp.StatusCode, string(bodyBytes)) {
					recordDomainStrategy(rawURL, "http", 0)
					return string(bodyBytes), "http", nil
				}
			}
		}
		return "", "", cErr
	}
	recordDomainStrategy(rawURL, "cdp", waitedSec)
	return s, "cdp", nil
}

func getSharedCDPAllocator(cdpURL string) context.Context {
	cdpAllocMu.Lock()
	defer cdpAllocMu.Unlock()
	if cdpAllocCtx == nil || cdpAllocURL != cdpURL || cdpAllocCtx.Err() != nil {
		if cdpAllocCancel != nil {
			cdpAllocCancel()
		}
		cdpAllocCtx, cdpAllocCancel = chromedp.NewRemoteAllocator(context.Background(), cdpURL)
		cdpAllocURL = cdpURL
	}
	return cdpAllocCtx
}

// Подключение к открытому Chrome по CDP с защитой URL, семафором (<=2 вкладки), переиспользованием allocator и ожиданием WAF
func fetchHTMLViaLocalChromeCDP(ctx context.Context, cdpURL, rawURL string, scrollSteps, initialWaitSec int) (htmlStr string, waitedSec int, err error) {
	if err := validateURL(rawURL); err != nil {
		return "", 0, err
	}
	if initialWaitSec < 3 {
		initialWaitSec = 3
	}

	select {
	case cdpSem <- struct{}{}:
		defer func() { <-cdpSem }()
	case <-ctx.Done():
		return "", 0, ctx.Err()
	}

	allocCtx := getSharedCDPAllocator(cdpURL)
	tabCtx, tabCancel := chromedp.NewContext(allocCtx)
	defer tabCancel()
	stopTabWatch := context.AfterFunc(ctx, tabCancel)
	defer stopTabWatch()

	timeout := time.Duration(appCfg.CDPTimeoutSec) * time.Second
	if scrollSteps > 0 {
		timeout += time.Duration(scrollSteps*3) * time.Second
	}
	runCtx, timeoutCancel := context.WithTimeout(tabCtx, timeout)
	defer timeoutCancel()

	if err := chromedp.Run(runCtx,
		chromedp.Navigate(rawURL),
		chromedp.WaitReady("body", chromedp.ByQuery),
	); err != nil {
		return "", 0, err
	}

	totalWaited := 0
	for attempt := 0; attempt < 4; attempt++ {
		stepWait := 3
		if attempt == 0 {
			stepWait = initialWaitSec
		}
		if err := chromedp.Run(runCtx,
			chromedp.Sleep(time.Duration(stepWait)*time.Second),
			chromedp.OuterHTML("html", &htmlStr, chromedp.ByQuery),
		); err != nil {
			return "", totalWaited, err
		}
		totalWaited += stepWait
		if !isWAFBlock(http.StatusOK, htmlStr) && len(htmlStr) > 3000 {
			break
		}
		if totalWaited >= 12 {
			break
		}
	}

	if isWAFBlock(http.StatusOK, htmlStr) {
		return "", totalWaited, fmt.Errorf("still blocked by WAF challenge after ~%ds in Chrome CDP", totalWaited)
	}

	for i := 0; i < scrollSteps; i++ {
		if err := chromedp.Run(runCtx,
			chromedp.Evaluate(`window.scrollTo(0, document.body.scrollHeight)`, nil),
			chromedp.Sleep(2*time.Second),
		); err != nil {
			break
		}
	}
	if scrollSteps > 0 {
		_ = chromedp.Run(runCtx, chromedp.OuterHTML("html", &htmlStr, chromedp.ByQuery))
	}

	return htmlStr, totalWaited, nil
}

// --- НАТИВНЫЕ БЫСТРЫЕ ДОРОЖКИ (REDDIT, GITHUB, ARXIV, YOUTUBE, RSS/ATOM) ---
func tryNativeFastTrack(ctx context.Context, rawURL string) (md string, source string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())

	// 1) Reddit тред -> .json эндпоинт (чистый пост + комментарии без тяжёлого JS и обходов)
	if (host == "reddit.com" || strings.HasSuffix(host, ".reddit.com")) && strings.Contains(u.Path, "/comments/") {
		if out, ok := fetchRedditJSON(ctx, u); ok {
			return out, "fast-track:reddit-json", true
		}
	}

	// 2) GitHub (файл blob -> raw.githubusercontent.com; корень репо -> GitHub API + README)
	if host == "github.com" {
		if out, src, ok := fetchGitHubFast(ctx, u); ok {
			return out, src, true
		}
	}

	// 3) ArXiv (/abs/ или /pdf/) -> Export Atom API
	if host == "arxiv.org" || strings.HasSuffix(host, ".arxiv.org") {
		if m := arxivIDRegex.FindStringSubmatch(u.Path); len(m) >= 2 {
			if out, ok := fetchArxivFast(ctx, m[1]); ok {
				return out, "fast-track:arxiv-api", true
			}
		}
	}

	// 4) YouTube метаданные -> oEmbed + og:description
	if host == "youtube.com" || host == "www.youtube.com" || host == "m.youtube.com" || host == "youtu.be" {
		if out, ok := fetchYouTubeFast(ctx, rawURL); ok {
			return out, "fast-track:youtube-oembed", true
		}
	}

	// 5) RSS / Atom ленты по URL
	lp := strings.ToLower(u.Path)
	if strings.HasSuffix(lp, ".rss") || strings.HasSuffix(lp, ".xml") || strings.HasSuffix(lp, "/feed") || strings.HasSuffix(lp, "/feed/") || strings.HasSuffix(lp, "/rss") || strings.HasSuffix(lp, "/rss/") {
		if out, ok := fetchFeedFast(ctx, rawURL); ok {
			return out, "fast-track:rss-atom", true
		}
	}

	return "", "", false
}

func fetchRedditJSON(ctx context.Context, u *url.URL) (string, bool) {
	cleanPath := strings.TrimSuffix(u.Path, "/")
	if !strings.HasSuffix(cleanPath, ".json") {
		cleanPath += ".json"
	}
	apiURL := "https://www.reddit.com" + cleanPath + "?raw_json=1&limit=30"

	resp, err := stealthClient.R().
		SetContext(ctx).
		SetHeader("Accept", "application/json").
		SetHeader("User-Agent", "netpick-go-mcp/10.0 (local research client)").
		DisableAutoReadResponse().
		Get(apiURL)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", false
	}

	var listings []struct {
		Data struct {
			Children []struct {
				Kind string          `json:"kind"`
				Data json.RawMessage `json:"data"`
			} `json:"children"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &listings); err != nil || len(listings) == 0 {
		return "", false
	}

	var sb strings.Builder
	// Пост
	if len(listings[0].Data.Children) > 0 {
		var post struct {
			Title     string  `json:"title"`
			Author    string  `json:"author"`
			Subreddit string  `json:"subreddit_name_prefixed"`
			Score     int     `json:"score"`
			NumComm   int     `json:"num_comments"`
			Selftext  string  `json:"selftext"`
			URL       string  `json:"url"`
			Created   float64 `json:"created_utc"`
		}
		if err := json.Unmarshal(listings[0].Data.Children[0].Data, &post); err == nil && post.Title != "" {
			dateStr := time.Unix(int64(post.Created), 0).UTC().Format("2006-01-02")
			sb.WriteString(fmt.Sprintf("# %s\n", post.Title))
			sb.WriteString(fmt.Sprintf("**%s** | by u/%s | Date: %s | Score: %d | Comments: %d\n\n", post.Subreddit, post.Author, dateStr, post.Score, post.NumComm))
			if strings.TrimSpace(post.Selftext) != "" {
				sb.WriteString(truncateRunes(post.Selftext, 6000) + "\n\n")
			} else if post.URL != "" {
				sb.WriteString("Link: " + post.URL + "\n\n")
			}
		}
	}

	// Комментарии
	if len(listings) > 1 && len(listings[1].Data.Children) > 0 {
		sb.WriteString("## Top Comments\n\n")
		count := 0
		for _, ch := range listings[1].Data.Children {
			if ch.Kind != "t1" || count >= 25 {
				continue
			}
			var comm struct {
				Author string `json:"author"`
				Score  int    `json:"score"`
				Body   string `json:"body"`
			}
			if err := json.Unmarshal(ch.Data, &comm); err == nil && strings.TrimSpace(comm.Body) != "" {
				count++
				sb.WriteString(fmt.Sprintf("### %d. u/%s (score: %d)\n%s\n\n", count, comm.Author, comm.Score, truncateRunes(strings.TrimSpace(comm.Body), 1200)))
			}
		}
	}

	out := strings.TrimSpace(sb.String())
	return out, len(out) > 80
}

func fetchGitHubFast(ctx context.Context, u *url.URL) (string, string, bool) {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return "", "", false
	}
	owner, repo := parts[0], parts[1]

	// 1) Конкретный файл: github.com/owner/repo/blob/branch/path/to/file
	if len(parts) >= 5 && parts[2] == "blob" {
		rawURL := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/%s", owner, repo, parts[3], strings.Join(parts[4:], "/"))
		resp, err := doGet(ctx, rawURL)
		if err != nil {
			return "", "", false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", "", false
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
		if err != nil {
			return "", "", false
		}
		ext := strings.TrimPrefix(strings.ToLower(path.Ext(rawURL)), ".")
		return fmt.Sprintf("# %s/%s — %s\n\n```%s\n%s\n```", owner, repo, strings.Join(parts[4:], "/"), ext, truncateRunes(string(b), 16000)), "fast-track:github-raw", true
	}

	// 2) Корень репозитория: github.com/owner/repo
	if len(parts) == 2 {
		var sb strings.Builder
		metaResp, err := doGetWithAccept(ctx, fmt.Sprintf("https://api.github.com/repos/%s/%s", owner, repo), "application/vnd.github+json")
		if err == nil {
			if metaResp.StatusCode == http.StatusOK {
				var meta struct {
					FullName    string   `json:"full_name"`
					Description string   `json:"description"`
					Stars       int      `json:"stargazers_count"`
					Forks       int      `json:"forks_count"`
					Language    string   `json:"language"`
					Topics      []string `json:"topics"`
					UpdatedAt   string   `json:"updated_at"`
					License     struct {
						Name string `json:"name"`
					} `json:"license"`
				}
				if json.NewDecoder(io.LimitReader(metaResp.Body, maxBodyBytes)).Decode(&meta) == nil && meta.FullName != "" {
					sb.WriteString(fmt.Sprintf("# %s\n", meta.FullName))
					if meta.Description != "" {
						sb.WriteString(meta.Description + "\n\n")
					}
					sb.WriteString(fmt.Sprintf("- **Stars:** %d | **Forks:** %d | **Language:** %s | **License:** %s | **Updated:** %s\n",
						meta.Stars, meta.Forks, meta.Language, meta.License.Name, meta.UpdatedAt))
					if len(meta.Topics) > 0 {
						sb.WriteString("- **Topics:** " + strings.Join(meta.Topics, ", ") + "\n")
					}
					sb.WriteString("\n")
				}
			}
			metaResp.Body.Close()
		}

		readmeResp, err := doGetWithAccept(ctx, fmt.Sprintf("https://api.github.com/repos/%s/%s/readme", owner, repo), "application/vnd.github.raw")
		if err == nil {
			if readmeResp.StatusCode == http.StatusOK {
				b, _ := io.ReadAll(io.LimitReader(readmeResp.Body, maxBodyBytes))
				if len(b) > 0 {
					sb.WriteString("## README\n\n" + truncateRunes(string(b), 14000))
				}
			}
			readmeResp.Body.Close()
		}

		out := strings.TrimSpace(sb.String())
		if len(out) > 80 {
			return out, "fast-track:github-api", true
		}
	}
	return "", "", false
}

func fetchArxivFast(ctx context.Context, arxivID string) (string, bool) {
	apiURL := "https://export.arxiv.org/api/query?id_list=" + url.QueryEscape(arxivID)
	resp, err := doGet(ctx, apiURL)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", false
	}

	var feed struct {
		Entries []struct {
			Title     string `xml:"title"`
			Summary   string `xml:"summary"`
			Published string `xml:"published"`
			Updated   string `xml:"updated"`
			Authors   []struct {
				Name string `xml:"name"`
			} `xml:"author"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(body, &feed); err != nil || len(feed.Entries) == 0 {
		return "", false
	}
	e := feed.Entries[0]
	title := strings.Join(strings.Fields(e.Title), " ")
	if title == "" {
		return "", false
	}
	var authors []string
	for _, a := range e.Authors {
		authors = append(authors, strings.TrimSpace(a.Name))
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# %s\n", title))
	sb.WriteString(fmt.Sprintf("**ArXiv ID:** %s | **Published:** %s | **PDF:** https://arxiv.org/pdf/%s.pdf\n", arxivID, e.Published, arxivID))
	sb.WriteString(fmt.Sprintf("**Authors:** %s\n\n", strings.Join(authors, ", ")))
	sb.WriteString("## Abstract\n\n" + strings.Join(strings.Fields(e.Summary), " "))
	return sb.String(), true
}

func fetchYouTubeFast(ctx context.Context, rawURL string) (string, bool) {
	oembedURL := "https://www.youtube.com/oembed?url=" + url.QueryEscape(rawURL) + "&format=json"
	resp, err := doGet(ctx, oembedURL)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var oe struct {
		Title      string `json:"title"`
		AuthorName string `json:"author_name"`
		AuthorURL  string `json:"author_url"`
		Thumbnail  string `json:"thumbnail_url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&oe); err != nil || oe.Title == "" {
		return "", false
	}

	desc := ""
	if pResp, pErr := doGet(ctx, rawURL); pErr == nil {
		if pResp.StatusCode == http.StatusOK {
			if doc, dErr := goquery.NewDocumentFromReader(io.LimitReader(pResp.Body, maxBodyBytes)); dErr == nil {
				if d, ok := doc.Find(`meta[name="description"]`).First().Attr("content"); ok {
					desc = strings.TrimSpace(d)
				}
			}
		}
		pResp.Body.Close()
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# %s\n", oe.Title))
	sb.WriteString(fmt.Sprintf("**Channel:** %s (%s)\n", oe.AuthorName, oe.AuthorURL))
	sb.WriteString(fmt.Sprintf("**URL:** %s\n**Thumbnail:** %s\n", rawURL, oe.Thumbnail))
	if desc != "" {
		sb.WriteString("\n## Description\n\n" + desc)
	}
	return sb.String(), true
}

func fetchFeedFast(ctx context.Context, rawURL string) (string, bool) {
	resp, err := doGet(ctx, rawURL)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return "", false
	}

	// Попытка RSS 2.0
	var rss struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Title   string `xml:"title"`
				Link    string `xml:"link"`
				PubDate string `xml:"pubDate"`
				Desc    string `xml:"description"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &rss); err == nil && len(rss.Channel.Items) > 0 {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("# RSS Feed: %s\n\n", strings.TrimSpace(rss.Channel.Title)))
		for i, it := range rss.Channel.Items {
			if i >= 25 {
				break
			}
			sb.WriteString(fmt.Sprintf("%d. **%s** (%s)\n   URL: %s\n   %s\n\n", i+1, strings.TrimSpace(it.Title), strings.TrimSpace(it.PubDate), strings.TrimSpace(it.Link), truncateRunes(strings.Join(strings.Fields(it.Desc), " "), 300)))
		}
		return sb.String(), true
	}

	// Попытка Atom
	var atom struct {
		Title   string `xml:"title"`
		Entries []struct {
			Title   string `xml:"title"`
			Updated string `xml:"updated"`
			Summary string `xml:"summary"`
			Link    struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(body, &atom); err == nil && len(atom.Entries) > 0 {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("# Atom Feed: %s\n\n", strings.TrimSpace(atom.Title)))
		for i, e := range atom.Entries {
			if i >= 25 {
				break
			}
			sb.WriteString(fmt.Sprintf("%d. **%s** (%s)\n   URL: %s\n   %s\n\n", i+1, strings.TrimSpace(e.Title), strings.TrimSpace(e.Updated), strings.TrimSpace(e.Link.Href), truncateRunes(strings.Join(strings.Fields(e.Summary), " "), 300)))
		}
		return sb.String(), true
	}

	return "", false
}

// --- РЕЖИМ «ОГЛАВЛЕНИЕ» (OUTLINE_ONLY: ~80 ТОКЕНОВ) ---
func buildMarkdownOutline(md string) string {
	lines := strings.Split(md, "\n")
	type sec struct {
		heading string
		chars   int
	}
	var sections []sec
	currHeading := "(Intro / Top)"
	currChars := 0

	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "## ") || strings.HasPrefix(t, "### ") || strings.HasPrefix(t, "#### ") {
			if currChars > 0 || len(sections) > 0 {
				sections = append(sections, sec{heading: currHeading, chars: currChars})
			}
			currHeading = t
			currChars = 0
		} else {
			currChars += utf8.RuneCountInString(t)
		}
	}
	sections = append(sections, sec{heading: currHeading, chars: currChars})

	var sb strings.Builder
	sb.WriteString("# Document Outline (use `focus` with a section keyword to read details)\n\n")
	for _, s := range sections {
		if s.heading == "(Intro / Top)" && s.chars == 0 {
			continue
		}
		sb.WriteString(fmt.Sprintf("- %s *(~%d chars)*\n", s.heading, s.chars))
	}
	return sb.String()
}

// Извлечение map[string]string из аргумента selectors
func parseSelectorsArg(req mcp.CallToolRequest) map[string]string {
	args := req.GetArguments()
	raw, ok := args["selectors"]
	if !ok || raw == nil {
		return nil
	}
	out := make(map[string]string)
	switch v := raw.(type) {
	case map[string]any:
		for k, val := range v {
			if s, ok := val.(string); ok && strings.TrimSpace(s) != "" {
				out[strings.TrimSpace(k)] = strings.TrimSpace(s)
			}
		}
	case string:
		var parsed map[string]string
		if err := json.Unmarshal([]byte(v), &parsed); err == nil {
			for k, val := range parsed {
				if strings.TrimSpace(val) != "" {
					out[strings.TrimSpace(k)] = strings.TrimSpace(val)
				}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// --- FOCUS-ФИЛЬТР ДЛЯ ЭКОНОМИИ 80-90% ТОКЕНОВ ---
func filterMarkdownByFocus(md, focusStr string) string {
	rawParts := strings.FieldsFunc(focusStr, func(r rune) bool {
		return r == ',' || r == ';'
	})
	var keywords []string
	for _, p := range rawParts {
		kw := strings.ToLower(strings.TrimSpace(p))
		if kw != "" {
			keywords = append(keywords, kw)
		}
	}
	if len(keywords) == 0 {
		return md
	}

	blocks := strings.Split(md, "\n\n")
	var kept []string
	lastHeading := ""
	emittedHeading := ""
	keepNext := false

	for i, b := range blocks {
		trimmed := strings.TrimSpace(b)
		if trimmed == "" {
			continue
		}
		isHeading := strings.HasPrefix(trimmed, "#")
		if isHeading {
			lastHeading = trimmed
			keepNext = false
			if i == 0 {
				kept = append(kept, trimmed)
				emittedHeading = trimmed
			}
			continue
		}

		lower := strings.ToLower(trimmed)
		matched := false
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				matched = true
				break
			}
		}

		if matched {
			if lastHeading != "" && lastHeading != emittedHeading {
				kept = append(kept, lastHeading)
				emittedHeading = lastHeading
			}
			kept = append(kept, trimmed)
			keepNext = true
		} else if keepNext {
			kept = append(kept, trimmed)
			keepNext = false
		}
	}

	if len(kept) <= 1 {
		return fmt.Sprintf("*(No exact matches for focus %q; showing truncated beginning)*\n\n%s", focusStr, truncateRunes(md, 2500))
	}

	filtered := strings.Join(kept, "\n\n")
	origLen := utf8.RuneCountInString(md)
	newLen := utf8.RuneCountInString(filtered)
	savedPct := 0
	if origLen > 0 && newLen < origLen {
		savedPct = int(float64(origLen-newLen) / float64(origLen) * 100)
	}
	return fmt.Sprintf("%s\n\n*(Focus filter %q: kept %d/%d blocks, ~%d%% tokens saved)*", filtered, focusStr, len(kept), len(blocks), savedPct)
}

type ddgResult struct {
	Title   string
	URL     string
	Snippet string
	Year    string
	Date    string
	Excerpt string
}

// --- 1. WEB SEARCH (BATCH + DEEP + CACHE) ---
