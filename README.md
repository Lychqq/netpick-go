<div align="center">

```text
  _   _      _   ____  _      _       ____       
 | \ | | ___| |_|  _ \(_) ___| | __  / ___| ___  
 |  \| |/ _ \ __| |_) | |/ __| |/ / | |  _ / _ \ 
 | |\  |  __/ |_|  __/| | (__|   <  | |_| | (_) |
 |_| \_|\___|\__|_|   |_|\___|_|\_\  \____|\___/ 
```

**Single-binary Go MCP server for web extraction, batch crawling, and smart noise filtering.**

[![Go Version](https://img.shields.io/badge/Go-1.24%2B-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://go.dev/)
[![MCP](https://img.shields.io/badge/MCP-Model%20Context%20Protocol-111111?style=for-the-badge)](https://modelcontextprotocol.io/)
[![Memory](https://img.shields.io/badge/RAM%20Limit-48%20MB-2EA44F?style=for-the-badge)](./config.go)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg?style=for-the-badge)](./LICENSE)

[Features](#features) • [Tools (12)](#tools-reference) • [Installation](#installation) • [Configuration CLI](#configuration-cli) • [Architecture](#architecture) • [License](#license)

</div>

---

## Overview

**netpick-go** is a lightweight, zero-Docker, single-binary [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server written in Go. It is designed to give AI coding agents fast, token-efficient access to the live web without Python environments, Node.js runtimes, or heavy headless browser clusters.

### Features

- **48 MB Soft Memory Cap:** Built-in `debug.SetMemoryLimit(48 MiB)` and `GC=50` tuning. Runs comfortably alongside local IDEs and agents.
- **12 Focused MCP Tools:** Search, batch extraction, crawling, pagination, table/field scraping, diffing, and media downloading.
- **Multi-Provider Search Chain:** Automatic failover and 60s cooldowns across **SearXNG** (JSON API + automatic HTML `goquery` fallback), **Brave Search API**, and **DuckDuckGo**.
- **Smart Excerpt Extraction (`pickExcerpt`):** Scores paragraphs against your `objective` or query using RU/EN stemming and stop-words, preserves parent headings, and respects `max_chars` token budgets.
- **Batch Processing:** Parallel `web_extract` (up to 15 URLs) and `web_download` with shared character budgets and configurable worker pools.
- **Bilingual Config CLI:** Interactive RU/EN terminal configurator (`netpick-go config`) with `show`, `get`, `set`, `reset`, and `path` subcommands.

---

## Tools Reference

| Tool | Description | Key Parameters |
| :--- | :--- | :--- |
| `web_search` | Multi-provider search with freshness, domain filters, and excerpt extraction | `query`, `objective`, `freshness`, `domains`, `max_results` |
| `web_extract` | Extract clean Markdown from a single URL or batch of up to 15 URLs | `url` / `urls`, `objective`, `max_chars`, `outline_only` |
| `web_research` | Multi-angle research dossier (supporting, criticism, OpenAlex papers) | `topic`, `deep`, `max_chars` |
| `web_crawl` | Recursive site crawler with depth and page limits | `url`, `max_depth`, `max_pages` |
| `web_crawl_paginated` | Follow pagination links (`next`, `?page=`) and aggregate content | `url`, `max_pages` |
| `web_map` | Discover internal URLs / sitemap structure of a domain | `url`, `max_urls` |
| `web_extract_tables` | Parse HTML `<table>` elements into structured Markdown/JSON | `url`, `table_index` |
| `web_extract_fields` | Extract structured fields via CSS recipes or JSON-LD | `url`, `recipe`, `list_recipes` |
| `web_diff` | Compare current page state against a saved snapshot | `url`, `save_snapshot` |
| `web_find_source` | Locate original primary sources or GitHub/docs links | `query`, `url` |
| `web_download` | Download files/images (single or batch) with optional WebP/PNG conversion | `url` / `urls`, `convert_to`, `filter` |
| `web_clone_page` | Save a clean local HTML/asset copy of a page | `url`, `output_dir` |

---

## Installation

### Build from Source

Requires **Go 1.24+**:

```bash
git clone https://github.com/Lychqq/netpick-go.git
cd netpick-go
go mod tidy
go build -o netpick-go.exe .
```

### MCP Client Configuration

Add `netpick-go` to your MCP client config (`mcp_config.json`, `claude_desktop_config.json`, etc.):

```json
{
  "mcpServers": {
    "netpick-go": {
      "command": "C:\\path\\to\\netpick-go.exe",
      "args": []
    }
  }
}
```

---

## Configuration CLI

`netpick-go` stores user overrides in `%APPDATA%\netpick-go\config.json` (Windows) or `~/.config/netpick-go/config.json` (Linux/macOS). Environment variables take precedence over file settings.

Launch the interactive configurator (supports English and Russian):

```bash
netpick-go config
```

### CLI Subcommands

```bash
netpick-go config path                  # Print config file path
netpick-go config show                  # Display all settings and overrides
netpick-go config get <key>             # Read a single parameter
netpick-go config set <key> <value>     # Update a parameter
netpick-go config reset [key]           # Reset one key or all settings to defaults
```

### Recommended Tuning

```bash
netpick-go config set search_providers searxng,ddg
netpick-go config set searxng_url https://opnxng.com
netpick-go config set deep_top_n 2
netpick-go config set http_timeout_sec 8
netpick-go config set batch_workers 3
netpick-go config set excerpt_chars 1200
```

---

## Architecture

```text
netpick-go/
├── main.go       # Entrypoint, memory limits, and 12 MCP tool registrations
├── config.go     # AppConfig, JSON persistence, and interactive RU/EN CLI
├── search.go     # Search providers (SearXNG JSON+HTML, Brave, DDG) & research
├── extract.go    # Batch/single extraction, pickExcerpt, tables, fields, diff
├── crawl.go      # Site mapping, recursive crawling, pagination
├── download.go   # Batch/single file downloader and image conversion
├── go.mod
└── LICENSE
```

---

## License

Distributed under the **MIT License**. See [LICENSE](./LICENSE) for details.
