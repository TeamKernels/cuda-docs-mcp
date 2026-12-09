<img src="logo.svg" alt="cuda-docs-mcp logo" width="96" align="right">

# cuda-docs-mcp

A single static executable that serves the CUDA Toolkit documentation to MCP clients (stdio). It indexes the docs into a local SQLite FTS5 database (BM25 plus a symbol table) and exposes 10 tools. No CGO, no runtime dependencies.

## Install

Download the archive for your platform from the GitHub Release (`linux_amd64` tar.gz or `windows_amd64` zip), verify it against `SHA256SUMS`, and put the binary on your `PATH`. Or build: `make build-all` (output in `dist/`).

To put it at `/usr/local/bin/cuda-docs-mcp`:

```bash
# from a release tarball
tar -xzf cuda-docs-mcp_<ver>_linux_amd64.tar.gz cuda-docs-mcp
sudo install -m 755 cuda-docs-mcp /usr/local/bin/cuda-docs-mcp

# or from source
make build && sudo install -m 755 dist/cuda-docs-mcp /usr/local/bin/cuda-docs-mcp
```

## Quick start

```bash
claude mcp add cuda-docs -- /usr/local/bin/cuda-docs-mcp --source 12.6=/data/CUDA_12.6.0_docs --source latest=official
```
```json
{ "mcpServers": { "cuda-docs": { "command": "/usr/local/bin/cuda-docs-mcp",
  "args": ["--source", "mirror=https://10.0.0.5:8443/cuda/", "--insecure"] } } }
```
The server answers `initialize` immediately and indexes in the background (a full 12.6 tree takes about 6 s from disk).

## Sources: `--source [name=]location` (repeatable)

| Location | Meaning |
|---|---|
| `official` / `official:12.6.0` | docs.nvidia.com/cuda (latest or a pinned version) |
| `https://host/path/` , `http://…` | self-hosted mirror |
| `/path/to/folder` | local folder (root auto-detected up to depth 2) |
| `docs.zip`, `.tar`, `.tgz`, `.tar.gz`, `.txz`, `.tzst` | local archive (extra top folder is fine) |

`--default-source NAME` picks the default; otherwise the first. Env: `CUDA_DOCS_SOURCES` and `CUDA_DOCS_CONFIG` are also read.

## TLS, auth, proxy

Flags: `--insecure` (skip verification), `--ca-cert FILE`, `--header 'K: V'`, `--proxy URL` / `--no-proxy`, `--concurrency N`, `--rate N`, `--max-pages N`, `--max-age DUR`. Per-source `tls_mode` (`auto` default: verify first, fall back to insecure with a warning; `verify`; `insecure`), `basic_auth`, `bearer_token`, `headers` and `proxy` go in the JSON config (`--config FILE` or `CUDA_DOCS_SOURCES`), where `${ENV}` is expanded:

```json
{"default_source":"mirror","sources":[{"name":"mirror","location":"https://10.0.0.5:8443/cuda/","basic_auth":{"user":"u","password":"${DOCS_PW}"}}]}
```
Credentials are never logged. Cache dir: `--cache-dir` or `CUDA_DOCS_MCP_CACHE`.

## Tools

| Tool | What it does |
|---|---|
| `list_sources` | Configured sources, versions, index status |
| `list_docs` | Guides and API references in a source |
| `search` | BM25 search with symbol boosts; returns refs and snippets |
| `read` | Read a node by ref; outline + cursor pagination for long sections |
| `lookup_api` | Exact/prefix/fuzzy symbol lookup (functions, types, enumerators, struct members, PTX) |
| `get_toc` | Table of contents of a guide, with token sizes |
| `grep` | Literal or regex search over the page text |
| `links` | Outgoing links and backlinks of a node |
| `compare` | Diff a symbol/section between two sources, or list API changes of a doc |
| `refresh` | Re-check a source for updates |

Refs look like `12.6:cuda-c-programming-guide/index.html#shared-memory` or `api:cudaMemcpyAsync`. Bad input yields a tool error with guidance, never a protocol error.

## Commands

`serve` (default), `index` (build and exit), `call <tool> '<json>'` (run one tool, handy for testing), `sources`, `version`.

```bash
cuda-docs-mcp --source 12.6=./CUDA_12.6.0_docs call search '{"query":"cudaMemcpyAsync"}'
```

## Cache and refresh

Indexes live under the user cache dir (`--cache-dir` to override), one folder per source, built atomically. Remote sources resume interrupted builds and refresh with conditional GETs; the `refresh` tool or `--max-age` triggers it. Deleting the folder forces a rebuild.

## Troubleshooting

- `index … is not ready yet`: the first build is still running; check `list_sources`.
- Certificate errors on a mirror: use `--ca-cert`, or leave `--tls auto`.
- Archive "several candidate roots": point `--source` at the inner folder.
- Logs go to stderr (`--log-level debug`, `--log-file`); stdout carries only protocol traffic.

## Development

`make test`, `make lint`, `make fixtures` (regenerates `testdata/cuda-mini` from `./CUDA_12.6.0_docs`), `make test-integration`, `make test-docker`.
