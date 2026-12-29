# Плагины

OpenCapsule спроектирован как ядро для плагинов. Плагин добавляет модели новые функции, реагирует на события, может выступать собственной ИИ-моделью или движком речи, отдавать HTTP-страницы и управлять железом колонки — без пересборки сервера или агента.

Плагин — это отдельная программа в своей папке рядом с файлом `plugin.json`. Сервер или агент запускает её и общается с ней по JSON-RPC 2.0 через `stdin`/`stdout` (по одному сообщению на строку). Писать плагины можно на любом языке; готовые SDK есть для:

- **Go** — [pkg/pluginsdk](../pkg/pluginsdk)
- **Python** — [sdk/python](../sdk/python/marusya_plugin.py) (только стандартная библиотека)
- **Rust** — [sdk/rust](../sdk/rust) (крейт `marusya-plugin-sdk`, подходит и для сервера, и для статической сборки под колонку `aarch64-unknown-linux-musl`)
- **C++** — [sdk/cpp](../sdk/cpp/marusya_plugin.hpp) (один заголовок без зависимостей)

Полная спецификация протокола: [sdk/README.md](../sdk/README.md).

> Безопасность: плагины выполняются с правами сервера или агента (на колонке это `root`). Ставьте только те плагины, которым доверяете.

## Каталог плагинов

Во вкладке **«Плагины»** веб-панели встроен поиск по каталогу плагинов — по умолчанию [marusya.ywfl.dev](https://marusya.ywfl.dev). Другой адрес задаётся через `MARUSYA_PLUGIN_REGISTRY` (`-plugin_registry`), пустое значение скрывает каталог. Скачивать плагины можно без аккаунта.

- **Серверные плагины:** кнопка «Установить» скачивает последнюю версию, сверяет SHA-512 с заголовком `X-Checksum-Sha512`, распаковывает архив в `MARUSYA_PLUGINS_DIR/<id>`, заменяет старую версию и запускает плагин. Установленные из каталога плагины помечаются файлом `.catalog.json`, и панель может их удалять (папки, положенные вручную, панель не удаляет).
- **Плагины для колонки (`agent`):** у плагина в результатах поиска есть кнопка установки для каждой подключённой колонки. Сервер скачивает архив, проверяет SHA-512 и хранит его в `MARUSYA_PLUGINS_DIR/.speakers/<id>/`. При подключении колонки и при изменениях агент скачивает нужные архивы с сервера (`GET /v1/plugins/<id>` с токеном колонки), проверяет SHA-512 и ограничения размера (до 64 МБ в архиве / 512 МБ распакованный), распаковывает в свой `MARUSYA_PLUGINS_DIR/<id>` и перечитывает плагины. Нужен агент с возможностью `catalog_plugins`.

### Поднять свой каталог

Каталог — отдельный сервис в [registry/](../registry): бэкенд на Go (gRPC-gateway + PostgreSQL) и сайт на Svelte. Версия плагина — ZIP-архив, в корне которого (или в единственной папке) лежит `plugin.json` (`id` должен совпадать с адресом проекта).

```bash
cd registry
cp backend/env.example .env     # задайте JWT_SECRET, пароли и REGISTRY_DOMAIN
docker compose up -d --build    # PostgreSQL и контейнер с сайтом и API на :8080; перед ним нужен TLS-прокси
```

## Где может работать плагин

Плагин работает в одном из трёх вариантов:

- **На сервере:** интернет-сервисы, ключи API, общие данные всех колонок, свои модели, синтез/распознавание речи, HTTP-страницы.
- **На колонке:** железо, файлы и процессы колонки (удобнее всего писать на Go, Rust или C++ и собирать статически под `linux/arm64`).
- **В обеих половинах сразу:** половины обмениваются сообщениями через WebSocket-соединение колонки с сервером (`plugin.send` / `message`).

Пример `plugin.json`:

```json
{
  "id": "dice",
  "name": "Кубики",
  "version": "1.0.0",
  "description": "Бросает игральные кубики",
  "server": {"command": ["./dice"]},
  "agent":  {"command": ["./dice-agent"], "env": {"X": "1"}},
  "config": {"max_dice": 10}
}
```

Плагины включаются указанием каталога `MARUSYA_PLUGINS_DIR` (`-plugins_dir`) на сервере и в `/etc/conf.d/marusya-agent` на колонке. Упавший плагин перезапускается автоматически с паузой от 1 секунды до минуты. В веб-панели видны состояние, функции, настройки (`config`, хранятся в `<каталог>/.state.json`), кнопки перезапуска, отключения и «Найти новые».

## Возможности плагинов

### Общее (сервер и колонка)

- **Объявлять функции (tools)** для модели — модель вызывает их наравне со встроенными. Имена встроенных функций защищены.
- **Выполнять действия на колонке** (`host.command`): громкость (`volume.set`, `volume.adjust`), музыка (`media.play_url`, `media.play_search`, `media.control`, `media.status`), кольцо и экран (`ring.set`, `ring.reset`, `display.show`, `display.reset`), ночник (`light.night`), Bluetooth, датчики (`sensors.get`).
- **Получать события:** на сервере — `connect`, `disconnect`, `turn`, `command`, `skill`, `wake`; на колонке — `state` (`idle`, `listening`, `thinking`, `speaking`, `error`, `announcing`, `disconnected`) и `volume` (`data.level`, `data.muted`).
- **Писать в лог** сервера или агента (через `log` или `stderr`).

### Только на сервере

- **Говорить через колонку** (`host.say`) — в том числе с ожиданием голосового ответа, как `/v1/ask`.
- **Задавать Марусе вопрос от имени пользователя** (`host.request`) — модель отвечает на текст так, будто его сказали вслух, может вызывать функции и озвучивает ответ (подходит для вебхуков: «в дверь позвонили — скажи, кто пришёл, по данным камеры»).
- **Своя ИИ-модель** (`Provider` / `@plugin.provider`) — во вкладке «Провайдеры» появляется тип «Плагин сервера (своя модель)», модель задаётся как `<плагин>/<провайдер>` (например `ollama/chat`). Поддерживает стриминг ответа (`turn.write`) и вызовы функций (до 8 циклов за реплику). Пример — [ollama](../examples/plugins/ollama).
- **Синтез и распознавание речи** (`Speech` / `@plugin.synthesizer`, `@plugin.transcriber`) — появляется в поле «Речь» как `plugin:<плагин>/<движок>`. Получает и отдаёт 16-битный моно PCM. Пример — [piper](../examples/plugins/piper).
- **Свой HTTP-интерфейс и вебхуки** (`HTTP` / `@plugin.http`) — запросы к `/plugins/<id>/<путь>` проксируются в плагин (тело до 4 МБ, таймаут минута). По умолчанию требуется вход в панель (плюс `X-Marusya-Panel: 1` для не-GET) или `Authorization: Bearer <MARUSYA_AUTH_TOKEN>`. С `public` адрес открыт всем (подпись/токен плагин проверяет сам). Примеры — [ytmusic](../examples/plugins/ytmusic), [mood](../examples/plugins/mood).
- **Дополнение к системной инструкции** (`instructions` при старте и `host.instructions` на лету) — характер, правила, знания о доме. Пример — [mood](../examples/plugins/mood).

### На колонке: JSON-RPC и D-Bus

Плагин колонки получает в `initialize` данные устройства (`device` и `config`) и переменные окружения `MARUSYA_PLUGIN_ID`, `MARUSYA_PLUGIN_DIR`, `MARUSYA_PLUGIN_HOST=agent`.

Для вещей вне протокола плагинов (нажатия кнопок `Sensors.Key`, `PropertiesChanged` для освещённости/состояния/микрофона, а также для обычных скриптов и демонов) используется системная шина D-Bus `ru.marusya.Agent` — подробнее в [hardware.md](hardware.md#d-bus). Чтобы плагин работал и без D-Bus, используйте `host.command` как основной путь.

## Примеры плагинов

Все примеры лежат в [examples/plugins/](../examples/plugins):

| Пример | Где работает | Что показывает |
|---|---|---|
| [coin](../examples/plugins/coin) | сервер, Python | одна функция, минимум кода |
| [dice](../examples/plugins/dice) | сервер, Go | функция с параметрами, `config` |
| [speaker-stats](../examples/plugins/speaker-stats) | колонка C++ + сервер Python | события и обмен между половинами |
| [airplay](../examples/plugins/airplay) | колонка + сервер, Go | следит за `shairport-sync`, светит кольцом/экраном, даёт модели `airplay_status` |
| [mood](../examples/plugins/mood) | сервер, Python | меняет характер Маруси, `ring.set`, своя страница в панели |
| [ytmusic](../examples/plugins/ytmusic) | сервер, Python | музыка с YouTube Music, `media.play_url`, страница с поиском |
| [ollama](../examples/plugins/ollama) | сервер, Python | своя модель (провайдер): история, стриминг, вызовы функций |
| [piper](../examples/plugins/piper) | сервер, Python | офлайн-синтез речи (Piper) |
| [sanotts](../examples/plugins/sanotts) | сервер, Python | сверхлёгкий офлайн-синтез речи (sanoTTS, ~200 КБ – 3 МБ, без PyTorch/ONNX) |
| [tinyasr](../examples/plugins/tinyasr) | сервер, Rust | офлайн-распознавание речи (TinyASR вместо Whisper) |

```sh
# Самый простой: «подбрось монетку» на Python
cp -r examples/plugins/coin plugins/
cp sdk/python/marusya_plugin.py plugins/coin/

# Серверный плагин на Go
go build -o examples/plugins/dice/dice ./examples/plugins/dice

# Двусторонний: колонка на C++, сервер на Python
make -C examples/plugins/speaker-stats CXX=aarch64-linux-gnu-g++ LDFLAGS=-static

# Сборка универсальных (amd64 + arm64) ZIP-архивов всех примеров и публикация в каталог
./scripts/publish-plugins.sh --build-only
REGISTRY_TOKEN=<jwt> ./scripts/publish-plugins.sh --arch universal

# Сборка и публикация on-device wake word плагина kws (требует Docker для TFLite aarch64-musl)
./scripts/publish-plugins.sh --only kws --build-only
REGISTRY_TOKEN=<jwt> ./scripts/publish-plugins.sh --only kws
```

Плагины на колонке также могут объявлять секцию `agent.wakeword` (или `wakeword`) для запуска локального детектора ключевого слова (сырой PCM 16 кГц в `stdin`, JSON `{"event":"detection"}` / `{"event":"ready"}` в `stdout`) и секцию `assets` для загрузки пользовательских файлов моделей через веб-панель (см. `examples/plugins/kws/`).

Пример на Go:

```go
p := pluginsdk.New()
p.Tool(pluginsdk.ToolSpec{
	Name:        "roll_dice",
	Description: "Rolls dice and returns the values.",
	Params:      []pluginsdk.Param{{Name: "count", Type: pluginsdk.TypeInteger}},
}, func(ctx context.Context, c pluginsdk.Call) (any, error) {
	p.Command(ctx, c.Device.ID, "ring.set", map[string]any{"scene": "rainbow"})
	return map[string]any{"values": []int{4}}, nil
})
log.Fatal(p.Run())
```

Пример на Python (провайдер + TTS + HTTP-вебхук):

```python
plugin = Plugin()
plugin.instructions = "Ты живёшь на кухне и знаешь рецепты бабушки."

@plugin.provider("chat", "Моя модель")
def chat(turn):                       # turn.text, turn.tool_results, turn.system, turn.tools
    turn.write("Сейчас посмотрю. ")   # говорится сразу
    return "Готово."                  # или {"text": ..., "tool_calls": [{"id","name","args"}]}

@plugin.synthesizer("voice", "Мой голос", sample_rate=22050)
def tts(text, language, voice):
    return pcm_bytes

@plugin.http(public=True)            # /plugins/<id>/...
def hook(req):
    plugin.request("В дверь позвонили, скажи об этом", device="hall")
    return {"ok": True}
```

> C++ SDK сейчас покрывает общее для обеих сторон (функции, события, `host.command`, `plugin.send`) и рассчитан на плагины колонки. Серверные расширения есть в Go и Python SDK.
