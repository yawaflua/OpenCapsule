# Архитектура, сборка и протокол

## Как это работает

Проект состоит из двух бинарников на Go:

| Бинарник | Где работает | Что делает |
|---|---|---|
| `marusya-agent` | на колонке (`linux/arm64`, статический, без cgo) | ждёт ключевое слово, пишет речь, стримит её на сервер, проигрывает ответ, выполняет команды (громкость, плеер, Bluetooth, кольцо, экран) |
| `marusya-server` | на любом сервере/ПК (`amd64`/`arm64`) | принимает поток от колонки, держит сессию с выбранным ИИ-провайдером, гоняет аудио туда и обратно, превращает function calls в команды для колонки и плагинов |

Жизненный цикл реплики:

1. **Ожидание.** Агент постоянно читает микрофон (`arecord`, 16 kHz mono) и отдаёт кадры детектору ключевого слова (серверный `marusya-wake`, внешний `-wake_command`, аппаратная кнопка `evdev` или `SIGUSR1`).
2. **Слушание.** После активации играет короткий сигнал, музыка ставится на паузу (ducking). VAD ловит начало речи и шлёт `turn_start` + аудио (с 300 мс pre-roll). Если играла музыка, в `turn_start.media` передаётся источник и название трека.
3. **Конец фразы.** Определяется моделью/сервером (`-vad server`) или после ~0.9 с тишины на устройстве (`turn_end`).
4. **Ответ.** Аудио ответа (24 kHz PCM) стримится на колонку и сразу воспроизводится через `aplay`.
5. **Команды.** Function calls модели уходят на колонку (`command` → `command_result`) или в серверные навыки/плагины, а результат возвращается модели.
6. **Продолжение диалога.** После ответа агент ещё 4 с слушает без ключевого слова (`-follow_up`). Сессия живёт `-idle_timeout` (по умолчанию 2 мин). Повторное ключевое слово во время ответа прерывает его (barge-in).

## Структура репозитория

```
cmd/
  marusya-agent/        точка входа агента (флаги, сборка зависимостей)
  marusya-server/       точка входа сервера
  marusya-ask/          CLI и хук для Claude Code
internal/
  models/               протокол, аудиоформаты, команды и результаты
  transport/            WebSocket-транспорт (общий для обеих сторон)
  provider/             интерфейс Provider/Session (gemini, openairt, pipeline, claude, openaichat, registry, echo)
  speech/               распознавание и синтез речи (geminispeech, openaispeech)
  tools/                описание функций, доступных модели
  server/               HTTP/WS-сервер, веб-панель и мост устройство ⇄ провайдер
  agent/                машина состояний устройства (idle → listening → thinking → speaking)
  audio/                Capturer/Player/Stream, ALSA, эквалайзер, earcons
  vad/                  энергетический VAD и эндпоинтер фраз
  wakeword/             детекторы ключевого слова (exec, button, signal)
  indicator/            LED-кольцо (spidev / sysfs) и мордашка на 7-сегментном экране
  display/seg7/         драйвер 7-сегментной панели
  sensor/light/         датчик освещённости (IIO)
  touchkeys/            сенсорная панель и медиа-кнопки
  surface/              ручное управление кольцом, экраном и датчиками
  dbusapi/              сервис ru.marusya.Agent на системной шине D-Bus
  controller/           управление громкостью (amixer), Bluetooth (bluez), плеерами (mpv, playerctl, stream)
  media/ytdlp/          поиск и стриминг звука YouTube/радио через yt-dlp + ffmpeg
  plugin/               движок плагинов: манифесты, процессы, перезапуск, инструменты
  netproxy/             маршрутизация через HTTP/HTTPS/SOCKS5 прокси и no_proxy
  skills/               встроенные серверные навыки (погода/время, Home Assistant, Spotify)
  alarms/               планировщик будильников и таймеров
  selfupdate/           самообновление агента с сервера по SHA-256
pkg/pluginsdk/          протокол плагинов и SDK для Go
sdk/                    SDK плагинов для C++ и Python, документация протокола
examples/plugins/       примеры плагинов (Go, Python, C++)
deploy/                 Dockerfile, docker-compose, OpenRC-сервисы, KWS
configs/                примеры конфигов (server.env.example, agent.conf.d.example)
registry/               каталог плагинов (Go + PostgreSQL + Svelte)
scripts/wakeword/       пример локального keyword-spotter на openWakeWord
```

## Сборка из исходников

```bash
make all
```

Получатся `bin/marusya-agent-linux-arm64` и `bin/marusya-server`. Проверить архитектуру колонки: `uname -m` (`aarch64` → arm64, `armv7l` → 32-битный ARM: `make agent AGENT_ARCH=arm`).

Запуск тестов (включая сквозной тест агент → сервер → echo):

```bash
make test
```

## Запуск без Docker и ручной деплой на колонку

### Сервер

```bash
cp configs/server.env.example configs/server.env   # ключи, токен, место
set -a; . configs/server.env; set +a
./bin/marusya-server -listen :8080
```

Полный список переменных окружения — в [configs/server.env.example](../configs/server.env.example).

Локальная сборка Docker-образа из репозитория:

```bash
docker compose -f deploy/server/docker-compose.yaml up -d --build
docker compose -f deploy/server/docker-compose.yaml logs -f
```

Готовые образы для `amd64` и `arm64` собираются в CI (`.github/workflows/docker.yml`):
- `ghcr.io/yawaflua/opencapsule-server` (тег `latest` — `master`, тег `dev` — `stage`);
- `ghcr.io/yawaflua/opencapsule-wake`.

> Старые имена образов `marusya-server` и `marusya-wake` помечены устаревшими.

### Колонка (Alpine Linux, вручную)

```bash
make device-deps DEVICE=root@<ip-колонки>    # apk add alsa-utils bluez mpv
make deploy-agent DEVICE=root@<ip-колонки>   # бинарник, OpenRC-сервис, rc-update add
```

Настройки агента лежат в `/etc/conf.d/marusya-agent` (шаблон — [configs/agent.conf.d.example](../configs/agent.conf.d.example)).

Управление сервисом на колонке:

```bash
rc-service marusya-agent restart
rc-service marusya-agent wake      # тестовая активация без ключевого слова (SIGUSR1)
tail -f /tmp/marusya-agent.log
```

Отключить автообновление агента с сервера: `MARUSYA_AUTO_UPDATE=false` в `/etc/conf.d/marusya-agent`.

## Основные флаги агента

| Флаг | Назначение |
|---|---|
| `-capture_device`, `-playback_device` | ALSA-устройства записи и воспроизведения |
| `-asound_conf` | файл ALSA с эквалайзером (по умолчанию `/etc/asound.conf`; `""` отключает) |
| `-wake_command` | внешний keyword-spotter (читает PCM из `stdin`, печатает строку при срабатывании) |
| `-button_device`, `-button_code` | аппаратная кнопка активации (`evdev`) |
| `-mixer_control` | ALSA-контрол громкости (`Master`, `PCM`, `Speaker`…; `""` отключает) |
| `-bt_pair_command` | утилита Bluetooth-сопряжения (`auto`, `bt-pair {timeout}` или `""` для `bluetoothctl`) |
| `-mpv_socket` | сокет `mpv` (`""` отключает) |
| `-vad_threshold_db`, `-vad_silence` | чувствительность VAD и длина паузы |
| `-ring`, `-ringled_brightness`, `-ring_dev`, `-ring_demo` | настройки LED-кольца (`auto` / `on` / `""`, `/dev/spidev0.0`) |
| `-display_rotate` | перевернуть экран на стоковом ядре 4.9 |
| `-state_command` | внешняя команда, получающая состояние (`idle`, `listening`, `thinking`, `speaking`, …) |
| `-follow_up`, `-duck_media`, `-earcons` | поведение диалога |
| `-touch_media_keys` | управление треками с сенсорных кнопок во время музыки |

## WebSocket-протокол

Подключение: `GET /v1/stream`, заголовок `Authorization: Bearer <token>`. Текстовые кадры — JSON `models.Message`, бинарные кадры — PCM. Подробная спецификация: [internal/models/doc.go](../internal/models/doc.go).

| Тип | Направление | Смысл |
|---|---|---|
| `hello` / `ready` | → / ← | рукопожатие, формат аудио, список возможностей устройства |
| `turn_start` / `turn_end` / `turn_cancel` | → | границы реплики пользователя (`turn_start.media` — что играло в начале реплики) |
| `transcript` | ← | распознанный текст пользователя и текст ответа |
| `command` / `command_result` | ← / → | вызов функции модели и результат |
| `interrupted` / `turn_complete` | ← | ответ прерван / завершён |
| `error` | ← | ошибка |
| `plugin` | ↔ | обмен сообщениями между половинами плагина (при `features: ["plugins"]`) |

Модели передаются только те инструменты, которые колонка объявила в `hello.capabilities`.
