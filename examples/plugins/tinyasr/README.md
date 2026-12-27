# TinyASR STT — плагин офлайн-распознавания речи

Серверный плагин распознавания речи (STT) для OpenCapsule на базе [TelegramMessenger/TinyASR](https://huggingface.co/TelegramMessenger/TinyASR) (`tinyasr`). Заменяет Whisper или облачный STT (Gemini / OpenAI) для текстовых провайдеров (Claude, OpenAI-совместимых API, Ollama и плагинов-провайдеров).

- **Компактные модели:** пакет `en-ru-uk.tzf.gz` (русский, английский, украинский) весит ~32 МБ и занимает ~46 МБ RAM.
- **Быстрый инференс на CPU:** квантованный INT4 Zapformer с встроенным Silero VAD и многопоточностью.
- **Прогрев в фоне:** модели загружаются в память один раз и переиспользуются между репликами.
- **Поддержка нескольких языковых пакетов:** можно подключить дополнительные пакеты (например, `he.tzf.gz` для иврита) в поле `models`.

## Сборка и установка

```sh
cd examples/plugins/tinyasr
cargo build --release
cp target/release/tinyasr ./tinyasr
./download-models.sh en-ru-uk        # скачает models/en-ru-uk.tzf.gz и models/silero_vad.onnx.gz
```

Чтобы установить в каталог плагинов сервера (`MARUSYA_PLUGINS_DIR`):

```sh
mkdir -p /path/to/plugins/tinyasr
cp plugin.json tinyasr /path/to/plugins/tinyasr/
cp -r models /path/to/plugins/tinyasr/
```

После этого в веб-панели:
1. Вкладка **«Плагины»** → **«Найти новые»** — должен появиться и запуститься `tinyasr`.
2. Вкладка **«Провайдеры»** → у текстового провайдера (OpenAI-совместимый, Claude, Ollama) выберите в поле **«Речь»** вариант `Плагин «TinyASR (офлайн)» (распознавание, остальное — Gemini)`.
   Если нужно сочетать TinyASR (STT) с другим движком синтеза (например, `plugin:piper/piper` или OpenAI TTS), задайте у провайдера `stt_provider: "plugin:tinyasr/tinyasr"` и нужный `tts_provider`.

## Настройки (`config`)

| Поле | По умолчанию | Назначение |
|---|---|---|
| `model` | `models/en-ru-uk.tzf.gz` | Основная модель распознавания (`.tzf.gz` или распакованный `.tzf`) |
| `models` | `{}` | Дополнительные модели по коду языка, например `{"he": "models/he.tzf.gz"}` |
| `vad` | `models/silero_vad.onnx.gz` | Модель Silero VAD (`.onnx.gz` или `.onnx`) |
| `default_language` | `ru` | Язык по умолчанию, если запрос не передал язык или его нет в модели |
| `beam` | `4` | Ширина луча декодера (`1` — быстрее, `4` — точнее) |
| `threads` | `0` | Число потоков (`0` — автоматически, до 4 потоков) |

Относительные пути считаются от каталога плагина (`MARUSYA_PLUGIN_DIR`).

## Лицензия

Библиотека `tinyasr` и веса моделей распространяются под лицензией **GPL-3.0-or-later**, поэтому собранный бинарник этого плагина также подчиняется условиям GPL-3.0-or-later. Плагин работает отдельным процессом по JSON-RPC и не линкуется в `marusya-server`.
