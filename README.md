# news_tools

Local helper for [news.pkrss.com/v2](https://news.pkrss.com/v2/).

Docs / demo site: [https://news-tools.pkrss.com/](https://news-tools.pkrss.com/) — project overview and a static preview of the control panel UI.

Listens on `0.0.0.0:18080` (all interfaces) so the web app can:

- Proxy RSS fetches (CORS)
- Synthesize TTS as network audio (`audio/wav`)
- Speak via the system TTS engine
- Offline translate via Argos Translate
- Open a browser for Cloudflare human verification (optional, default on)

Control UI: [http://127.0.0.1:18080/](http://127.0.0.1:18080/) (opens on start)

**Basic → Startup** can register login auto-start (built binary required, not `go run`): Linux systemd user unit (crontab `@reboot` fallback), macOS LaunchAgent, Windows Startup folder. Autostart launches with `--autostart` (skips opening the browser).

## Install Go

Needs Go 1.22+. Official guide: [https://go.dev/doc/install](https://go.dev/doc/install)

- Linux (amd64 example; adjust version/arch from the downloads page):

```bash
curl -fsSL -o /tmp/go.tgz https://go.dev/dl/go1.22.12.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf /tmp/go.tgz
export PATH=$PATH:/usr/local/go/bin
```

- macOS: download the `.pkg` from the same page, or `brew install go`
- Windows: download the `.msi` from the same page, or `winget install GoLang.Go`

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
- Windows: built-in Speech API (Settings → Speech / WinRT, SAPI fallback; no install)
- Optional neural voices: use **Install Piper engine** in the control panel, then select voice models (select-all / Confirm)
- Optional higher-quality neural voices: **Install Sherpa-onnx** (managed Python venv with sherpa-onnx + piper_phonemize), then select voice models (Piper/Mimic3/MMS or Kokoro) the same way
- Sherpa voice models live under `~/.local/share/pkrss-helper/sherpa`; legacy `~/.local/share/pkrss-helper/kokoro` models are still detected
- Delete only removes helper-managed installs under `~/.local/share/pkrss-helper/` (or `%LOCALAPPDATA%\pkrss-helper` on Windows)

The control panel at `/` shows engine status and managed Install/Delete. Sherpa-onnx model cache size (default **4**) and thread count (default **0** = auto, half of CPU cores, max 8) are configurable on the TTS tab; changes restart the worker.

## TTS for news

News can call this helper with language (`auto` supported), voice, and text, and play the returned WAV:

```
http://127.0.0.1:18080/rss_api/tts?text={text}&lang={lang}
```

Optional: `voice`, `rate` / `speed`. Also `POST /tts` with JSON `{text, lang, voice, rate}`.
Prefix (`rss_api` by default) and `apiKey` are set in the **Basic** tab; root paths still work for the control panel. TTS apiKey validation is off by default; enable **Allow API Key** on the TTS tab to require it.

In news Tools → Speak, choose **Sherpa-onnx online** (uses `https://news-api2.o2f.net/news_tools/rss_api/tts`) or paste the local URL as Custom speak URL.

## Translate (Argos)

Needs Python 3. Use the **Translate** tab to install the Argos venv and language packs, or:

```bash
python3 -m venv ~/.local/share/pkrss-helper/argos-venv
~/.local/share/pkrss-helper/argos-venv/bin/pip install -U pip argostranslate fasttext-langdetect
```

Then install packs from the control panel (at least `en_zh` / `zh_en`). The Argos model cache size in memory defaults to **3** and is configurable on the Translate tab; changes restart the worker.

News: Tools → Translate → **Argos-translate online** (served by this helper). API:

```
POST http://127.0.0.1:18080/translate
{"q":"Hello","source":"auto","target":"zh"}
```

Also supports `GET /translate?q={text}&tl={target}` (`sl`/`source`/`target` aliases accepted), `items` batch (max 128), and `fasttext-langdetect` for Latin language detection. Disable **Allow API Key** on the Translate tab to accept keyless localhost calls (`/rss_api/translate?q=…&tl=…`).

## Extensions

Optional bridges under the **Extensions** tab (OpenBB + RSSHub).

### OpenBB

Bridge to a local [OpenBB](https://docs.openbb.co/odp/python/quickstart/rest_api) Platform API. Enable it and set the API address (default `http://127.0.0.1:6900`).

Extensions → OpenBB → **Install / Start / Stop / Uninstall / Check for updates** (and optional **Start with program** / **Stop with program**) manage a helper venv at `~/.local/share/pkrss-helper/openbb` using the same packages as:

```bash
python3 -m venv ~/.local/share/pkrss-helper/openbb
~/.local/share/pkrss-helper/openbb/bin/pip install 'openbb-platform-api>=2.0,<3' 'openbb-news>=2.0,<3' 'openbb-nasdaq>=2.0,<3' 'openbb-tmx>=2.0,<3'
~/.local/share/pkrss-helper/openbb/bin/openbb-api
```

News Manage → **open_bb** baseURL: `/openbb/{apiKey}/` (empty key → `_`). Append route after. Providers (OpenBB 2.x): `rss` (free outlets), `nasdaq` / `tmx` (company). Examples: `/openbb/_/rss/news/rss?outlet=benzinga`, `/openbb/_/rss/news/company?provider=nasdaq&symbol=NVDA`.

### RSSHub

Bridge to a local [RSSHub](https://docs.rsshub.app/) instance. Enable it and set the address (default `http://127.0.0.1:1200`).

Extensions → RSSHub → **Install / Start / Stop / Uninstall / Check for updates** (and optional **Start with program** / **Stop with program** / **Scheduled update** with interval in days, default off) manage a Docker container named `rsshub` (image `diygod/rsshub`), same as:

```bash
docker run -d --name rsshub -p 1200:1200 diygod/rsshub
```

News Manage → **rssHub** baseURL: `/rsshub/{apiKey}/` (empty key → `_`; append route after). Upstream `ACCESS_KEY` still uses `?key=`.

## Endpoints

| Path | Method | Notes |
|------|--------|--------|
| `/` | GET | Control panel (Basic + TTS + Translate + CORS + Network + Extensions + Lyrics + Logs) |
| `/health` | GET | Liveness |
| `/api/settings` | GET/POST | `{…, notifyEnabled, notifyLyrics, notifyShowTranslation, …}` |
| `/api/status` | GET | Settings + challenge state + host capabilities + autostart status |
| `/api/autostart` | GET/POST | Login auto-start: Linux systemd/`@reboot`, macOS LaunchAgent, Windows Startup; `{enabled}` |
| `/api/local-ips` | GET | Local IPv4 addresses |
| `/api/autofetch/feeds` | GET/DELETE | Auto-fetch feed list (`?url=` to delete) |
| `/api/autofetch/opml` | GET/POST | Export / import OPML for auto-fetch feeds |
| `/api/logs/ws` | WS | Real-time logs (proxy, TTS, translate, system) |

When **Basic → Security** has a non-empty username or password, the control panel and `/api/settings`, `/api/status`, `/api/autostart`, `/api/local-ips`, `/api/logs/ws` require HTTP Basic Auth (`Authorization: Basic …`). News-facing APIs still use `apiKey` only.
| `/rss?url=` | GET | Fetch remote RSS/XML; may open Chrome for CF. With auto-fetch on and no pagination, serves latest 20 cached items when available |
| `/tts` | GET/POST | `{text\|q, lang?, voice?, rate?}` → `audio/wav` |
| `/tts/speak` | POST | Queue local system speak (`loop` optional) |
| `/tts/stop` | POST | Stop local speak loop |
| `/tts/voices` | GET | Available voices |
| `/tts/engines` | GET | Engine status + Piper/Sherpa voice model lists |
| `/tts/install` | POST | `{action:"engine"\|"delete"\|"packages", engine:"piper"\|"sherpa-kokoro", ids?:[], remove?:[]}` |
| `/tts/models/download` | POST | `{id}` download curated Piper voice (legacy; prefer `/tts/install`) |
| `/tts/windows/speech` | GET/POST | Windows only: list/install/uninstall speech language packs; `{action, language?, page?}` |
| `/translate` | GET/POST | `{q\|text, source?, target, split?}` or `{items:[…]}` |
| `/translate/engines` | GET | Argos status + install hints + available packs |
| `/translate/install` | POST | `{action:"engine"\|"packages", pairs?:[]}` |
| `/openbb/status` | GET | OpenBB bridge status (`openbbEnabled`, `openbbApiUrl`, `managed`, providers) |
| `/openbb/providers` | GET | Provider + RSS outlet catalog (always on) |
| `/openbb/manage` | GET/POST | Managed install/start/stop/uninstall/update; `set_fmp_key` + `{fmpApiKey}` |
| `/openbb/rss/news/world` | GET | World news → RSS (`provider=fmp\|tiingo`) |
| `/openbb/rss/news/company` | GET | Company news → RSS (`provider=`, `symbol=`) |
| `/openbb/rss/news/rss` | GET | OpenBB News RSS outlet → RSS (`outlet=`) |
| `/openbb/api/v1/…` | GET/POST | JSON reverse proxy to configured OpenBB API |
| `/rsshub/status` | GET | RSSHub bridge status (`rsshubEnabled`, `rsshubApiUrl`, `managed`) |
| `/rsshub/manage` | GET/POST | Managed Docker install/start/stop/uninstall/update (`{action}`) |
| `/rsshub/{route}` | GET | Reverse proxy to configured RSSHub (e.g. `/rsshub/twitter/user/DIYgod`) |
| `/lyrics/config` | GET | `{enabled, lyrics, translation}` — news page probes this (no apiKey) |
| `/lyrics` | GET/POST | Desktop lyrics state; POST `{action:"show"\|"update"\|"hide", title, line, lineTr, text, charIndex, charLen}` |
| `/lyrics/ws` | WS | Live lyrics stream for the overlay window |
| `/lyrics-overlay.html` | GET | Transparent karaoke overlay (Chrome `--app` window) |

**Basic → Security → Allowed domains** restricts browser cross-origin requests when enabled (off by default). List one domain per line; `pkrss.com` allows `pkrss.com` and any `*.pkrss.com`. Requests without an `Origin` header and same-origin requests stay allowed. Disallowed origins get `403` (`origin_forbidden`).

Each CORS / Translate / TTS / OpenBB / RSSHub tab has an **Allow API Key** switch below its enable switch (Translate and TTS default off; others on). It can only be changed while that service is enabled. When off, the news URL omits `apiKey` (bridge URLs use `_`) and requests to that service skip `apiKey` validation.
