# news_tools

Local helper for [news.pkrss.com/v2](https://news.pkrss.com/v2/).

Listens on `127.0.0.1:18080` so the web app can:

- Proxy RSS fetches (CORS)
- Trigger system text-to-speech

## Run

```bash
go run .
```

## Endpoints

| Path | Method | Notes |
|------|--------|--------|
| `/health` | GET | Liveness |
| `/rss?url=` | GET | Fetch remote RSS/XML |
| `/tts/speak` | POST | JSON `{text, lang?, rate?}`; queues TTS |
