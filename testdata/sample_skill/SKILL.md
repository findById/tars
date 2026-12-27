---
name: document_triage
description: Summarize scanned PDFs or images via the OCR worker and store an idempotent digest in SQLite.
always: false
---
# Document Triage Procedure

1. Call the mounted OCR MCP tool on the target file path.
2. Extract key dates, entities, action items, and a concise 3-bullet summary.
3. Call `save_ocr_doc` with the file path and digest so repeated runs remain idempotent.
4. If action items were found, propose adding them to todos instead of silently mutating state.
