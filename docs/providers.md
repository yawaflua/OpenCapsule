# Провайдеры ИИ и прокси

OpenCapsule не привязан к одной модели. Стартовый провайдер выбирается переменной `MARUSYA_PROVIDER` (или флагом `-provider`), а во вкладке **«Провайдеры»** веб-панели можно добавить сколько угодно провайдеров и переключаться между ними на лету без перезапуска сервера.

Ключи провайдеров, добавленных через веб-панель, хранятся на сервере (`MARUSYA_PROVIDERS_FILE=/data/providers.json`, права `0600`) и обратно в браузер не отдаются.

> Вход работает только по API-ключам: потребительские подписки ChatGPT Plus и Claude.ai для сторонних приложений не предназначены.

## Поддерживаемые провайдеры

| Тип | Значение `MARUSYA_PROVIDER` | Как отвечает | Что нужно |
|---|---|---|---|
| **Gemini Live** | `gemini` (по умолчанию) | голос в голос (нативное аудио) | `GEMINI_API_KEY`; адрес API можно заменить на Gemini-совместимый шлюз; поддерживается Vertex AI (`-vertex -gcp_project …`) |
| **OpenAI Realtime** | `openai-realtime` | голос в голос (`gpt-realtime`), конец фразы определяет модель | `OPENAI_API_KEY` |
| **OpenAI-совместимый чат** | `openai` | распознавание речи → текстовая модель → озвучка по предложениям | `OPENAI_API_KEY` и `OPENAI_BASE_URL` (OpenAI, OpenRouter, DeepSeek, Groq, Ollama, LM Studio…) |
| **Anthropic Claude** | `claude` | распознавание речи → Claude (с инструментами и web search) → озвучка по предложениям | `ANTHROPIC_API_KEY` + `GEMINI_API_KEY` для речи (или другой STT/TTS в панели) |
| **Плагин сервера** | через веб-панель | любая своя модель через [плагин](plugins.md) | плагин с методом `Provider` (например, [ollama](../examples/plugins/ollama)) |
| **Echo (отладка)** | `echo` | loopback без расхода квоты | ничего |

### Речь (STT и TTS) для текстовых моделей

Текстовым моделям (OpenAI Chat, OpenRouter, Ollama, Claude, плагинам) нужны распознавание и синтез речи. В карточке провайдера в веб-панели их можно выбрать из нескольких источников:

- **Gemini сервера** (`GEMINI_API_KEY`);
- **Этот же API** (эндпоинты `/audio/transcriptions` и `/audio/speech` — есть у OpenAI, LocalAI, Speaches);
- **Другой провайдер** Gemini или OpenAI из списка;
- **Плагин речи** (`plugin:<плагин>/<движок>`, например офлайн-синтез [piper](../examples/plugins/piper) или сверхлёгкий [sanotts](../examples/plugins/sanotts)).

При желании можно задать **запасной синтез речи** (`MARUSYA_FALLBACK_TTS=plugin:sanotts/sanotts` для всего сервера или поле «Запасной синтез речи» в карточке провайдера): если основной облачный TTS недоступен, ответ всё равно прозвучит локально с автоматическим согласованием частоты дискретизации.

Если у нового провайдера другой формат звука или другой способ определения конца фразы, колонки переподключатся автоматически примерно за секунду. Модель и голос из «Настроек» относятся к выбранному провайдеру и сохраняются внутри него.

## Примеры запуска

### Gemini Live (по умолчанию)

```ini
MARUSYA_PROVIDER=gemini
GEMINI_API_KEY=<ключ из https://aistudio.google.com/apikey>
```

Основные флаги: `-gemini_model`, `-gemini_voice` (`Kore`, `Puck`, `Charon`, `Aoede`, …), `-google_search`, `-system_prompt_file`, `-idle_timeout`, `-vertex -gcp_project …`.

Конец фразы по умолчанию определяет Gemini (`-vad server` / `MARUSYA_VAD=server`) — это надёжнее работает в шумной комнате. Энергетический детектор колонки остаётся запасным вариантом (`-vad device`).

### OpenAI Realtime

```ini
MARUSYA_PROVIDER=openai-realtime
OPENAI_API_KEY=sk-...
MARUSYA_OPENAI_VOICE=marin
```

### OpenAI-совместимый API (OpenRouter, DeepSeek, Ollama и др.)

```ini
MARUSYA_PROVIDER=openai
OPENAI_API_KEY=sk-or-...
OPENAI_BASE_URL=https://openrouter.ai/api/v1
MARUSYA_OPENAI_MODEL=google/gemini-2.5-flash
```

Или при запуске бинарником:

```bash
OPENAI_API_KEY=... ./bin/marusya-server -provider openai-realtime -openai_voice marin
OPENAI_API_KEY=... ./bin/marusya-server -provider openai \
    -openai_base_url https://openrouter.ai/api/v1 -openai_model google/gemini-2.5-flash
```

### Claude

`MARUSYA_PROVIDER=claude` (флаг `-provider claude`) отвечает через Claude (по умолчанию `claude-haiku-5-5`, флаг `-claude_model`). По умолчанию распознавание речи и озвучка по предложениям идут через Gemini (`-stt_model`, `-tts_model`, голос `-gemini_voice`), поэтому при запуске через CLI/env нужны оба ключа: `ANTHROPIC_API_KEY` и `GEMINI_API_KEY`.

`-claude_effort low` (по умолчанию) даёт самые быстрые ответы. В этом режиме конец фразы определяет колонка.

```bash
ANTHROPIC_API_KEY=... GEMINI_API_KEY=... ./bin/marusya-server -provider claude \
    -auth_token secret -agent_dir bin -default_timezone UTC
```

## Прокси и обход блокировок

Если нужный ИИ-провайдер недоступен из вашей страны или сервер выходит в интернет через прокси / локальный VPN-клиент (например, Xray, V2Ray, sing-box с SOCKS5/HTTP-инбаундом), задайте `MARUSYA_PROXY` (флаг `-proxy`).

Поддерживаются схемы:
- `http://`
- `https://` (TLS до прокси)
- `socks5://`
- `socks5h://` (DNS разрешается на стороне прокси)

Логин и пароль указываются прямо в URL:

```ini
MARUSYA_PROXY=socks5h://user:pass@proxy.example.com:1080
```

Через прокси идут все исходящие запросы сервера: Gemini (REST и Live API), OpenAI, Claude, Spotify, Open-Meteo, Home Assistant и `yt-dlp` (ему передаётся `--proxy`, если его нет в `MARUSYA_YTDLP_ARGS`; для `https://`-прокси `yt-dlp` нужен модуль `requests`).

Дополнительные настройки маршрутизации:

- `MARUSYA_GEMINI_PROXY` (`-gemini_proxy`) — отдельный прокси только для Gemini. Значение `direct` подключает Gemini напрямую, даже если задан `MARUSYA_PROXY`.
- `MARUSYA_NO_PROXY` (`-no_proxy`) — список адресов, к которым сервер ходит напрямую: хосты, домены (`.example.com`) и подсети CIDR. По умолчанию туда уже входят частные сети (`192.168.0.0/16`, `10.0.0.0/8`, …) и домены `.local`, `.lan`, `.home.arpa`, поэтому Home Assistant в домашней сети работает без прокси. `localhost` и имена без точки (сервисы Docker вроде `marusya-wake`, `homeassistant`) всегда идут напрямую.

Если `MARUSYA_PROXY` не задан, сервер учитывает стандартные `HTTPS_PROXY`, `HTTP_PROXY` и `NO_PROXY`.
