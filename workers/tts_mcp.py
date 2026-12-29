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
import atexit
import fcntl
import hashlib
import json
import os
import re
import shutil
import signal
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
PLAY_LOCK_PATH = Path(os.environ.get("TARS_TTS_LOCK_FILE", "~/.tars/runtime/tts_play.lock")).expanduser()
PLAY_PID_PATH = Path(os.environ.get("TARS_TTS_PID_FILE", "~/.tars/runtime/tts_player.pid")).expanduser()

_KOKORO_INSTANCE: Any = None
_MATCHA_INSTANCE: Any = None
_MODEL_LOCK = threading.Lock()
_PLAY_THREAD_LOCK = threading.Lock()
_ACTIVE_PLAYER_LOCK = threading.Lock()
_ACTIVE_PLAYER: subprocess.Popen[bytes] | None = None

server = MCPServer(
    name="tars-tts-worker",
    version="0.1.0",
    description="Isolated local TTS worker for TARS (af_heart EN + Matcha-Vocos ZH)",
    log_level="WARNING",
)

_RE_CJK = re.compile(r"[\u4e00-\u9fff]")
_RE_LATIN_WORD = re.compile(r"[A-Za-z]{2,}")
_RE_HAS_SPEECH = re.compile(r"[\u4e00-\u9fffA-Za-z0-9]")
_RE_CODE_BLOCK = re.compile(r"```.*?```", re.DOTALL)
_RE_MD_LINK = re.compile(r"\[([^\]]+)\]\([^)]+\)")
_RE_MD_SYMBOLS = re.compile(r"[`*_#>|~]+")


def _clean_for_speech(text: str) -> str:
    s = _RE_CODE_BLOCK.sub(" ", text)
    s = _RE_MD_LINK.sub(r"\1", s)
    s = _RE_MD_SYMBOLS.sub(" ", s)
    s = re.sub(r"\s+", " ", s).strip()
    return s[:1200]


def _split_bilingual_segments(text: str) -> list[tuple[str, str]]:
    """Split mixed Chinese+English text into ordered (lang, chunk) pairs for dual-engine TTS."""
    raw_chunks: list[tuple[str, str]] = []
    # Split on CJK runs (keeping CJK punctuation with the CJK run) so English phrases use Kokoro af_heart.
    parts = re.split(r"([\u4e00-\u9fff][\u4e00-\u9fff0-9，、。！？：；（）“”《》\s]*)", text)
    for part in parts:
        chunk = part.strip()
        if not chunk or not _RE_HAS_SPEECH.search(chunk):
            continue
        seg_lang = "zh" if _RE_CJK.search(chunk) else "en"
        if raw_chunks and raw_chunks[-1][0] == seg_lang:
            sep = "" if seg_lang == "zh" else " "
            raw_chunks[-1] = (seg_lang, raw_chunks[-1][1] + sep + chunk)
        else:
            raw_chunks.append((seg_lang, chunk))
    return raw_chunks


def _resample_linear(samples: Any, src_sr: int, dst_sr: int) -> Any:
    import numpy as np  # type: ignore[import-not-found]

    arr = np.asarray(samples, dtype=np.float32).reshape(-1)
    if src_sr == dst_sr or arr.size == 0:
        return arr
    dst_len = max(1, int(round(arr.size * float(dst_sr) / float(src_sr))))
    x_old = np.linspace(0.0, 1.0, num=arr.size, endpoint=False)
    x_new = np.linspace(0.0, 1.0, num=dst_len, endpoint=False)
    return np.interp(x_new, x_old, arr).astype(np.float32)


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


def _stop_active_player() -> None:
    global _ACTIVE_PLAYER
    with _ACTIVE_PLAYER_LOCK:
        proc = _ACTIVE_PLAYER
        _ACTIVE_PLAYER = None
    if proc is not None and proc.poll() is None:
        try:
            proc.terminate()
            proc.wait(timeout=1.0)
        except Exception:
            try:
                proc.kill()
            except Exception:
                pass


atexit.register(_stop_active_player)


def _play_audio(wav_path: Path) -> tuple[bool, str]:
    global _ACTIVE_PLAYER
    candidates: list[list[str]] = []
    if sys.platform == "darwin":
        candidates.append(["afplay", str(wav_path)])
    else:
        candidates.extend([
            ["aplay", "-q", str(wav_path)],
            ["paplay", str(wav_path)],
            ["ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", str(wav_path)],
        ])
    cmd = next((c for c in candidates if shutil.which(c[0])), None)
    if cmd is None:
        return False, "no supported audio player found (afplay/aplay/paplay/ffplay)"

    # Serialize audio playback across both threads and separate on-demand worker processes
    # so two TTS responses can never talk over each other simultaneously.
    PLAY_LOCK_PATH.parent.mkdir(parents=True, exist_ok=True)
    with _PLAY_THREAD_LOCK:
        with PLAY_LOCK_PATH.open("a+") as lock_file:
            fcntl.flock(lock_file.fileno(), fcntl.LOCK_EX)
            try:
                proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                with _ACTIVE_PLAYER_LOCK:
                    _ACTIVE_PLAYER = proc
                try:
                    PLAY_PID_PATH.parent.mkdir(parents=True, exist_ok=True)
                    PLAY_PID_PATH.write_text(str(proc.pid), encoding="utf-8")
                except Exception:
                    pass
                try:
                    rc = proc.wait(timeout=180)
                finally:
                    try:
                        PLAY_PID_PATH.unlink(missing_ok=True)
                    except Exception:
                        pass
                    with _ACTIVE_PLAYER_LOCK:
                        if _ACTIVE_PLAYER is proc:
                            _ACTIVE_PLAYER = None
                    if proc.poll() is None:
                        proc.kill()
                if rc != 0:
                    return False, f"{cmd[0]} exited with code {rc}"
                return True, cmd[0]
            except Exception as exc:
                _stop_active_player()
                return False, f"{cmd[0]} failed: {exc}"
            finally:
                fcntl.flock(lock_file.fileno(), fcntl.LOCK_UN)


@server.tool(
    name="tts_stop",
    description="Immediately stop any active local audio playback started by TARS TTS.",
)
def tts_stop() -> str:
    stopped = False
    with _ACTIVE_PLAYER_LOCK:
        if _ACTIVE_PLAYER is not None and _ACTIVE_PLAYER.poll() is None:
            stopped = True
    _stop_active_player()
    if PLAY_PID_PATH.exists():
        try:
            pid = int(PLAY_PID_PATH.read_text(encoding="utf-8").strip())
            PLAY_PID_PATH.unlink(missing_ok=True)
            if pid > 1:
                os.kill(pid, signal.SIGTERM)
                stopped = True
        except Exception:
            try:
                PLAY_PID_PATH.unlink(missing_ok=True)
            except Exception:
                pass
    return json.dumps({"status": "ok", "stopped": stopped}, ensure_ascii=False)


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

    has_zh = bool(_RE_CJK.search(cleaned))
    has_en = bool(_RE_LATIN_WORD.search(cleaned))
    is_mixed = lang == "auto" and has_zh and has_en and voice in {"", "auto", "tars_default"}
    is_zh = has_zh if lang == "auto" else (lang.lower() in {"zh", "zh-cn", "cmn"})
    eff_voice = DEFAULT_EN_VOICE if voice in {"", "auto", "tars_default"} else voice

    if DRY_RUN:
        segs = _split_bilingual_segments(cleaned) if is_mixed else []
        return json.dumps(
            {
                "status": "dry_run",
                "backend": "bilingual(kokoro+matcha)" if len(segs) > 1 else ("matcha-zh" if is_zh else backend),
                "voice": f"{eff_voice}+matcha_zh_female" if len(segs) > 1 else ("matcha_zh_female" if is_zh else eff_voice),
                "speed": speed,
                "lang": "zh-en" if len(segs) > 1 else ("zh" if is_zh else "en-us"),
                "segments": len(segs) if len(segs) > 1 else 1,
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

    # 0) Mixed Chinese + English -> stitch native Kokoro af_heart (EN) + Matcha-Vocos (ZH).
    if is_mixed:
        segs = _split_bilingual_segments(cleaned)
        if len(segs) > 1:
            matcha, matcha_name = _get_matcha_zh()
            try:
                kokoro, kokoro_name = _get_kokoro()
            except ImportError:
                kokoro, kokoro_name = None, None
            if matcha is not None and kokoro is not None:
                import numpy as np  # type: ignore[import-not-found]

                target_sr = 24000
                gap = np.zeros(int(target_sr * 0.16), dtype=np.float32)
                pieces: list[Any] = []
                for seg_lang, seg_text in segs:
                    if seg_lang == "zh":
                        audio = matcha.generate(seg_text, sid=0, speed=speed)
                        pieces.append(_resample_linear(audio.samples, int(audio.sample_rate), target_sr))
                    else:
                        s_en, sr_en = kokoro.create(seg_text, voice=eff_voice, speed=speed, lang="en-us")
                        pieces.append(_resample_linear(s_en, int(sr_en), target_sr))
                    pieces.append(gap)
                if pieces:
                    combined = np.concatenate(pieces[:-1])
                    sf.write(str(out_file), combined, target_sr)
                    played, player_info = _play_audio(out_file) if play else (False, "skipped")
                    return json.dumps(
                        {
                            "status": "ok",
                            "backend": "bilingual(kokoro+matcha)",
                            "model": f"{kokoro_name}+{matcha_name}",
                            "voice": f"{eff_voice}+matcha_zh_female",
                            "lang": "zh-en",
                            "segments": len(segs),
                            "sample_rate": target_sr,
                            "duration_sec": round(len(combined) / float(target_sr), 2),
                            "played": played,
                            "player": player_info,
                            "output_path": str(out_file),
                        },
                        ensure_ascii=False,
                    )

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
    for sig in (signal.SIGTERM, signal.SIGINT):
        signal.signal(sig, lambda _s, _f: (_stop_active_player(), sys.exit(0)))
    if not DRY_RUN:
        threading.Thread(target=_warmup_models, daemon=True).start()
    if args.transport == "streamable-http":
        server.run(transport="streamable-http", host=args.host, port=args.port, streamable_http_path="/mcp")
    else:
        server.run(transport="stdio")


if __name__ == "__main__":
    main()
