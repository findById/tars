#!/usr/bin/env python3
"""TARS Dual-Engine TTS MCP Worker.

Routes by response language automatically:
  - English text -> `kokoro-onnx` (`kokoro-v1.0.int8.onnx`) with voice `af_heart`
                    (matching tars_ec9035aa23f6.wav)
  - Chinese text -> `sherpa-onnx` `matcha-icefall-zh-en` + `vocos-16khz-univ.onnx`
                    (warm, clear Mandarin female voice with native zh/en lexicon)
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import threading
from pathlib import Path
from typing import Any

from mcp.server import MCPServer

DRY_RUN = False
SUPPORTED_BACKENDS = {"kokoro", "qwen3-tts-mlx"}
MODELS_DIR = Path(os.environ.get("TARS_MODELS_DIR", "~/.tars/models")).expanduser()
DEFAULT_EN_VOICE = os.environ.get("TARS_TTS_VOICE", "af_heart")

_KOKORO_INSTANCE: Any = None
_MATCHA_INSTANCE: Any = None
_MODEL_LOCK = threading.Lock()

server = MCPServer(
    name="tars-tts-worker",
    version="0.1.0",
    description="Isolated local TTS worker for TARS (af_heart EN + Matcha-Vocos ZH)",
    log_level="WARNING",
)

_RE_CJK = re.compile(r"[\u4e00-\u9fff]")
_RE_CODE_BLOCK = re.compile(r"```.*?```", re.DOTALL)
_RE_MD_LINK = re.compile(r"\[([^\]]+)\]\([^)]+\)")
_RE_MD_SYMBOLS = re.compile(r"[`*_#>|~]+")


def _clean_for_speech(text: str) -> str:
    s = _RE_CODE_BLOCK.sub(" ", text)
    s = _RE_MD_LINK.sub(r"\1", s)
    s = _RE_MD_SYMBOLS.sub(" ", s)
    s = re.sub(r"\s+", " ", s).strip()
    return s[:1200]


def _get_kokoro() -> tuple[Any, str] | tuple[None, None]:
    global _KOKORO_INSTANCE
    kdir = MODELS_DIR / "kokoro"
    model_path = kdir / "kokoro-v1.0.int8.onnx"
    if not model_path.exists():
        model_path = kdir / "kokoro-v1.0.onnx"
    voices_path = kdir / "voices-v1.0.bin"
    if not model_path.exists() or not voices_path.exists():
        return None, None
    with _MODEL_LOCK:
        if _KOKORO_INSTANCE is None:
            from kokoro_onnx import Kokoro  # type: ignore[import-not-found]

            _KOKORO_INSTANCE = Kokoro(str(model_path), str(voices_path))
    return _KOKORO_INSTANCE, model_path.name


def _get_matcha_zh() -> tuple[Any, str] | tuple[None, None]:
    global _MATCHA_INSTANCE
    mdir = MODELS_DIR / "matcha-icefall-zh-en"
    acoustic = mdir / "model-steps-3.onnx"
    vocoder = mdir / "vocos-16khz-univ.onnx"
    if not acoustic.exists() or not vocoder.exists():
        return None, None
    with _MODEL_LOCK:
        if _MATCHA_INSTANCE is None:
            import sherpa_onnx  # type: ignore[import-not-found]

            fsts = [str(mdir / name) for name in ("phone-zh.fst", "date-zh.fst", "number-zh.fst") if (mdir / name).exists()]
            cfg = sherpa_onnx.OfflineTtsConfig(
                model=sherpa_onnx.OfflineTtsModelConfig(
                    matcha=sherpa_onnx.OfflineTtsMatchaModelConfig(
                        acoustic_model=str(acoustic),
                        vocoder=str(vocoder),
                        lexicon=str(mdir / "lexicon.txt"),
                        tokens=str(mdir / "tokens.txt"),
                        data_dir=str(mdir / "espeak-ng-data"),
                    ),
                    num_threads=4,
                    provider="cpu",
                ),
                rule_fsts=",".join(fsts),
                max_num_sentences=1,
            )
            _MATCHA_INSTANCE = sherpa_onnx.OfflineTts(cfg)
    return _MATCHA_INSTANCE, "matcha-icefall-zh-en+vocos"


def _warmup_models() -> None:
    try:
        _get_kokoro()
    except Exception:
        pass
    try:
        _get_matcha_zh()
    except Exception:
        pass


def _play_audio(wav_path: Path) -> tuple[bool, str]:
    candidates: list[list[str]] = []
    if sys.platform == "darwin":
        candidates.append(["afplay", str(wav_path)])
    else:
        candidates.extend([
            ["aplay", "-q", str(wav_path)],
            ["paplay", str(wav_path)],
            ["ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", str(wav_path)],
        ])
    for cmd in candidates:
        if shutil.which(cmd[0]):
            try:
                subprocess.run(cmd, check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=120)
                return True, cmd[0]
            except Exception as exc:
                return False, f"{cmd[0]} failed: {exc}"
    return False, "no supported audio player found (afplay/aplay/paplay/ffplay)"


@server.tool(
    name="tts_speak",
    description="Synthesize speech locally (af_heart for English, Matcha-Vocos female voice for Chinese) and optionally play it.",
)
def tts_speak(
    text: str,
    backend: str = "kokoro",
    voice: str = "auto",
    speed: float = 1.0,
    lang: str = "auto",
    output_path: str = "",
    play: bool = True,
) -> str:
    cleaned = _clean_for_speech(text)
    if not cleaned:
        return json.dumps({"status": "error", "error": "text must not be empty"}, ensure_ascii=False)
    if len(text.strip()) > 4000:
        return json.dumps({"status": "error", "error": "text exceeds 4000 char safety limit"}, ensure_ascii=False)
    if backend not in SUPPORTED_BACKENDS:
        return json.dumps(
            {"status": "error", "error": f"unsupported backend {backend!r}; choose from {sorted(SUPPORTED_BACKENDS)}"},
            ensure_ascii=False,
        )
    if not (0.5 <= speed <= 2.0):
        return json.dumps({"status": "error", "error": "speed must be between 0.5 and 2.0"}, ensure_ascii=False)

    is_zh = bool(_RE_CJK.search(cleaned)) if lang == "auto" else (lang.lower() in {"zh", "zh-cn", "cmn"})
    eff_voice = DEFAULT_EN_VOICE if voice in {"", "auto", "tars_default"} else voice

    if DRY_RUN:
        return json.dumps(
            {
                "status": "dry_run",
                "backend": "matcha-zh" if is_zh else backend,
                "voice": "matcha_zh_female" if is_zh else eff_voice,
                "speed": speed,
                "lang": "zh" if is_zh else "en-us",
                "play": play,
                "output_path": output_path,
                "spoken_chars": len(cleaned),
                "preview": cleaned[:120],
            },
            ensure_ascii=False,
        )

    if backend == "qwen3-tts-mlx":
        try:
            __import__("mlx_audio")
        except ImportError:
            return json.dumps(
                {"status": "diagnostic", "backend": backend, "error": "mlx_audio is not installed; use backend='kokoro'"},
                ensure_ascii=False,
            )
        return json.dumps({"status": "ready_no_weights", "backend": backend}, ensure_ascii=False)

    try:
        import soundfile as sf  # type: ignore[import-not-found]
    except ImportError:
        return json.dumps({"status": "diagnostic", "error": "soundfile not installed in worker venv"}, ensure_ascii=False)

    if output_path:
        out_file = Path(output_path).expanduser()
    else:
        digest = hashlib.sha256(cleaned.encode("utf-8")).hexdigest()[:12]
        out_file = Path("~/.tars/workspace/tts").expanduser() / f"tars_{digest}.wav"
    out_file.parent.mkdir(parents=True, exist_ok=True)

    # 1) Chinese text -> warm Matcha-TTS + Vocos female voice (unless caller explicitly requested a Kokoro voice).
    if is_zh and voice in {"", "auto", "tars_default"}:
        matcha, model_name = _get_matcha_zh()
        if matcha is not None:
            audio = matcha.generate(cleaned, sid=0, speed=speed)
            sf.write(str(out_file), audio.samples, audio.sample_rate)
            played, player_info = _play_audio(out_file) if play else (False, "skipped")
            return json.dumps(
                {
                    "status": "ok",
                    "backend": "sherpa-onnx/matcha-vocos",
                    "model": model_name,
                    "voice": "matcha_zh_female",
                    "lang": "zh",
                    "sample_rate": audio.sample_rate,
                    "duration_sec": round(len(audio.samples) / float(audio.sample_rate), 2),
                    "played": played,
                    "player": player_info,
                    "output_path": str(out_file),
                },
                ensure_ascii=False,
            )

    # 2) English text (or fallback) -> kokoro-onnx `af_heart`.
    try:
        kokoro, model_name = _get_kokoro()
    except ImportError:
        return json.dumps(
            {"status": "diagnostic", "error": "kokoro_onnx not installed in worker venv"},
            ensure_ascii=False,
        )
    if kokoro is None or model_name is None:
        return json.dumps(
            {
                "status": "diagnostic",
                "error": f"Kokoro model files not found under {MODELS_DIR / 'kokoro'}",
                "install_hint": "uv run --project workers python workers/download_models.py --only tts",
            },
            ensure_ascii=False,
        )

    eff_lang = "cmn" if is_zh else "en-us"
    samples, sample_rate = kokoro.create(cleaned, voice=eff_voice, speed=speed, lang=eff_lang)
    sf.write(str(out_file), samples, sample_rate)
    played, player_info = _play_audio(out_file) if play else (False, "skipped")
    return json.dumps(
        {
            "status": "ok",
            "backend": "kokoro-onnx",
            "model": model_name,
            "voice": eff_voice,
            "lang": eff_lang,
            "sample_rate": sample_rate,
            "duration_sec": round(len(samples) / float(sample_rate), 2),
            "played": played,
            "player": player_info,
            "output_path": str(out_file),
        },
        ensure_ascii=False,
    )


def main() -> None:
    global DRY_RUN
    parser = argparse.ArgumentParser(description="TARS TTS MCP Worker")
    parser.add_argument("--dry-run", action="store_true", help="Validate parameters and return dry-run JSON")
    parser.add_argument("--transport", choices=["stdio", "streamable-http"], default="stdio")
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=8764)
    args = parser.parse_args()

    DRY_RUN = args.dry_run
    if not DRY_RUN:
        threading.Thread(target=_warmup_models, daemon=True).start()
    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
