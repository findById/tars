#!/usr/bin/env python3
"""TARS STT + KWS MCP Worker (sherpa-onnx SenseVoice & KeywordSpotter).

Reads wake_words and kws_threshold from ~/.tars/config.json (or --config / TARS_CONFIG),
and loads ONNX weights lazily from ~/.tars/models/.
"""

from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
from typing import Any

from mcp.server import MCPServer

DRY_RUN = False
DEFAULT_WAKE_WORDS = ["hey tars", "塔斯"]
DEFAULT_KWS_THRESHOLD = 0.5
CONFIG_PATH: str | None = None
MODELS_DIR = Path(os.environ.get("TARS_MODELS_DIR", "~/.tars/models")).expanduser()
_SENSE_VOICE: Any = None

server = MCPServer(
    name="tars-stt-worker",
    version="0.1.0",
    description="Isolated local STT (SenseVoice) and KWS wake-word worker for TARS",
    log_level="WARNING",
)


def _load_kws_config() -> tuple[list[str], float]:
    raw_path = CONFIG_PATH or os.environ.get("TARS_CONFIG") or "~/.tars/config.json"
    cfg_file = Path(raw_path).expanduser()
    if not cfg_file.exists():
        return list(DEFAULT_WAKE_WORDS), DEFAULT_KWS_THRESHOLD
    try:
        data: dict[str, Any] = json.loads(cfg_file.read_text(encoding="utf-8"))
        words = data.get("wake_words") or DEFAULT_WAKE_WORDS
        threshold = float(data.get("kws_threshold", DEFAULT_KWS_THRESHOLD))
        return [str(w) for w in words if str(w).strip()], threshold
    except Exception:
        return list(DEFAULT_WAKE_WORDS), DEFAULT_KWS_THRESHOLD


def _find_model_dir(prefix: str) -> Path | None:
    if not MODELS_DIR.exists():
        return None
    for p in sorted(MODELS_DIR.iterdir()):
        if p.is_dir() and prefix in p.name:
            return p
    return None


def _read_mono_float32(audio_path: Path) -> tuple[Any, int]:
    import numpy as np  # type: ignore[import-not-found]
    import soundfile as sf  # type: ignore[import-not-found]

    samples, sr = sf.read(str(audio_path), dtype="float32", always_2d=False)
    if getattr(samples, "ndim", 1) > 1:
        samples = np.mean(samples, axis=1, dtype=np.float32)
    return samples, int(sr)


@server.tool(
    name="stt_transcribe",
    description="Transcribe local WAV/FLAC audio via sherpa-onnx SenseVoice (or dry-run diagnostic).",
)
def stt_transcribe(audio_path: str, language: str = "auto") -> str:
    global _SENSE_VOICE
    target = Path(audio_path).expanduser()
    if DRY_RUN:
        return json.dumps(
            {
                "status": "dry_run",
                "engine": "sherpa-onnx/sense-voice (dry-run)",
                "audio_path": str(target),
                "exists": target.exists(),
                "language": language,
                "text": "[dry-run] transcription placeholder",
            },
            ensure_ascii=False,
        )

    if not target.exists():
        return json.dumps({"status": "error", "error": f"audio file not found: {target}"}, ensure_ascii=False)

    try:
        import sherpa_onnx  # type: ignore[import-not-found]
    except ImportError:
        return json.dumps(
            {
                "status": "diagnostic",
                "error": "sherpa_onnx is not installed in worker venv",
                "install_hint": "uv sync --project workers --extra stt",
            },
            ensure_ascii=False,
        )

    model_dir = _find_model_dir("sense-voice")
    if model_dir is None:
        return json.dumps(
            {
                "status": "diagnostic",
                "error": f"SenseVoice model not found under {MODELS_DIR}",
                "install_hint": "uv run --project workers python workers/download_models.py --only stt",
            },
            ensure_ascii=False,
        )

    model_file = model_dir / "model.int8.onnx"
    if not model_file.exists():
        model_file = model_dir / "model.onnx"
    tokens_file = model_dir / "tokens.txt"

    if _SENSE_VOICE is None:
        _SENSE_VOICE = sherpa_onnx.OfflineRecognizer.from_sense_voice(
            model=str(model_file),
            tokens=str(tokens_file),
            num_threads=2,
            language="" if language == "auto" else language,
            use_itn=True,
        )

    samples, sr = _read_mono_float32(target)
    stream = _SENSE_VOICE.create_stream()
    stream.accept_waveform(sr, samples)
    _SENSE_VOICE.decode_stream(stream)
    return json.dumps(
        {
            "status": "ok",
            "engine": "sherpa-onnx/sense-voice",
            "model": model_dir.name,
            "audio_path": str(target),
            "sample_rate": sr,
            "text": stream.result.text.strip(),
        },
        ensure_ascii=False,
    )


@server.tool(
    name="kws_check_wake_word",
    description="Check configured wake_words and kws_threshold on text or WAV audio via sherpa-onnx KWS.",
)
def kws_check_wake_word(transcript_or_audio: str = "", threshold: float | None = None) -> str:
    wake_words, cfg_threshold = _load_kws_config()
    eff_threshold = cfg_threshold if threshold is None else float(threshold)
    if not (0.0 < eff_threshold <= 1.0):
        return json.dumps({"status": "error", "error": "kws_threshold must be in (0.0, 1.0]"}, ensure_ascii=False)

    lower = transcript_or_audio.lower()
    matched = [w for w in wake_words if w.lower() in lower]

    if DRY_RUN:
        return json.dumps(
            {
                "status": "dry_run",
                "engine": "sherpa-onnx/kws (dry-run)",
                "wake_words": wake_words,
                "kws_threshold": eff_threshold,
                "detected": len(matched) > 0,
                "matched": matched,
            },
            ensure_ascii=False,
        )

    try:
        import sherpa_onnx  # type: ignore[import-not-found]
    except ImportError:
        return json.dumps(
            {
                "status": "diagnostic",
                "wake_words": wake_words,
                "kws_threshold": eff_threshold,
                "error": "sherpa_onnx is not installed in worker venv",
                "install_hint": "uv sync --project workers --extra stt",
            },
            ensure_ascii=False,
        )

    kws_dir = _find_model_dir("kws")
    if kws_dir is None:
        return json.dumps(
            {
                "status": "diagnostic",
                "wake_words": wake_words,
                "kws_threshold": eff_threshold,
                "error": f"KWS model not found under {MODELS_DIR}",
                "install_hint": "uv run --project workers python workers/download_models.py --only kws",
            },
            ensure_ascii=False,
        )

    audio_candidate = Path(transcript_or_audio).expanduser()
    if not audio_candidate.exists():
        return json.dumps(
            {
                "status": "ok",
                "mode": "text_match",
                "model": kws_dir.name,
                "wake_words": wake_words,
                "kws_threshold": eff_threshold,
                "detected": len(matched) > 0,
                "matched": matched,
            },
            ensure_ascii=False,
        )

    encoder = next(kws_dir.glob("encoder-*.int8.onnx"), None) or next(kws_dir.glob("encoder-*.onnx"))
    decoder = next(kws_dir.glob("decoder-*.int8.onnx"), None) or next(kws_dir.glob("decoder-*.onnx"))
    joiner = next(kws_dir.glob("joiner-*.int8.onnx"), None) or next(kws_dir.glob("joiner-*.onnx"))
    tokens = kws_dir / "tokens.txt"
    keywords_file = kws_dir / "keywords.txt"
    if not keywords_file.exists():
        keywords_file = next(kws_dir.glob("*keywords*.txt"))

    spotter = sherpa_onnx.KeywordSpotter(
        tokens=str(tokens),
        encoder=str(encoder),
        decoder=str(decoder),
        joiner=str(joiner),
        keywords_file=str(keywords_file),
        keywords_threshold=eff_threshold,
        num_threads=2,
    )
    samples, sr = _read_mono_float32(audio_candidate)
    stream = spotter.create_stream()
    stream.accept_waveform(sr, samples)
    stream.input_finished()
    detected_words: list[str] = []
    while spotter.is_ready(stream):
        spotter.decode_stream(stream)
        kw = spotter.get_result(stream)
        if kw:
            detected_words.append(kw)
            spotter.reset_stream(stream)

    return json.dumps(
        {
            "status": "ok",
            "mode": "audio_kws",
            "model": kws_dir.name,
            "audio_path": str(audio_candidate),
            "wake_words": wake_words,
            "kws_threshold": eff_threshold,
            "detected": len(detected_words) > 0,
            "matched": detected_words,
        },
        ensure_ascii=False,
    )


def main() -> None:
    global DRY_RUN, CONFIG_PATH
    parser = argparse.ArgumentParser(description="TARS STT/KWS MCP Worker")
    parser.add_argument("--dry-run", action="store_true", help="Run without loading sherpa-onnx weights")
    parser.add_argument("--config", default=None, help="Path to tars config.json for wake_words/kws_threshold")
    parser.add_argument("--transport", choices=["stdio", "streamable-http"], default="stdio")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8765)
    args = parser.parse_args()

    DRY_RUN = args.dry_run
    CONFIG_PATH = args.config
    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
