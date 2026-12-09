# news_tools

Local helper for [news.pkrss.com/v2](https://news.pkrss.com/v2/).

Listens on `127.0.0.1:18080` so the web app can:

- Proxy RSS fetches (CORS)
- Trigger system text-to-speech
- Open a browser for Cloudflare human verification (optional, default on)

Control UI: [http://127.0.0.1:18080/](http://127.0.0.1:18080/) (opens on start)

## Run

```bash
go run .
```

Requires Google Chrome / Chromium for human verification.

## Endpoints

| Path | Method | Notes |
|------|--------|--------|
| `/` | GET | Control panel |
| `/health` | GET | Liveness |
| `/api/settings` | GET/POST | `{humanInteract}` (default `true`) |
| `/api/status` | GET | Settings + challenge state |
| `/rss?url=` | GET | Fetch remote RSS/XML; may open Chrome for CF |
| `/tts/speak` | POST | JSON `{text, lang?, rate?}`; queues TTS |
