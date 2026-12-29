#!/usr/bin/env python3
"""TARS STT + KWS MCP Worker (sherpa-onnx SenseVoice & KeywordSpotter).

Reads wake_words and kws_threshold from ~/.tars/config.json (or --config / TARS_CONFIG),
and loads ONNX weights lazily from ~/.tars/models/.
Supports both short utterances (`stt_transcribe`) and chunked long recordings
(`stt_transcribe_long`) with `[MM:SS-MM:SS]` traceable timestamps.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import tempfile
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
    version="0.2.0",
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


def _ensure_decodable_wav(src: Path) -> tuple[Path, bool]:
    """Convert non-WAV/FLAC formats (.m4a/.mp3/.webm/.ogg) into a temporary 16kHz mono WAV."""
    if src.suffix.lower() in {".wav", ".flac"}:
        return src, False
    tmp_fd, tmp_name = tempfile.mkstemp(prefix="tars_stt_", suffix=".wav")
    os.close(tmp_fd)
    tmp_path = Path(tmp_name)

    ffmpeg = shutil.which("ffmpeg")
    if ffmpeg:
        proc = subprocess.run(
            [ffmpeg, "-y", "-i", str(src), "-ac", "1", "-ar", "16000", "-f", "wav", str(tmp_path)],
            capture_output=True,
            text=True,
            timeout=120,
        )
        if proc.returncode == 0 and tmp_path.exists() and tmp_path.stat().st_size > 0:
            return tmp_path, True

    afconvert = shutil.which("afconvert")
    if afconvert:
        proc = subprocess.run(
            [afconvert, "-f", "WAVE", "-d", "LEI16@16000", "-c", "1", str(src), str(tmp_path)],
            capture_output=True,
            text=True,
            timeout=120,
        )
        if proc.returncode == 0 and tmp_path.exists() and tmp_path.stat().st_size > 0:
            return tmp_path, True

    tmp_path.unlink(missing_ok=True)
    raise RuntimeError(f"cannot decode {src.suffix} audio: install ffmpeg (or convert to 16kHz WAV)")


def _format_mmss(seconds: float) -> str:
    sec = max(0, int(round(seconds)))
    return f"{sec // 60:02d}:{sec % 60:02d}"


def _split_audio_chunks(samples: Any, sr: int, chunk_seconds: int = 20) -> list[tuple[float, float, Any]]:
    """Split waveform into ~chunk_seconds windows, choosing a low-energy boundary to avoid cutting words."""
    import numpy as np  # type: ignore[import-not-found]

    total = len(samples)
    if total == 0 or sr <= 0:
        return []
    max_len = max(sr * 5, sr * max(5, min(chunk_seconds, 60)))
    search_win = min(sr * 4, max_len // 3)
    frame = max(1, int(sr * 0.2))

    chunks: list[tuple[float, float, Any]] = []
    start = 0
    while start < total:
        end = min(total, start + max_len)
        if end < total and end - start > search_win + frame:
            # Find quietest 200ms frame in the trailing search window.
            best_pos = end
            best_rms = float("inf")
            scan_start = max(start + frame, end - search_win)
            for pos in range(scan_start, end - frame, frame):
                seg = samples[pos : pos + frame]
                rms = float(np.sqrt(np.mean(seg * seg)))
                if rms < best_rms:
                    best_rms = rms
                    best_pos = pos + frame // 2
            end = best_pos
        chunks.append((start / sr, end / sr, samples[start:end]))
        start = end
    return chunks


def _load_sense_voice(language: str = "auto") -> tuple[Any | None, Path | None, str | None]:
    global _SENSE_VOICE
    try:
        import sherpa_onnx  # type: ignore[import-not-found]
    except ImportError:
        return None, None, json.dumps(
            {
                "status": "diagnostic",
                "error": "sherpa_onnx is not installed in worker venv",
                "install_hint": "uv sync --project workers --extra stt",
            },
            ensure_ascii=False,
        )

    model_dir = _find_model_dir("sense-voice")
    if model_dir is None:
        return None, None, json.dumps(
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
    return _SENSE_VOICE, model_dir, None


@server.tool(
    name="stt_transcribe",
    description="Transcribe local WAV/FLAC audio via sherpa-onnx SenseVoice (or dry-run diagnostic).",
)
def stt_transcribe(audio_path: str, language: str = "auto") -> str:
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

    recognizer, model_dir, err_json = _load_sense_voice(language)
    if err_json is not None or recognizer is None or model_dir is None:
        return err_json or json.dumps({"status": "error", "error": "failed to initialize SenseVoice"})

    wav_path, cleanup = _ensure_decodable_wav(target)
    try:
        samples, sr = _read_mono_float32(wav_path)
    finally:
        if cleanup:
            wav_path.unlink(missing_ok=True)

    stream = recognizer.create_stream()
    stream.accept_waveform(sr, samples)
    recognizer.decode_stream(stream)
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
    name="stt_transcribe_long",
    description="Transcribe long local recordings (WAV/FLAC/M4A/MP3/WebM) with offline chunking and [MM:SS-MM:SS] timestamps.",
)
def stt_transcribe_long(audio_path: str, language: str = "auto", chunk_seconds: int = 20) -> str:
    target = Path(audio_path).expanduser()
    if DRY_RUN:
        return json.dumps(
            {
                "status": "dry_run",
                "engine": "sherpa-onnx/sense-voice-long (dry-run)",
                "audio_path": str(target),
                "exists": target.exists(),
                "language": language,
                "duration_sec": 20.0,
                "text": "[dry-run] long recording transcription placeholder",
                "segments": [
                    {
                        "locator": "00:00-00:20",
                        "text": "[dry-run] long recording transcription placeholder",
                    }
                ],
            },
            ensure_ascii=False,
        )

    if not target.exists():
        return json.dumps({"status": "error", "error": f"audio file not found: {target}"}, ensure_ascii=False)

    recognizer, model_dir, err_json = _load_sense_voice(language)
    if err_json is not None or recognizer is None or model_dir is None:
        return err_json or json.dumps({"status": "error", "error": "failed to initialize SenseVoice"})

    try:
        wav_path, cleanup = _ensure_decodable_wav(target)
    except Exception as exc:
        return json.dumps({"status": "error", "error": str(exc)}, ensure_ascii=False)

    try:
        samples, sr = _read_mono_float32(wav_path)
    finally:
        if cleanup:
            wav_path.unlink(missing_ok=True)

    duration_sec = round(len(samples) / float(sr), 2) if sr > 0 else 0.0
    segments: list[dict[str, str]] = []
    full_lines: list[str] = []
    for start_s, end_s, chunk_samples in _split_audio_chunks(samples, sr, chunk_seconds=chunk_seconds):
        stream = recognizer.create_stream()
        stream.accept_waveform(sr, chunk_samples)
        recognizer.decode_stream(stream)
        txt = stream.result.text.strip()
        if not txt:
            continue
        locator = f"{_format_mmss(start_s)}-{_format_mmss(end_s)}"
        segments.append({"locator": locator, "text": txt})
        full_lines.append(f"[{locator}] {txt}")

    return json.dumps(
        {
            "status": "ok",
            "engine": "sherpa-onnx/sense-voice-long",
            "model": model_dir.name,
            "audio_path": str(target),
            "sample_rate": sr,
            "duration_sec": duration_sec,
            "text": "\n".join(full_lines),
            "segments": segments,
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
