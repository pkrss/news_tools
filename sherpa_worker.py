#!/usr/bin/env python3
"""JSON-lines Sherpa-onnx TTS worker for pkrss-local-helper."""
from __future__ import annotations

import io
import json
import os
import sys
import threading
import wave
from collections import OrderedDict
from pathlib import Path
from typing import Any, Optional

try:
    import numpy as np
    import sherpa_onnx
except Exception as e:  # pragma: no cover
    sherpa_onnx = None
    np = None
    _IMPORT_ERROR = str(e)
else:
    _IMPORT_ERROR = ""

try:
    from piper_phonemize import phonemize_espeak
except Exception:  # pragma: no cover
    phonemize_espeak = None  # type: ignore

def _env_int(name: str, default: int) -> int:
    try:
        return max(1, int(os.environ.get(name, "") or default))
    except ValueError:
        return default

MAX_CACHED = _env_int("SHERPATTS_MAX_CACHED", 4)
NUM_THREADS = _env_int("SHERPATTS_NUM_THREADS", 2)
MAX_CHARS = int(os.environ.get("SHERPATTS_MAX_CHARS", "4000"))

_cache: "OrderedDict[str, tuple[Any, dict[str, Any]]]" = OrderedDict()
_cache_lock = threading.Lock()


def reply(obj: dict) -> None:
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def _ensure_ready() -> None:
    if sherpa_onnx is None or np is None:
        raise RuntimeError(f"sherpa-onnx import failed: {_IMPORT_ERROR}")


def find_file(model_dir: Path, patterns: list[str]) -> Optional[Path]:
    for pat in patterns:
        hits = sorted(model_dir.glob(pat))
        if hits:
            return hits[0]
    return None


def sanitize_piper_tokens(tokens_path: Path) -> Path:
    """Drop multi-codepoint token lines that sherpa-onnx Piper reader rejects."""
    raw = tokens_path.read_text(encoding="utf-8")
    keep: list[str] = []
    dropped = False
    for line in raw.splitlines():
        if not line.strip():
            continue
        tok = line.rsplit(" ", 1)[0]
        if len(tok) > 1:
            dropped = True
            continue
        keep.append(line)
    if not dropped:
        return tokens_path
    out = tokens_path.with_name("tokens.sherpa.txt")
    out.write_text("\n".join(keep) + "\n", encoding="utf-8")
    return out


def resolve_vits_paths(model_dir: Path) -> tuple[Path, Path, str, str, str]:
    onnx = find_file(model_dir, ["*.onnx", "model.onnx", "**/model.onnx"])
    if not onnx:
        raise FileNotFoundError(f"No .onnx in {model_dir}")
    tokens = find_file(model_dir, ["tokens.txt"])
    if not tokens:
        raise FileNotFoundError(f"No tokens.txt in {model_dir}")
    tokens = sanitize_piper_tokens(tokens)

    espeak = model_dir / "espeak-ng-data"
    lexicon_path = find_file(model_dir, ["lexicon.txt"])
    lexicon = ""
    data_dir = ""
    if espeak.is_dir():
        data_dir = str(espeak)
    elif lexicon_path:
        lexicon = str(lexicon_path)

    fsts = []
    for name in ("phone.fst", "date.fst", "number.fst"):
        p = model_dir / name
        if p.is_file():
            fsts.append(str(p))
    return onnx, tokens, lexicon, data_dir, ",".join(fsts)


def espeak_voice_for(lang: str, model_dir: Path) -> str:
    for js in model_dir.glob("*.onnx.json"):
        try:
            meta = json.loads(js.read_text(encoding="utf-8"))
            v = (meta.get("espeak") or {}).get("voice")
            if v:
                return str(v)
        except Exception:
            pass
    low = str(lang or "en").replace("_", "-").lower()
    mapping = {
        "zh": "cmn", "zh-cn": "cmn", "zh-tw": "cmn", "ja": "ja", "ja-jp": "ja",
        "ko": "ko", "ko-kr": "ko", "en": "en-us", "en-us": "en-us",
        "en-gb": "en-gb", "de": "de", "fr": "fr-fr", "es": "es", "it": "it",
        "ru": "ru", "pt": "pt", "pt-br": "pt-br", "nl": "nl", "pl": "pl",
        "tr": "tr", "vi": "vi", "uk": "uk", "id": "id", "hi": "hi",
        "ar": "ar", "sv": "sv", "cs": "cs", "th": "th",
    }
    if low in mapping:
        return mapping[low]
    base = low.split("-")[0]
    return mapping.get(base, base or "en-us")


def create_vits_tts(model_dir: Path, kind: str, lang: str):
    onnx, tokens, lexicon, data_dir, rule_fsts = resolve_vits_paths(model_dir)
    use_phonemize = bool(data_dir) or kind in ("piper", "mimic3", "mms")
    if use_phonemize and phonemize_espeak is None:
        raise RuntimeError("piper_phonemize not installed")
    cfg = sherpa_onnx.OfflineTtsConfig(
        model=sherpa_onnx.OfflineTtsModelConfig(
            vits=sherpa_onnx.OfflineTtsVitsModelConfig(
                model=str(onnx),
                tokens=str(tokens),
                lexicon="" if use_phonemize else lexicon,
                data_dir="",
            ),
            provider="cpu",
            debug=False,
            num_threads=NUM_THREADS,
        ),
        rule_fsts=rule_fsts,
        max_num_sentences=2,
    )
    if not cfg.validate():
        raise RuntimeError("Invalid VITS TTS config")
    return sherpa_onnx.OfflineTts(cfg), {
        "use_phonemize": use_phonemize,
        "espeak": espeak_voice_for(lang, model_dir) if use_phonemize else "",
    }


def _kokoro_model_file(model_dir: Path) -> Optional[Path]:
    for name in ("model.onnx", "model.int8.onnx"):
        p = model_dir / name
        if p.is_file():
            return p
    return find_file(model_dir, ["*.onnx", "**/model.onnx"])


def create_kokoro_tts(model_dir: Path):
    model = _kokoro_model_file(model_dir)
    if not model:
        raise FileNotFoundError(f"No Kokoro .onnx in {model_dir}")
    tokens = find_file(model_dir, ["tokens.txt"])
    voices = find_file(model_dir, ["voices.bin"])
    if not tokens or not voices:
        raise FileNotFoundError(f"Kokoro tokens/voices missing in {model_dir}")
    lexicons = []
    for pat in ("lexicon-us-en.txt", "lexicon-zh.txt", "lexicon.txt"):
        p = model_dir / pat
        if p.is_file():
            lexicons.append(str(p))
    fsts = []
    for name in ("phone-zh.fst", "date-zh.fst", "number-zh.fst"):
        p = model_dir / name
        if p.is_file():
            fsts.append(str(p))
    cfg = sherpa_onnx.OfflineTtsConfig(
        model=sherpa_onnx.OfflineTtsModelConfig(
            kokoro=sherpa_onnx.OfflineTtsKokoroModelConfig(
                model=str(model),
                voices=str(voices),
                tokens=str(tokens),
                lexicon=",".join(lexicons),
            ),
            provider="cpu",
            debug=False,
            num_threads=NUM_THREADS,
        ),
        rule_fsts=",".join(fsts),
        max_num_sentences=2,
    )
    if not cfg.validate():
        raise RuntimeError("Invalid Kokoro TTS config")
    return sherpa_onnx.OfflineTts(cfg), {"use_phonemize": False, "espeak": ""}


def get_tts(model_dir: Path, kind: str, lang: str):
    key = str(model_dir)
    with _cache_lock:
        if key in _cache:
            _cache.move_to_end(key)
            return _cache[key]
    if kind == "kokoro":
        tts, meta = create_kokoro_tts(model_dir)
    else:
        tts, meta = create_vits_tts(model_dir, kind, lang)
    with _cache_lock:
        _cache[key] = (tts, meta)
        _cache.move_to_end(key)
        while len(_cache) > MAX_CACHED:
            _cache.popitem(last=False)
    return tts, meta


def synthesize(text: str, model_dir: Path, kind: str, lang: str, speed: float, sid: int) -> tuple[bytes, int]:
    _ensure_ready()
    tts, meta = get_tts(model_dir, kind, lang)
    speed = max(0.5, min(2.0, float(speed) or 1.0))
    if kind == "kokoro" and int(sid) == 0 and str(lang).lower().replace("_", "-").startswith("zh"):
        sid = 47
    gen = sherpa_onnx.GenerationConfig()
    gen.sid = int(sid)
    gen.speed = speed
    gen.silence_scale = 0.2
    if kind == "kokoro" and lang:
        gen.extra["lang"] = str(lang).replace("_", "-")
    if meta.get("use_phonemize"):
        if phonemize_espeak is None:
            raise RuntimeError("piper_phonemize missing")
        sentences = phonemize_espeak(text, meta.get("espeak") or "en-us")
        gen.phoneme_codepoints = [[ord(c) for c in s] for s in sentences]
        audio = tts.generate("", gen)
    else:
        audio = tts.generate(text, gen)
    if audio is None or len(audio.samples) == 0:
        raise RuntimeError("TTS produced empty audio")
    samples = np.asarray(audio.samples, dtype=np.float32)
    samples = np.clip(samples, -1.0, 1.0)
    pcm = (samples * 32767.0).astype(np.int16)
    buf = io.BytesIO()
    with wave.open(buf, "wb") as wf:
        wf.setnchannels(1)
        wf.setsampwidth(2)
        wf.setframerate(int(audio.sample_rate))
        wf.writeframes(pcm.tobytes())
    return buf.getvalue(), int(audio.sample_rate)


def handle(msg: dict) -> dict:
    op = str(msg.get("op") or "tts")
    if op == "status":
        return {"ok": True, "installed": bool(sherpa_onnx and np), "error": _IMPORT_ERROR}
    if op != "tts":
        raise ValueError(f"unknown op: {op}")
    _ensure_ready()
    text = str(msg.get("text") or "").strip()
    if not text:
        raise ValueError("text required")
    if len(text) > MAX_CHARS:
        text = text[:MAX_CHARS]
    model_dir = Path(str(msg.get("modelDir") or ""))
    if not model_dir.is_dir():
        raise FileNotFoundError(f"model dir missing: {model_dir}")
    kind = str(msg.get("kind") or "vits")
    lang = str(msg.get("lang") or "en")
    speed = float(msg.get("speed") or 1.0)
    sid = int(msg.get("sid") or 0)
    wav, sample_rate = synthesize(text, model_dir, kind, lang, speed, sid)
    out_path = str(msg.get("output") or "").strip()
    if out_path:
        Path(out_path).write_bytes(wav)
    return {"ok": True, "bytes": len(wav), "sampleRate": sample_rate}


def main() -> None:
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
            reply(handle(msg))
        except Exception as e:
            reply({"ok": False, "error": str(e)})


if __name__ == "__main__":
    main()
