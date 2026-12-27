#!/usr/bin/env python3
"""Download local ONNX model weights for TARS multimodal workers into ~/.tars/models/.

Models:
  - OCR : RapidOCR (bundled inside rapidocr-onnxruntime wheel, no extra download)
  - TTS : Kokoro-v1.0 INT8 ONNX + voices-v1.0.bin (~115 MB)
  - STT : sherpa-onnx SenseVoice multilingual INT8 (~160 MB archive)
  - KWS : sherpa-onnx Zipformer WenetSpeech 3.3M (~5 MB archive)
"""

from __future__ import annotations

import argparse
import os
import shutil
import tarfile
import urllib.request
from pathlib import Path

DEFAULT_MODELS_DIR = Path(os.environ.get("TARS_MODELS_DIR", "~/.tars/models")).expanduser()

KOKORO_BASE = "https://github.com/thewh1teagle/kokoro-onnx/releases/download/model-files-v1.0"
SHERPA_ASR = "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models"
SHERPA_KWS = "https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models"
SHERPA_TTS = "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models"
SHERPA_VOCODER = "https://github.com/k2-fsa/sherpa-onnx/releases/download/vocoder-models"

SENSE_VOICE_DIR = "sherpa-onnx-sense-voice-zh-en-ja-ko-yue-int8-2024-07-17"
KWS_DIR = "sherpa-onnx-kws-zipformer-wenetspeech-3.3M-2024-01-01"
KWS_EN_DIR = "sherpa-onnx-kws-zipformer-gigaspeech-3.3M-2024-01-01"
MATCHA_ZH_EN_DIR = "matcha-icefall-zh-en"
MATCHA_VOCODER = "vocos-16khz-univ.onnx"
KOKORO_ZH_EN_DIR = "kokoro-multi-lang-v1_1"


def download_file(url: str, dst: Path) -> None:
    if dst.exists() and dst.stat().st_size > 0:
        print(f"[skip] {dst} ({dst.stat().st_size // 1024} KiB)")
        return
    dst.parent.mkdir(parents=True, exist_ok=True)
    part = dst.with_suffix(dst.suffix + ".part")
    print(f"[get ] {url} -> {dst}")
    req = urllib.request.Request(url, headers={"User-Agent": "tars-model-downloader/0.1"})
    with urllib.request.urlopen(req, timeout=300) as resp, part.open("wb") as out:
        shutil.copyfileobj(resp, out, length=1 << 20)
    part.replace(dst)
    print(f"[ok  ] {dst} ({dst.stat().st_size // 1024} KiB)")


def download_and_extract_tar_bz2(url: str, target_dir: Path, sentinel_file: str) -> None:
    if (target_dir / sentinel_file).exists():
        print(f"[skip] {target_dir} already extracted")
        return
    target_dir.parent.mkdir(parents=True, exist_ok=True)
    archive = target_dir.parent / (target_dir.name + ".tar.bz2")
    download_file(url, archive)
    print(f"[tar ] extracting {archive.name} -> {target_dir.parent}")
    with tarfile.open(archive, "r:bz2") as tf:
        tf.extractall(path=target_dir.parent, filter="data")
    archive.unlink(missing_ok=True)
    if not (target_dir / sentinel_file).exists():
        raise RuntimeError(f"Expected {target_dir / sentinel_file} after extracting {archive.name}")
    print(f"[ok  ] {target_dir}")


def main() -> None:
    parser = argparse.ArgumentParser(description="Download local ONNX models for TARS workers")
    parser.add_argument("--models-dir", type=Path, default=DEFAULT_MODELS_DIR)
    parser.add_argument("--only", choices=["all", "tts", "stt", "kws"], default="all")
    args = parser.parse_args()

    root: Path = args.models_dir.expanduser()
    root.mkdir(parents=True, exist_ok=True)

    if args.only in {"all", "tts"}:
        download_and_extract_tar_bz2(
            f"{SHERPA_TTS}/{MATCHA_ZH_EN_DIR}.tar.bz2",
            root / MATCHA_ZH_EN_DIR,
            "model-steps-3.onnx",
        )
        download_file(
            f"{SHERPA_VOCODER}/{MATCHA_VOCODER}",
            root / MATCHA_ZH_EN_DIR / MATCHA_VOCODER,
        )
        kokoro_dir = root / "kokoro"
        try:
            download_file(f"{KOKORO_BASE}/kokoro-v1.0.int8.onnx", kokoro_dir / "kokoro-v1.0.int8.onnx")
        except Exception as exc:
            print(f"[warn] int8 kokoro unavailable ({exc}), falling back to kokoro-v1.0.onnx")
            download_file(f"{KOKORO_BASE}/kokoro-v1.0.onnx", kokoro_dir / "kokoro-v1.0.onnx")
        download_file(f"{KOKORO_BASE}/voices-v1.0.bin", kokoro_dir / "voices-v1.0.bin")

    if args.only in {"all", "stt"}:
        download_and_extract_tar_bz2(
            f"{SHERPA_ASR}/{SENSE_VOICE_DIR}.tar.bz2",
            root / SENSE_VOICE_DIR,
            "model.int8.onnx",
        )

    if args.only in {"all", "kws"}:
        download_and_extract_tar_bz2(
            f"{SHERPA_KWS}/{KWS_DIR}.tar.bz2",
            root / KWS_DIR,
            "tokens.txt",
        )
        download_and_extract_tar_bz2(
            f"{SHERPA_KWS}/{KWS_EN_DIR}.tar.bz2",
            root / KWS_EN_DIR,
            "tokens.txt",
        )

    print(f"All requested models ready under {root}")


if __name__ == "__main__":
    main()
