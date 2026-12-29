# Интеграции и веб-панель

## Веб-панель

Включается переменной `MARUSYA_PANEL_PASSWORD` и открывается по адресу `http://<ip-сервера>:8080/panel/`. Без пароля панель отключена.

> Пароль передаётся открытым текстом: если открываете панель наружу из интернета, обязательно ставьте перед ней reverse proxy с HTTPS.

Вкладки панели:

- **Колонки:** подключённые устройства, их IP и статус, пульт управления (громкость, музыка, поток по ссылке, ночник, Bluetooth), карточка «Кольцо и экран», эквалайзер, будильники, профиль колонки, отправка вопроса текстом (Маруся ответит голосом — нужен агент с `remote_turn`, кроме провайдера `echo`) и «Забыть разговор» для сброса контекста.
- **История:** живая лента последних 500 событий в памяти (распознанная речь, ответы, вызванные команды и навыки, подключения, ошибки).
- **Настройки:** системный промпт, город и часовой пояс по умолчанию, язык, ключевое слово, голос, модель, ключи Spotify. В Docker сохраняются в `/data/settings.json` и имеют приоритет над `server.env`.
- **Провайдеры:** добавление и переключение ИИ-провайдеров на лету.
- **Плагины:** установка из каталога, включение/выключение, перезапуск, настройки `config` и ссылки на HTTP-страницы плагинов.

Встроенные серверные навыки (`-skills`, включены по умолчанию) работают без ключей через [Open-Meteo](https://open-meteo.com): `time_now` (время в своём или любом городе) и `weather_forecast` (погода и прогноз до 7 дней).

## Home Assistant

### Маруся управляет домом

Добавьте в `server.env` (или `.env`):

```ini
MARUSYA_HA_URL=http://homeassistant.local:8123
MARUSYA_HA_TOKEN=<долгосрочный токен: профиль → Безопасность>
```

Модель получает навыки `home_find` и `home_control`:
- «включи свет на кухне»;
- «яркость в спальне на 30»;
- «какая температура в детской»;
- «закрой шторы», «запусти сцену кино».

По умолчанию доступны домены: `light`, `switch`, `fan`, `cover`, `climate`, `media_player`, `scene`, `script`, `input_boolean`, `vacuum`, `humidifier`, `button`. Датчики только читаются. Замки и сигнализация выключены ради безопасности; список меняется через `MARUSYA_HA_DOMAINS=light,switch,lock`.

### Home Assistant говорит через Марусю

Через эндпоинт `/v1/ask` (см. ниже). В `configuration.yaml`:

```yaml
rest_command:
  marusya_say:
    url: http://192.168.1.10:8080/v1/ask
    method: POST
    headers:
      Authorization: !secret marusya_bearer   # в secrets.yaml: marusya_bearer: "Bearer <токен>"
    content_type: application/json
    payload: '{"text": {{ text | to_json }}, "source": "homeassistant"}'
    timeout: 60
  marusya_ask:
    url: http://192.168.1.10:8080/v1/ask
    method: POST
    headers:
      Authorization: !secret marusya_bearer
    content_type: application/json
    payload: '{"text": {{ text | to_json }}, "listen": true, "timeout": 120, "source": "homeassistant"}'
    timeout: 150
```

Пример автоматизации с вопросом и голосовым подтверждением:

```yaml
actions:
  - action: rest_command.marusya_ask
    data:
      text: "Стирка закончилась. Включить сушилку?"
    response_variable: r
  - if: "{{ r.status == 200 and r.content.answered and 'да' in r.content.answer | lower }}"
    then:
      - action: switch.turn_on
        target: { entity_id: switch.dryer }
```

## Яндекс Умный Дом (УДЯ)

OpenCapsule поддерживает голосовое управление устройствами и сценариями Яндекс Умного Дома через официальный API `https://api.iot.yandex.net`.

Добавьте в `server.env` (или `.env`) OAuth-токен Яндекса с правами `iot:view` и `iot:control`:

```ini
MARUSYA_YA_TOKEN=<OAuth-токен Яндекс Умного Дома>
```

Модель получает три навыка:
- `yandex_home_find` — поиск устройств, комнат, сценариев и их текущего состояния;
- `yandex_home_control` — управление светом, розетками, кондиционерами, пылесосами и другими устройствами (включение/выключение, яркость, температура и т.д.);
- `yandex_home_scene` — запуск пользовательских сценариев (например, «Спокойной ночи»).

Для простых команд («включи свет на кухне», «выключи розетку», «запусти сценарий…») в OpenAI-совместимом провайдере дополнительно работает быстрый путь без лишнего обращения к текстовой модели.

## Музыка: YouTube, радио, Spotify и AirPlay 2

### YouTube и интернет-радио

«Маруся, включи Кино — Группа крови», «поставь лоу-фай», «включи видео про котов с ютуба»: модель вызывает `media_play_search`, сервер ищет звук через [yt-dlp](https://github.com/yt-dlp/yt-dlp), `ffmpeg` декодирует его в PCM 48 kHz mono, и колонка стримит поток по HTTP (`GET /v1/media?q=…` или `?url=…`). Прямые ссылки (YouTube, радио) также можно вставить в панели.

На колонке ничего ставить не нужно; в Docker-образе `yt-dlp`, `ffmpeg` и Node.js уже есть. Без Docker установите `yt-dlp` и `ffmpeg` на сервер.

Полезные флаги:
- `-media=false` — отключить стриминг с сервера;
- `MARUSYA_YTDLP_ARGS` (`-ytdlp_args`) — дополнительные аргументы `yt-dlp`, например `--js-runtimes node` (по умолчанию в образе) или `--cookies /data/cookies.txt`, если YouTube просит подтвердить, что вы не бот;
- `-server_streams=false` — отключить на стороне колонки.

### Spotify

Если Spotify настроен, музыка по умолчанию ищется в нём (`spotify_play`), а если трека нет или `spotifyd` не отвечает — автоматически включается с YouTube. Нужен Spotify Premium для аккаунта на колонке.

**1. На сервере:** создайте приложение в [developer.spotify.com](https://developer.spotify.com/dashboard) (Web API) и введите `Client ID` и `Client Secret` в веб-панели (**«Настройки» → «Spotify»**). Ключи проверяются и сохраняются в `spotify.json` (в томе `/data`). Также можно задать через `MARUSYA_SPOTIFY_CLIENT_ID`, `MARUSYA_SPOTIFY_CLIENT_SECRET` и `MARUSYA_SPOTIFY_MARKET` (ISO-код страны, например `RU`, `US`). Одного приложения хватает на любое число колонок; ищутся только публичные плейлисты.

**2. На колонке:** в форме «Добавить колонку» включите переключатель **Spotify** — сервер установит `spotifyd 0.4+`, `playerctl`, `dbus`, конфиги (`deploy/agent/spotifyd.*`) и покажет ссылку для входа в Spotify. После авторизации скопируйте итоговый URL `http://127.0.0.1:8000/login?code=…` обратно в панель. Вход сохраняется в `/var/cache/spotifyd`. Перед воспроизведением агент сам активирует устройство через `rs.spotifyd.Controls.TransferPlayback`.

Вручную: `apk add spotifyd playerctl dbus`, скопируйте [deploy/agent/spotifyd.conf](../deploy/agent/spotifyd.conf), [deploy/agent/spotifyd-dbus.conf](../deploy/agent/spotifyd-dbus.conf) и [deploy/agent/spotifyd.openrc](../deploy/agent/spotifyd.openrc) в `/etc/spotifyd.conf`, `/etc/dbus-1/system.d/spotifyd.conf` и `/etc/init.d/spotifyd`, включите `dbus` и `spotifyd` в OpenRC и выполните `spotifyd authenticate`.

### AirPlay 2

Колонка принимает AirPlay 2 с iPhone, iPad и Mac через `shairport-sync` ([ryysel/capsula-mini-airplay2](https://github.com/ryysel/capsula-mini-airplay2)). Проще всего включить переключатель **AirPlay 2** в форме «Добавить колонку».

Агент сам находит `shairport-sync` на системной шине D-Bus (`org.gnome.ShairportSync`):
- голосовые команды «пауза», «дальше», «что играет» уходят на телефон (протокол DACP, задержка ~1 с);
- на время разговора с ассистентом музыка ставится на паузу и затем продолжается;
- при запуске YouTube/Spotify AirPlay автоматически ставится на паузу.

Отключить интеграцию на колонке: `MARUSYA_AIRPLAY=false`.

## Объявления и вопросы (`POST /v1/ask`)

Любая внешняя программа может заговорить через колонку и при необходимости получить голосовой ответ:

```bash
curl -s http://192.168.1.10:8080/v1/ask -H "Authorization: Bearer $MARUSYA_AUTH_TOKEN" \
  -d '{"text": "Закрыть шторы?", "listen": true, "timeout": 120}'
# {"device":"vk-mini-a113x","answered":true,"answer":"да, закрой"}
```

Как это работает:
1. Сервер синтезирует текст голосом Gemini (нужен `GEMINI_API_KEY`, Vertex AI не подойдёт; по умолчанию озвучивает Live-модель, чтобы не упираться в лимит TTS, переключить можно через `MARUSYA_ASK_TTS=tts`).
2. Если колонка занята, сервер ждёт окончания разговора.
3. Колонка играет звонок, кольцо пульсирует оранжевым, зачитывается текст.
4. При `listen: true` колонка 10 секунд ждёт ответа и возвращает распознанный текст в JSON (в диалог с ассистентом он не попадает). Нажатие кнопки во время чтения сразу переводит колонку в режим слушания.

Если ни одна колонка не подключена, возвращается `200 OK` с `"skipped": true`.

Поля запроса: `text` (до 1000 символов), `listen` (bool), `device` (ID колонки, по умолчанию первая), `timeout` (секунды, по умолчанию 120, макс. 600), `source` (метка для истории в панели).

## ИИ-агенты в терминале: Claude Code, Gemini CLI и Codex (`marusya-ask`)

`marusya-ask` — CLI-утилита и голосовой хук для **Claude Code** (и вкладки Code в Claude Desktop), **Gemini CLI** и **Codex CLI**:
- Агент закончил работу или задал вопрос — колонка зачитывает его, а ваш голосовой ответ отправляется обратно агенту; если промолчать, можно ответить с клавиатуры.
- При диалоге с вариантами (`AskUserQuestion`) колонка читает вопрос и варианты; ответ голосом закрывает диалог.
- Когда нужно подтвердить выполнение команды (`permission_prompt`), колонка уведомляет об этом.
- В **Gemini CLI** и **Codex CLI** `marusya-ask` можно вызывать как через совместимые хуки (`marusya-ask hook`), так и напрямую из скриптов/уведомлений (`marusya-ask "Сборка готова"` или `marusya-ask -listen "Деплоить?"`).

Установка:

```bash
go install ./cmd/marusya-ask     # → ~/go/bin/marusya-ask
marusya-ask -server http://192.168.1.10:8080 -token "$MARUSYA_AUTH_TOKEN" -listen "Проверка связи?"
```

Пример настройки хуков в `~/.claude/settings.json`:

```json
{
  "env": {
    "MARUSYA_URL": "http://192.168.1.10:8080",
    "MARUSYA_AUTH_TOKEN": "токен из .env"
  },
  "hooks": {
    "Stop": [
      { "hooks": [{ "type": "command", "command": "$HOME/go/bin/marusya-ask hook", "timeout": 600 }] }
    ],
    "PreToolUse": [
      { "matcher": "AskUserQuestion", "hooks": [{ "type": "command", "command": "$HOME/go/bin/marusya-ask hook", "timeout": 600 }] }
    ],
    "Notification": [
      { "matcher": "permission_prompt", "hooks": [{ "type": "command", "command": "$HOME/go/bin/marusya-ask hook" }] }
    ]
  }
}
```

Если вопросов в конце ответа Claude нет, колонка зачитывает «закончил:» и первую фразу (отключить: `-on_done=false`). Код, ссылки и markdown вырезаются.
