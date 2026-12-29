#!/usr/bin/env python3
"""JSON-lines Sherpa-onnx TTS worker for pkrss-local-helper."""
from __future__ import annotations

import io
import json
import os
import re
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

try:
    import pyopenjtalk
except Exception:  # pragma: no cover
    pyopenjtalk = None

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

# OpenJTalk phone -> IPA (Piper Japanese voices). Multi-char IPA is split later.
_OPENJTALK_TO_IPA = {
    "a": "a", "i": "i", "u": "ɯ", "e": "e", "o": "o",
    "k": "k", "ky": "kʲ", "kw": "kʷ", "g": "ɡ", "gy": "ɡʲ", "gw": "ɡʷ",
    "s": "s", "sh": "ɕ", "z": "z", "j": "dʑ",
    "t": "t", "ts": "ts", "ty": "tʲ", "ch": "tɕ", "d": "d", "dy": "dʲ",
    "n": "n", "ny": "nʲ", "h": "h", "hy": "hʲ", "f": "ɸ",
    "b": "b", "by": "bʲ", "p": "p", "py": "pʲ", "m": "m", "my": "mʲ",
    "y": "j", "r": "ɾ", "ry": "ɾʲ", "w": "w", "v": "v",
    "N": "ɴ", "cl": "ʔ",
}
_JA_PROSODY = frozenset({"↑", "↓", "#", ",", ".", "?"})
_JA_DEVOICED = frozenset({"A", "I", "U", "E", "O"})
_JA_MORA_FINAL = frozenset({"a", "i", "u", "e", "o", "A", "I", "U", "E", "O", "N", "cl"})
_JA_SENTENCE_END = re.compile(r"[。．！？!?]+[」』）】〉》”’\"')\]\s]*")
_JA_PHONE = re.compile(r"\-(.*?)\+")
_JA_NO_FEATURE = -50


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


def piper_config(model_dir: Path) -> dict:
    for js in sorted(model_dir.glob("*.onnx.json")):
        try:
            return json.loads(js.read_text(encoding="utf-8"))
        except Exception:
            pass
    return {}


def _ja_numeric(pattern: str, label: str) -> int:
    m = re.search(pattern, label)
    if not m:
        return _JA_NO_FEATURE
    try:
        return int(m.group(1))
    except ValueError:
        return _JA_NO_FEATURE


def _ja_split_sentences(text: str) -> list[str]:
    sentences: list[str] = []
    start = 0
    for match in _JA_SENTENCE_END.finditer(text):
        if match.group(0) == ".":
            before = text[match.start() - 1] if match.start() > 0 else ""
            after = text[match.end()] if match.end() < len(text) else ""
            if before.isdigit() and after.isdigit():
                continue
        sentence = text[start:match.end()].strip()
        if sentence:
            sentences.append(sentence)
        start = match.end()
    tail = text[start:].strip()
    if tail:
        sentences.append(tail)
    return sentences


def _ja_phonemize_sentence(sentence: str) -> list[str]:
    if pyopenjtalk is None:
        raise RuntimeError("pyopenjtalk-plus not installed")
    labels = pyopenjtalk.make_label(pyopenjtalk.run_frontend(sentence))
    phones: list[str] = []
    n = len(labels)
    for i, label in enumerate(labels):
        m = _JA_PHONE.search(label)
        if not m:
            continue
        phone = m.group(1)
        if phone in _JA_DEVOICED:
            phone = phone.lower()
        if phone == "sil":
            if i == n - 1:
                phones.append("?" if _ja_numeric(r"!(\d+)_", label) == 1 else ".")
            continue
        if phone == "pau":
            phones.append(",")
            continue
        phones.append(phone)
        if i >= n - 1:
            continue
        a1 = _ja_numeric(r"/A:([0-9\-]+)\+", label)
        a2 = _ja_numeric(r"\+(\d+)\+", label)
        a3 = _ja_numeric(r"\+(\d+)/", label)
        f1 = _ja_numeric(r"/F:(\d+)_", label)
        a2_next = _ja_numeric(r"\+(\d+)\+", labels[i + 1])
        if a3 == 1 and a2_next == 1 and phone in _JA_MORA_FINAL:
            phones.append("#")
        elif a1 == 0 and a2_next == (a2 + 1) and a2 != f1:
            phones.append("↓")
        elif a2 == 1 and a2_next == 2:
            phones.append("↑")
    return phones


def phonemize_japanese(text: str) -> list[list[str]]:
    out: list[list[str]] = []
    for sentence in _ja_split_sentences(text):
        ipa: list[str] = []
        for phone in _ja_phonemize_sentence(sentence):
            if phone in _JA_PROSODY:
                ipa.append(phone)
                continue
            mapped = _OPENJTALK_TO_IPA.get(phone)
            if mapped:
                ipa.extend(mapped)
        if ipa:
            out.append(ipa)
    return out


def espeak_voice_for(lang: str, model_dir: Path) -> str:
    meta = piper_config(model_dir)
    v = (meta.get("espeak") or {}).get("voice")
    if v:
        return str(v)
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
    cfg_json = piper_config(model_dir)
    phoneme_type = str(cfg_json.get("phoneme_type") or "")
    model_name = model_dir.name.lower()
    use_japanese = phoneme_type == "japanese" or (
        not phoneme_type and ("ja_jp" in model_name or "ja-jp" in model_name)
    )
    use_phonemize = (not use_japanese) and (bool(data_dir) or kind in ("piper", "mimic3", "mms"))
    if use_japanese and pyopenjtalk is None:
        raise RuntimeError("pyopenjtalk-plus not installed")
    if use_phonemize and phonemize_espeak is None:
        raise RuntimeError("piper_phonemize not installed")
    cfg = sherpa_onnx.OfflineTtsConfig(
        model=sherpa_onnx.OfflineTtsModelConfig(
            vits=sherpa_onnx.OfflineTtsVitsModelConfig(
                model=str(onnx),
                tokens=str(tokens),
                lexicon="" if (use_phonemize or use_japanese) else lexicon,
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
        "use_japanese": use_japanese,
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
    if meta.get("use_japanese"):
        sentences = phonemize_japanese(text)
        if not sentences:
            raise RuntimeError("Japanese phonemizer produced no phonemes")
        gen.phoneme_codepoints = [[ord(c) for c in s] for s in sentences]
        audio = tts.generate("", gen)
    elif meta.get("use_phonemize"):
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
