# Implementation gaps (SPEC.md vs code)

Found by a fresh-context review against the commit `dc4fef1`. Verified by reading code and running `call` on `testdata/cuda-mini` and the full 12.6 tree. `go test ./...` was green.

Met: all 10 tools, §9.1 instructions text, clean stdout, the 12 §15.2 symbols on the full corpus, full build in ~5.5 s (428 MB peak RSS, 102 MB on disk).

## High

1. **§15.1 tests mostly unwritten.**
   - Missing: objects.inv counts, family detection, node splitting, golden markdown (`testdata/golden/`, `-update`), ref-resolution forms and nearest-match error, ranking, lookup modes, grep cases, compare diff and `api_changes`, zip-slip rejection.
   - HTTP/TLS missing: expired cert, wrong hostname, TLS 1.0-only server, bearer/header auth, proxy, off-host redirect credential leak, 503/Retry-After, "zero requests to nvidia.com" remap.
   - Also missing: subprocess MCP e2e (instructions, <300 ms initialize, all tools, JSON-only stdout) and the two-process lock test.
   - `TestReadPagination` only checks fences, not that a cursor walk equals the `full` rendering. `TestAllTools` runs in-process, not through the SDK command transport.
2. **§15.2 integration, §15.3 Docker test, §15.4 live tests, §13 `bench_test.go` absent.** Docker compose/nginx/squid files exist but no Go test drives them. No golden agent tasks, no 98% link-resolution check, no performance targets measured or logged.
3. **§17 CI and release workflows never run.** Windows behaviour (paths, locks, rename, archives) unverified.

## Medium

4. Release workflow lacks a static-binary check (CI has `file | grep`). `make test-docker` runs nothing (no Go tests in `test/`). `staticcheck` is only a conditional skip.
5. §9.6/§8.4 search-while-building: wait/warning only seen on the happy path, untested; the building warning is suppressed during `starting`.
6. §6.3 closest-match error for a bad ref returns unrelated titles; trigram similarity is not used effectively.
7. §9.4 `list_docs`: `_root` pseudo-doc listed last, not in landing-page order; doc titles differ from `get_toc` ("Programming Guide" vs "CUDA C++ Programming Guide").
8. §7.4/§9.7 weak `brief` for some symbols: `__nv_fmaf` is `**Prototype**:`, `cufftPlan1d` empty, `cublasSgemm` a boilerplate sentence.
9. §9.5/§8.3 parent/child dedupe in grep has no visible implementation (not verified by running).

## Low

10. `idempotentHint` false on read-only tools (spec requires it only for `refresh`).
11. No unit tests for crawl, markdown, refs, tools, util. No LICENSE file (release script's copy is a no-op).
12. §8.1/TLS fallback paths, `meta.json` fields, `.partial` resume and the `official:12.6` probe exist in code but are untested.

## Not verified

Live official site, Docker, TLS 1.0 server, two-process locking, Windows rename path, p95 latency targets, 654-page `htmlFileList` coverage and `status=error` count.
