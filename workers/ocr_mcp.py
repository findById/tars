#!/usr/bin/env python3
"""TARS OCR & Document Extraction MCP Worker (stdio / Streamable HTTP).

Supports:
- Images (.png/.jpg/.jpeg/.webp/.bmp/.tif/.tiff) via RapidOCR (lazy import)
- Word documents (.docx) via Python stdlib zipfile + XML (zero extra deps)
- PDF documents (.pdf) via pypdf or PyMuPDF (with RapidOCR fallback for scanned pages)
- Deterministic --dry-run mode when weights are absent
"""

from __future__ import annotations

import argparse
import hashlib
import json
import tempfile
import xml.etree.ElementTree as ET
import zipfile
from pathlib import Path
from typing import Any

from mcp.server import MCPServer

DRY_RUN = False
_OCR_ENGINE: Any = None
_WORD_NS = "{http://schemas.openxmlformats.org/wordprocessingml/2006/main}"

server = MCPServer(
    name="tars-ocr-worker",
    version="0.2.0",
    description="Isolated local OCR and document extraction worker for TARS",
    log_level="WARNING",
)


def _file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def _get_rapidocr() -> Any:
    global _OCR_ENGINE
    if _OCR_ENGINE is None:
        from rapidocr_onnxruntime import RapidOCR  # type: ignore[import-not-found]

        _OCR_ENGINE = RapidOCR()
    return _OCR_ENGINE


def _extract_docx_pages(target: Path) -> list[dict[str, str]]:
    """Extract paragraphs and table cells from a .docx file using only Python stdlib."""
    with zipfile.ZipFile(target, "r") as zf:
        if "word/document.xml" not in zf.namelist():
            raise ValueError("invalid docx: missing word/document.xml")
        xml_bytes = zf.read("word/document.xml")

    root = ET.fromstring(xml_bytes)
    paragraphs: list[str] = []
    for p in root.iter(f"{_WORD_NS}p"):
        parts: list[str] = []
        for elem in p.iter():
            if elem.tag == f"{_WORD_NS}t" and elem.text:
                parts.append(elem.text)
            elif elem.tag == f"{_WORD_NS}tab":
                parts.append("\t")
            elif elem.tag == f"{_WORD_NS}br":
                parts.append("\n")
        line = "".join(parts).strip()
        if line:
            paragraphs.append(line)

    if not paragraphs:
        return []

    pages: list[dict[str, str]] = []
    buf: list[str] = []
    buf_len = 0
    for para in paragraphs:
        if buf and buf_len + len(para) > 1800:
            pages.append({"locator": f"section {len(pages) + 1}", "text": "\n\n".join(buf)})
            buf = [para]
            buf_len = len(para)
        else:
            buf.append(para)
            buf_len += len(para) + 2
    if buf:
        pages.append({"locator": f"section {len(pages) + 1}", "text": "\n\n".join(buf)})
    return pages


def _format_table_markdown(rows: list[list[Any]]) -> str:
    """Render an extracted PDF table as Markdown while preserving empty cells and removing pure spacer columns."""
    cleaned_rows: list[list[str]] = []
    max_cols = 0
    for row in rows:
        if not row:
            continue
        cells = [" ".join((str(c or "")).split()) for c in row]
        if any(cells):
            cleaned_rows.append(cells)
            max_cols = max(max_cols, len(cells))
    if not cleaned_rows or max_cols == 0:
        return ""

    # Normalize column widths and drop columns that are completely empty in every row.
    for r in cleaned_rows:
        if len(r) < max_cols:
            r.extend([""] * (max_cols - len(r)))
    keep_cols = [c for c in range(max_cols) if any(r[c] for r in cleaned_rows)]
    if not keep_cols:
        return ""
    norm_rows = [[r[c].replace("|", "/") for c in keep_cols] for r in cleaned_rows]

    lines: list[str] = []
    table_started = False
    for r in norm_rows:
        non_empty = [c for c in r if c]
        if len(non_empty) == 1 and len(r) >= 2:
            if table_started:
                lines.append("")
                table_started = False
            lines.append(f"### {non_empty[0]}")
            continue
        if not table_started:
            lines.append("| " + " | ".join(r) + " |")
            lines.append("| " + " | ".join("---" for _ in r) + " |")
            table_started = True
        else:
            lines.append("| " + " | ".join(r) + " |")
    return "\n".join(lines).strip()


def _extract_pymupdf_page_text(page: Any) -> str:
    """Extract PDF page text preserving table row/column alignment and visual reading order."""
    tables: list[Any] = []
    try:
        found = page.find_tables()
        tables = list(found.tables or [])
    except Exception:
        tables = []

    if not tables:
        return (page.get_text("text", sort=True) or "").strip()

    items: list[tuple[float, float, str]] = []
    bboxes: list[tuple[float, float, float, float]] = []
    for tb in tables:
        bbox = tuple(tb.bbox)
        bboxes.append(bbox)
        md = _format_table_markdown(tb.extract())
        if md:
            items.append((bbox[1], bbox[0], md))

    # Include any non-table prose blocks outside table bounding boxes.
    for blk in page.get_text("blocks") or []:
        if len(blk) < 5 or (len(blk) >= 7 and blk[6] != 0):
            continue
        x0, y0, x1, y1, txt = blk[0], blk[1], blk[2], blk[3], str(blk[4] or "").strip()
        if not txt:
            continue
        cx, cy = (x0 + x1) / 2.0, (y0 + y1) / 2.0
        inside_table = any(bx0 - 2 <= cx <= bx1 + 2 and by0 - 2 <= cy <= by1 + 2 for bx0, by0, bx1, by1 in bboxes)
        if not inside_table:
            items.append((y0, x0, txt))

    items.sort(key=lambda it: (it[0], it[1]))
    return "\n\n".join(it[2] for it in items).strip()


def _extract_pdf_pages(target: Path) -> tuple[str, list[dict[str, str]]]:
    """Extract text per PDF page using PyMuPDF (table-aware + RapidOCR fallback) or pypdf."""
    try:
        import pymupdf as fitz  # type: ignore[import-not-found]

        pages: list[dict[str, str]] = []
        with fitz.open(str(target)) as doc:
            for idx, page in enumerate(doc, start=1):
                txt = _extract_pymupdf_page_text(page)
                if not txt:
                    # Scanned PDF page: render to PNG and run RapidOCR if available.
                    try:
                        engine = _get_rapidocr()
                        pix = page.get_pixmap(dpi=180)
                        with tempfile.NamedTemporaryFile(suffix=".png", delete=True) as tmp:
                            pix.save(tmp.name)
                            ocr_res, _ = engine(tmp.name)
                            lines = [item[1] for item in (ocr_res or []) if len(item) >= 2]
                            txt = "\n".join(lines).strip()
                    except ImportError:
                        pass
                if txt:
                    pages.append({"locator": f"page {idx}", "text": txt})
        return "pymupdf+rapidocr", pages
    except ImportError:
        pass

    try:
        from pypdf import PdfReader  # type: ignore[import-not-found]

        reader = PdfReader(str(target))
        pages = []
        for idx, page in enumerate(reader.pages, start=1):
            txt = (page.extract_text() or "").strip()
            if txt:
                pages.append({"locator": f"page {idx}", "text": txt})
        return "pypdf", pages
    except ImportError:
        return "", []


@server.tool(
    name="ocr_extract",
    description="Extract text from a local image, DOCX, or PDF path with page/section locators.",
)
def ocr_extract(path: str, lang: str = "auto") -> str:
    target = Path(path).expanduser()
    if not target.exists():
        return json.dumps(
            {
                "status": "error",
                "error": f"file not found: {target}",
                "path": str(target),
            },
            ensure_ascii=False,
        )

    doc_hash = _file_sha256(target)
    ext = target.suffix.lower()

    if DRY_RUN:
        preview = ""
        if ext in {".txt", ".md", ".json"}:
            preview = target.read_text(encoding="utf-8", errors="replace")[:200]
        elif ext == ".docx":
            try:
                pages = _extract_docx_pages(target)
                preview = "\n\n".join(p["text"] for p in pages)
                return json.dumps(
                    {
                        "status": "dry_run",
                        "engine": "docx-stdlib (dry-run)",
                        "path": str(target),
                        "doc_hash": doc_hash,
                        "lang": lang,
                        "text": preview or f"[dry-run] DOCX ready for {target.name}",
                        "pages": pages,
                    },
                    ensure_ascii=False,
                )
            except Exception:
                pass
        text = preview or f"[dry-run] OCR ready for {target.name} ({target.stat().st_size} bytes)"
        result: dict[str, Any] = {
            "status": "dry_run",
            "engine": "rapidocr (dry-run)",
            "path": str(target),
            "doc_hash": doc_hash,
            "lang": lang,
            "text": text,
            "pages": [{"locator": "page 1", "text": text}],
        }
        return json.dumps(result, ensure_ascii=False)

    if ext == ".docx":
        try:
            pages = _extract_docx_pages(target)
        except Exception as exc:
            return json.dumps(
                {
                    "status": "error",
                    "error": f"docx parse failed: {exc}",
                    "path": str(target),
                    "doc_hash": doc_hash,
                },
                ensure_ascii=False,
            )
        return json.dumps(
            {
                "status": "ok",
                "engine": "docx-stdlib",
                "path": str(target),
                "doc_hash": doc_hash,
                "lang": lang,
                "text": "\n\n".join(p["text"] for p in pages),
                "pages": pages,
            },
            ensure_ascii=False,
        )

    if ext == ".pdf":
        engine_name, pages = _extract_pdf_pages(target)
        if not engine_name:
            return json.dumps(
                {
                    "status": "diagnostic",
                    "error": "neither pymupdf nor pypdf is installed in worker venv",
                    "install_hint": "uv pip install --python workers/.venv/bin/python pypdf",
                    "path": str(target),
                    "doc_hash": doc_hash,
                },
                ensure_ascii=False,
            )
        return json.dumps(
            {
                "status": "ok",
                "engine": engine_name,
                "path": str(target),
                "doc_hash": doc_hash,
                "lang": lang,
                "text": "\n\n".join(p["text"] for p in pages),
                "pages": pages,
            },
            ensure_ascii=False,
        )

    try:
        engine = _get_rapidocr()
    except ImportError:
        return json.dumps(
            {
                "status": "diagnostic",
                "error": "rapidocr_onnxruntime is not installed in worker venv",
                "install_hint": "uv sync --project workers --extra ocr",
                "path": str(target),
                "doc_hash": doc_hash,
            },
            ensure_ascii=False,
        )

    ocr_result, _ = engine(str(target))
    lines = [item[1] for item in (ocr_result or []) if len(item) >= 2]
    joined = "\n".join(lines)
    return json.dumps(
        {
            "status": "ok",
            "engine": "rapidocr_onnxruntime",
            "path": str(target),
            "doc_hash": doc_hash,
            "lang": lang,
            "text": joined,
            "pages": [{"locator": "page 1", "text": joined}] if joined else [],
        },
        ensure_ascii=False,
    )


def main() -> None:
    global DRY_RUN
    parser = argparse.ArgumentParser(description="TARS OCR MCP Worker")
    parser.add_argument("--dry-run", action="store_true", help="Return deterministic dry-run output without loading OCR weights")
    parser.add_argument("--transport", choices=["stdio", "streamable-http"], default="stdio")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8763)
    args = parser.parse_args()

    DRY_RUN = args.dry_run
    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
