#!/usr/bin/env bash
# Regenerates testdata/cuda-mini{,.zip,.tar.gz} from the full docs copy (default ./CUDA_12.6.0_docs).
set -euo pipefail
cd "$(dirname "$0")/.."
SRC="${1:-${CUDA_DOCS_FIXTURE:-./CUDA_12.6.0_docs}}"
go run ./scripts/mkfixtures "$SRC" testdata
du -sh testdata/cuda-mini testdata/cuda-mini.zip testdata/cuda-mini.tar.gz
