#!/usr/bin/env python3
"""JSON-lines Argos Translate worker for pkrss-local-helper."""
from __future__ import annotations

import json
import re
import sys
from typing import Any, Optional

_TRAD_CHARS = set("國語體們來時東車門開關風發與對過從點這還為說經會應關廣長條見書後當麼齊")
_SENT_SPLIT_RE = re.compile(r"(?<=[\.\!\?\n。！？；;])\s+")
_NON_LATIN = frozenset({"zh", "zt", "ja", "ko", "ru", "ar", "he", "th", "hi", "el"})
_model_cache: dict[str, Any] = {}


def reply(obj: dict) -> None:
    sys.stdout.write(json.dumps(obj, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def normalize_lang(code: Optional[str]) -> str:
    c = str(code or "").strip().replace("_", "-").lower()
    if not c or c in ("auto", "und", "unknown"):
        return ""
    if c in ("zh-tw", "zh-hk", "zh-mo") or "hant" in c:
        return "zt"
    if c.startswith("zh"):
        return "zh"
    if c in ("pt-br", "pt-brs"):
        return "pb"
    if c == "no" or c.startswith("nb-") or c.startswith("nn-"):
        return "nb"
    return c.split("-")[0] or ""


def char_script_family(ch: str) -> str:
    cp = ord(ch)
    if (0x1100 <= cp <= 0x11FF) or (0x3130 <= cp <= 0x318F) or (0xAC00 <= cp <= 0xD7AF):
        return "hangul"
    if (0x3040 <= cp <= 0x309F) or (0x30A0 <= cp <= 0x30FF) or (0x31F0 <= cp <= 0x31FF):
        return "kana"
    if (0x3400 <= cp <= 0x4DBF) or (0x4E00 <= cp <= 0x9FFF) or (0xF900 <= cp <= 0xFAFF):
        return "han"
    if (0x0400 <= cp <= 0x04FF) or (0x0500 <= cp <= 0x052F):
        return "cyrillic"
    if (0x0600 <= cp <= 0x06FF) or (0x0750 <= cp <= 0x077F) or (0xFB50 <= cp <= 0xFDFF) or (0xFE70 <= cp <= 0xFEFF):
        return "arabic"
    if (0x0590 <= cp <= 0x05FF) or (0xFB1D <= cp <= 0xFB4F):
        return "hebrew"
    if 0x0E00 <= cp <= 0x0E7F:
        return "thai"
    if 0x0900 <= cp <= 0x097F:
        return "devanagari"
    if (0x0370 <= cp <= 0x03FF) or (0x1F00 <= cp <= 0x1FFF):
        return "greek"
    if (0x41 <= cp <= 0x5A) or (0x61 <= cp <= 0x7A) or (0xC0 <= cp <= 0x24F) or (0x1E00 <= cp <= 0x1EFF):
        return "latin"
    return "neutral"


def split_family(family: str) -> str:
    return "cjk" if family in ("han", "kana") else family


def guess_lang_from_script(text: str) -> Optional[str]:
    hangul = kana = han = cyrillic = arabic = hebrew = thai = devanagari = greek = latin = trad = 0
    for ch in text:
        f = char_script_family(ch)
        if f == "hangul":
            hangul += 1
        elif f == "kana":
            kana += 1
        elif f == "han":
            han += 1
            if ch in _TRAD_CHARS:
                trad += 1
        elif f == "cyrillic":
            cyrillic += 1
        elif f == "arabic":
            arabic += 1
        elif f == "hebrew":
            hebrew += 1
        elif f == "thai":
            thai += 1
        elif f == "devanagari":
            devanagari += 1
        elif f == "greek":
            greek += 1
        elif f == "latin":
            latin += 1
    cjk = han + kana
    scored = [
        ("ko", hangul),
        ("ja", cjk if kana > 0 else 0),
        ("zh", han if kana == 0 and han > 0 else 0),
        ("ru", cyrillic),
        ("ar", arabic),
        ("he", hebrew),
        ("th", thai),
        ("hi", devanagari),
        ("el", greek),
        ("latin", latin),
    ]
    scored.sort(key=lambda x: x[1], reverse=True)
    top, top_n = scored[0]
    if not top_n or top == "latin":
        return None
    if top == "zh":
        if han > 0 and trad / han >= 0.12:
            return "zt"
        return "zh"
    return top


def detect_lang(text: str) -> str:
    sample = re.sub(r"\s+", " ", str(text or "")).strip()[:800]
    if not sample:
        return "en"
    script = guess_lang_from_script(sample)
    if script:
        return normalize_lang(script) or "en"
    return "en"


def split_by_script(text: str) -> list[dict]:
    raw: list[dict] = []
    for ch in text:
        fam = split_family(char_script_family(ch))
        last = raw[-1] if raw else None
        if fam == "neutral":
            if last:
                last["text"] += ch
            else:
                raw.append({"family": "neutral", "text": ch})
            continue
        if last and last["family"] == fam:
            last["text"] += ch
        elif last and last["family"] == "neutral":
            last["family"] = fam
            last["text"] += ch
        else:
            raw.append({"family": fam, "text": ch})
    out = []
    for run in raw:
        fam, t = run["family"], run["text"]
        if fam == "neutral":
            out.append({"lang": None, "text": t})
        elif fam == "cjk":
            out.append({"lang": guess_lang_from_script(t), "text": t})
        elif fam == "hangul":
            out.append({"lang": "ko", "text": t})
        elif fam == "cyrillic":
            out.append({"lang": "ru", "text": t})
        elif fam == "arabic":
            out.append({"lang": "ar", "text": t})
        elif fam == "hebrew":
            out.append({"lang": "he", "text": t})
        elif fam == "thai":
            out.append({"lang": "th", "text": t})
        elif fam == "devanagari":
            out.append({"lang": "hi", "text": t})
        elif fam == "greek":
            out.append({"lang": "el", "text": t})
        elif fam == "latin":
            out.append({"lang": None, "text": t})
        else:
            out.append({"lang": guess_lang_from_script(t), "text": t})
    return out


def resolve_segments(text: str, do_split: bool) -> list[dict]:
    s = str(text or "")
    if not s.strip():
        return [{"lang": "en", "text": s}]
    if not do_split:
        return [{"lang": detect_lang(s), "text": s}]
    parts = split_by_script(s)
    if not parts:
        return [{"lang": detect_lang(s), "text": s}]
    resolved: list[dict] = []
    for part in parts:
        chunk = part["text"]
        if not chunk.strip():
            if resolved:
                resolved[-1]["text"] += chunk
            else:
                resolved.append({"lang": "en", "text": chunk})
            continue
        lang = normalize_lang(part.get("lang"))
        if lang:
            resolved.append({"lang": lang, "text": chunk})
            continue
        sentences = _SENT_SPLIT_RE.split(chunk) if len(chunk) > 80 else [chunk]
        for sent in sentences:
            if not sent.strip():
                if resolved:
                    resolved[-1]["text"] += sent
                else:
                    resolved.append({"lang": "en", "text": sent})
                continue
            resolved.append({"lang": detect_lang(sent), "text": sent})
    merged: list[dict] = []
    for seg in resolved:
        if merged and merged[-1]["lang"] == seg["lang"]:
            merged[-1]["text"] += seg["text"]
        else:
            merged.append(dict(seg))
    return merged


def is_hash_garbage(text: str) -> bool:
    t = re.sub(r"\s+", "", str(text or ""))
    if len(t) < 4:
        return False
    hashes = t.count("#")
    if hashes >= 4 and hashes / len(t) >= 0.45:
        return True
    spaced = str(text or "").strip()
    return spaced.count("#") >= 8 and spaced.count("#") >= max(1, len(re.sub(r"[\s#]", "", spaced))) * 2


def get_model(from_code: str, to_code: str):
    import argostranslate.translate as tr

    key = f"{from_code}->{to_code}"
    if key in _model_cache:
        return _model_cache[key]
    langs = tr.get_installed_languages()
    from_lang = next((l for l in langs if l.code == from_code), None)
    to_lang = next((l for l in langs if l.code == to_code), None)
    if not from_lang or not to_lang:
        raise ValueError(f"Language pair {from_code} -> {to_code} not installed.")
    translation = from_lang.get_translation(to_lang)
    if not translation:
        raise ValueError(f"Language pair {from_code} -> {to_code} not installed.")
    if len(_model_cache) >= 4:
        _model_cache.pop(next(iter(_model_cache)))
    _model_cache[key] = translation
    return translation


def argos_raw(q: str, src: str, tgt: str) -> str:
    try:
        return get_model(src, tgt).translate(q)
    except ValueError:
        pass
    if src != "en" and tgt != "en":
        mid = get_model(src, "en").translate(q)
        return get_model("en", tgt).translate(mid)
    raise ValueError(f"Language pair {src} -> {tgt} not installed.")


def resolve_source_lang(q: str, declared: Optional[str]) -> str:
    src = normalize_lang(declared)
    script = normalize_lang(guess_lang_from_script(q) or "")
    if not src:
        return script or detect_lang(q)
    if script and script != src:
        if src in ("en", "fr", "de", "es", "it", "pt", "nl") and script in _NON_LATIN:
            return script
        if src in _NON_LATIN and script in _NON_LATIN and src != script:
            return script
    return src


def translate_once(q: str, source: str, target: str) -> str:
    src = resolve_source_lang(q, source)
    tgt = normalize_lang(target)
    if not tgt:
        raise ValueError("target language required.")
    if src == tgt or not str(q or "").strip():
        return q
    out = argos_raw(q, src, tgt)
    if not is_hash_garbage(out):
        return out
    retry_src = detect_lang(q)
    if retry_src and retry_src != src and retry_src != tgt:
        try:
            retry = argos_raw(q, retry_src, tgt)
            if not is_hash_garbage(retry):
                return retry
        except ValueError:
            pass
    return q


def translate_text(q: str, source: Optional[str], target: str, do_split: bool = True) -> dict:
    tgt = normalize_lang(target)
    if not tgt:
        raise ValueError("target language required.")
    text = str(q or "")
    if not text.strip():
        return {"translatedText": text, "detectedSource": normalize_lang(source) or "en", "segments": 0}
    if normalize_lang(source):
        src = resolve_source_lang(text, source)
        out = translate_once(text, src, tgt)
        return {"translatedText": out, "detectedSource": src, "segments": 1}
    segs = resolve_segments(text, do_split=do_split)
    pieces = []
    detected = segs[0]["lang"] if segs else "en"
    for seg in segs:
        chunk = seg["text"]
        src = seg["lang"] or "en"
        if not chunk.strip() or src == tgt:
            pieces.append(chunk)
            continue
        pieces.append(translate_once(chunk, src, tgt))
    joined = "".join(pieces)
    if is_hash_garbage(joined):
        return {"translatedText": text, "detectedSource": detected, "segments": len(segs)}
    return {"translatedText": joined, "detectedSource": detected, "segments": len(segs)}


def installed_packages() -> list[str]:
    import argostranslate.package as pkg

    return [f"{p.from_code}_{p.to_code}" for p in pkg.get_installed_packages()]


def available_packages(*, refresh: bool = False) -> list[dict[str, str]]:
    import argostranslate.package as pkg

    if refresh:
        _progress("Updating Argos package index…")
        pkg.update_package_index()
    pkgs = list(pkg.get_available_packages())
    if not pkgs and not refresh:
        _progress("Argos package index empty; updating…")
        pkg.update_package_index()
        pkgs = list(pkg.get_available_packages())
    out: list[dict[str, str]] = []
    seen: set[str] = set()
    for p in pkgs:
        code = f"{p.from_code}_{p.to_code}"
        if code in seen:
            continue
        seen.add(code)
        out.append({"id": code, "label": f"{p.from_name} → {p.to_name}"})
    for code in installed_packages():
        if code in seen:
            continue
        seen.add(code)
        a, _, b = code.partition("_")
        out.append({"id": code, "label": f"{a} → {b}"})
    out.sort(key=lambda x: x["id"])
    return out


def _progress(msg: str) -> None:
    sys.stderr.write(str(msg).rstrip() + "\n")
    sys.stderr.flush()


def install_packages(pairs: list[str]) -> str:
    import argostranslate.package as pkg

    want = {str(p).strip() for p in pairs if str(p).strip()}
    if not want:
        return "no pairs requested"
    _progress(f"Updating Argos package index ({len(want)} pair(s) requested)…")
    pkg.update_package_index()
    available = pkg.get_available_packages()
    installed = set(installed_packages())
    count = 0
    pending = [p for p in available if f"{p.from_code}_{p.to_code}" in want and f"{p.from_code}_{p.to_code}" not in installed]
    if not pending:
        _progress("All requested packs already installed")
    for i, p in enumerate(pending, 1):
        code = f"{p.from_code}_{p.to_code}"
        _progress(f"Downloading pack {i}/{len(pending)}: {code}")
        path = p.download()
        _progress(f"Installing pack {i}/{len(pending)}: {code}")
        pkg.install_from_path(path)
        installed.add(code)
        count += 1
    _model_cache.clear()
    return f"installed {count} package(s); have {len(installed)}"


def uninstall_packages(pairs: list[str]) -> str:
    import argostranslate.package as pkg

    want = {str(p).strip() for p in pairs if str(p).strip()}
    if not want:
        return "no pairs to remove"
    installed_pkgs = pkg.get_installed_packages()
    count = 0
    for p in installed_pkgs:
        code = f"{p.from_code}_{p.to_code}"
        if code not in want:
            continue
        _progress(f"Removing pack: {code}")
        pkg.uninstall(p)
        count += 1
    _model_cache.clear()
    return f"removed {count} package(s); have {len(installed_packages())}"


def handle(msg: dict) -> dict:
    op = str(msg.get("op") or "translate")
    if op == "status":
        try:
            import argostranslate  # noqa: F401

            return {"ok": True, "installed": True, "packages": installed_packages()}
        except Exception as e:
            return {"ok": True, "installed": False, "packages": [], "error": str(e)}
    if op == "available_packages":
        refresh = bool(msg.get("refresh"))
        return {"ok": True, "models": available_packages(refresh=refresh)}
    if op == "install_packages":
        pairs = msg.get("pairs") or []
        if not isinstance(pairs, list):
            raise ValueError("pairs must be a list")
        message = install_packages([str(x) for x in pairs])
        return {"ok": True, "message": message, "packages": installed_packages()}
    if op == "uninstall_packages":
        pairs = msg.get("pairs") or []
        if not isinstance(pairs, list):
            raise ValueError("pairs must be a list")
        message = uninstall_packages([str(x) for x in pairs])
        return {"ok": True, "message": message, "packages": installed_packages()}
    if op == "batch":
        items = msg.get("items") or []
        if not isinstance(items, list) or not items:
            raise ValueError("items required")
        default_src = msg.get("source", "auto")
        default_tgt = msg.get("target")
        default_split = bool(msg.get("split", True))
        rows = []
        for it in items:
            if not isinstance(it, dict):
                continue
            q = str(it.get("q") or "")
            src = it.get("source", default_src)
            tgt = it.get("target", default_tgt)
            sp = default_split if it.get("split") is None else bool(it.get("split"))
            out = translate_text(q, src, str(tgt or ""), do_split=sp)
            row = {
                "translatedText": out["translatedText"],
                "detectedSource": out["detectedSource"],
                "segments": out["segments"],
            }
            if it.get("id") is not None:
                row["id"] = it.get("id")
            rows.append(row)
        return {"ok": True, "translations": rows}
    if op == "translate":
        q = str(msg.get("q") or msg.get("text") or "")
        source = msg.get("source", "auto")
        target = str(msg.get("target") or "")
        split = bool(msg.get("split", True))
        out = translate_text(q, source, target, do_split=split)
        return {"ok": True, **out}
    raise ValueError(f"unknown op: {op}")


def main() -> None:
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            msg = json.loads(line)
            if not isinstance(msg, dict):
                raise ValueError("object required")
            reply(handle(msg))
        except Exception as e:
            reply({"ok": False, "error": str(e)})


if __name__ == "__main__":
    main()
