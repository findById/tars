#!/usr/bin/env python3
"""TARS Voice Wake-Word + Command Capture Worker.

Runs dual streaming sherpa-onnx KeywordSpotters in parallel:
  - English GigaSpeech 3.3M KWS -> acoustic /tɑːrz/ ("hey tars", "tars")
  - Chinese WenetSpeech 3.3M KWS -> pinyin ("塔斯")
Combined with SenseVoice offline ASR for bilingual command transcription.
"""

from __future__ import annotations

import argparse
import collections
import json
import os
import queue
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path
from typing import Any

import numpy as np

SAMPLE_RATE = 16000
CHUNK_SAMPLES = 1600  # 100ms
DEFAULT_WAKE_WORDS = ["hey tars", "塔斯"]
DEFAULT_KWS_THRESHOLD = 0.25
MODELS_DIR = Path(os.environ.get("TARS_MODELS_DIR", "~/.tars/models")).expanduser()

KNOWN_ZH_KWS = {
    "塔斯": "t ǎ s ī @塔斯",
    "你好塔斯": "n ǐ h ǎo t ǎ s ī @你好塔斯",
    "嘿塔斯": "h ēi t ǎ s ī @嘿塔斯",
}

# English GigaSpeech BPE entries strictly requiring "hey" + /tɑːrz/ to minimize false wakes.
DEFAULT_EN_KWS = [
    "▁HE Y ▁TA R S @hey_tars",
    "▁HE Y ▁TA R Z @hey_tars",
    "▁HE Y ▁T AR S @hey_tars",
    "▁HE Y ▁T AR Z @hey_tars",
]

# Strict English wake: must start with "hey"/"嘿" + (tars | tarz | trs | ts | t),
# plus "he" + (tars | tarz | trs | ts) for clipped ASR like "he,ts,..." without matching bare "he t...".
EN_WAKE_PATTERNS = [
    r"(?:hey|嘿)[\s,，、]*(?:tars|tarz|trs|ts|t)(?![a-zA-Z])",
    r"\bhe[\s,，、]+(?:tars|tarz|trs|ts)(?![a-zA-Z])",
]

ZH_WAKE_PATTERNS = [
    r"(?:你好|嘿)?(?:塔尔斯|塔尔兹|塔斯|塔思|ter尔斯)",
]

FILLER_NOISE = {"哎", "嗯", "啊", "哦", "呃", "呵", "哈", "oh", "uh", "um", "hm", "hmm", "ah", "eh", "yeah", "yep", "a", "i"}


def emit(payload: dict[str, Any]) -> None:
    sys.stdout.write(json.dumps(payload, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def load_kws_config(cfg_path: str | None) -> tuple[list[str], float]:
    raw_path = cfg_path or os.environ.get("TARS_CONFIG") or "~/.tars/config.json"
    p = Path(raw_path).expanduser()
    if not p.exists():
        return list(DEFAULT_WAKE_WORDS), DEFAULT_KWS_THRESHOLD
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
        words = [str(w).strip() for w in (data.get("wake_words") or DEFAULT_WAKE_WORDS) if str(w).strip()]
        threshold = float(data.get("kws_threshold", DEFAULT_KWS_THRESHOLD))
        return words or list(DEFAULT_WAKE_WORDS), threshold
    except Exception:
        return list(DEFAULT_WAKE_WORDS), DEFAULT_KWS_THRESHOLD


def find_model_dir(keyword: str) -> Path | None:
    if not MODELS_DIR.exists():
        return None
    for p in sorted(MODELS_DIR.iterdir()):
        if p.is_dir() and keyword in p.name:
            return p
    return None


def play_chime_sync(audio_q: queue.Queue[np.ndarray]) -> None:
    if sys.platform == "darwin" and shutil.which("afplay"):
        sound = Path("/System/Library/Sounds/Tink.aiff")
        if sound.exists():
            try:
                subprocess.run(["afplay", str(sound)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=2)
            except Exception:
                pass
            time.sleep(0.15)
    while not audio_q.empty():
        try:
            audio_q.get_nowait()
        except queue.Empty:
            break


def extract_wake_command(text: str, wake_words: list[str]) -> tuple[str | None, str]:
    cleaned = text.strip()
    if not cleaned:
        return None, ""

    cjk_custom = [re.escape(w) for w in wake_words if re.search(r"[\u4e00-\u9fff]", w)]
    en_custom = [re.escape(w) for w in wake_words if not re.search(r"[\u4e00-\u9fff]", w)]

    zh_all = cjk_custom + ZH_WAKE_PATTERNS
    if zh_all:
        zh_re = re.compile(r"(" + "|".join(zh_all) + r")[\s.,，。：:、!！?？]*")
        m = zh_re.search(cleaned)
        if m and m.start() <= 6:
            rest = cleaned[m.end():].strip(" \t\r\n.,，。！？!?：:、")
            return m.group(1), rest

    en_all = en_custom + EN_WAKE_PATTERNS
    if en_all:
        en_re = re.compile(r"(?i)(?:^|[\s.,，。！？!?])(" + "|".join(en_all) + r")[\s.,，。：:、!！?？]*")
        m = en_re.search(cleaned)
        if m and m.start() <= 10:
            rest = cleaned[m.end():].strip(" \t\r\n.,，。！？!?：:、")
            return m.group(1), rest

    return None, cleaned


def _make_spotter(kws_dir: Path, lines: list[str], score: float, threshold: float) -> tuple[Any, Path]:
    import sherpa_onnx  # type: ignore[import-not-found]

    fd, tmp_name = tempfile.mkstemp(prefix="tars_kw_", suffix=".txt")
    os.close(fd)
    kw_tmp = Path(tmp_name)
    kw_tmp.write_text("\n".join(lines) + "\n", encoding="utf-8")

    encoder = next(kws_dir.glob("encoder-*.int8.onnx"), None) or next(kws_dir.glob("encoder-*.onnx"))
    decoder = next(kws_dir.glob("decoder-*.int8.onnx"), None) or next(kws_dir.glob("decoder-*.onnx"))
    joiner = next(kws_dir.glob("joiner-*.int8.onnx"), None) or next(kws_dir.glob("joiner-*.onnx"))
    spotter = sherpa_onnx.KeywordSpotter(
        tokens=str(kws_dir / "tokens.txt"),
        encoder=str(encoder),
        decoder=str(decoder),
        joiner=str(joiner),
        keywords_file=str(kw_tmp),
        keywords_score=score,
        keywords_threshold=threshold,
        num_threads=1,
    )
    return spotter, kw_tmp


def build_engines(wake_words: list[str], kws_threshold: float) -> tuple[Any, list[Any], list[Path]]:
    import sherpa_onnx  # type: ignore[import-not-found]

    sv_dir = find_model_dir("sense-voice")
    if sv_dir is None:
        raise RuntimeError(f"SenseVoice model not found under {MODELS_DIR}")
    sv_model = sv_dir / "model.int8.onnx"
    if not sv_model.exists():
        sv_model = sv_dir / "model.onnx"
    recognizer = sherpa_onnx.OfflineRecognizer.from_sense_voice(
        model=str(sv_model),
        tokens=str(sv_dir / "tokens.txt"),
        num_threads=2,
        language="",
        use_itn=True,
    )

    spotters: list[Any] = []
    tmp_files: list[Path] = []
    eff_th = max(0.15, min(kws_threshold, 0.25))

    zh_kws_dir = find_model_dir("kws-zipformer-wenetspeech")
    if zh_kws_dir is not None:
        zh_lines = [KNOWN_ZH_KWS[w] for w in wake_words if w in KNOWN_ZH_KWS] or [KNOWN_ZH_KWS["塔斯"]]
        sp, tf = _make_spotter(zh_kws_dir, zh_lines, score=2.0, threshold=eff_th)
        spotters.append(sp)
        tmp_files.append(tf)

    en_kws_dir = find_model_dir("kws-zipformer-gigaspeech")
    if en_kws_dir is not None:
        sp, tf = _make_spotter(en_kws_dir, DEFAULT_EN_KWS, score=2.0, threshold=eff_th)
        spotters.append(sp)
        tmp_files.append(tf)

    return recognizer, spotters, tmp_files


def transcribe(recognizer: Any, samples: np.ndarray, sr: int = SAMPLE_RATE) -> str:
    if len(samples) < int(sr * 0.25):
        return ""
    stream = recognizer.create_stream()
    stream.accept_waveform(sr, samples.astype(np.float32))
    recognizer.decode_stream(stream)
    return stream.result.text.strip()


def run_test_wav(wav_path: Path, recognizer: Any, spotters: list[Any], wake_words: list[str]) -> None:
    import soundfile as sf  # type: ignore[import-not-found]

    samples, sr = sf.read(str(wav_path), dtype="float32", always_2d=False)
    if getattr(samples, "ndim", 1) > 1:
        samples = np.mean(samples, axis=1, dtype=np.float32)

    # Pad 0.4s trailing silence so streaming Zipformer KWS flushes its final token on short clips.
    padded = np.concatenate([samples, np.zeros(int(sr * 0.4), dtype=np.float32)])
    kws_hit = ""
    for sp in spotters:
        kstream = sp.create_stream()
        kstream.accept_waveform(int(sr), padded)
        kstream.input_finished()
        while sp.is_ready(kstream):
            sp.decode_stream(kstream)
            res = sp.get_result(kstream)
            if res:
                kws_hit = res.replace("_", " ")
                sp.reset_stream(kstream)
                break
        if kws_hit:
            break

    text = transcribe(recognizer, samples, int(sr))
    matched, cmd = extract_wake_command(text, wake_words)
    if kws_hit or matched:
        emit({"event": "wake", "word": matched or kws_hit, "raw_transcript": text})
        # If acoustic KWS hit on an utterance whose ASR text only had the wake word, wait for command;
        # otherwise emit the stripped command (or full text if acoustic KWS hit and ASR had non-wake words).
        if matched:
            if cmd:
                emit({"event": "command", "text": cmd})
        elif len(text.split()) >= 3 or len(text) >= 8:
            emit({"event": "command", "text": text})
    else:
        emit({"event": "no_wake", "raw_transcript": text})


def run_mic_loop(
    recognizer: Any,
    spotters: list[Any],
    wake_words: list[str],
    kws_threshold: float,
    base_vad_rms: float,
    follow_up_sec: float = 10.0,
) -> None:
    import sounddevice as sd  # type: ignore[import-not-found]

    audio_q: queue.Queue[np.ndarray] = queue.Queue(maxsize=128)
    paused = threading.Event()
    continuous = threading.Event()
    awaiting_reply = threading.Event()
    suppress_next_followup = threading.Event()
    awaiting_since = [0.0]
    follow_up_until = [0.0]
    stop_ev = threading.Event()

    def drain_audio_q() -> None:
        while not audio_q.empty():
            try:
                audio_q.get_nowait()
            except queue.Empty:
                break

    def stdin_control() -> None:
        for line in sys.stdin:
            cmd = line.strip().lower()
            if cmd == "pause":
                paused.set()
            elif cmd == "resume":
                time.sleep(0.35)
                drain_audio_q()
                awaiting_reply.clear()
                paused.clear()
                if suppress_next_followup.is_set():
                    suppress_next_followup.clear()
                    follow_up_until[0] = 0.0
                elif not continuous.is_set() and follow_up_sec > 0:
                    follow_up_until[0] = time.monotonic() + follow_up_sec
                    emit({"event": "followup_start", "seconds": round(follow_up_sec, 1)})
            elif cmd == "continuous_on":
                continuous.set()
                suppress_next_followup.clear()
                follow_up_until[0] = 0.0
                drain_audio_q()
                emit({"event": "mode", "continuous": True})
            elif cmd == "continuous_off":
                continuous.clear()
                awaiting_reply.clear()
                follow_up_until[0] = 0.0
                drain_audio_q()
                emit({"event": "mode", "continuous": False})
            elif cmd == "end_session":
                continuous.clear()
                follow_up_until[0] = 0.0
                suppress_next_followup.set()
                drain_audio_q()
                emit({"event": "session_ended"})
            elif cmd in {"quit", "stop"}:
                stop_ev.set()
                break

    threading.Thread(target=stdin_control, daemon=True).start()

    def callback(indata: np.ndarray, _frames: int, _time_info: Any, _status: Any) -> None:
        if paused.is_set() or awaiting_reply.is_set():
            return
        try:
            audio_q.put_nowait(indata[:, 0].copy())
        except queue.Full:
            pass

    kstreams = [(sp, sp.create_stream()) for sp in spotters]
    pre_roll: collections.deque[np.ndarray] = collections.deque(maxlen=4)
    mode = "idle"
    kws_triggered_in_utterance = ""
    utterance: list[np.ndarray] = []
    speech_started = False
    silence_chunks = 0
    wait_chunks = 0

    with sd.InputStream(samplerate=SAMPLE_RATE, channels=1, dtype="float32", blocksize=CHUNK_SAMPLES, callback=callback):
        noise_samples = []
        for _ in range(5):
            try:
                c = audio_q.get(timeout=0.3)
                noise_samples.append(float(np.sqrt(np.mean(c * c))))
            except queue.Empty:
                break
        noise_floor = float(np.median(noise_samples)) if noise_samples else 0.0005
        vad_rms = max(base_vad_rms, min(noise_floor * 3.0, 0.012))

        emit({
            "event": "ready",
            "wake_words": wake_words,
            "kws_engines": len(spotters),
            "kws_threshold": kws_threshold,
            "vad_rms": round(vad_rms, 5),
            "noise_floor": round(noise_floor, 5),
        })

        while not stop_ev.is_set():
            if awaiting_reply.is_set() and (time.monotonic() - awaiting_since[0]) > 35.0:
                awaiting_reply.clear()
                drain_audio_q()

            if paused.is_set() or awaiting_reply.is_set():
                for sp, ks in kstreams:
                    sp.reset_stream(ks)
                utterance.clear()
                pre_roll.clear()
                speech_started = False
                silence_chunks = 0
                kws_triggered_in_utterance = ""
                mode = "idle"
                time.sleep(0.05)
                continue

            try:
                chunk = audio_q.get(timeout=0.2)
            except queue.Empty:
                continue

            rms = float(np.sqrt(np.mean(chunk * chunk)))
            is_speech = rms >= vad_rms

            # Expire short Follow-Up window back to wake-word IDLE when user stays quiet.
            if not continuous.is_set() and follow_up_until[0] > 0 and not speech_started:
                if time.monotonic() >= follow_up_until[0]:
                    follow_up_until[0] = 0.0
                    pre_roll.clear()
                    emit({"event": "followup_timeout"})

            # Open-mic listening: either persistent Continuous Mode (Tutor/Skill) or Siri-style short Follow-Up window.
            in_continuous = continuous.is_set()
            in_follow_up = (not in_continuous) and (follow_up_until[0] > 0)
            if in_continuous or in_follow_up:
                if is_speech:
                    if not speech_started:
                        utterance.extend(pre_roll)
                        pre_roll.clear()
                        speech_started = True
                    silence_chunks = 0
                    utterance.append(chunk)
                elif speech_started:
                    utterance.append(chunk)
                    silence_chunks += 1
                else:
                    pre_roll.append(chunk)

                if speech_started and (silence_chunks >= 10 or len(utterance) >= 150):
                    pcm = np.concatenate(utterance)
                    utterance.clear()
                    pre_roll.clear()
                    speech_started = False
                    silence_chunks = 0
                    text = transcribe(recognizer, pcm)
                    _, stripped = extract_wake_command(text, wake_words)
                    final_cmd = (stripped or text).strip()
                    clean_tok = final_cmd.strip(" .,，。！？!?:：").lower()
                    has_meaningful = bool(re.search(r"[\u4e00-\u9fff]|[A-Za-z]{2,}", final_cmd))
                    if in_follow_up and (len(pcm) < int(SAMPLE_RATE * 0.35) or clean_tok in FILLER_NOISE):
                        has_meaningful = False
                    if has_meaningful:
                        follow_up_until[0] = 0.0
                        awaiting_since[0] = time.monotonic()
                        awaiting_reply.set()
                        emit({"event": "command", "text": final_cmd})
                continue

            if mode == "idle":
                for sp, ks in kstreams:
                    ks.accept_waveform(SAMPLE_RATE, chunk)
                    while sp.is_ready(ks):
                        sp.decode_stream(ks)
                    hit = sp.get_result(ks)
                    if hit:
                        sp.reset_stream(ks)
                        kws_triggered_in_utterance = hit.replace("_", " ")

                if is_speech:
                    if not speech_started:
                        utterance.extend(pre_roll)
                        pre_roll.clear()
                        speech_started = True
                    silence_chunks = 0
                    utterance.append(chunk)
                    if len(utterance) > 120:
                        utterance = utterance[-120:]
                elif speech_started:
                    utterance.append(chunk)
                    silence_chunks += 1
                    if silence_chunks >= 8:
                        pcm = np.concatenate(utterance)
                        utterance.clear()
                        speech_started = False
                        silence_chunks = 0
                        kws_hit = kws_triggered_in_utterance
                        kws_triggered_in_utterance = ""

                        text = transcribe(recognizer, pcm)
                        matched, cmd_text = extract_wake_command(text, wake_words)
                        wake_word = matched or kws_hit
                        if wake_word:
                            emit({"event": "wake", "word": wake_word})
                            # If text matched wake prefix -> dispatch stripped remainder;
                            # if acoustic KWS hit on a longer utterance where ASR mangled "TARS", still dispatch!
                            final_cmd = cmd_text if matched else (text if (len(text.split()) >= 3 or len(text) >= 8) else "")
                            if final_cmd:
                                awaiting_since[0] = time.monotonic()
                                awaiting_reply.set()
                                emit({"event": "command", "text": final_cmd})
                            else:
                                play_chime_sync(audio_q)
                                pre_roll.clear()
                                mode = "recording"
                                wait_chunks = 0
                        elif text:
                            emit({"event": "heard", "text": text})
                else:
                    pre_roll.append(chunk)
                    if kws_triggered_in_utterance:
                        w = kws_triggered_in_utterance
                        kws_triggered_in_utterance = ""
                        emit({"event": "wake", "word": w})
                        play_chime_sync(audio_q)
                        pre_roll.clear()
                        mode = "recording"
                        wait_chunks = 0
            else:
                wait_chunks += 1
                if is_speech:
                    if not speech_started:
                        utterance.extend(pre_roll)
                        pre_roll.clear()
                        speech_started = True
                    silence_chunks = 0
                    utterance.append(chunk)
                elif speech_started:
                    utterance.append(chunk)
                    silence_chunks += 1
                else:
                    pre_roll.append(chunk)

                done_by_silence = speech_started and silence_chunks >= 10
                done_by_maxlen = len(utterance) >= 150
                timed_out_idle = (not speech_started) and wait_chunks >= 80

                if done_by_silence or done_by_maxlen:
                    pcm = np.concatenate(utterance) if utterance else np.zeros(0, dtype=np.float32)
                    utterance.clear()
                    pre_roll.clear()
                    speech_started = False
                    silence_chunks = 0
                    text = transcribe(recognizer, pcm)
                    _, stripped = extract_wake_command(text, wake_words)
                    final_cmd = (stripped or text).strip()
                    if final_cmd:
                        mode = "idle"
                        awaiting_since[0] = time.monotonic()
                        awaiting_reply.set()
                        emit({"event": "command", "text": final_cmd})
                elif timed_out_idle:
                    utterance.clear()
                    pre_roll.clear()
                    mode = "idle"
                    emit({"event": "timeout"})


def main() -> None:
    parser = argparse.ArgumentParser(description="TARS Voice Wake-Word + Command Listener")
    parser.add_argument("--config", default=None, help="Path to tars config.json")
    parser.add_argument("--vad-rms", type=float, default=0.0035, help="Minimum energy VAD RMS threshold")
    parser.add_argument("--follow-up-sec", type=float, default=10.0, help="Siri-style wake-free follow-up window after normal replies (0 to disable)")
    parser.add_argument("--test-wav", type=Path, default=None, help="Run offline wake+STT test on a WAV file")
    args = parser.parse_args()

    wake_words, kws_threshold = load_kws_config(args.config)
    tmp_files: list[Path] = []
    try:
        recognizer, spotters, tmp_files = build_engines(wake_words, kws_threshold)
        if args.test_wav is not None:
            run_test_wav(args.test_wav.expanduser(), recognizer, spotters, wake_words)
        else:
            run_mic_loop(recognizer, spotters, wake_words, kws_threshold, args.vad_rms, args.follow_up_sec)
    except KeyboardInterrupt:
        pass
    except Exception as exc:
        emit({"event": "error", "error": str(exc)})
        sys.exit(1)
    finally:
        for tf in tmp_files:
            tf.unlink(missing_ok=True)


if __name__ == "__main__":
    main()
