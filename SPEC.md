# cuda-docs-mcp: Specification

Status: final, ready for implementation
Spec version: 1.0 (2026-12-09)
Implementer: Claude Code (autonomous)

---

## 0. Read this first: rules for the implementing agent

1. **Do not ask the user questions.** This spec plus the decisions log (§19) is the full set of requirements. When something is unclear or not covered:
   - If this spec gives a recommended or default option, use it.
   - Otherwise pick the simplest option that fits the goals in §1. Write the choice and a one-line reason in `DECISIONS.md` at the repo root, then continue.
   - Ask the user **only** when you are blocked on something only they can provide *and* every other piece of work is already done. Examples: a secret you need, or permission to push to a remote you can't reach. Even then, include your recommended answer in the question. If any reasonable default exists, use it and don't ask.
2. **Verify every library API before you use it.** Pin exact versions in `go.mod`. Read the pinned version's docs or source from the module cache (`go doc`, `$GOPATH/pkg/mod`) before calling it. Don't use APIs from memory. If a dependency named here doesn't exist or doesn't do what this spec says, replace it with the nearest equivalent and log that in `DECISIONS.md`.
3. **Use the real docs as ground truth.** The CUDA 12.6.0 documentation is at `./CUDA_12.6.0_docs/` in the repo root. Add it to `.gitignore` and never commit it. Look at the actual HTML before you write a parser. Everything in §7 about page structure was checked against this copy, but if the files disagree with this spec, the files win. Log the difference.
4. **Work in milestones (§18).** Every milestone ends with a green `go test ./...` and a commit. Don't move to the next milestone while tests are red.
5. **Definition of done:** every item in §17 (Acceptance criteria) passes.

---

## 1. Goal

`cuda-docs-mcp` is a single self-contained executable. It runs as an MCP server over **stdio** and lets an AI coding agent search, navigate and read NVIDIA CUDA Toolkit documentation quickly and precisely. Agents use it to:

- find the right page or section for a concept, e.g. "how do I avoid shared memory bank conflicts"
- look up an exact API, e.g. `cudaMemcpyAsync`, `__shfl_sync`, `cublasSgemm`, `cudaErrorInvalidValue`, `cudaDeviceProp::sharedMemPerBlock`, PTX `cp.async.bulk`
- read sections as clean, token-efficient Markdown, one section at a time, with pagination
- grep for exact strings, browse tables of contents, and follow links
- compare an API or section between two CUDA versions

It must work against **any** of these sources, several of them at the same time:

1. the official site, `https://docs.nvidia.com/cuda/` (latest, currently 13.x), or NVIDIA's versioned archive, `https://docs.nvidia.com/cuda/archive/<X.Y.Z>/`
2. a **self-hosted mirror**, addressed by DNS name or IP, with or without a port, over HTTP or HTTPS, **including broken TLS** (self-signed, expired, hostname/IP mismatch, old TLS versions, missing intermediates), and optionally behind auth or a proxy
3. a **local folder** that contains the docs, such as `./CUDA_12.6.0_docs`
4. a **local archive file** (`.zip`, `.tar`, `.tar.gz`/`.tgz`, `.tar.xz`, `.tar.zst`) that contains the docs, read in place without extracting it

### Non-goals (v1)

- PDF ingestion: the `pdf/` folder in archives is ignored.
- Docs outside the CUDA Toolkit tree. On the official site that's anything not under the source's base path, for example `/nsight-compute/`, `/cupti/`, `/compute-sanitizer/`, `nvidia.github.io/cccl`. These links are kept as plain external URLs and never crawled.
- Semantic or embedding search. Lexical BM25 search plus the symbol table is enough here; keep the binary dependency-free.
- HTTP/SSE MCP transport. Only stdio.
- Any write operation on the docs.

---

## 2. Glossary

| Term | Meaning |
|---|---|
| **Source** | One configured documentation root (official URL, mirror URL, folder or archive). It has a short **name**, e.g. `12.6` or `latest`. |
| **Base** | The root location of a source. For URLs it's a scheme+host+port+path prefix. For folders and archives it's the directory that holds the top-level `index.html`. |
| **Doc** | One guide or reference inside a source. Its id is the first path segment under the base, e.g. `cuda-runtime-api`, `cuda-c-programming-guide`, `cublas`. Pages directly in the base belong to the pseudo-doc `_root`. |
| **Page** | One HTML file, identified by its path relative to the base, e.g. `cuda-runtime-api/group__CUDART__STREAM.html`. |
| **Node** | The unit of retrieval: a page, a heading section within a page, or an API entry (function, typedef, enum, enumerator, struct, struct member, macro, PTX instruction). Nodes form a tree. |
| **Ref** | A string that identifies a node. Agents pass refs between tools. See §6.3. |
| **Symbol** | A named API entity, indexed in the symbol table and resolvable with `api:<name>`. |

---

## 3. Technology choices (fixed)

| Concern | Choice | Notes |
|---|---|---|
| Language | **Go** (latest stable; `go.mod` `go` directive ≥ 1.24) | Static binaries, trivial cross-compilation, good stdlib HTTP/TLS/archive support. |
| CGO | **Disabled** (`CGO_ENABLED=0`) | All dependencies must be pure Go. Required for an easy Windows cross-build. |
| MCP | `github.com/modelcontextprotocol/go-sdk` (official SDK, latest v1.x, ≥ v1.8.0) | stdio transport, typed tool handlers with JSON-schema struct tags. |
| HTML parsing | `golang.org/x/net/html` (+ `github.com/PuerkitoBio/goquery` or `github.com/andybalholm/cascadia` for selectors) | |
| HTML→Markdown | `github.com/JohannesKaufmann/html-to-markdown/v2` with the table plugin and custom rules (§7.5) | You can write your own converter on top of `x/net/html` if the library can't meet the golden tests. Log the decision. |
| Storage + full-text | SQLite through **`modernc.org/sqlite`** (pure Go) with the **FTS5** extension | The **first test you write** must create an FTS5 table and run a `bm25()` query. If FTS5 isn't available in the pinned version, use `github.com/blevesearch/bleve/v2` with an on-disk index instead and log it. |
| Archives | stdlib `archive/zip`, `archive/tar`, `compress/gzip`; `github.com/ulikunitz/xz`; `github.com/klauspost/compress/zstd` | |
| File locking | `github.com/gofrs/flock` | Must work on Linux and Windows. |
| Config | JSON (stdlib) | |
| Logging | stdlib `log/slog` to **stderr** | **Never write anything to stdout except MCP protocol frames.** |

Module path: if the repo has a git remote, derive `github.com/<owner>/cuda-docs-mcp` from it. Otherwise use `cuda-docs-mcp`.

---

## 4. Sources

### 4.1 Location syntax

A source is given as `[NAME=]LOCATION`. `LOCATION` is resolved in this order:

| Form | Example | Resolves to |
|---|---|---|
| `official` | `official` | `https://docs.nvidia.com/cuda/` |
| `official:<ver>` | `official:12.6.0`, `official:12.6` | `https://docs.nvidia.com/cuda/archive/<ver>/`. If `<ver>` has two components, probe `<ver>.0`, then `<ver>.1`, `<ver>.2` and so on until a page answers 200; give up after `.9`. |
| URL with scheme | `https://10.0.0.5:8443/docs/cuda/`, `http://docs.internal/cuda-12.6/index.html` | That URL. If it ends in a file (`*.html`), the base is its directory. |
| Scheme-less host | `10.0.0.5:8080/cuda`, `docs.internal`, `[fe80::1]:8443/cuda` | Anything that isn't an existing local path and looks like `host[:port][/path]`. Try `https://` first. If that fails at the TCP or TLS-handshake level (not certificate verification, which is handled by §5.1), or if the server speaks plain HTTP on that port, use `http://`. Remember the scheme that worked in the cache metadata. |
| Existing directory | `./CUDA_12.6.0_docs`, `C:\docs\cuda` | Local folder. **Root auto-detection:** if the folder has no `index.html` but has exactly one subfolder (at depth ≤ 2) that does, use that subfolder. |
| Existing file with an archive extension | `~/Downloads/cuda_docs_12.6.0.zip` | Archive. Root auto-detection works the same way inside the archive. Read entries in place; never extract to disk. |
| `file://` URL | `file:///opt/cuda-docs` | Same as a directory or archive. |

`~` is expanded and relative paths are resolved against the process's working directory.

### 4.2 Names

- Use the explicit `NAME=` if given. Allowed pattern: `[A-Za-z0-9._-]{1,32}`. Reserved (rejected) names: `api`, `http`, `https`, `file`, `official`, `all`.
- Otherwise use the detected version (§4.3), e.g. `12.6`.
- For bare `official` with no name, use `latest`.
- Fallback: the host name or directory basename, sanitised.
- Duplicate names get `-2`, `-3` and so on.
- **The default source** (used when a tool call doesn't name one) is the first source configured.

### 4.3 Version detection

Detect in this order and stop at the first hit:

1. The `<title>` of the base `index.html`, matched against `CUDA Toolkit Documentation (\d+\.\d+(\.\d+)?)` (12.6 copy: `CUDA Toolkit Documentation 12.6`).
2. Any `<doc>/VERSION` file (12.6 copy: `cuda-c-programming-guide/VERSION` contains `12.6`) or `<doc>/project.json` `version`.
3. An `/archive/<X.Y.Z>/` segment in the URL.
4. A `(\d+\.\d+(\.\d+)?)` match in the folder or archive basename (`CUDA_12.6.0_docs` gives `12.6.0`).
5. Otherwise unknown (`?`).

Show it in `list_sources`.

### 4.4 Default

With no sources configured through flags, environment or config, use exactly one source: `latest=official`.

---

## 5. Networking (remote sources)

Every remote source has its own `http.Client`, built from these settings.

### 5.1 TLS modes

Per source: `tls_mode` ∈ `auto` | `verify` | `insecure`.

- `verify`: normal verification. Uses the system roots, plus the source's `ca_cert` file if set.
- `insecure`: `InsecureSkipVerify: true`, `MinVersion: tls.VersionTLS10`, and `CipherSuites` set to every suite from `tls.CipherSuites()` **plus** `tls.InsecureCipherSuites()`. This lets very old or misconfigured servers (RSA key exchange, 3DES, TLS 1.0) still connect. Never send credentials over plain HTTP or `insecure` without logging a one-time warning.
- `auto` (**default for every host except `docs.nvidia.com`**): try `verify` first. If the error is a certificate verification error (`x509.UnknownAuthorityError`, `x509.HostnameError`, `x509.CertificateInvalidError`, `tls.CertificateVerificationError`) or a handshake failure caused by protocol version or cipher mismatch, retry the request as `insecure`. From then on, use `insecure` for that source for the rest of the process. Record `tls: insecure (auto-fallback: <reason>)` in the cache metadata and in `list_sources`, and log one warning to stderr.
- `docs.nvidia.com` defaults to `verify`. The user can still override it.

The global flag `--insecure` sets `insecure` for all sources. Setting `ca_cert` per source (or globally with `--ca-cert`) implies `verify` unless `tls_mode` is set explicitly.

### 5.2 Auth and headers

Per source, all optional:

- `basic_auth`: `{ "user": "...", "password": "..." }`. Userinfo in the URL (`https://u:p@host/`) also works and is stripped from the URL used for display and refs.
- `bearer_token`: sent as `Authorization: Bearer ...`.
- `headers`: an arbitrary map, e.g. `{"X-Api-Key": "..."}`.
- Any string value in the config file can be `${ENV_VAR}` and is expanded from the environment. This keeps secrets out of `.mcp.json`.
- Credentials are only sent to the source's own host:port, **never** on redirects to a different host.
- Credentials must never be logged, cached or shown in tool output.

### 5.3 Proxy

- By default, honour `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` (`http.ProxyFromEnvironment`).
- `proxy` per source or `--proxy URL` globally: an explicit proxy for every host, including loopback (`http.ProxyURL`). Proxy URLs may include userinfo for basic auth.
- `--no-proxy` / `"proxy": "none"` disables proxies.

### 5.4 Behaviour

- `User-Agent: cuda-docs-mcp/<version> (+stdio MCP server)`.
- Timeouts: connect 10 s, TLS handshake 10 s, response headers 30 s, whole request 120 s (big pages are several MB).
- Accept gzip, deflate and br through the standard transport. Handle `Content-Encoding` correctly.
- Redirects: follow up to 10. A redirect to the same host but a different scheme or port is allowed and applies the source's TLS mode. A redirect off-host is followed only for that single fetch and never changes the base.
- Retries: 3 attempts with exponential backoff and jitter (0.5 s, 1 s, 2 s) on network errors, 429, 502, 503 and 504. Honour `Retry-After`.
- Concurrency and politeness: `docs.nvidia.com` gets at most 4 concurrent requests and 8 requests/s. Other hosts get 8 concurrent requests and no rate limit. Both are configurable per source (`concurrency`, `rate_per_sec`).
- Conditional requests on refresh: store `ETag` and `Last-Modified`, send `If-None-Match` and `If-Modified-Since`.
- Maximum body size per page: 64 MiB. Anything larger is skipped and logged.
- Charset: decode using `Content-Type` charset or `<meta charset>`, defaulting to UTF-8 (`golang.org/x/net/html/charset`).

---

## 6. Corpus model

### 6.1 Entities

```
Source 1─* Doc 1─* Page 1─* Node (tree; page node is the root of its page)
Node *─* Symbol (a symbol points to one node; a node may define many symbols)
Node 1─* Link (outgoing; target resolved to a node ref when internal)
```

Node fields: `id` (int), `source`, `doc`, `page_path`, `anchor` (may be empty for a page node), `kind` (`page` | `section` | `api`), `api_kind` (`function` | `typedef` | `enum` | `enumerator` | `struct` | `member` | `macro` | `variable` | `ptx-instruction` | `""`), `title`, `number` (e.g. `3.2.4`, when the doc numbers its sections), `breadcrumb` (titles of ancestors, doc title first), `level`, `parent_id`, `order` (document order within doc), `markdown` (this node's **own** content: everything from its heading up to its first child node), `tokens_own`, `tokens_subtree`, `signature` (API nodes), `brief` (first sentence or first 200 chars of the description), `deprecated` (bool), `is_index_page` (bool, §7.6).

### 6.2 Docs

- The doc id is the first path segment under the base.
- The doc title, in order of preference: the link text on the base `index.html` that points to `<doc>/index.html`; otherwise the doc's `index.html` `<title>` with ` :: CUDA Toolkit Documentation` (and similar suffixes) removed, or `<h1>`.
- `kind`: `api-reference` if more than 50 % of its nodes are `api` nodes, `guide` otherwise.
- Page order within a doc follows the Sphinx toctree or navigation order when available: the sidebar nav (`nav`, `.wy-menu`, `.toctree-wrapper`) or `contents.html` in the doc's index page. Otherwise discovery order, then alphabetical.

### 6.3 Refs (stable identifiers)

Canonical form:

```
<source>:<page_path>[#<anchor>]
e.g. 12.6:cuda-c-programming-guide/index.html#shared-memory
     12.6:cuda-runtime-api/group__CUDART__MEMORY.html#group__CUDART__MEMORY_1g85073372f776b4c4d5f89f7124b7bf79
```

Accepted input forms. Every tool taking a `ref` must accept all of them; resolve in this order:

1. Canonical ref (above).
2. Ref without `<source>:`, which uses the tool's `source` argument or the default source.
3. `api:<symbol>` or `<source>:api:<symbol>`, which resolves through the symbol table (§7.7). It's case-sensitive first; if that finds nothing, it retries case-insensitively. `api:cudaDeviceProp::sharedMemPerBlock` and `api:cudaDeviceProp.sharedMemPerBlock` are both accepted. If the name maps to several nodes (overloads, or the same name in two docs), all of them are returned (by `read`) or listed (by other tools).
4. `<doc>#<anchor>`: the anchor is looked up inside the doc's pages.
5. A full URL (official, archive or mirror) or `file://` path. Its path is mapped onto the matching source's base. URLs under `https://docs.nvidia.com/cuda/` or `/cuda/archive/<v>/` map to whichever configured source has that version, or to the base-path match.
6. A path relative to the base (`cuda-runtime-api/index.html`, with or without `#anchor`).

If nothing resolves, return an error that lists the 5 closest matches by title or symbol name (trigram or Levenshtein similarity).

**Compact refs in output.** When the server prints refs (in search results, TOCs and links inside Markdown):
- API symbol nodes use `api:<name>`, provided that name resolves to exactly that node within the source.
- Other nodes use the canonical form.
- The `<source>:` prefix is omitted when it's the default source **and** only one source is configured.

---

## 7. Ingestion pipeline

```
discover pages → fetch → detect page family → extract main content → split into nodes
→ convert to Markdown → extract symbols & links → write to index (batched transactions)
```

### 7.1 Page discovery

Combine **all** of the following; the union is the page set.

1. **Link crawl** (BFS) from the base `index.html`, or from the base itself if it serves a directory listing.
   - Follow `<a href>` and `<area href>` only.
   - Resolve against `<base href>` when present.
   - Strip `#fragment` and `?query`.
   - Normalise `dir/` → `dir/index.html` (try `index.html`; for local sources, a directory without `index.html` is listed instead).
   - Percent-decode paths for local filesystem lookups.
2. **Seed files**, when present (fetch them quietly, 404 is fine):
   - `search/htmlFileList.js` at the base: lines `fl["N"]= "path";`. In 12.6 this lists the 654 legacy API pages.
   - `<doc>/objects.inv` for every doc found: Sphinx inventory v2, a 4-line text header then zlib. Parse lines `name domain:role priority uri dispname`, where `$` in `uri` means "replace with name" and `-` in `dispname` means "same as name". Collect the unique page URIs.
   - `<doc>/searchindex.js` (Sphinx): parse the `docnames` array, giving page paths `docname + ".html"`.
3. **Mirror and absolute-link remapping.** Links with an absolute URL under `https://docs.nvidia.com/cuda/` or `https://docs.nvidia.com/cuda/archive/<v>/` (canonical links and some cross-doc links) are treated as **internal**: the path after the prefix is remapped onto the current source's base. **A non-official source must never fetch from nvidia.com.** Mirrors may be air-gapped.

**Scope rules.** A URL is in scope only if:
- it is under the base (same scheme, host and port after redirects, and path prefix), and
- it ends in `.html`/`.htm` or is a directory, and
- none of its path segments is in `_static`, `_sphinx_design_static`, `_images`, `_sources`, `_downloads`, `search`, `pdf`, and
- its basename isn't `search.html`, `genindex.html`, `py-modindex.html` or `check.html`.

Max pages per source: 50,000 (configurable). Local sources skip HTTP but use the same scope rules. For local sources, also walk the filesystem and include every in-scope `*.html`, because some pages are reachable only from JS navigation.

### 7.2 Page families and detection

Run on the parsed DOM, in order:

| Family | Detection | 12.6 examples |
|---|---|---|
| **A. Legacy NVIDIA API reference** (DITA/Doxygen) | `article#contents` exists **and** (`dt.description` or `.member_name` exists, or `h2.topictitle2` exists) | `cuda-runtime-api/*`, `cuda-driver-api/*`, `debugger-api/*`, `curand/*` group pages, `libdevice-users-guide/*` |
| **B. Sphinx C/C++ domain API** | `div[itemprop=articleBody]` (or `div[role=main]`) contains `dl.cpp`, `dl.c` or `dt.sig.sig-object` | `cuda-math-api/cuda_math_api/*.html` |
| **C. Sphinx narrative** | `div[itemprop=articleBody]` or `div[role=main] .document` or `<meta name="generator" content="Docutils…">` | `cuda-c-programming-guide/index.html` (one 3.6 MB page, about 420 sections), `parallel-thread-execution/index.html`, `cublas/index.html`, every new multi-page 13.x guide |
| **D. Generic** | fallback | anything else |

Pages can mix families, e.g. Sphinx narrative pages that contain `dl.cpp` blocks. Apply C and B together: B's API entries become child nodes of the enclosing C section.

### 7.3 Main-content extraction

Content container, first match wins:
- A: `article#contents`
- B/C: `div[itemprop=articleBody]`, then `div[role=main]`, then `main`, then `article`
- D: `main`, then `article`, then `div[role=main]`, then `#content`, `.content`, `.body`; otherwise the `<body>` child element with the most text that isn't in an `<a>`.

Remove before conversion:
- `script`, `style`, `noscript`, `nav`, `header`, `footer`, `form`
- `.headerlink`, `a.headerlink`, `#breadcrumbs*`, `.wy-breadcrumbs`, `.rst-footer-buttons`, `#release-info`, `.related`, `.sphinxsidebar`, `.toc-backref`, `#resize-nav`, `#site-nav`, feedback widgets
- elements with `display:none`
- "Permalink to this headline" anchors, and `¶`/`#` glyphs inside headings

### 7.4 Node splitting

**Family C/D (narrative):** walk the content in document order.
- Each `section[id]` becomes a node, using the section's `id` as the anchor and its first `h1`–`h6` as the title. Without `section` elements, each heading `h1`–`h6` starts a node: the anchor is the heading `id`, or the `id`/`name` of an immediately preceding empty `<a>`/`<span>`, or a slug of the title as a fallback (mark it `synthetic_anchor=true`).
- Nesting follows section nesting or heading levels.
- Strip the section number prefix (`<span class="section-number">3.2.4. </span>`) from `title` and store it in `number`.
- A Sphinx page's top `<h1>` section is the page node's title. Single-page guides therefore become one page node with a deep section tree.

**Family A (legacy API):**
- The page node's title is the `h2.topictitle2` text, e.g. "6.5. Stream Management"; the number goes to `number`.
- Group by `h3.sectiontitle` / `h3.fake_sectiontitle` ("Functions", "Typedefs", "Enumerations", "Defines", "Variables", plus struct pages' member lists) as `section` nodes.
- Each `dt.description` entry with its anchor `a[name]` (e.g. `group__CUDART__MEMORY_1g85073372f776b4c4d5f89f7124b7bf79`) and its following `dd.description` becomes an `api` node. `signature` is the `dt`'s whitespace-normalised text. Its name comes from:
  1. the member summary list at the top of the page (`span.member_name a[href="#anchor"]` and `span.member_name_long_type a`, link text → anchor), which is the most reliable;
  2. otherwise the identifier right before the first `(` in the signature, or the last identifier for typedefs, enums and variables.
- `api_kind` comes from the enclosing `h3` group.
- **Enumerators:** inside an enum's `dd`, each `dt > span.enum-member-name-def` (e.g. `cudaErrorInvalidValue = 1`) plus its `dd` becomes an `api` node of kind `enumerator`. Its parent is the enum node; its anchor is the parent's anchor. Give it an internal ordinal so it has a unique ref; append `~<name>` to the anchor in the canonical ref, e.g. `...TYPES.html#group__CUDART__TYPES_1g...~cudaErrorInvalidValue`.
- **Struct pages** (`struct*.html`, `union*.html`): the page node is the struct (`api_kind=struct`, name from the title, e.g. `cudaDeviceProp`). Each member (`span.member_name a` → its `dt`/`dd` detail) becomes `api_kind=member` named `Struct::member`, also aliased `Struct.member`.
- **One-entity-per-page pages** (e.g. `libdevice-users-guide/__nv_fmaf.html`, title `h2.topictitle2` = "3.145. __nv_fmaf", body "Prototype: … Description: … Returns: …"): if a family-A page has no `dt.description` entries and its title (without the number) is a single identifier (`^[A-Za-z_]\w*$`), the page node itself becomes an `api` node (`api_kind=function`). Its symbol is the title. Its signature is the text after the "Prototype" label when that label is present.
- Pages listed in §7.6 as index pages become page nodes only.

**Family B (Sphinx C++ API):** each `dl.cpp`/`dl.c` (`function`, `struct`, `class`, `enum`, `enumerator`, `type`, `member`, `macro`, `var`) becomes an `api` node.
- Anchor: the `dt` `id` (e.g. `_CPPv45acosff`).
- Name: the text of `.sig-name.descname`, qualified with the enclosing class or struct.
- Signature: the `dt` text without the `¶`/headerlink.
- Body: the `dd`.
- Also register every alternative id on the `dt` (the `span[id]` children, e.g. `_CPPv35acosff`, `acosf__float`, `group__cuda__math__single_1ga63d...`) as anchor aliases, so links to any of them resolve.

**Narrative symbol extraction (family C).** Also create symbols, pointing at the section node, for:
- PTX instruction headings. A title matching `^(.*Instructions?):\s*(\S+)$` gives one symbol per `/`-separated part of the second group, with `api_kind=ptx-instruction`. Strip the headerlink glyph (U+F0C1) and `¶` first. Examples:
  - "Data Movement and Conversion Instructions: cp.async.bulk" → `cp.async.bulk`
  - "Asynchronous Multiply-and-Accumulate Instruction: wgmma.mma_async" → `wgmma.mma_async`
  - "Multiply-and-Accumulate Instruction: mma.sp/mma.sp::ordered_metadata" → `mma.sp` and `mma.sp::ordered_metadata`
  The 12.6 PTX ISA has about 166 such headings.
- **Declaration blocks.** A code block in a section titled "Synopsis" or "Prototype", or any code block whose non-empty lines are all C/C++ declarations ending in `;`, registers each declared function name (the identifier before `(`) as `api_kind=function`. The symbol points at the enclosing section, or at that section's **parent** when the section is titled "Synopsis", so `read` returns the description as well. Example: programming guide §7.22.1 "Synopsis" (id `warp-shuffle-synopsis`) declares `__shfl_sync`, `__shfl_up_sync`, `__shfl_down_sync` and `__shfl_xor_sync`, which point at `warp-shuffle-functions`. Skip blocks over 200 lines, and skip names shorter than 3 chars or that are C keywords.
- Function-like headings matching `^[A-Za-z_][\w<>:]*\(\)$`, e.g. `cublas<t>gemm()`. Register the heading name, and also every function name declared in the **first code block** of that section (regex over the `<pre>` text: identifiers followed by `(` that appear after a return type at line start, e.g. `cublasSgemm`, `cublasDgemm`, `cublasCgemm`, `cublasZgemm`, `cublasHgemm`).
- Every entry of `objects.inv` whose domain is `c:*` or `cpp:*` (except `cpp:functionParam` and `cpp:templateParam`): name to `uri` anchor. Also `std:label` entries as anchor aliases (`<name>` → `uri`).

**Long nodes.** If a node's own Markdown is over 12,000 tokens (for example a huge table), split it at block boundaries into continuation parts. These aren't separate nodes; they're read through cursors (§9.6).

### 7.5 Markdown conversion rules

Output must be compact, faithful and deterministic:

- Headings: `#`×level relative to the node being rendered (the requested node is `##`, children `###` and so on, capped at `######`). Include the number: `## 3.2.4 Shared Memory`.
- **Code blocks:** fenced. The language comes from the wrapper class `highlight-<lang>` (`cuda`, `c++`, `cpp`, `c`, `python`, `bash`, `console`, `text`, `ptx`) or the `pre` class (`pre screen` → `text`). Keep whitespace **exactly**. Strip Sphinx line-number columns and `<span class="gp">$ </span>` prompt-copy artefacts only when they sit inside a "copybutton" structure. Never wrap or reflow code.
- **Inline code:** `` `x` `` for `code`, `tt`, `span.pre`, `.literal`, `samp`, `kbd`. Merge adjacent `span.pre` fragments into one code span.
- **Tables:** GitHub-flavoured Markdown tables. For `rowspan`/`colspan`, expand by repeating the spanned cell's text. Cells containing block content (lists, code, paragraphs) are flattened with `<br>` between blocks. A table with no `thead` uses its first row as the header. If a table can't be represented (nested tables), emit an indented plain-text grid instead of dropping it.
- **Admonitions** (`div.admonition`, `.note`, `.warning`, `.attention`, `p.note`, the legacy `div.note`) become `> **Note:** …` / `> **Warning:** …`.
- **Deprecated:** legacy `dl.deprecated` or text starting "Deprecated", or Sphinx `.deprecated`, becomes `> **Deprecated:** …`, and the node's `deprecated` is set to true.
- **Definition lists** (legacy parameter tables `dl.table-display-params`, return-value lists): `- **name**: description`. Legacy API entries render in this order:
  `**Signature**` (fenced `c`), the brief, `**Parameters**`, `**Returns**`, a `**Description**` paragraph or paragraphs, notes, and `**See also**` (links).
- **Math:** keep MathJax TeX as `$…$` (inline) or `$$…$$` (display). Sphinx `span.math` contains `\(…\)`/`\[…\]`; convert the delimiters only.
- **Images:** `[image: <alt or caption or filename>]`. Figures: `[figure: <caption>]`. Never emit image URLs.
- **Links:**
  - Internal links (resolving to a node in the same source) become `[text](<compact ref>)`.
  - External links become `[text](absolute URL)`.
  - Links whose text equals their target, or that point to the current node, become plain text.
  - With `links: "none"` (tool option), keep the text only.
- Collapse runs of more than 2 blank lines. Trim trailing spaces. No HTML is left in the output except `<br>` inside table cells.
- `markdown` stored per node is its **own** content (excluding child nodes). Subtree rendering concatenates its own content with the rendered children.

Token estimate: `ceil(len(utf8 bytes)/4)`. Use this one function everywhere.

### 7.6 Index pages

These pages are mostly lists of links: legacy `functions.html`, `functions_*.html`, `annotated.html`, `modules.html`, `notices-header.html`, `genindex.html`, `contents.html`, and any page where more than 60 % of its text is link text. Mark them `is_index_page=true` and multiply their search score by 0.2. They're still readable and grep-able.

### 7.7 Symbol table

Table `symbols(name, name_lower, alias_of, node_id, api_kind, doc, source)`.

Add aliases:
- `Struct::member` ↔ `Struct.member`
- names with leading underscores stripped are **not** aliases (`__syncthreads` must be looked up as written)
- for C++ overloads, the plain name maps to every overload node
- PTX: the base mnemonic also maps (e.g. `cp.async.bulk.tensor` → also reachable through the prefix lookup for `cp.async.bulk`)

Lookup modes: `exact`, then `case-insensitive`, then `prefix`, then `fuzzy` (trigram similarity ≥ 0.4, or Damerau-Levenshtein ≤ 2 for names ≤ 20 chars). Results report which mode matched.

---

## 8. Index, cache and lifecycle

### 8.1 Cache location and layout

- Root: `--cache-dir`, otherwise `$CUDA_DOCS_MCP_CACHE`, otherwise `os.UserCacheDir()/cuda-docs-mcp` (`~/.cache/cuda-docs-mcp` on Linux, `%LocalAppData%\cuda-docs-mcp` on Windows).
- One directory per source: `<root>/<key>/`. `key` = `sha256(normalised base location + tls/auth-independent identity)[:16]`. Identity: the URL without userinfo, or the absolute real path of a local folder or archive.
- Files:
  - `index.sqlite` holds everything: docs, pages (with gzip-compressed raw HTML for **remote** sources only), nodes, FTS tables, symbols, links, http validators.
  - `meta.json` holds base, detected version, scheme, TLS state, `schema_version`, `parser_version`, timestamps, counts and build status.
- `schema_version` or `parser_version` mismatch:
  - remote sources re-parse from the stored raw HTML (no refetch) into a new DB file;
  - local sources re-read from disk.
  Bump `parser_version` whenever the extraction or conversion logic changes in a way that changes output.

### 8.2 SQLite schema (guideline; adjust if needed, but keep FTS5 and the fields)

```sql
CREATE TABLE docs(id TEXT PRIMARY KEY, title TEXT, kind TEXT, ord INTEGER, pages INTEGER, nodes INTEGER, symbols INTEGER, tokens INTEGER);
CREATE TABLE pages(path TEXT PRIMARY KEY, doc TEXT, title TEXT, family TEXT, is_index INTEGER, etag TEXT, last_modified TEXT, fetched_at INTEGER, raw_gz BLOB, status TEXT);
CREATE TABLE nodes(id INTEGER PRIMARY KEY, doc TEXT, page_path TEXT, anchor TEXT, kind TEXT, api_kind TEXT, title TEXT, number TEXT,
  breadcrumb TEXT, level INTEGER, parent_id INTEGER, ord INTEGER, markdown TEXT, tokens_own INTEGER, tokens_subtree INTEGER,
  signature TEXT, brief TEXT, deprecated INTEGER, is_index INTEGER, UNIQUE(page_path, anchor));
CREATE TABLE anchor_alias(page_path TEXT, alias TEXT, node_id INTEGER, PRIMARY KEY(page_path, alias));
CREATE TABLE symbols(name TEXT, name_lower TEXT, node_id INTEGER, api_kind TEXT, doc TEXT, is_alias INTEGER);
CREATE INDEX symbols_name ON symbols(name); CREATE INDEX symbols_lower ON symbols(name_lower);
CREATE TABLE links(from_node INTEGER, to_node INTEGER, to_url TEXT, text TEXT);
CREATE VIRTUAL TABLE nodes_fts USING fts5(title, breadcrumb, idents, body, tokenize="unicode61 tokenchars '_'", content='', contentless_delete=1);
```

**`idents` column.** For each node, collect identifier-like tokens from the title, signature, inline code and code blocks (regex `[A-Za-z_][A-Za-z0-9_]*(?:(?:\.|::)[A-Za-z_][A-Za-z0-9_]*)*`). Store each in three forms: (a) as-is, with `.` and `::` replaced by `_` (`cp_async_bulk`, `cudaDeviceProp_sharedMemPerBlock`); (b) split into camelCase and underscore/dot parts (`cuda memcpy async`, `cp async bulk`); (c) lowercase. Apply the **same** transformation to identifier-like query terms at query time.

If `contentless_delete` isn't supported by the SQLite version you pin, use a normal external-content FTS table instead.

### 8.3 Ranking

Score with `bm25(nodes_fts, 10.0, 3.0, 6.0, 1.0)` (title, breadcrumb, idents, body), then apply these multipliers:
- ×3.0 if the query (trimmed) exactly equals a symbol name of the node, and ×1.5 if it equals the node title (case-insensitive)
- ×0.2 for index pages
- ×0.7 for deprecated nodes
- ×0.85 for `page` nodes that have children (so the most specific section wins over the page wrapper)

**Query parsing:**
- Quoted phrases become FTS phrases.
- Bare terms are ANDed. If there are 0 results, retry with OR and say so in the output ("no results for all terms; showing results matching any term").
- FTS5 special characters in user input are escaped. **A user query must never cause an FTS syntax error.**

Deduplicate: if a node and its parent both match, keep both only if the parent's own text also matches. Otherwise keep the child.

### 8.4 Lifecycle and concurrency

- **Startup:**
  1. Parse config and resolve sources. This is cheap: no network calls before the MCP handshake.
  2. Start the MCP server immediately. The `initialize` response must arrive in under 300 ms regardless of cache state.
  3. In a background goroutine, for each source: open the existing index if it's valid. Then:
     - remote source with no index → full build
     - local folder → compute a fingerprint (count, total size and max mtime of in-scope files) and rebuild incrementally if it changed
     - archive → fingerprint is size + mtime + sha256 of the first and last 1 MiB
     - stale remote index (§8.5) → incremental refresh in the background while the old index keeps serving
- **Atomic builds:** build into `index.sqlite.tmp-<pid>`, then rename over `index.sqlite`. Readers hold their connection; on Windows, where rename over an open file fails, readers reopen after the swap through a generation counter checked before each query. Use a WAL-mode DB for incremental refreshes in place.
- **Cross-process locking:** several agent sessions may start the server at once. Use `<key>/build.lock` (gofrs/flock).
  - Only the lock holder builds.
  - Other processes use any existing index read-only and poll every 5 s for a finished build: `meta.json` `build_id` changes.
  - If no index exists yet, non-builders serve on-demand reads only (below) and report status `building (by another process)`.
- **On-demand reads while building:** if `read` targets a page that isn't indexed yet, fetch and parse that one page synchronously (remote: one HTTP GET; local: one file), insert it, and serve it.
- **Search while building:** results come from the indexed subset, and the output starts with `⚠ Index for <source> is building: <done>/<total> pages (<pct>%). Results may be incomplete.` If the source has less than 25 % indexed, the first `search` call waits up to 20 s for progress before answering.
- **Shutdown:** on stdin EOF or SIGINT/SIGTERM, cancel crawls, commit the current batch, keep the partial tmp DB as `index.sqlite.partial`, and exit within 2 s. On the next start, resume from the partial DB: pages already present (validated by ETag/mtime) aren't refetched.

### 8.5 Freshness

- Local folder and archive: always checked at startup with the fingerprint.
- `official` (latest): stale after `max_age` (default **7 days**). Refresh in the background with conditional requests.
- `official:<ver>` and mirrors: never stale by default (`max_age: 0`). Refresh manually with the `refresh` tool or the `index --refresh` CLI.

---

## 9. MCP interface

### 9.1 Server metadata

- `serverInfo.name`: `cuda-docs-mcp`; `version` is the build version (ldflags).
- `instructions` (sent in the `initialize` result) must be exactly this text, with `{SOURCES}` filled in as `name (version, kind)` entries:

```
CUDA documentation server. Sources: {SOURCES}.
Workflow: (1) For a known API name use lookup_api (functions, types, enums/error codes, struct members, PTX instructions).
(2) For concepts use search; results give refs. (3) Read a ref with read; long sections return an outline of child refs
plus a cursor - read children or pass the cursor to continue. (4) Use get_toc to browse a guide, grep for exact strings or
regexes, links to follow "see also"/backlinks, compare to diff an API or section across versions.
Refs look like "12.6:cuda-c-programming-guide/index.html#shared-memory" or "api:cudaMemcpyAsync"; any ref, docs URL or
relative path is accepted wherever a ref is expected. Omit `source` to use the default ({DEFAULT}).
```

- Capabilities: tools only. The prompts and resources capabilities aren't declared in v1.
- All tools return **text content only** (one `TextContent` block, Markdown). There's no `structuredContent`, to save tokens. On a usage error, return a tool result with `isError: true` and a single helpful message: what was wrong, plus the closest valid alternatives. Never return a protocol error for bad user input.
- Tool annotations: every tool `readOnlyHint: true`, except `refresh` (`readOnlyHint: false`, `idempotentHint: true`). All tools are `openWorldHint: false`.

### 9.2 Common parameters and output conventions

- `source` (string, optional): a source name, or `all` where documented. Default: the default source.
- `max_tokens` (int, optional): the output budget. Default and maximum vary by tool. Clamp to the maximum silently.
- Every list output ends with a footer when more results exist: `More results: call again with offset=<n>` (or `cursor="<c>"`).
- The first line of every `search`, `lookup_api`, `get_toc` and `grep` output identifies the source and version when more than one source is configured, e.g. `[12.6]`.
- Never put raw HTML in output.
- Breadcrumbs are joined with ` › ` and truncated in the middle with `…` to 120 chars.

### 9.3 Tool: `list_sources`

**Description (verbatim):** "List configured CUDA documentation sources with version, location, index status and size. Call this first if unsure which versions are available."

Input: none.

Output example:
```
Sources (default: 12.6)
- 12.6  local folder ./CUDA_12.6.0_docs  version 12.6.0  index: ready  docs 66 · pages 1,804 · sections 18,950 · api symbols 11,230 · built 2026-12-09 11:52
- latest  https://docs.nvidia.com/cuda/  version 13.5  index: building 412/1,530 pages (27%)  tls: verify
- mirror  https://10.0.0.5:8443/cuda/  version 12.4.1  index: ready  tls: insecure (auto-fallback: x509: certificate signed by unknown authority)
```
(The counts shown are examples, not requirements.)

### 9.4 Tool: `list_docs`

**Description:** "List the guides and API references in a CUDA docs source (id, title, kind, size). Use the id as `doc` in other tools."

| Param | Type | Default | Notes |
|---|---|---|---|
| `source` | string | default | |
| `filter` | string | — | case-insensitive substring over id and title |

Output: one line per doc, ordered as on the source's landing page:
`cuda-runtime-api — CUDA Runtime API [api-reference] · 108 pages · 2,950 symbols · ~1.9M tokens`

### 9.5 Tool: `search`

**Description:** "Full-text search over CUDA documentation sections and API entries (BM25, identifier-aware). Returns ranked refs with breadcrumbs and snippets. Use quotes for phrases. For an exact API name prefer lookup_api."

| Param | Type | Default | Notes |
|---|---|---|---|
| `query` | string | required | |
| `source` | string | default | `all` searches every source; results are then tagged by source |
| `docs` | string[] | all | restrict to doc ids |
| `kind` | `any`\|`section`\|`api` | `any` | |
| `limit` | int | 10 | max 50 |
| `offset` | int | 0 | |
| `include_deprecated` | bool | true | when false, excludes deprecated nodes |

Output per hit (compact):
```
1. [api·function] cudaMemcpyAsync — CUDA Runtime API › Memory Management   (~1.1k tok)
   ref: api:cudaMemcpyAsync
   cudaError_t cudaMemcpyAsync(void* dst, const void* src, size_t count, cudaMemcpyKind kind, cudaStream_t stream = 0)
   …Copies count bytes from the memory area pointed to by src to the memory area pointed to by dst…
```
- Snippets: FTS5 `snippet()` (or equivalent) on `body`, about 160 chars, with matches marked by `…` boundaries only. No ANSI or HTML highlighting.
- API hits show `signature` (one line, truncated to 200 chars) instead of the first snippet line.
- Total output is capped at about 3,500 tokens; drop trailing hits beyond that and point to `offset`.

### 9.6 Tool: `read`

**Description:** "Read a documentation node (page, section or API entry) as Markdown. Accepts a ref, `api:<name>`, a docs URL or a relative path. Long content returns the section's own text plus an outline of child refs and a cursor to continue."

| Param | Type | Default | Notes |
|---|---|---|---|
| `ref` | string | required unless `cursor` is given | any accepted ref form (§6.3) |
| `source` | string | default | used when the ref has no source |
| `mode` | `auto`\|`full`\|`own`\|`outline` | `auto` | see below |
| `max_tokens` | int | 6000 | max 20000 |
| `cursor` | string | — | continue a previous read; other params are ignored except `max_tokens` |
| `links` | `compact`\|`none` | `compact` | |

Modes:
- `own`: only the node's own content (no children).
- `outline`: the node's header plus its child tree (titles, refs and token sizes, two levels deep). No body text.
- `full`: the subtree in document order, paginated linearly with the cursor.
- `auto`: if `tokens_subtree ≤ max_tokens`, same as `full`. Otherwise output the node's own content, plus a `### Contents` list of direct children (title, ref, ~tokens), plus `cursor` for linear continuation through the subtree.

Output header (always):
```
# <number> <title>
<breadcrumb>  ·  ref: <canonical ref>  ·  ~<tokens_subtree> tok  ·  source <name> (<version>)
[prev: <ref>] [next: <ref>] [parent: <ref>]
```
Then the body. If truncated, end with `--- truncated: <shown>/<total> tok. Continue: read(cursor="<c>")`. Cursors are opaque base64 of `{source, node_id, offset_in_rendered_subtree, mode, build_id}`. If `build_id` changes, re-resolve by node `(page_path, anchor)` and continue at the nearest block boundary.

`api:<name>` with several matches:
- if their combined size is ≤ max_tokens, render all of them separated by `---`;
- otherwise list the matches (`[doc] signature — ref`) and ask the caller to pick one.

Split pages only at block boundaries (paragraph, list, code block, table row group). **Never split inside a code block** unless that single block alone exceeds the budget; then split at line boundaries and reopen the fence.

### 9.7 Tool: `lookup_api`

**Description:** "Look up CUDA API symbols by name: runtime/driver functions, types, enums and error codes, struct members (Struct::member), math intrinsics, library functions (cuBLAS etc.) and PTX instructions. Exact match first, then case-insensitive, prefix and fuzzy."

| Param | Type | Default | Notes |
|---|---|---|---|
| `name` | string | required | supports a trailing `*` for an explicit prefix |
| `source` | string | default | `all` allowed |
| `docs` | string[] | all | |
| `kind` | string | any | an `api_kind` value |
| `limit` | int | 20 | max 100 |
| `detail` | `auto`\|`brief`\|`full` | `auto` | |

Output:
- `auto`: when exactly one node matches exactly and its size is ≤ 2,500 tokens, include its full rendered Markdown, the same as `read` mode `own` for that node, which already contains signature, params, returns and description. Otherwise give a list:
  `- cudaMemcpyAsync [function] cuda-runtime-api › Memory Management — Copies data between host and device. — api:cudaMemcpyAsync`
- The first line says how it matched: `exact match`, `case-insensitive match`, `prefix matches (12)` or `no exact match; closest: …`.

### 9.8 Tool: `get_toc`

**Description:** "Show the table of contents of a guide or a subtree, with refs and approximate token sizes, to plan what to read."

| Param | Type | Default | Notes |
|---|---|---|---|
| `doc` | string | — | doc id; one of `doc` or `ref` is required |
| `ref` | string | — | root the TOC at this node |
| `source` | string | default | |
| `depth` | int | 2 | max 6 |
| `include_api` | bool | false | include `api` nodes (can be thousands) |
| `max_tokens` | int | 4000 | max 15000 |

Output: an indented tree. One line per node: `<number> <title> — <compact ref> (~<tokens_subtree>)`. If it's over budget, reduce depth automatically and say `(depth reduced to N to fit; request a subtree with ref=…)`.

### 9.9 Tool: `grep`

**Description:** "Exact or regex search over the Markdown text of the docs, for strings BM25 search handles poorly (error strings, flags like -arch=sm_90a, code fragments). Returns matching lines with context and refs."

| Param | Type | Default | Notes |
|---|---|---|---|
| `pattern` | string | required | |
| `regex` | bool | false | Go RE2 syntax |
| `case_sensitive` | bool | false | |
| `source` | string | default | `all` allowed |
| `docs` | string[] | all | |
| `context_lines` | int | 1 | max 5 |
| `limit` | int | 30 | matching lines; max 200 |
| `offset` | int | 0 | |

Behaviour:
- Scan node Markdown in document order, using parallel workers.
- For a literal pattern, use an FTS pre-filter when the pattern contains at least one token of three or more characters; it's only an optimisation and must not change results.
- Group the output by node: the `ref` line, then `L<n>:` lines with context.
- Time budget: 5 s. If exceeded, return partial results marked `⚠ grep stopped after 5s; narrow with docs=[…]`.
- An invalid regex returns `isError` with the RE2 error message.

### 9.10 Tool: `links`

**Description:** "Show outgoing links from a node (resolved to refs) and/or backlinks — which sections link to it. Useful for 'See also' chains and finding where an API is discussed."

| Param | Type | Default | Notes |
|---|---|---|---|
| `ref` | string | required | |
| `source` | string | default | |
| `direction` | `out`\|`in`\|`both` | `both` | |
| `limit` | int | 50 | max 200 |

Output: `Outgoing (n):` then `- <text> → <compact ref | URL>`; `Incoming (n):` then `- <breadcrumb> — <compact ref>`. Deduplicate by target.

### 9.11 Tool: `compare`

**Description:** "Compare documentation between two sources (e.g. CUDA 12.6 vs 13.5): diff one API entry or section, or list API symbols added/removed/deprecated in a doc."

| Param | Type | Default | Notes |
|---|---|---|---|
| `from_source` | string | required | |
| `to_source` | string | required | |
| `target` | string | — | a ref, an `api:<name>` or a bare symbol name. If omitted, `doc` is required and the mode is `api_changes`. |
| `doc` | string | — | for `api_changes` |
| `mode` | `auto`\|`diff`\|`api_changes` | `auto` | |
| `max_tokens` | int | 6000 | max 20000 |

Matching a target in the other source, first match wins:
1. symbol name
2. same `page_path#anchor`
3. same doc and breadcrumb+title (normalised: lowercase, numbers stripped)
4. best title similarity ≥ 0.6 within the doc's alias family

Built-in doc alias families (extend as needed): `{cuda-c-programming-guide, cuda-programming-guide}`.

Output:
- `diff`: a header naming both matched refs, then a **unified diff** of the rendered `own` Markdown with 3 lines of context. Show `Signature changed:` first when the signature differs. Report `identical` if equal.
- `api_changes`: three lists, `Added (n)`, `Removed (n)` and `Newly deprecated (n)`, plus `Signature changed (n)` showing the old and new signatures.

### 9.12 Tool: `refresh`

**Description:** "Re-index a source (incremental by default). Use only if docs changed or the index looks wrong."

| Param | Type | Default |
|---|---|---|
| `source` | string | default |
| `full` | bool | false (`true` discards the cache and refetches everything) |

It returns immediately: `Refresh started for <source>; check list_sources for progress.` If a build is already running, it says so instead.

---

## 10. CLI and configuration

### 10.1 Commands

```
cuda-docs-mcp [serve] [flags]          # default: run the MCP server on stdio
cuda-docs-mcp index [flags]            # build/refresh indexes for configured sources, print progress to stderr, exit
cuda-docs-mcp call <tool> '<json-args>' [flags]   # run one tool in-process (after ensuring index) and print its text output to stdout
cuda-docs-mcp sources [flags]          # same output as list_sources
cuda-docs-mcp version
```

`call` exists for debugging and tests. It builds or loads the index synchronously first.

### 10.2 Flags (all commands)

| Flag | Env | Meaning |
|---|---|---|
| `--source [NAME=]LOCATION` (repeatable) | `CUDA_DOCS_SOURCES` (`;`-separated) | add a source |
| `--default-source NAME` | `CUDA_DOCS_DEFAULT_SOURCE` | |
| `--config PATH` | `CUDA_DOCS_CONFIG` | JSON config (below) |
| `--cache-dir PATH` | `CUDA_DOCS_MCP_CACHE` | |
| `--insecure` | `CUDA_DOCS_INSECURE=1` | TLS insecure for all sources |
| `--ca-cert PATH` | `CUDA_DOCS_CA_CERT` | extra CA bundle (PEM) for all sources |
| `--proxy URL` / `--no-proxy` | standard proxy env vars | |
| `--header 'K: V'` (repeatable) | — | extra header for all remote sources |
| `--concurrency N`, `--rate N` | — | override crawl politeness |
| `--max-pages N` | — | cap on pages per source (default 50,000) |
| `--max-age DURATION` | — | staleness for remote sources (`0` = never) |
| `--no-index-on-start` | — | don't build in the background; build only when a tool needs the index |
| `--log-level debug\|info\|warn\|error` | `CUDA_DOCS_LOG_LEVEL` | default `info` |
| `--log-file PATH` | — | also log to a file |

Precedence: flags, then environment, then config file, then defaults. Sources from flags and environment are **added** to config sources. The default source is `--default-source`, otherwise the first source listed.

### 10.3 Config file

```json
{
  "default_source": "12.6",
  "cache_dir": "~/.cache/cuda-docs-mcp",
  "sources": [
    { "name": "12.6", "location": "./CUDA_12.6.0_docs" },
    { "name": "latest", "location": "official" },
    {
      "name": "mirror",
      "location": "10.0.0.5:8443/cuda/",
      "tls_mode": "auto",
      "ca_cert": "/etc/ssl/internal-ca.pem",
      "basic_auth": { "user": "${MIRROR_USER}", "password": "${MIRROR_PASS}" },
      "bearer_token": "${MIRROR_TOKEN}",
      "headers": { "X-Team": "gpu" },
      "proxy": "http://proxy.corp:3128",
      "concurrency": 8,
      "rate_per_sec": 0,
      "max_age": "0"
    }
  ]
}
```

Unknown keys produce a warning, not an error.

### 10.4 Example MCP client registration (for the README)

```bash
claude mcp add cuda-docs -- /usr/local/bin/cuda-docs-mcp --source 12.6=/data/CUDA_12.6.0_docs --source latest=official
```
```json
{ "mcpServers": { "cuda-docs": { "command": "/usr/local/bin/cuda-docs-mcp",
  "args": ["--source", "mirror=https://10.0.0.5:8443/cuda/", "--insecure"] } } }
```

---

## 11. Logging and diagnostics

- Use structured `slog` text to stderr. Log at `info` level: source resolution, TLS fallback, build start and finish with counts and duration, and errors.
- Log progress at most once every 5 s during builds.
- Never log credentials, `Authorization` headers or full URLs that contain userinfo.
- On build failure, keep the previous index, set `meta.json` `last_error`, and show it in `list_sources`.

---

## 12. Security and robustness

- **Local paths:** resolve every page path against the base and reject anything that escapes it (`..`, symlinks pointing outside). This also applies to refs given by the agent.
- **Archives:** reject entries with absolute paths or `..` (zip-slip). Cap total uncompressed bytes read at 4 GiB and per-entry size at 64 MiB.
- **HTML parsing must never panic:** recover per page, log it, mark the page `status=error` and continue.
- **Untrusted content:** doc content is returned as data. The server never acts on content, never executes JS and never fetches images.
- **Bounded memory:** process pages in a streaming pipeline (fetch workers, then parse workers, then a single writer with batched transactions of about 200 pages). Target < 600 MB peak RSS while building the full 12.6 corpus and < 200 MB when idle.

---

## 13. Performance targets (measured on the 12.6 fixture, 8-core x64, SSD)

| Operation | Target |
|---|---|
| MCP `initialize` response | < 300 ms, cold or warm |
| Full index build, local 12.6 folder | < 120 s |
| Full index build, local 12.6 zip | < 150 s |
| Opening a warm index at startup | < 500 ms |
| `search` (warm) | p95 < 200 ms |
| `lookup_api` | p95 < 30 ms |
| `read` | p95 < 80 ms |
| `grep` literal over the whole corpus | < 3 s |
| Cache size for 12.6 (local, no raw HTML) | < 400 MB |

Benchmarks live in `bench_test.go` (skipped when the fixture is absent). Missing a target by less than 2× is acceptable; log it in `DECISIONS.md`.

---

## 14. Repository layout

```
cmd/cuda-docs-mcp/main.go        # flag parsing, subcommands, version via ldflags
internal/config/                 # flags/env/json merge, source location parsing (§4)
internal/fetch/                  # Source interface: List/Open for local dir, archive (zip/tar*), HTTP (§5)
internal/crawl/                  # discovery, scope rules, seeds (objects.inv, searchindex.js, htmlFileList.js)
internal/parse/                  # family detection, content extraction, node splitting, symbol extraction
internal/markdown/               # HTML→Markdown rules (§7.5)
internal/index/                  # sqlite schema, writer, FTS queries, ranking, grep, symbols, links, cache/lock/lifecycle
internal/refs/                   # ref parsing/formatting/resolution (§6.3)
internal/tools/                  # one file per MCP tool; output formatting
internal/server/                 # MCP wiring (go-sdk), instructions text
testdata/                        # small committed fixtures (see §15.1) + golden outputs
scripts/make-fixtures.sh         # regenerates testdata/ from ./CUDA_12.6.0_docs
test/docker/                     # docker-compose e2e for mirrors
.github/workflows/ci.yml, release.yml
README.md, DECISIONS.md, SPEC.md, .gitignore (must include CUDA_12.6.0_docs/, dist/)
```

`internal/fetch` exposes one interface so local, archive and HTTP sources are interchangeable:
```go
type Source interface {
    Name() string
    Base() string                                   // display form, no credentials
    Get(ctx context.Context, relPath string) (Page, error) // Page{Body []byte, ContentType, ETag, LastModified, FinalPath}
    List(ctx context.Context) ([]string, error)     // in-scope pages; HTTP returns nil (crawl instead)
}
```

---

## 15. Testing

All tests must be runnable with `go test ./...`. Gated suites skip themselves with a clear message when their prerequisite is missing.

### 15.1 Unit tests (always run; use committed `testdata/` only)

Write `scripts/make-fixtures.sh` to copy and **trim** representative pages from `./CUDA_12.6.0_docs` into `testdata/cuda-mini/`, keeping total size under 1.5 MB. Keep enough of each page that the parser paths are exercised:
- the root `index.html` (doc list)
- `cuda-c-programming-guide/index.html`, cut to the first 3 top-level sections plus the `shared-memory` and `warp-shuffle-functions` sections, with `objects.inv`, `VERSION` and `project.json`
- `cuda-runtime-api/group__CUDART__STREAM.html`, `group__CUDART__MEMORY.html` (trimmed so `cudaMemcpyAsync` remains), `group__CUDART__TYPES.html` (trimmed so the `cudaError` enum with `cudaErrorInvalidValue` remains), `structcudaDeviceProp.html`, `functions.html`
- `cuda-math-api/cuda_math_api/group__CUDA__MATH__SINGLE.html` (trimmed), plus that doc's `objects.inv`
- `parallel-thread-execution/index.html`, trimmed to keep the `data-movement-and-conversion-instructions-cp-async-bulk` section
- `cublas/index.html`, trimmed to keep the `cublas-t-gemm` section
- `search/htmlFileList.js`, trimmed to the pages kept

Also create `testdata/cuda-mini.zip` and `testdata/cuda-mini.tar.gz` from the same tree, with an extra top-level folder (to test root auto-detection).

Required unit tests:
1. **FTS5 smoke test** (§3): create an FTS5 table, insert, `MATCH` and `bm25()`.
2. **Source location parsing:** every row of §4.1, including `10.0.0.5:8080/cuda`, `[::1]:8443`, `official:12.6`, a Windows path in table-driven tests (logic only), and an archive path.
3. **objects.inv parser:** decodes the 12.6 programming guide inventory. Expected counts: 461 entries; `cuda-math-api` has 4,581 entries, of which `cpp:function` = 1,172 (verified on the real files; the mini fixtures may differ). Expands `$` and `-`.
4. **Family detection:** each fixture page maps to the expected family.
5. **Node splitting:**
   - The programming guide's `shared-memory` and `warp-shuffle-functions` anchors exist with the correct titles and numbers.
   - The legacy STREAM page yields `api` nodes for `cudaStreamCreateWithPriority` and `cudaStreamAddCallback` with signatures.
   - The TYPES page yields an `enumerator` `cudaErrorInvalidValue` whose parent is the `cudaError` enum.
   - `cudaDeviceProp::sharedMemPerBlock` exists.
   - Math SINGLE yields `acosf` with anchor `_CPPv45acosff` and alias `acosf__float`.
   - PTX yields symbol `cp.async.bulk`.
   - The programming guide yields `__shfl_sync` pointing at `warp-shuffle-functions`.
   - cuBLAS yields symbols `cublas<t>gemm`, `cublasSgemm` and `cublasDgemm`, all pointing at `cublas-t-gemm`.
6. **Markdown golden tests:** `testdata/golden/*.md` for 6+ nodes: a narrative section with a code block, a table with rowspan, a note admonition, a legacy API function, a Sphinx C++ function and an enum. Use `go test -update` to regenerate. Review the diffs by eye before committing.
7. **Ref resolution:** all six input forms in §6.3, plus the nearest-match error message.
8. **Search ranking** (on the mini index):
   - `cudaMemcpyAsync` → hit #1 is the API node.
   - `shared memory bank conflicts` → a node under `shared-memory` is in the top 3.
   - `memcpy async` → `cudaMemcpyAsync` in the top 5 (identifier splitting).
   - `"warp shuffle"` → `warp-shuffle-functions` in the top 3.
   - `cp.async.bulk` → the PTX section is #1.
   - A query with FTS syntax characters (`foo" OR (bar*`) doesn't error.
9. **Read pagination:** a cursor walk over the whole mini programming guide reproduces the exact `full` rendering when concatenated; never splits inside a code fence (except the oversize case); `auto` mode returns a Contents list when the subtree exceeds the budget.
10. **Lookup modes:** exact, case-insensitive (`CUDAMEMCPYASYNC`), prefix (`cudaStream*`), fuzzy (`cudaMemcpyAsyn`).
11. **Grep:** literal, regex, case sensitivity, context, invalid-regex error.
12. **Compare:** build two mini indexes, where the second is a modified copy with one signature changed, one function removed and one added; check the `diff` and `api_changes` outputs.
13. **Archive sources:** zip and tar.gz give the same node set as the folder; zip-slip entries are rejected.
14. **HTTP / TLS** (in-process with `httptest`, serving `testdata/cuda-mini`):
   - plain HTTP on `127.0.0.1:<port>`, using the scheme-less location `127.0.0.1:<port>` (https attempt fails, http works)
   - `httptest.NewTLSServer` (self-signed): `auto` falls back to insecure and the status reports it; `verify` fails with a clear error; `verify` + `ca_cert` (the test server's cert written to PEM) succeeds
   - a cert generated in-test that is **expired**, and one for the **wrong hostname** (IP SAN missing): `auto` succeeds
   - a server limited to `tls.VersionTLS10`/`TLS11` (`MaxVersion`): `auto`/`insecure` succeed
   - basic auth (401 without credentials, 200 with); bearer; custom header
   - an explicit proxy: a minimal in-test forward proxy (handles `CONNECT` and absolute-URI GET) and assert that requests went through it
   - an off-host redirect doesn't leak `Authorization`
   - 503 then 200 retries; `Retry-After` honoured
   - a mirror page with absolute `https://docs.nvidia.com/cuda/...` links: remapped to the mirror, and **zero** requests to nvidia.com (inject a transport that fails the test on any other host)
15. **MCP end-to-end:** start the built binary as a subprocess with the go-sdk client over its command transport, pointed at `testdata/cuda-mini`. Run `initialize` (assert the instructions text is present and the response comes in < 300 ms), `tools/list` (all 10 tools with schemas) and a call to each tool. Also assert that **stdout carries only valid JSON-RPC frames**.
16. **Concurrency:** two server processes on the same cache dir with an empty cache: exactly one builds, the other serves on-demand reads and then picks up the finished index.

### 15.2 Integration: full local fixture (`CUDA_DOCS_FIXTURE`, default `./CUDA_12.6.0_docs`; skipped if missing)

- Index the full folder. Assert:
  - docs ≥ 55 (the archive has 59 doc folders; a few may be stubs)
  - version `12.6`
  - symbols include `__nv_fmaf` (libdevice), `cudaMemcpyAsync`, `cuMemAlloc` (driver API), `__shfl_sync`, `cublasSgemm`, `cufftPlan1d`, `curandCreateGenerator`, `nvrtcCompileProgram`, `cudaErrorInvalidValue`, `cudaDeviceProp::sharedMemPerBlock`, `cp.async.bulk`, `wgmma.mma_async`
  - `read api:cudaMemcpyAsync` includes "Parameters" and "stream"
  - every page in `search/htmlFileList.js` is indexed (654)
  - no page has status `error`; if some legitimately can't parse, list them in `DECISIONS.md` with the reason
- Every internal link resolves for ≥ 98 % of links. Write a report of the unresolved ones to the test log.
- Run the §13 benchmarks.
- Golden "agent tasks". Each must be answerable with ≤ 4 tool calls; assert the expected ref shows up:
  1. "What does cudaStreamNonBlocking do?" → `lookup_api cudaStreamNonBlocking` or `search` finds a runtime-API stream node.
  2. "Max shared memory per block on compute capability 9.0" → `search` returns a node in the programming guide's features/technical-specifications area or `compute-capability-9-0`.
  3. "Syntax of mma.sync in PTX" → `lookup_api mma` with prefix finds PTX `mma*` instructions.
  4. "nvcc flag for relocatable device code" → `grep -rdc` or `search relocatable device code` finds `cuda-compiler-driver-nvcc`.

### 15.3 Docker e2e (`CUDA_DOCS_DOCKER=1`; skipped otherwise)

`test/docker/docker-compose.yml` with:
- `nginx` serving `testdata/cuda-mini` on **HTTPS with a self-signed cert** at `127.0.0.1:18443` and plain **HTTP** at `127.0.0.1:18080`
- the same server behind **basic auth** at `:18444`
- `squid` (or `ubuntu/squid`) proxy at `:13128`

The test builds the binary, runs `cuda-docs-mcp call search '{"query":"cudaMemcpyAsync"}' --source https://127.0.0.1:18443/` (no flags: `auto` must handle the bad cert), then repeats with HTTP, with basic auth through config `${ENV}` expansion, and through the proxy (`--proxy http://127.0.0.1:13128`). It asserts the API hit each time.

### 15.4 Live tests (`CUDA_DOCS_LIVE=1`; skipped otherwise; never in default CI)

- `--source official:12.6.0`: a **bounded** crawl (`--max-pages 200`) succeeds, the version is detected as 12.6.0 and the reads look structurally like the local fixture's.
- `--source official`: `list_docs` works and the version is ≥ 13. Read `cuda-programming-guide/index.html` (13.x has a **multi-page** Sphinx guide with paths like `02-basics/intro-to-cuda-cpp.html`); the TOC must show the multiple pages in the right order.
- Politeness limits are respected (assert through a transport wrapper that counts concurrency).

---

## 16. Build, CI and release

- `Makefile`:
  - `build` (host)
  - `build-all` → `dist/cuda-docs-mcp-linux-amd64` and `dist/cuda-docs-mcp-windows-amd64.exe`
  - `test`
  - `test-integration` (sets `CUDA_DOCS_FIXTURE`)
  - `test-docker`
  - `fixtures`
  - `lint` (`go vet` + `staticcheck` if available)
- Build flags: `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)"`, where `VERSION` comes from `git describe --tags --always --dirty`.
- `.github/workflows/ci.yml` runs on push and PR, on `ubuntu-latest` with `actions/setup-go` and `go-version-file: go.mod`: `go vet ./...`, `go test ./...` (unit plus in-process HTTP/TLS tests; gated suites skip), and `make build-all`. It uploads the two binaries as workflow artifacts. A second job runs `go test ./...` on `windows-latest` (catches path, lock and rename issues).
- `.github/workflows/release.yml` runs on tag `v*`: run unit tests, build both targets, package `cuda-docs-mcp_<ver>_linux_amd64.tar.gz` and `cuda-docs-mcp_<ver>_windows_amd64.zip` (each with the binary, README and LICENSE if present), generate `SHA256SUMS`, and create a GitHub Release with those assets using `gh release create` and `GITHUB_TOKEN` (`permissions: contents: write`).
- Linux binary: statically linked; check with `file` / `ldd` in CI, which must say "statically linked" or "not a dynamic executable".
- The README covers: what it is, install (download release), quick start for Claude Code, a source syntax table, TLS/auth/proxy options, the tool list with one-line descriptions, cache location and refresh, and troubleshooting.

---

## 17. Acceptance criteria (definition of done)

1. `make build-all` produces a static Linux x64 binary and a Windows x64 `.exe`. CI and release workflows exist and pass on GitHub Actions (or, if no remote is configured, pass locally with `act` or by running each step manually; note this in `DECISIONS.md`).
2. All of §15.1 passes on Linux and Windows CI runners. §15.2 passes locally with the 12.6 fixture. §15.3 passes locally with Docker.
3. With no arguments, the binary serves `latest=official`. The §15.4 live tests pass when run manually.
4. All 10 tools exist with the names, parameters, descriptions and output formats in §9.
5. A self-signed/expired/wrong-host/TLS1.0 HTTPS mirror at an `IP:port` works with **no extra flags** (`auto`), and over plain HTTP via a scheme-less location.
6. stdout is clean MCP. `initialize` < 300 ms, cold.
7. Cache, locking and atomic rebuild work with two simultaneous processes. Restarting after an interrupted build resumes it.
8. `README.md` and `DECISIONS.md` are complete.

---

## 18. Milestones (implement in this order)

1. **Skeleton:** module, `main`, config and location parsing, the FTS5 smoke test, the go-sdk stdio server with a `list_sources` stub, the e2e harness (§15.1 #15 skeleton) and CI.
2. **Local ingestion:** the folder source, page discovery and seeds, family detection, node splitting, Markdown conversion and the fixtures script. Golden tests.
3. **Index:** schema, writer, symbols, links, FTS ranking, and cache dir/meta/fingerprint/lock/atomic swap.
4. **Tools:** `list_docs`, `search`, `read`, `lookup_api`, `get_toc`, then `grep`, `links`, `compare`, `refresh`. The `call` subcommand.
5. **Archives:** zip, tar, gz, xz, zst, with root auto-detection.
6. **HTTP sources:** crawler, TLS modes, auth, proxy, retries, politeness, remapping, conditional refresh, on-demand reads during builds, and the HTTP/TLS test suite.
7. **Integration, Docker and live suites,** benchmarks, then performance work.
8. **Release workflow,** README and the final acceptance pass.

---

## 19. Decisions log (already decided with the user; don't revisit)

| # | Decision | Source |
|---|---|---|
| D1 | Remote sources are crawled fully once and indexed into an on-disk cache. Later starts are instant. Explicit refresh. | user |
| D2 | One server handles multiple named sources/versions; tools take `source`; a `compare` tool exists. | user |
| D3 | Inputs: HTML folder, HTTP(S) site, and archive files read directly. **PDFs aren't ingested.** Sibling NVIDIA docs outside the base path aren't crawled. | user |
| D4 | Mirrors: broken TLS must work out of the box (`auto` fallback), plus a custom CA bundle, basic/bearer/header auth and HTTP proxy support. | user |
| D5 | With no source configured, default to the official site (`latest=official`). `official:<ver>` maps to NVIDIA's versioned archive. | user |
| D6 | Targets: **linux x64 and windows x64**, plus a GitHub Actions release workflow. | user |
| D7 | Test environment: `./CUDA_12.6.0_docs` is in the repo root (git-ignored); internet access and Docker are available. | user |
| D8 | Language Go, pure Go (no CGO), SQLite FTS5 via modernc, official MCP go-sdk. | spec author (user left the language open) |
| D9 | Tool output is plain Markdown text only (no structuredContent), to keep token cost low. | spec author |
| D10 | Lexical (BM25 + identifier-aware) search plus a symbol table; no embeddings. | spec author |
| D11 | Mirrors never contact nvidia.com; absolute official links are remapped onto the mirror. | spec author |

### Facts about the 12.6 archive (verified while writing this spec)

- Doc directories at the root: 59, plus `_static`, `_sphinx_design_static`, `common`, `pdf`, `search`, `index.html` and `search.html`. Landing `<title>`: `CUDA Toolkit Documentation 12.6`.
- `search/htmlFileList.js` lists 654 legacy-format pages: libdevice 324, driver API 125, runtime API 108, math API 54, debugger API 30, cuRAND 12, cuDLA 1. **It does not cover the Sphinx guides**, so you can't rely on it for discovery.
- Single-page Sphinx guides: `cuda-c-programming-guide/index.html` (3.6 MB, about 421 `section[id]` elements, 636 `<pre>` blocks), `parallel-thread-execution/index.html` (2.4 MB) and `cublas/index.html` (2.1 MB). Every Sphinx doc folder has `objects.inv`, `searchindex.js`, `project.json` and `VERSION`.
- libdevice has one page per function (`__nv_*.html`, 300+ pages) in the legacy layout, with a "Prototype / Description / Returns" body and no `dt.description` entries.
- Legacy API pages: content in `article#contents`; title `h2.topictitle2` ("6.5. Stream Management"); groups in `h3.fake_sectiontitle.member_header` and `h3.sectiontitle`; entries `dt.description > a[name=group__…_1g<hash>]` + `dd.description`; summary links `span.member_name(_long_type) a[href=#anchor]`; enumerators `dt > span.enum-member-name-def` with **no anchor of their own**; struct members `span.member_name a`. `<link rel="canonical">` points to `https://docs.nvidia.com/cuda/...`.
- Math API (Sphinx + C++ domain): `dl.cpp.function > dt.sig.sig-object#_CPPv4…` with alias spans (`_CPPv3…`, `_CPPv2…`, `acosf__float`, `group__cuda__math__single_1g…`); `objects.inv` has `cpp:function` entries such as `__cosf cpp:function 1 cuda_math_api/group__CUDA__MATH__INTRINSIC__SINGLE.html#_CPPv46__cosff -`.
- PTX headings look like `9.7.10.24.6. Data Movement and Conversion Instructions: cp.async.bulk` and `9.7.16.5.2. Asynchronous Multiply-and-Accumulate Instruction: wgmma.mma_async`.
- Some narrative guides embed Sphinx C-domain API blocks (`nvrtc/index.html` has `dl.c`/`dl.cpp`, e.g. `nvrtcCompileProgram`). Others use function-like headings: cuFFT `3.2.1. cufftPlan1d()`. Headings carry a trailing U+F0C1 headerlink glyph when the `a.headerlink` isn't removed.
- The cuBLAS heading `2.7.1. cublas<t>gemm()` (id `cublas-t-gemm`) is followed by a code block declaring `cublasSgemm`, `cublasDgemm`, `cublasCgemm`, `cublasZgemm`, `cublasHgemm`.
- The live official site (13.5 as of Dec 2026) renamed the programming guide to `cuda-programming-guide/` and split it into **many pages** (`01-introduction/introduction.html`, `02-basics/intro-to-cuda-cpp.html`, and so on). The parser must not assume single-page guides. NVIDIA's versioned archive is at `https://docs.nvidia.com/cuda/archive/12.6.0/`; some of its landing-page links leave the archive prefix (Nsight, CUPTI, CCCL on github.io). Those are out of scope and stay external links.
