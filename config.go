package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	_ "image/gif"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/imroc/req/v3"
	_ "golang.org/x/image/webp"
)

type appConfig struct {
	GCPercent         int      `json:"gc_percent" group:"Память" label:"GC percent" hint:"Меньше значение — меньше ОЗУ в простое, но чаще работает сборщик мусора" min:"10" max:"400"`
	MemoryLimitMB     int      `json:"memory_limit_mb" group:"Память" label:"Мягкий лимит ОЗУ, МБ" hint:"Целевой потолок памяти Go. Слишком низкое значение замедляет работу из-за частого GC" min:"16" max:"4096"`
	HTTPTimeoutSec    int      `json:"http_timeout_sec" group:"Таймауты" label:"HTTP-запрос, сек" hint:"Таймаут обычных запросов (поиск, страницы, API)" min:"3" max:"120"`
	JinaTimeoutSec    int      `json:"jina_timeout_sec" group:"Таймауты" label:"Jina Reader, сек" hint:"Таймаут запроса к r.jina.ai" min:"5" max:"120"`
	CDPTimeoutSec     int      `json:"cdp_timeout_sec" group:"Таймауты" label:"Chrome CDP, сек" hint:"Таймаут рендера страницы в твоём Chrome" min:"5" max:"120"`
	HandlerTimeoutSec int      `json:"handler_timeout_sec" group:"Таймауты" label:"Общий дедлайн инструмента, сек" hint:"Для search, extract, fields, tables, diff, research, find_source. Многие MCP-клиенты рвут вызов после ~60 сек" min:"10" max:"300"`
	CrawlTimeoutSec   int      `json:"crawl_timeout_sec" group:"Таймауты" label:"Дедлайн обхода сайтов, сек" hint:"Для web_map, web_crawl, web_crawl_paginated" min:"20" max:"600"`
	BatchTimeoutSec   int      `json:"batch_timeout_sec" group:"Таймауты" label:"Дедлайн пакетной загрузки, сек" hint:"Для web_download (несколько urls) и web_clone_page" min:"20" max:"900"`
	AcceptLanguage    string   `json:"accept_language" group:"Таймауты" label:"Заголовок Accept-Language" hint:"Влияет на язык выдачи и сайтов. Пример: en-US,en;q=0.9" nonempty:"1"`
	MaxBodyKB         int      `json:"max_body_kb" group:"Лимиты" label:"Макс. размер HTML/текста, КБ" hint:"Всё, что больше, обрезается при чтении страницы" min:"64" max:"8192"`
	MaxDownloadMB     int      `json:"max_download_mb" group:"Лимиты" label:"Макс. размер скачиваемого файла, МБ" hint:"Файлы больше лимита отклоняются" min:"1" max:"2048"`
	MaxImageConvertMB int      `json:"max_image_convert_mb" group:"Лимиты" label:"Макс. размер картинки для конвертации, МБ" hint:"Картинка целиком читается в ОЗУ" min:"1" max:"200"`
	MaxImageMPix      int      `json:"max_image_mpix" group:"Лимиты" label:"Макс. разрешение для конвертации, Мпикс" hint:"Выше — файл сохраняется без конвертации (защита ОЗУ)" min:"1" max:"100"`
	MaxOutputChars    int      `json:"max_output_chars" group:"Лимиты" label:"Бюджет ответа, символов" hint:"Лимит текста в ответе web_extract и web_search (≈4 символа на токен)" min:"2000" max:"200000"`
	ExcerptChars      int      `json:"excerpt_chars" group:"Лимиты" label:"Размер выдержки на результат, символов" hint:"Сколько текста из каждой страницы попадает в web_search" min:"300" max:"8000"`
	DeepTopN          int      `json:"deep_top_n" group:"Параллелизм" label:"Страниц для deep-извлечения" hint:"Сколько верхних результатов поиска читать целиком" min:"1" max:"8"`
	DeepWorkers       int      `json:"deep_workers" group:"Параллелизм" label:"Потоков deep-извлечения" hint:"Больше потоков — быстрее, но выше пик ОЗУ" min:"1" max:"6"`
	BatchWorkers      int      `json:"batch_workers" group:"Параллелизм" label:"Потоков пакетных операций" hint:"web_extract с urls и web_download с urls" min:"1" max:"6"`
	CDPTabs           int      `json:"cdp_tabs" group:"Параллелизм" label:"Одновременных вкладок Chrome" hint:"Лимит вкладок, которые сервер открывает в твоём Chrome" min:"1" max:"4"`
	MaxBatchURLs      int      `json:"max_batch_urls" group:"Параллелизм" label:"Макс. URL в одном пакетном вызове" hint:"Для urls в web_extract и web_download" min:"2" max:"50"`
	CacheTTLMin       int      `json:"cache_ttl_min" group:"Кэш и диск" label:"Время жизни кэша, мин" hint:"Кэш результатов в ОЗУ" min:"1" max:"1440"`
	CacheEntries      int      `json:"cache_entries" group:"Кэш и диск" label:"Записей в кэше" hint:"Каждая запись занимает память, пока жива" min:"5" max:"500"`
	DiskTTLDays       int      `json:"disk_ttl_days" group:"Кэш и диск" label:"Срок хранения на диске, дней" hint:"Для доменов, рецептов и снапшотов web_diff" min:"1" max:"365"`
	MaxDomainEntries  int      `json:"max_domain_entries" group:"Кэш и диск" label:"Макс. записей Domain Intelligence" hint:"Файл .domains.json" min:"20" max:"2000"`
	MaxRecipeEntries  int      `json:"max_recipe_entries" group:"Кэш и диск" label:"Макс. сохранённых рецептов" hint:"Файл .recipes.json" min:"10" max:"500"`
	MaxSnapshotFiles  int      `json:"max_snapshot_files" group:"Кэш и диск" label:"Макс. снапшотов web_diff" hint:"Старые удаляются автоматически" min:"5" max:"500"`
	DownloadDir       string   `json:"download_dir" group:"Кэш и диск" label:"Папка загрузок" hint:"Пусто — ./downloads. Переменная окружения DOWNLOAD_DIR имеет приоритет"`
	SearchProviders   []string `json:"search_providers" group:"Поиск" label:"Провайдеры поиска по порядку" hint:"Через запятую: ddg, searxng, brave. Следующий используется, если предыдущий не ответил" choices:"ddg,searxng,brave"`
	SearchRegion      string   `json:"search_region" group:"Поиск" label:"Регион поиска" hint:"Код вида ru-ru, us-en, wt-wt. Пусто — по умолчанию у провайдера" validate:"region"`
	SearxngURL        string   `json:"searxng_url" group:"Поиск" label:"Адрес SearXNG" hint:"Например http://localhost:8888 (в инстансе должен быть включён формат json). Переменная SEARXNG_URL приоритетнее" validate:"url"`
	BraveAPIKey       string   `json:"brave_api_key" group:"Поиск" label:"Ключ Brave Search API" hint:"Хранится в файле настроек открытым текстом. Надёжнее задать переменную BRAVE_API_KEY" secret:"1"`
	SearchMaxResults  int      `json:"search_max_results" group:"Поиск" label:"Макс. результатов в ответе" hint:"После объединения и дедупликации" min:"3" max:"20"`
	MaxPerDomain      int      `json:"max_per_domain" group:"Поиск" label:"Макс. результатов с одного домена" hint:"Защита от выдачи из одного сайта" min:"1" max:"10"`
	DisableCDP        bool     `json:"disable_cdp" group:"Приватность" label:"Отключить Chrome CDP" hint:"Сервер не будет открывать страницы в твоём Chrome (последний уровень каскада)"`
	CDPURL            string   `json:"cdp_url" group:"Приватность" label:"Адрес CDP (ws://...)" hint:"Пусто — искать твой Chrome автоматически. Можно указать отдельный Chrome с другим профилем. Переменная CDP_URL приоритетнее" validate:"ws"`
	DisableJina       bool     `json:"disable_jina" group:"Приватность" label:"Отключить Jina Reader" hint:"Не отправлять URL стороннему сервису r.jina.ai"`
	JinaAPIKey        string   `json:"jina_api_key" group:"Приватность" label:"Ключ Jina API" hint:"Необязателен. Переменная JINA_API_KEY приоритетнее" secret:"1"`
}

func defaultConfig() appConfig {
	return appConfig{
		GCPercent:         50,
		MemoryLimitMB:     48,
		HTTPTimeoutSec:    12,
		JinaTimeoutSec:    25,
		CDPTimeoutSec:     35,
		HandlerTimeoutSec: 55,
		CrawlTimeoutSec:   90,
		BatchTimeoutSec:   120,
		AcceptLanguage:    "ru-RU,ru;q=0.9,en-US;q=0.8,en;q=0.7",
		MaxBodyKB:         1024,
		MaxDownloadMB:     150,
		MaxImageConvertMB: 25,
		MaxImageMPix:      8,
		MaxOutputChars:    24000,
		ExcerptChars:      1800,
		DeepTopN:          3,
		DeepWorkers:       2,
		BatchWorkers:      2,
		CDPTabs:           2,
		MaxBatchURLs:      15,
		CacheTTLMin:       15,
		CacheEntries:      40,
		DiskTTLDays:       30,
		MaxDomainEntries:  150,
		MaxRecipeEntries:  50,
		MaxSnapshotFiles:  30,
		SearchProviders:   []string{"ddg"},
		SearchMaxResults:  8,
		MaxPerDomain:      2,
	}
}

type fieldInfo struct {
	Index    int
	Key      string
	Group    string
	Label    string
	Hint     string
	Kind     reflect.Kind
	IsList   bool
	Min, Max int
	Secret   bool
	NonEmpty bool
	Validate string
	Choices  []string
}

func configFields() []fieldInfo {
	t := reflect.TypeOf(appConfig{})
	out := make([]fieldInfo, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		key := strings.Split(f.Tag.Get("json"), ",")[0]
		if key == "" || key == "-" {
			continue
		}
		fi := fieldInfo{
			Index:    i,
			Key:      key,
			Group:    f.Tag.Get("group"),
			Label:    f.Tag.Get("label"),
			Hint:     f.Tag.Get("hint"),
			Kind:     f.Type.Kind(),
			IsList:   f.Type.Kind() == reflect.Slice,
			Secret:   f.Tag.Get("secret") == "1",
			NonEmpty: f.Tag.Get("nonempty") == "1",
			Validate: f.Tag.Get("validate"),
		}
		if v := f.Tag.Get("min"); v != "" {
			fi.Min, _ = strconv.Atoi(v)
		}
		if v := f.Tag.Get("max"); v != "" {
			fi.Max, _ = strconv.Atoi(v)
		}
		if v := f.Tag.Get("choices"); v != "" {
			fi.Choices = strings.Split(v, ",")
		}
		out = append(out, fi)
	}
	return out
}

func normalizeList(in, choices, fallback []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		ok := len(choices) == 0
		for _, ch := range choices {
			if ch == p {
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	if len(out) == 0 {
		return append([]string(nil), fallback...)
	}
	return out
}

func validateStringField(fi fieldInfo, s string) error {
	switch fi.Validate {
	case "url":
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("нужен адрес вида http://host:port")
		}
	case "ws":
		if !strings.HasPrefix(s, "ws://") && !strings.HasPrefix(s, "wss://") {
			return fmt.Errorf("нужен адрес вида ws://127.0.0.1:9222/devtools/browser/...")
		}
	case "region":
		if !regionRegex.MatchString(strings.ToLower(s)) {
			return fmt.Errorf("нужен код вида ru-ru, us-en или wt-wt")
		}
	}
	return nil
}

func clampConfig(c *appConfig) {
	def := defaultConfig()
	v := reflect.ValueOf(c).Elem()
	dv := reflect.ValueOf(def)
	for _, fi := range configFields() {
		f := v.Field(fi.Index)
		switch {
		case fi.IsList:
			f.Set(reflect.ValueOf(normalizeList(f.Interface().([]string), fi.Choices, dv.Field(fi.Index).Interface().([]string))))
		case fi.Kind == reflect.Int:
			n := int(f.Int())
			if n < fi.Min {
				n = fi.Min
			}
			if n > fi.Max {
				n = fi.Max
			}
			f.SetInt(int64(n))
		case fi.Kind == reflect.String:
			s := strings.TrimSpace(f.String())
			if fi.Validate == "region" {
				s = strings.ToLower(s)
			}
			if s == "" && fi.NonEmpty {
				s = dv.Field(fi.Index).String()
			}
			if s != "" && validateStringField(fi, s) != nil {
				s = dv.Field(fi.Index).String()
			}
			f.SetString(s)
		}
	}
}

func applyEnvOverrides(c *appConfig) {
	if v := strings.TrimSpace(os.Getenv("DOWNLOAD_DIR")); v != "" {
		c.DownloadDir = v
	}
	if v := strings.TrimSpace(os.Getenv("CDP_URL")); v != "" {
		c.CDPURL = v
	}
	if v := strings.TrimSpace(os.Getenv("JINA_API_KEY")); v != "" {
		c.JinaAPIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("SEARXNG_URL")); v != "" {
		c.SearxngURL = v
	}
	if v := strings.TrimSpace(os.Getenv("BRAVE_API_KEY")); v != "" {
		c.BraveAPIKey = v
	}
}

func envOverrideNotes() []string {
	pairs := [][2]string{
		{"DOWNLOAD_DIR", "download_dir"},
		{"CDP_URL", "cdp_url"},
		{"JINA_API_KEY", "jina_api_key"},
		{"SEARXNG_URL", "searxng_url"},
		{"BRAVE_API_KEY", "brave_api_key"},
	}
	var notes []string
	for _, p := range pairs {
		if strings.TrimSpace(os.Getenv(p[0])) != "" {
			notes = append(notes, fmt.Sprintf("Переменная окружения %s переопределяет параметр %s", p[0], p[1]))
		}
	}
	return notes
}

func configFilePath() string {
	if p := strings.TrimSpace(os.Getenv("LIGHT_TAVILY_CONFIG")); p != "" {
		return p
	}
	if dir, err := os.UserConfigDir(); err == nil && dir != "" {
		return filepath.Join(dir, "netpick-go", "config.json")
	}
	return "netpick-go.config.json"
}

func loadFileConfig() (appConfig, error) {
	c := defaultConfig()
	data, err := os.ReadFile(configFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return defaultConfig(), fmt.Errorf("не удалось разобрать файл настроек: %v", err)
	}
	clampConfig(&c)
	return c, nil
}

func loadConfig() (appConfig, error) {
	c, err := loadFileConfig()
	applyEnvOverrides(&c)
	clampConfig(&c)
	return c, err
}

func saveFileConfig(c appConfig) error {
	def := defaultConfig()
	cv := reflect.ValueOf(c)
	dv := reflect.ValueOf(def)
	m := make(map[string]interface{})
	for _, fi := range configFields() {
		cur := cv.Field(fi.Index).Interface()
		if !reflect.DeepEqual(cur, dv.Field(fi.Index).Interface()) {
			m[fi.Key] = cur
		}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(configFilePath(), append(data, '\n'))
}

func applyConfig(c appConfig) {
	appCfg = c
	maxBodyBytes = int64(c.MaxBodyKB) * 1024
	maxDownloadBytes = int64(c.MaxDownloadMB) * 1024 * 1024
	maxImageConvertBytes = int64(c.MaxImageConvertMB) * 1024 * 1024
	maxImagePixels = int64(c.MaxImageMPix) * 1_000_000
	cacheTTL = time.Duration(c.CacheTTLMin) * time.Minute
	maxCacheEntries = c.CacheEntries
	maxDomainEntries = c.MaxDomainEntries
	maxRecipeEntries = c.MaxRecipeEntries
	maxSnapshotFiles = c.MaxSnapshotFiles
	diskEntryTTLSec = int64(c.DiskTTLDays) * 24 * 3600
	maxBatchURLs = c.MaxBatchURLs
	memCache = newLightCache(maxCacheEntries, cacheTTL)
	stealthClient = req.C().ImpersonateChrome().SetTimeout(time.Duration(c.HTTPTimeoutSec) * time.Second).SetRedirectPolicy(ssrfRedirectPolicy())
	renderClient.Timeout = time.Duration(c.JinaTimeoutSec) * time.Second
	cdpSem = make(chan struct{}, c.CDPTabs)
}

func handlerTimeout() time.Duration { return time.Duration(appCfg.HandlerTimeoutSec) * time.Second }
func crawlTimeout() time.Duration   { return time.Duration(appCfg.CrawlTimeoutSec) * time.Second }
func batchTimeout() time.Duration   { return time.Duration(appCfg.BatchTimeoutSec) * time.Second }

func maskSecret(s string) string {
	if s == "" {
		return "(не задан)"
	}
	r := []rune(s)
	if len(r) <= 8 {
		return "********"
	}
	return string(r[:2]) + "********" + string(r[len(r)-2:])
}

func fieldString(c *appConfig, fi fieldInfo, mask bool) string {
	f := reflect.ValueOf(c).Elem().Field(fi.Index)
	switch {
	case fi.IsList:
		return strings.Join(f.Interface().([]string), ",")
	case fi.Kind == reflect.Int:
		return strconv.FormatInt(f.Int(), 10)
	case fi.Kind == reflect.Bool:
		if f.Bool() {
			return "да"
		}
		return "нет"
	default:
		s := f.String()
		if fi.Secret && mask {
			return maskSecret(s)
		}
		if s == "" {
			return "(пусто)"
		}
		return s
	}
}

func fieldDiffers(c, def *appConfig, fi fieldInfo) bool {
	return !reflect.DeepEqual(reflect.ValueOf(c).Elem().Field(fi.Index).Interface(), reflect.ValueOf(def).Elem().Field(fi.Index).Interface())
}

func parseBoolInput(s string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "да", "д", "yes", "y", "true", "1", "on", "вкл":
		return true, true
	case "нет", "н", "no", "n", "false", "0", "off", "выкл":
		return false, true
	}
	return false, false
}

func setConfigField(c *appConfig, fi fieldInfo, raw string) error {
	raw = strings.TrimSpace(raw)
	f := reflect.ValueOf(c).Elem().Field(fi.Index)
	switch {
	case fi.IsList:
		var parts []string
		for _, p := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == ' ' }) {
			p = strings.ToLower(strings.TrimSpace(p))
			ok := false
			for _, ch := range fi.Choices {
				if ch == p {
					ok = true
					break
				}
			}
			if !ok {
				return fmt.Errorf("неизвестное значение %q (допустимо: %s)", p, strings.Join(fi.Choices, ", "))
			}
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			return fmt.Errorf("нужно указать хотя бы одно значение (допустимо: %s)", strings.Join(fi.Choices, ", "))
		}
		f.Set(reflect.ValueOf(normalizeList(parts, fi.Choices, parts)))
		return nil
	case fi.Kind == reflect.Int:
		n, err := strconv.Atoi(raw)
		if err != nil {
			return fmt.Errorf("нужно целое число")
		}
		if n < fi.Min || n > fi.Max {
			return fmt.Errorf("значение должно быть от %d до %d", fi.Min, fi.Max)
		}
		f.SetInt(int64(n))
		return nil
	case fi.Kind == reflect.Bool:
		b, ok := parseBoolInput(raw)
		if !ok {
			return fmt.Errorf("нужно да или нет (yes/no, true/false, 1/0)")
		}
		f.SetBool(b)
		return nil
	case fi.Kind == reflect.String:
		if fi.Validate == "region" {
			raw = strings.ToLower(raw)
		}
		if raw == "" && fi.NonEmpty {
			return fmt.Errorf("значение не может быть пустым")
		}
		if raw != "" {
			if err := validateStringField(fi, raw); err != nil {
				return err
			}
		}
		f.SetString(raw)
		return nil
	}
	return fmt.Errorf("неподдерживаемый тип параметра")
}

func resetConfigField(c, def *appConfig, fi fieldInfo) {
	reflect.ValueOf(c).Elem().Field(fi.Index).Set(reflect.ValueOf(def).Elem().Field(fi.Index))
}

func findConfigField(fields []fieldInfo, key string) (fieldInfo, bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	for _, fi := range fields {
		if fi.Key == key {
			return fi, true
		}
	}
	return fieldInfo{}, false
}

func printConfigTable(c, def *appConfig, fields []fieldInfo, numbered bool) {
	lastGroup := ""
	for i, fi := range fields {
		if fi.Group != lastGroup {
			fmt.Fprintf(cliOut, "\n[%s]\n", fi.Group)
			lastGroup = fi.Group
		}
		mark := " "
		if fieldDiffers(c, def, fi) {
			mark = "*"
		}
		if numbered {
			fmt.Fprintf(cliOut, "%s%2d. %s (%s): %s\n", mark, i+1, fi.Label, fi.Key, fieldString(c, fi, true))
		} else {
			fmt.Fprintf(cliOut, "%s %s = %s\n", mark, fi.Key, fieldString(c, fi, true))
		}
	}
	fmt.Fprintln(cliOut, "\n* — значение отличается от значения по умолчанию")
}

func describeConfigField(c, def *appConfig, fi fieldInfo) {
	fmt.Fprintf(cliOut, "\n%s (%s)\n%s\n", fi.Label, fi.Key, fi.Hint)
	fmt.Fprintf(cliOut, "Сейчас: %s\n", fieldString(c, fi, true))
	fmt.Fprintf(cliOut, "По умолчанию: %s\n", fieldString(def, fi, true))
	switch {
	case fi.IsList:
		fmt.Fprintf(cliOut, "Допустимо: %s (через запятую)\n", strings.Join(fi.Choices, ", "))
	case fi.Kind == reflect.Int:
		fmt.Fprintf(cliOut, "Диапазон: %d–%d\n", fi.Min, fi.Max)
	case fi.Kind == reflect.Bool:
		fmt.Fprintln(cliOut, "Допустимо: да или нет")
	}
}

func printConfigHelp() {
	fmt.Fprintln(cliOut, "Использование:")
	fmt.Fprintln(cliOut, "  netpick-go config               интерактивное меню настроек")
	fmt.Fprintln(cliOut, "  netpick-go config show          показать все параметры")
	fmt.Fprintln(cliOut, "  netpick-go config get <ключ>    показать один параметр")
	fmt.Fprintln(cliOut, "  netpick-go config set <ключ> <значение>")
	fmt.Fprintln(cliOut, "  netpick-go config reset [ключ]  сбросить параметр или все параметры")
	fmt.Fprintln(cliOut, "  netpick-go config path          путь к файлу настроек")
	fmt.Fprintln(cliOut, "Без аргументов бинарник запускается как MCP-сервер.")
}

func runConfigCLI(args []string) int {
	path := configFilePath()
	c, err := loadFileConfig()
	if err != nil {
		fmt.Fprintf(cliOut, "Предупреждение: %v\nБудут использованы значения по умолчанию.\n", err)
	}
	fields := configFields()
	def := defaultConfig()

	if len(args) == 0 {
		return interactiveConfig(c, path)
	}

	switch strings.ToLower(args[0]) {
	case "path":
		fmt.Fprintln(cliOut, path)
		return 0
	case "show":
		fmt.Fprintf(cliOut, "Файл: %s\n", path)
		printConfigTable(&c, &def, fields, false)
		for _, n := range envOverrideNotes() {
			fmt.Fprintln(cliOut, n)
		}
		return 0
	case "get":
		if len(args) < 2 {
			fmt.Fprintln(cliOut, "Нужен ключ: netpick-go config get <ключ>")
			return 2
		}
		fi, ok := findConfigField(fields, args[1])
		if !ok {
			fmt.Fprintf(cliOut, "Нет параметра %q. Список: netpick-go config show\n", args[1])
			return 2
		}
		fmt.Fprintln(cliOut, fieldString(&c, fi, true))
		return 0
	case "set":
		if len(args) < 3 {
			fmt.Fprintln(cliOut, "Нужны ключ и значение: netpick-go config set <ключ> <значение>")
			return 2
		}
		fi, ok := findConfigField(fields, args[1])
		if !ok {
			fmt.Fprintf(cliOut, "Нет параметра %q. Список: netpick-go config show\n", args[1])
			return 2
		}
		if err := setConfigField(&c, fi, strings.Join(args[2:], " ")); err != nil {
			fmt.Fprintf(cliOut, "Ошибка: %v\n", err)
			return 2
		}
		if err := saveFileConfig(c); err != nil {
			fmt.Fprintf(cliOut, "Не удалось сохранить: %v\n", err)
			return 1
		}
		fmt.Fprintf(cliOut, "%s = %s (сохранено, применится при следующем запуске сервера)\n", fi.Key, fieldString(&c, fi, true))
		return 0
	case "reset":
		if len(args) >= 2 {
			fi, ok := findConfigField(fields, args[1])
			if !ok {
				fmt.Fprintf(cliOut, "Нет параметра %q. Список: netpick-go config show\n", args[1])
				return 2
			}
			resetConfigField(&c, &def, fi)
		} else {
			c = defaultConfig()
		}
		if err := saveFileConfig(c); err != nil {
			fmt.Fprintf(cliOut, "Не удалось сохранить: %v\n", err)
			return 1
		}
		fmt.Fprintln(cliOut, "Сброшено и сохранено.")
		return 0
	case "help", "-h", "--help":
		printConfigHelp()
		return 0
	}
	fmt.Fprintf(cliOut, "Неизвестная команда %q\n", args[0])
	printConfigHelp()
	return 2
}

func interactiveConfig(c appConfig, path string) int {
	fields := configFields()
	def := defaultConfig()
	reader := bufio.NewReader(cliIn)
	dirty := false

	ask := func(msg string) (string, bool) {
		fmt.Fprint(cliOut, msg)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return "", false
		}
		return strings.TrimSpace(line), true
	}

	lang := "ru"
	fmt.Fprintln(cliOut, "Select language / Выберите язык:")
	fmt.Fprintln(cliOut, "  [1] English")
	fmt.Fprintln(cliOut, "  [2] Русский")
	if lChoice, ok := ask("> "); ok {
		lc := strings.ToLower(strings.TrimSpace(lChoice))
		if lc == "1" || lc == "en" || lc == "english" {
			lang = "en"
		}
	}
	tr := func(ru, en string) string {
		if lang == "en" {
			return en
		}
		return ru
	}

	fmt.Fprintf(cliOut, tr("netpick-go — настройки\nФайл: %s\n", "netpick-go — settings\nFile: %s\n"), path)
	if runtime.GOOS == "windows" && lang == "ru" {
		fmt.Fprintln(cliOut, "Если русский текст отображается криво, выполни в консоли: chcp 65001")
	}
	fmt.Fprintln(cliOut, tr(
		"Изменения применяются при следующем запуске MCP-сервера (перезапусти клиент).",
		"Changes apply on the next MCP server start (restart your client).",
	))
	for _, n := range envOverrideNotes() {
		fmt.Fprintln(cliOut, n)
	}

	for {
		printConfigTable(&c, &def, fields, true)
		fmt.Fprintln(cliOut, tr(
			"Команды: <номер> — изменить | d <номер> — сбросить | r — сбросить всё | s — сохранить и выйти | q — выйти без сохранения",
			"Commands: <num> — edit | d <num> — reset | r — reset all | s — save & exit | q — quit without saving",
		))
		line, ok := ask("> ")
		if !ok {
			fmt.Fprintln(cliOut)
			if dirty {
				fmt.Fprintln(cliOut, tr("Ввод закрыт, изменения не сохранены.", "Input closed, changes not saved."))
				return 1
			}
			return 0
		}
		parts := strings.Fields(line)
		if len(parts) == 0 {
			continue
		}
		switch strings.ToLower(parts[0]) {
		case "q":
			if dirty {
				ans, ok := ask(tr("Есть несохранённые изменения. Выйти без сохранения? (да/нет): ", "Unsaved changes. Quit without saving? (yes/no): "))
				if ok {
					if yes, _ := parseBoolInput(ans); !yes {
						continue
					}
				}
			}
			return 0
		case "s":
			if err := saveFileConfig(c); err != nil {
				fmt.Fprintf(cliOut, tr("Не удалось сохранить: %v\n", "Failed to save: %v\n"), err)
				continue
			}
			fmt.Fprintf(cliOut, tr("Сохранено: %s\nПерезапусти MCP-клиент, чтобы применить настройки.\n", "Saved: %s\nRestart your MCP client to apply settings.\n"), path)
			return 0
		case "r":
			ans, ok := ask(tr("Сбросить все параметры по умолчанию? (да/нет): ", "Reset all settings to defaults? (yes/no): "))
			if ok {
				if yes, _ := parseBoolInput(ans); yes {
					c = defaultConfig()
					dirty = true
				}
			}
			continue
		case "d":
			if len(parts) < 2 {
				fmt.Fprintln(cliOut, tr("Укажи номер: d <номер>", "Specify number: d <num>"))
				continue
			}
			n, err := strconv.Atoi(parts[1])
			if err != nil || n < 1 || n > len(fields) {
				fmt.Fprintln(cliOut, tr("Нет такого номера.", "Invalid number."))
				continue
			}
			resetConfigField(&c, &def, fields[n-1])
			dirty = true
			continue
		}

		n, err := strconv.Atoi(parts[0])
		if err != nil || n < 1 || n > len(fields) {
			fmt.Fprintln(cliOut, "Не понял команду.")
			continue
		}
		fi := fields[n-1]
		describeConfigField(&c, &def, fi)
		val, ok := ask("Новое значение (Enter — отмена, - — по умолчанию): ")
		if !ok {
			fmt.Fprintln(cliOut)
			if dirty {
				fmt.Fprintln(cliOut, "Ввод закрыт, изменения не сохранены.")
				return 1
			}
			return 0
		}
		if val == "" {
			continue
		}
		if val == "-" {
			resetConfigField(&c, &def, fi)
			dirty = true
			continue
		}
		if err := setConfigField(&c, fi, val); err != nil {
			fmt.Fprintf(cliOut, "Ошибка: %v\n", err)
			continue
		}
		dirty = true
	}
}

type searchOptions struct {
	Freshness string
	Include   []string
	Exclude   []string
}

type httpStatusError struct {
	Provider string
	Code     int
}

func (e *httpStatusError) Error() string { return fmt.Sprintf("%s status %d", e.Provider, e.Code) }

var (
	errProviderUnconfigured = fmt.Errorf("search provider is not configured")
	providerCooldownMu      sync.Mutex
	providerCooldown        = map[string]time.Time{}
	braveEndpoint           = "https://api.search.brave.com/res/v1/web/search"
	ddgHTMLEndpoint         = "https://html.duckduckgo.com/html/"
	ddgLiteEndpoint         = "https://lite.duckduckgo.com/lite/"
	htmlTagRegex            = regexp.MustCompile(`<[^>]+>`)
	htmlEntityReplacer      = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", "\"", "&#39;", "'", "&#x27;", "'", "&nbsp;", " ")
	regionRegex             = regexp.MustCompile(`^[a-z]{2}-[a-z]{2}$`)
)

func providerCoolingDown(name string) bool {
	providerCooldownMu.Lock()
	defer providerCooldownMu.Unlock()
	until, ok := providerCooldown[name]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(providerCooldown, name)
		return false
	}
	return true
}

func setProviderCooldown(name string, d time.Duration) {
	providerCooldownMu.Lock()
	providerCooldown[name] = time.Now().Add(d)
	providerCooldownMu.Unlock()
}

func normalizeFreshness(f string) string {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "day", "d", "24h":
		return "day"
	case "week", "w":
		return "week"
	case "month", "m":
		return "month"
	case "year", "y":
		return "year"
	}
	return ""
}

func freshnessToDDG(f string) string {
	switch f {
	case "day":
		return "d"
	case "week":
		return "w"
	case "month":
		return "m"
	case "year":
		return "y"
	}
	return ""
}

func freshnessToBrave(f string) string {
	switch f {
	case "day":
		return "pd"
	case "week":
		return "pw"
	case "month":
		return "pm"
	case "year":
		return "py"
	}
	return ""
}

func regionParts(region string) (country, lang string) {
	region = strings.ToLower(strings.TrimSpace(region))
	if !regionRegex.MatchString(region) || region == "wt-wt" {
		return "", ""
	}
	parts := strings.SplitN(region, "-", 2)
	return parts[0], parts[1]
}

func cleanDomain(d string) string {
	d = strings.ToLower(strings.TrimSpace(d))
	d = strings.TrimPrefix(d, "https://")
	d = strings.TrimPrefix(d, "http://")
	d = strings.TrimPrefix(d, "www.")
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		d = d[:i]
	}
	for _, r := range d {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '.' && r != '-' {
			return ""
		}
	}
	return d
}

func parseDomainList(raw []string) (include, exclude []string) {
	for _, d := range raw {
		d = strings.TrimSpace(d)
		if strings.HasPrefix(d, "-") {
			if cd := cleanDomain(strings.TrimPrefix(d, "-")); cd != "" {
				exclude = append(exclude, cd)
			}
			continue
		}
		if cd := cleanDomain(d); cd != "" {
			include = append(include, cd)
		}
	}
	return include, exclude
}

func applyDomainOps(query string, include, exclude []string) string {
	q := query
	var inc []string
	for _, d := range include {
		inc = append(inc, "site:"+d)
	}
	if len(inc) == 1 {
		q += " " + inc[0]
	} else if len(inc) > 1 {
		q += " (" + strings.Join(inc, " OR ") + ")"
	}
	for _, d := range exclude {
		q += " -site:" + d
	}
	return q
}

func stripHTMLText(s string) string {
	return strings.TrimSpace(htmlEntityReplacer.Replace(htmlTagRegex.ReplaceAllString(s, "")))
}

func shortDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		return s[:10]
	}
	return ""
}
