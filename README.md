# news_tools

Local helper for [news.pkrss.com/v2](https://news.pkrss.com/v2/).

Listens on `127.0.0.1:18080` so the web app can:

- Proxy RSS fetches (CORS)
- Synthesize TTS as network audio (`audio/wav`)
- Speak via the system TTS engine
- Open a browser for Cloudflare human verification (optional, default on)

Control UI: [http://127.0.0.1:18080/](http://127.0.0.1:18080/) (opens on start)

## Run

```bash
go run .
```

Requires Google Chrome / Chromium for human verification.

## TTS engine (required for network audio)

`/tts` needs a WAV-capable engine. On Debian/Ubuntu:

```bash
sudo apt-get update && sudo apt-get install -y espeak-ng
```

- macOS: built-in `say` (no install)
- Windows: built-in SAPI (no install)
- Optional neural voices: install [Piper](https://github.com/rhasspy/piper/releases), then download a model from the control panel

The control panel at `/` also shows engine status and copyable install commands.

## TTS for news

News can call this helper with language (`auto` supported), voice, and text, and play the returned WAV:

```
http://127.0.0.1:18080/tts?text={text}&lang={lang}
```

Optional: `voice`, `rate` / `speed`. Also `POST /tts` with JSON `{text, lang, voice, rate}`.

In news Tools → Speak, choose **Local helper** (or paste the URL as Custom speak URL).
## Endpoints

| Path | Method | Notes |
|------|--------|--------|
| `/` | GET | Control panel (Control + CORS + Logs tabs) |
| `/health` | GET | Liveness |
| `/api/settings` | GET/POST | `{humanInteract}` (default `true`) |
| `/api/status` | GET | Settings + challenge state |
| `/api/logs/ws` | WS | Real-time logs (proxy, TTS, system); replays recent history |
| `/rss?url=` | GET | Fetch remote RSS/XML; may open Chrome for CF |
| `/tts` | GET/POST | `{text\|q, lang?, voice?, rate?}` → `audio/wav` |
| `/tts/speak` | POST | Queue local system speak |
| `/tts/voices` | GET | Available voices |
| `/tts/engines` | GET | Engine status + install hints + Piper models |
| `/tts/models/download` | POST | `{id}` download curated Piper voice |
