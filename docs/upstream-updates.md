# Чистые upstream и наши адаптеры

Решение: upstream репозитории клонируются без наших изменений. Наш проект хранит
контракты, политики, адаптеры и тесты отдельно. `services/research/vendor/`
исключён из нашего Git. Публичные URL, release tag и точный commit записаны в
`services/research/upstream.lock.json` и в lock-файле основного движка worker.
Bootstrap воспроизводит эти checkout на другой машине. Fork для этого не нужен.

```text
services/research/                  Python research service
  tradingbot/adapters/              интерфейсы внешних компонентов
    tradingagents.py               imports/config/context/graph/report boundary
    tradingagents_worker/          локальный JSONL-адаптер движка и модельного клиента
    tradingagents_cli.py           отдельный headless JSONL-адаптер
    tradingagents_cli_lock.json    пины релиза и исполняемых файлов CLI
  tradingbot/contracts.py           наш стабильный JSON contract и проверки
  tradingbot/research.py            общий portfolio arbitration
  tradingbot/nautilus_probe.py      отдельная граница Nautilus engine
  tests/                           offline contract/integration/update tests
  scripts/upstream.py               clone / verify / check / tested update
  upstream.lock.json               проверенные upstream tag + SHA
  uv.lock                          проверенные Python dependencies
  vendor/                          отдельные ignored Git checkout
    trading-agents/                clean detached HEAD, remote upstream
    trading-agents-worker-1.0.1/   движок Node.js, clean detached HEAD и npm lock
    nautilus-trader/                clean detached HEAD, reference source
```

Локальные команды группы `legacy-analysis` подключают Python TradingAgents как
editable dependency из чистого checkout. Worker собирается из отдельного
релиза Node.js. Свои расширения храним в нашем пакете. Для Nautilus
checkout служит исходным reference, а runtime устанавливается из официального
wheel с точной версией. Обновление reference без соответствующего runtime не
считается проверенной миграцией.

## Пины и лицензии

Сверка 18.11.2026. Даты в таблице — `published_at` релиза GitHub в UTC. Теги
проверены через точные `refs/tags/...`, а файлы LICENSE прочитаны из Git-объектов
закреплённых коммитов. Локальные HEAD и Git blob LICENSE совпали с upstream.

| Компонент | Релиз и commit | Лицензия и evidence |
|---|---|---|
| TradingAgents Python, локальная группа `legacy-analysis` | [v0.7.1](https://github.com/TauricResearch/TradingAgents/releases/tag/v0.7.1), 27.10.2026 08:43:04 UTC, `c4544913a14ed3df5f1ed7b9e8483270ce20682a` | Apache-2.0, [LICENSE](https://github.com/TauricResearch/TradingAgents/blob/c4544913a14ed3df5f1ed7b9e8483270ce20682a/LICENSE), blob `261eeb9e9f8b2b4b0d119366dda99c6fd7d35c64` |
| NautilusTrader, source reference и wheel BacktestEngine | [v1.231.0](https://github.com/nautechsystems/nautilus_trader/releases/tag/v1.231.0), 02.08.2026 18:53:49 UTC, `27a8e54e7ac3c57d6cbf8891f0283dfbaee97317` | LGPL-3.0-or-later в `pyproject.toml` и metadata wheel, [LICENSE](https://github.com/nautechsystems/nautilus_trader/blob/27a8e54e7ac3c57d6cbf8891f0283dfbaee97317/LICENSE), blob `5550e2db15f239ea8d3cf54bfa3b035eab8d3174` |

[Upstream lock](../services/research/upstream.lock.json) хранит оба commit,
лицензии и пустые списки `patches`. Исторический тестовый патч v0.6.0 хранится
отдельно и исключён из bootstrap. В Dockerfile research копируются наш пакет
и manifests, а TradingAgents получается из закреплённого checkout. Dockerfile
evaluation копирует наш evaluator и устанавливает закреплённый wheel
NautilusTrader. В списках зависимостей, в поставляемом коде и в путях сборки
ссылок на ATLAS или его закрытые промпты не найдено.

[Research lock](../services/research/uv.lock) фиксирует версии, даты загрузки
и SHA-256 wheel/sdist для LangChain, LangGraph и SDK провайдеров. По `LICENSE`
установленных пакетов сверены `langchain-core 1.6.6`, `langgraph 1.2.12`,
`langgraph-sdk 0.4.5`, `langchain-openai 1.6.7`, `langchain-anthropic 1.7.5`,
`langchain-google-genai 4.4.0` и `anthropic 1.11.0` (MIT),
`openai 3.24.0` и `google-genai 2.28.0` (Apache-2.0 на сам пакет).
[Evaluation lock](../services/evaluation/uv.lock) отдельно фиксирует wheel
NautilusTrader по платформам и `msgspec 0.22.0` (BSD-3-Clause). Go-зависимости
закреплены в `go.mod` и `go.sum` каждого сервиса. В модуле
`pgkit/v2` на `d8cfea48af9d2031f602d7c09ecc255c4542d439` условия Apache 2.0
заявлены в [README исходника](https://github.com/goware/pgkit/blob/d8cfea48af9d2031f602d7c09ecc255c4542d439/README.md#license).
Отдельный текст LICENSE в этом коммите и модуле отсутствует.

При передаче сборок третьим лицам Apache-2.0 §4 предусматривает сохранение
лицензии и применимых уведомлений об авторстве, включая upstream NOTICE при
его наличии, а MIT и BSD требуют сохранять соответствующие тексты и уведомления.
Для Nautilus LGPLv3 §4 описывает уведомления, тексты GPL/LGPL и возможность
использовать изменённую совместимую библиотеку или выполнить требования по
передаче соответствующих исходников. Публичный комплект таких материалов для
контейнеров и полный перечень их транзитивных лицензий пока не проверены.
Совместимость подтверждена для закреплённых версий. Доступ к платным моделям
и миграция Nautilus на v2 остаются открытыми.

Из корня проекта локальные пины проверяются командами
`uv --directory services/research run --offline --no-project --python 3.12 python scripts/upstream.py verify`,
`uv --directory services/research lock --offline --check` и
`uv --directory services/evaluation lock --offline --check`.
Go-модули проверяются `go mod verify` в каталогах
`services/trading-api`, `services/trade-events` и `services/notifications`.

## Обновление research worker

Основной worker использует `v1.0.1`, коммит
`121265d18d467ac717f7af99cb0d669c15d2e73c`. Версия и SHA-256 исходного
`package-lock.json` записаны в [lock-файле worker](../services/research/tradingbot/tradingagents_worker_lock.json).
Сборка проверяет точный тег и checkout, устанавливает зависимости через
`npm ci --ignore-scripts`, компилирует имеющийся upstream TypeScript и упаковывает
Node.js в research image. При старте worker сверяет хеш скомпилированного `dist`.
[Релиз](https://github.com/TauricResearch/TradingAgents/releases/tag/v1.0.1).

Для следующего релиза обновите `ref`, `source_commit` и `package_lock_sha256` в
lock-файле. Хеш считается от `package-lock.json` из зафиксированного коммита с
переводами строк LF. Выполните bootstrap с Node.js 22 или новее. Из корня проекта:

```powershell
uv --directory services/research run --no-project --python 3.12 python -m tradingbot.tradingagents_worker_runtime install
uv --directory services/research run --frozen --extra evaluation tradingbot doctor
uv --directory services/research run --frozen --extra evaluation pytest
docker build --target research -t tradingbot-research:candidate services/research
```

В CI `Quality` проверяет ограничение вызовов, проекцию архивных данных и
сохранение результата текущего контракта в Go. Для принятия нового образа
пройдите Compose smoke и зафиксируйте digest. Для отката замените образ на
предыдущий после drain или окончания lease. Рабочие jobs и их расход бюджета
хранит PostgreSQL. Результат и образ содержат точный коммит движка.

Рабочий профиль `prepared_provider` использует OAuth-файл
`chatgpt-auth.json` в существующем томе провайдера. Для нового входа используется
`tradingbot provider-login`. [Настройка профиля](../README.md#ai-по-расписанию-с-виртуальным-исполнением).

## Обновление локальной Python-линейки и Nautilus

В PowerShell перейдите в `services/research` из корня проекта.

```powershell
Set-Location services/research

# Воспроизвести проверенные исходники и окружение
.\scripts\bootstrap.ps1

# Узнать последний стабильный релиз Python без смены версии
.\scripts\update-upstream.ps1 -CheckOnly

# Обновить TradingAgents до последнего стабильного релиза Python и проверить
.\scripts\update-upstream.ps1

# Явный release, в том числе для проверенного возврата назад
.\scripts\update-upstream.ps1 -Release v0.6.0

# Nautilus обновляется отдельно, с повторной проверкой native engine
.\scripts\update-upstream.ps1 -Repository nautilus-trader
```

Кроссплатформенные эквиваленты также запускаются из `services/research`.

```text
uv run --no-project --python 3.12 python scripts/upstream.py bootstrap
uv sync --frozen --extra evaluation
uv run --no-project --python 3.12 python scripts/upstream.py verify
uv run --no-project --python 3.12 python scripts/upstream.py check --repo trading-agents
uv run --no-project --python 3.12 python scripts/upstream.py update --repo trading-agents
```

Updater предназначен для рабочего checkout разработки: выполнять его нужно
при остановленных процессах, использующих его `.venv`. Он не участвует в запуске
анализа, не меняет работающий live deployment и не обращается к LLM или кошельку.
Для future production переносится проверенный набор SHA/lock в отдельное
окружение; deployment/restart остаётся отдельной операцией.

Транзакция обновления:

1. Проверить независимые Git checkout, их remote URL, отсутствие локальных
   изменений/неотслеживаемых файлов и соответствие HEAD нашему lock.
2. Найти стабильный релиз через официальный GitHub API или выбрать указанный
   version tag. Для TradingAgents проверяются метаданные Python-пакета в точном
   коммите тега. Автоматический поиск пропускает draft и prerelease, а явный
   `--ref` принимает только тег версии.
3. Fetch конкретного тега без перезаписи локальных тегов, разрешить annotated
   tag до commit SHA. Смена SHA уже проверенного release отклоняется.
4. Сохранить исходные HEAD и байты `pyproject.toml`, `uv.lock`,
   `upstream.lock.json`; переключить checkout на candidate в detached HEAD.
5. Записать tag/SHA кандидата в рабочий манифест транзакции. Обновить package
   requirement, разрешить зависимости через uv и установить frozen lock. Для
   Python TradingAgents uv принудительно пересобирает editable-метаданные после
   смены checkout. Затем выполняются dependency metadata check, doctor, Ruff,
   pytest и сборка.
6. При успехе сохранить проверенные пины и отчёт в `runtime/upstream-updates/`.
   При ошибке вернуть HEAD, файлы и прежнее frozen окружение. Ошибка самого
   восстановления, включая повторную проверку метаданных окружения, явно сообщается.

Параллельные bootstrap/update отклоняются через `.upstream-update.lock`.
После аварийного завершения процесса этот файл может остаться: сначала нужно
проверить PID, текущие HEAD и lock-файлы, восстановить согласованное состояние,
затем удалить только файл блокировки. Восстановление после выключения питания
не гарантируется; Git сохраняет исходный commit, но backups транзакции в памяти.
Dirty checkout не сбрасывается и не очищается автоматически.
Если первый fetch прервался, bootstrap может продолжить пустой Git checkout
без HEAD с проверенным remote. Наличие любых пользовательских файлов, включая
ignored файлы, запрещает это возобновление; они не удаляются.

## Совместимость Python-линейки

Адаптер проверяет реальные доступные exports, signature графа с `portfolio`,
модель portfolio context, конфигурацию и форму результата. Номер версии сам по
себе не запрещает обновление. Тест запускает настоящий upstream graph с
scripted LangChain models и запрещённой сетью: проверяется передача свободного
cash, реальных quantities и получение analyst/PM reports. Наши строгие JSON,
evidence и risk checks проверяются независимо.

Это устраняет merge нашего кода с TradingAgents. Несовместимые изменения API
всё ещё возможны: gate остановит обновление, и правка потребуется в адаптере.
Offline green не доказывает provider availability, качество стратегии, alpha
или live execution. Платный model/provider smoke и forward paper остаются
отдельными этапами исходного плана.

Оба компонента обновляются независимо. В частности, миграция Nautilus v1→v2
может потребовать адаптации `nautilus_probe.py`, окружения и данных; одной смены
тега недостаточно. Текущая проверка native engine должна оставаться зелёной.

## TradingAgents CLI 1.0.1

В v1.0.1 upstream публикует отдельную программу на Bun, с другим интерфейсом
и набором инструментов. Проверенный тег от 25.11.2026 07:48:13 UTC указывает на
`121265d18d467ac717f7af99cb0d669c15d2e73c`. Лицензия Apache-2.0, blob
`261eeb9e9f8b2b4b0d119366dda99c6fd7d35c64`. [Бинарники релиза](https://github.com/TauricResearch/TradingAgents/releases/tag/v1.0.1), [LICENSE](https://github.com/TauricResearch/TradingAgents/blob/121265d18d467ac717f7af99cb0d669c15d2e73c/LICENSE).

`upstream-report` запускается вручную для исследования публичных данных.
Команда принимает явный путь к официальному бинарнику и проверяет его SHA-256
перед запуском. Рабочий каталог и домашний каталог процесса временные,
cloud sync и автообновление отключены. Модель и доступ к сети нужны для
обычного исследования. Используйте публичные вопросы без данных счёта или
секретов. [Провайдеры CLI](https://github.com/TauricResearch/TradingAgents/blob/121265d18d467ac717f7af99cb0d669c15d2e73c/docs/models.md).

На Linux, macOS или внутри WSL скачайте из релиза бинарник своей архитектуры,
сделайте его исполняемым и укажите абсолютный путь. Для WSL используйте отдельное
Linux-окружение uv. Пример для настроенного OpenAI-совместимого сервера с
`TRADINGAGENTS_BASE_URL` в окружении:

```bash
chmod +x /path/to/tradingagents-linux-x64
uv --directory services/research run --frozen tradingbot upstream-report \
  --binary /path/to/tradingagents-linux-x64 \
  --model openai-compatible/your-model \
  --prompt 'Summarize the public drivers of the latest NVDA earnings.' \
  --output runtime/ta-cli-nvda
```

По успешному завершению `report.json` содержит текст отчёта, данные о релизе
и доступные источники и usage из потока upstream. На один вопрос CLI получает
до 90 секунд, 12 шагов основного агента и лимит 50 000 токенов. Research jobs,
point-in-time replay и paper используют программный worker 1.0.1 с
зафиксированными входами и допуском вызовов.

При следующем CLI-релизе сверить тег, SHA коммита, SHA-256 официальных бинарников
и версию потокового протокола. Обновить пины в [lock-файле CLI](../services/research/tradingbot/adapters/tradingagents_cli_lock.json),
прогнать тесты адаптера `test_adapter_tradingagents_cli.py` и повторить проверку
с настоящим бинарником и локальным scripted provider.
Из корня проекта на Linux x64 или в WSL с Docker:

```bash
docker build --target research -t tradingbot-research:ta-cli-local services/research
docker run --rm --pull never --network none --cap-drop ALL \
  --security-opt no-new-privileges \
  --mount "type=bind,source=$PWD/services/research/scripts/check_tradingagents_cli.py,target=/check_cli.py,readonly" \
  --mount "type=bind,source=/path/to/tradingagents-linux-x64,target=/upstream-cli,readonly" \
  --entrypoint /opt/tradingbot/.venv/bin/python tradingbot-research:ta-cli-local \
  /check_cli.py --binary /upstream-cli --version 1.0.1 \
  --commit 121265d18d467ac717f7af99cb0d669c15d2e73c \
  --sha256 6bf8f17a4fa02c74358c2943756038f840044c025a68329075c07497bae32717
```

## Автоматическая проверка свежести

[Quality](../.github/workflows/quality.yml) проверяет Python-зависимости, lint,
тесты и сборку на Ubuntu и Windows при push и pull request. На Linux он также
проверяет четыре Go-модуля, в том числе гонки данных и сценарии с PostgreSQL 17.
Compose smoke проверяет отказ при неподдерживаемой версии результата, замену и
откат сервиса `research-worker-offline`, сохранение заданий и запуск `evaluation`.
[Сценарий smoke](../deploy/research/smoke.py).

[Проверка совместимости](../.github/workflows/upstream-compatibility.yml)
запускается ежедневно на default branch и вручную. Один job выбирает тег и SHA
последнего стабильного TradingAgents для Python, оба окружения проверяют этот SHA.
При успехе workflow сохраняет candidate locks, `pyproject.toml` и журнал
обновления. Оба workflow используют `contents: read`. Версия в репозитории
меняется локальным updater. [История запусков](https://github.com/Averia17/TradingBot/actions).

Внешние Actions закреплены по commit. Dependabot еженедельно предлагает
обновления, которые проходят Quality. На 14.11.2026 проверены
[checkout v7.0.1](https://github.com/actions/checkout/releases/tag/v7.0.1),
[setup-go v7.0.0](https://github.com/actions/setup-go/releases/tag/v7.0.0),
[setup-uv v10.3.3](https://github.com/astral-sh/setup-uv/releases/tag/v10.3.3),
[upload-artifact v7.0.2](https://github.com/actions/upload-artifact/releases/tag/v7.0.2).

Целевая service architecture и отдельные runtime artifacts описаны в
[architecture](architecture.md). Текущий updater обслуживает dev/build checkout;
этапы упаковки и развёртывания описаны в [service migration](planning/service-migration.md).

Полный upstream suite запускается в Linux CI, а наш adapter suite — на Linux
и Windows. В TradingAgents v0.7.1 upstream исправил предположение теста,
что системный TEMP всегда вне домашнего каталога.
Исторический patch для v0.6.0 сохранён в
[архиве патчей первого M1](../services/research/patches/).
Bootstrap и updater работают с чистыми checkout.
Прежняя локальная ветка `bot/integration` также сохранена отдельно.

При первоначальном M1 `clone --branch v0.6.0` выбирал одноимённую upstream
release ветку с SHA `ff0d0b1`; официальный тег указывает на merge commit
`1394a3f`. Git tree обоих commit идентичен (`8bd10e1`), runtime не изменился.
Текущий bootstrap использует `git init` и точный fetch `refs/tags/...`, поэтому
такое совпадение имён больше не влияет на pin. Рабочий lock содержит SHA тега.

Первичные источники: [TradingAgents releases](https://github.com/TauricResearch/TradingAgents/releases),
[Nautilus releases и v2 transition](https://github.com/nautechsystems/nautilus_trader/releases/tag/v1.231.0),
[GitHub latest release API](https://docs.github.com/en/rest/releases/releases#get-the-latest-release),
[uv lock и frozen sync](https://docs.astral.sh/uv/concepts/projects/sync/),
[GitHub schedule](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#schedule).
