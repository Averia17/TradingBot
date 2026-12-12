# Self-custody AI trader

**Для разработки есть dev, для реального исполнения через Jupiter есть prod.** TradingAgents анализирует рынок, а portfolio manager выбирает BUY/SELL/HOLD/ADD/REDUCE и размер позиции. Go проверяет решения, выдаёт задания по lease и ведёт виртуальные счета в PostgreSQL. Nautilus воспроизводит исторические сценарии. Отчёты и уведомления о виртуальных исполнениях доступны в Telegram.

Реальное исполнение использует отдельный протокол Jupiter, подписанную политику владельца и независимый подписант. [Запуск dev и prod](#локальный-контур-в-docker-compose).

| Каталог сервиса | Назначение |
|---|---|
| [`services/research`](services/research/) | Python CLI, адаптеры TradingAgents и Nautilus, тесты и upstream locks |
| [`services/evaluation`](services/evaluation/) | Исторические прогоны Nautilus, эталоны и оценка расходов |
| [`services/trading-api`](services/trading-api/) | Go API, research jobs, PostgreSQL и тесты |
| [`services/trade-events`](services/trade-events/) | Чтение outbox Accounts по HTTP и публикация событий в Kafka через pgqueue |
| [`services/notifications`](services/notifications/) | Kafka consumer и личные уведомления в Telegram |
| [`services/portfolio-analytics`](services/portfolio-analytics/) | Go-проекция paper-счёта и отчёты NAV, P&L и доходности. [Запуск](docs/runbooks/paper.md#аналитика-портфеля-в-telegram) |
| [`services/venue-quotes`](services/venue-quotes/) | Go-сервис индикативных котировок и адаптер Jupiter Swap v2. [Запуск котировок](#котировки-jupiter) |

Код, зависимости и тесты принадлежат своим сервисам. В [`contracts/`](contracts/)
лежат JSON-схемы и примеры payload. Конфигурация Compose — в [`deploy/`](deploy/).

## Выбранные компоненты

| Компонент | Выбор | Использование |
|---|---|---|
| Research worker | TradingAgents 1.0.1 | Движок и клиенты моделей из закреплённого исходного релиза. [Обновление worker](docs/upstream-updates.md#обновление-research-worker) |
| Отдельные исследовательские отчёты | TradingAgents CLI v1.0.1 | Опциональный `upstream-report`. [Запуск](docs/upstream-updates.md#tradingagents-cli-101) |
| Evaluation engine | NautilusTrader v1.231.0 | `vendor/nautilus-trader` reference; pinned binary wheel runtime |
| Торговый маршрут | Jupiter Swap v2 | Котировки и маршрутизация свопов в Solana через Jupiter |
| Future Solana primitives | Solana Foundation solana-go v2 | SDK, не собственная криптография |
| Memory | Native TradingAgents baseline | FinMem concepts только после ablation; не второй runtime |

Пины TradingAgents находятся в [lock-файле движка](services/research/tradingbot/tradingagents_worker_lock.json) и [lock-файле CLI](services/research/tradingbot/adapters/tradingagents_cli_lock.json). [Процедура обновления](docs/upstream-updates.md).

## Установка и запуск

Для повседневной работы начните с [локального запуска в Docker Compose](#локальный-контур-в-docker-compose).

Для локального bootstrap нужны Git, uv, Node.js 22 или новее и npm. Python 3.12 выбран в `.python-version`. Bootstrap сверяет checkout по SHA, собирает движок worker из `package-lock.json` и ставит закреплённые Python-зависимости. Docker содержит собственный Node.js.

```powershell
.\services\research\scripts\bootstrap.ps1
uv --directory services/research run --frozen --extra evaluation tradingbot doctor
```

`update-upstream.ps1` проверяет релиз движка и запускает проверку совместимости перед обновлением пина.

```powershell
.\services\research\scripts\update-upstream.ps1 -CheckOnly
.\services\research\scripts\update-upstream.ps1
```

`Quality` собирает движок и проверяет worker на Linux и Windows. В Linux дополнительно проверяются Go-модули и Compose. [Описание CI](docs/upstream-updates.md#автоматическая-проверка-свежести).


## Котировки Jupiter

`venue-quotes` слушает `127.0.0.1:18083`. Для смены адреса задайте
`TRADINGBOT_QUOTE_LISTEN`. Единственный источник торговых котировок —
[Jupiter Swap v2](https://developers.jup.ag/docs/swap).

```powershell
go -C services/venue-quotes run ./cmd/venue-quotes
```

`POST /v1/quotes` принимает входной и выходной mint и сумму в минимальных
единицах входного токена. `POST /v1/quotes/round-trip` дополнительно запрашивает
обратную котировку на ожидаемый выход первого свопа.
Локальный ключ `TRADINGBOT_JUPITER_API_KEY` задаётся в корневом `.env`.
Команды Go с `-C services/venue-quotes` читают его при запуске. Явная
переменная процесса имеет приоритет.

Пример котировки обмена 100 USDC на NVDAx для второго терминала.

```powershell
$request = @{
    network = 'solana-mainnet'
    input_mint = 'EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v'
    output_mint = 'Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh'
    in_amount = '100000000'
} | ConvertTo-Json -Compress
Invoke-RestMethod -Method Post -Uri http://127.0.0.1:18083/v1/quotes -ContentType 'application/json' -Body $request
```

Ответ содержит расчётный выход и порог с учётом допуска на проскальзывание,
сообщённую комиссию свопа, маршрут, ID Jupiter и локальное время получения.
При отсутствии срока действия в ответе провайдера `provider_expires_at`
равен `null`.
Тип котировки — `indicative`. Сетевые затраты и стоимость исполнения
измеряются отдельно. Для paper fills требуется источник с подтверждённой
исполнимостью.

## Локальный Trading API

```powershell
go -C services/trading-api run ./cmd/trading-api
```

По умолчанию адрес `127.0.0.1:8080`. `GET /healthz` проверяет liveness,
`GET /v1/capabilities` показывает поддерживаемые возможности.
`POST /v1/research/validate` принимает JSON с полями `batch`, `portfolio`
и `requested_symbols`. После проверки возвращает `{"valid":true}`.
Максимальный размер запроса 256 KiB, базовый предел возраста research — 1 час.
Это локальная диагностика на данных вызывающей стороны.

Чтобы включить локальное хранилище заданий, перед запуском задайте
`TRADINGBOT_DATABASE_URL` для выделенной PostgreSQL. Trading API проверяет доступ и
применяет миграции при старте. `GET /readyz` проверяет доступность
базы заданий. Для запуска Accounts вне Compose задайте его собственную
`TRADINGBOT_ACCOUNTS_DATABASE_URL` и запустите `go -C services/trading-api run
./cmd/accounts --listen 127.0.0.1:18081`. Укажите Trading API адрес Accounts
через `TRADINGBOT_ACCOUNTS_URL`. Оба процесса используют одинаковый
`TRADINGBOT_PAPER_INTERNAL_TOKEN` или файл `TRADINGBOT_PAPER_INTERNAL_TOKEN_FILE`.
Accounts использует отдельный `TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN` или
`TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN_FILE` для relay.

`POST /v1/research/jobs` принимает JSON с `job_schema_version: "0.1"`,
`job_id` (UUID), `portfolio`, `requested_symbols`, `data_manifest`
(`ref` и `sha256`), `policy_version` и `max_llm_calls` (1–64).
После commit возвращает `201` и `Location`. Задание читается через
`GET /v1/research/jobs/{id}`. Повтор с тем же каноническим payload возвращает
`200` с сохранённым заданием, даже если исходный snapshot уже устарел. Повтор
ID с другим содержимым возвращает `409`. UUID приводятся к нижнему регистру,
`as_of` — к UTC. Порядок массивов и запись decimal strings сохраняются.
Trading API проверяет формат `data_manifest` и сохраняет ссылку и хеш. Чтение
файла и проверка его содержимого входят в будущую интеграцию с архивом.

Worker вызывает `POST /v1/research/jobs/claim` с `worker_id` и UUID `claim_id`.
Ответ `200` содержит исходное задание, номер попытки, `lease_token`,
`lease_expires_at` и `attempt_deadline`. При неопределённом ответе повторите
запрос с тем же worker и claim ID. При `204` заданий к выдаче сейчас нет,
и тот же claim ID можно использовать для следующей проверки.

Для продления worker вызывает `POST /v1/research/jobs/{id}/heartbeat`
с `worker_id` и `lease_token`. Повтор claim и heartbeat для истёкшего или
чужого lease возвращают `409`. Lease выдаётся на срок до 60 секунд, общий
предел попытки — 15 минут или остаток срока свежести снимка. После истечения
lease задание может получить новую попытку с новым токеном, всего до трёх.
Состояния `expired` и `failed` фиксируются при обходе очереди.
[JSON Schema](contracts/research-job.schema.json) и
[примеры запросов](contracts/valid-lease-requests.json).

Рабочий research worker берёт задания `0.3` с режимом `prepared_provider`.
`POST /v1/research/jobs/{id}/complete` принимает для них результат `0.4`
с полями `worker_id`, `lease_token`, `batch`, `reports` и `metadata`.
Trading API сохраняет поддержку форматов ранее записанных результатов.
Trading API проверяет batch по сохранённым portfolio и universe, а хеши evidence
по тексту отчётов. Запись результата, статус `completed` и событие outbox
фиксируются одной транзакцией. Первый запрос возвращает `201`. Повтор той же
попытки с тем же содержимым возвращает прежний результат с `200`, в том числе
после истечения lease. `GET /v1/research/jobs/{id}/result` читает результат.
[JSON Schema результата](contracts/research-result.schema.json).

Для общего потолка вызовов по всем заданиям задайте лимит на сутки UTC.
День и остаток можно прочитать через `research-budget show`. PostgreSQL
считает все выданные разрешения, включая разрешения по прерванным
попыткам и по другим заданиям. Повтор с исходным ID возвращает исходную
квитанцию. Лимит задаётся один раз на дату. С первой зарегистрированной
даты сутки без лимита блокируют новые вызовы.

```powershell
go -C services/trading-api run ./cmd/research-budget show
go -C services/trading-api run ./cmd/research-budget set --day $budgetUtcDay --max-calls 64
```

Перед первой активацией остановите экземпляры Trading API предыдущей версии.
Показатели относятся к количеству выданных разрешений. Выставленные
провайдером расходы учитываются отдельно.

### Research worker

Для штатного воркера укажите конфигурацию провайдера, архив данных и пин
реестра инструментов. Параметры запуска описаны в разделе
[AI по расписанию с виртуальным исполнением](#ai-по-расписанию-с-виртуальным-исполнением).

До каждого вызова Python отправляет `POST /v1/research/jobs/{id}/authorize-call`
с `worker_id`, `lease_token` и UUID `call_id`. Trading API проверяет действующую
аренду, записывает разрешение в PostgreSQL и возвращает `201`. Если ответ
потерян, повтор с тем же ID и действующей арендой возвращает `200` и прежнюю
квитанцию. В ней есть `remaining_llm_calls` на момент выдачи разрешения.
`422 budget_exhausted` останавливает модель до вызова. Израсходованный слот
остаётся списанным даже при сбое между записью разрешения и вызовом модели.
Успешный результат `0.4` должен содержать число вызовов, равное числу
разрешений текущей попытки. Общий лимит действует на все попытки задания.
USD billing и подтверждение полноты и прав на рыночные данные входят в следующие срезы.

Воркеры сверяют SHA-256 `data_manifest`, отбирают ревизии локального архива,
доступные к `as_of`, и включают хеш выбранного снимка в результат.

## Исследование по устойчивому ID бумаги

Отбор `0.3` связывает тикер с `security_id`, действующим листингом
и источниками данных на момент среза. Отдельный пин владельца задаётся
ссылкой и SHA-256 реестра. В результате отбора `job` версии `0.2`
сохраняет привязки в порядке запрошенных тикеров. Архивный воркер
использует эти же привязки и сохраняет хеш полученного среза в результате
`0.3`. [Пример отбора](services/research/examples/selection/identity-request.json) ·
[Схема реестра](contracts/research-identity-registry.schema.json).

```powershell
$env:TRADINGBOT_PAPER_ARCHIVE_DIR = (Resolve-Path services/research/examples/selection).Path
$env:TRADINGBOT_RESEARCH_ARCHIVE_ROOT = '/archive'
$env:TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF = 'identity-registry.json'
$registryPath = Join-Path $env:TRADINGBOT_PAPER_ARCHIVE_DIR $env:TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF
$env:TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256 = (Get-FileHash $registryPath -Algorithm SHA256).Hash.ToLowerInvariant()
docker compose --env-file .env -f deploy/research/compose.yaml up -d --build --wait research-worker
```

Передайте те же `--identity-registry-ref` и `--identity-registry-sha256`
при запуске отбора. Для постановки задания используйте свежий снимок
и доступный к нему архив. Исторические даты примера пригодны для локальной
проверки отбора. Для штатного воркера укажите `prepared_provider` и лимит
в один вызов, чтобы отбор сформировал задание `0.3`. Перед сменой пина
завершите уже поставленные задания этого реестра. Допуск к виртуальной
заявке даёт планировщик входов владельца.

Для проверки сохранённого среза выгрузите завершённое задание через
`research-replay-export --job`. Передайте SHA-256 выгрузки, корень исходного
архива и пин владельца в `verify-identity-export`. Команда воспроизводит
проекцию архива и сверяет сохранённый хеш без запуска графа.

```powershell
$identityExportPath = (Resolve-Path $identityExport).Path
$identityExportHash = (Get-FileHash $identityExportPath -Algorithm SHA256).Hash.ToLowerInvariant()
uv --directory services/research run --offline --frozen tradingbot verify-identity-export --input $identityExportPath --input-sha256 $identityExportHash --archive-root $env:TRADINGBOT_PAPER_ARCHIVE_DIR --identity-registry-ref $env:TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF --identity-registry-sha256 $env:TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256
```

## Сигнал на шорт и реальное исполнение

Research-команда `equity-theses --recommend-route` возвращает `short_signal`
с действием `OPEN_SHORT`, когда Go выбирает `PERP_SHORT` после проверки
издержек, доступного залога, рисков и торговой сессии. В сигнале есть
`expected_price_return_bps` со знаком минус, горизонт, интервал пересмотра,
условия опровержения и хеши свидетельств. Например, `-250` означает ожидаемое
снижение на 2,5%. Когда Go выбирает другой маршрут или пропускает сделку,
`short_signal` равен `null`. `--output` сохраняет отдельно исходные тезисы,
привязанные к исследованию. Для оценки маршрута используется тот же прогноз
без дополнительного вызова модели.

Для изолированного шорта Trade[XYZ] с залогом USDC сигнал версии `0.2` возвращает
выбранное плечо и объект `liquidation` с ценой входа, текущей mark price,
расчётным уровнем ликвидации по mark price, количеством, залогом, стрессовыми
издержками и расстоянием до ликвидации в базисных пунктах. Go вычисляет
уровень по нормализованному снимку. Кандидат исключается,
если ликвидация возможна в заданном политикой стресс-сценарии роста.
Оценка относится к одной новой позиции с залогом USDC и зависит от цены
исполнения, funding и состояния счёта. Полный отчёт `equity-route` содержит
оценки по рассмотренным уровням плеча и причины отклонения кандидатов.
[Модель маржи Hyperliquid](https://hyperliquid.gitbook.io/hyperliquid-docs/trading/liquidations)

`hyperliquid-short-study` читает рынки `xyz:SYMBOL` в публичном API Hyperliquid
mainnet. Команда берёт обе стороны стакана, mark price, oracle price,
часовой funding и действующее ограничение плеча. Она рассчитывает
издержки на заданное количество с учётом `taker_fee_bps` из политики
владельца. Команда отклоняет устаревшие снимки и рынки с недостаточной
глубиной или многоступенчатой маржой.
[Рыночные данные Hyperliquid](https://hyperliquid.gitbook.io/hyperliquid-docs/for-developers/api/info-endpoint/perpetuals)

План `--plan` содержит `schema_version: "0.1"`, `symbol`, `security_id`,
`horizon_hours`, целое положительное `quantity`, `external_session_until`
в RFC 3339, десятичную строку `taker_fee_bps`, подтверждение
`corporate_action_window_clear`, поля `market_stress_up_bps` и
`market_stress_down_bps`, `execution_stress_bps`, `basis_stress_bps`,
`funding_stress_bps`, `max_input_age_seconds` и `policy` из схемы исследования.
В `account` передайте `source: "owner_supplied_phantom_account"`,
`snapshot_id`, SHA-256 исходного снимка как `snapshot_sha256`,
`observed_at`, `available_at`, `perp_collateral_usd`,
`remaining_stress_budget_usd`, `has_open_perps` и `has_pending_orders`.
Сигнал сохраняет хеш рыночного ответа и происхождение снимка счёта в
`hyperliquid_inputs`. Баланс и позиции в нём предоставлены владельцем и служат
входом для исследования.

```powershell
go -C services/trading-api run ./cmd/hyperliquid-short-study --plan $hyperliquidPlan > $studyPath
```

Подготовьте нормализованный снимок по [схеме исследования](services/trading-api/internal/contract/equity-route-study.schema.json).
Для вызова модели нужен `source_mode: "observed_market"` и закреплённый архив
по устойчивому ID бумаги.

```powershell
go -C services/trading-api build -mod=readonly -o $routeBinary ./cmd/equity-route
uv --directory services/research run --frozen tradingbot equity-theses --recommend-route --route-binary $routeBinary --study $studyPath --archive-root $archiveRoot --data-manifest-ref $manifestRef --data-manifest-sha256 $manifestHash --identity-registry-ref $registryRef --identity-registry-sha256 $registryHash --output $thesesPath
uv --directory services/research run --frozen tradingbot schema --document short-signal --output $schemaPath
```

### Сервис short-execution

`short-execution` владеет отдельным журналом PostgreSQL и исполняет только
заявки `execution_mode: "live"` после подтверждения подписи и повторной
проверки площадки. Общий интерфейс адаптера покрывает подготовку, проверку
подписи, отправку и сверку. Адаптер работает напрямую с Hyperliquid
mainnet для Ethereum-адреса владельца в Phantom. Он проверяет делегированный
API-кошелёк, доступный залог USDC, плечо в изолированном режиме, стакан и
расстояние до расчётной ликвидации. Перед открытием сервис также проверяет
верхнюю оценку комиссии taker по текущей таблице Hyperliquid и режиму
рынка. Открытие отправляется как IOC sell,
закрытие как IOC buy с `reduce-only`.
[Phantom equity perps](https://help.phantom.com/articles/46856867235603) ·
[Hyperliquid Exchange API](https://hyperliquid.gitbook.io/hyperliquid-docs/for-developers/api/exchange-endpoint)

`TRADINGBOT_SHORTS_ENABLED=false` используется по умолчанию. Сервис в этом
режиме запускается без торговых ключей, отвечает на `GET /healthz` и
отклоняет запросы к шортам до подключения к площадке или базе.

```powershell
docker compose --env-file .env -f deploy/short-execution.compose.yaml up -d --build
Invoke-RestMethod http://127.0.0.1:8085/healthz
go -C services/short-execution run ./cmd/short-execution intent --signal $signalPath --id $intentId --limit-price-usd $limitPrice --collateral-usdc $fundedCollateral
```

Подкоманда `intent` формирует заявку из сохранённого вывода
`equity-theses --recommend-route`. Она принимает наблюдение Hyperliquid
младше пяти минут, привязывает SHA-256 сигнала, требует указанные владельцем
минимальную цену входа и предел залога, выводит JSON без обращения к
площадке. Для подачи заявки нужен отдельный Bearer-токен сервиса. В ответе
`POST /v1/shorts` поле `prepared` содержит данные для независимого signer,
включая `message_sha256`. Подкоманда signer принимает только утверждённый
хеш сообщения, сверяет действие и лимиты по своей копии политики и выводит
тело для `/submit`.

```powershell
$prepared.prepared | ConvertTo-Json -Depth 10 -Compress | go -C services/short-execution run ./cmd/short-sign --config $signerConfig --approve-message-sha256 $approvedMessageHash
```

| HTTP | Действие |
|---|---|
| `POST /v1/shorts` | Проверить [live-заявку](services/short-execution/intent.schema.json) и зафиксировать проверенное неподписанное сообщение. |
| `POST /v1/shorts/{id}/submit` | Принять `signed_transaction_base64` с точным EIP-712-подписанным ордером и отправить его один раз. |
| `POST /v1/shorts/{id}/reconcile` | Проверить терминальный статус заявки по биржевому ID и сверить исполнения, включая частичные. |
| `GET /v1/shorts/{id}` | Прочитать сохранённую попытку. |

Для включения нужны подтверждённый допуск владельца к рынкам Trade[XYZ],
активное разрешение от Ethereum-адреса Phantom для отдельного именованного
Hyperliquid API-кошелька, реальный баланс USDC в режиме Standard или
Unified и заранее установленные изолированное плечо и режим маржи рынка.
Используйте выделенный аккаунт Phantom для этого контура. В конфигурации
задайте `"adapter": "hyperliquid"`, `"venue_automation_approved": true` и объект
`hyperliquid` по [схеме конфигурации](services/short-execution/internal/hyperliquid_adapter/adapter.go)
с публичными адресами Phantom и API-кошелька, лимитами и разрешёнными рынками
с закреплёнными `asset_id`. Приватный ключ API-кошелька передаётся только
независимому signer через `TRADINGBOT_HYPERLIQUID_AGENT_KEY_FILE`. При потере
ответа с биржевым ID журнал сохраняет попытку в неопределённом состоянии
и блокирует новую заявку для этого аккаунта.

Файлы конфигурации, токена и DSN отдельной базы задаются
переменными `TRADINGBOT_SHORTS_CONFIG_FILE`, `TRADINGBOT_SHORTS_TOKEN_FILE`,
`TRADINGBOT_SHORTS_DATABASE_URL_FILE`.
Контейнер с этими файлами запускается через отдельный
[`short-execution.live.compose.yaml`](deploy/short-execution.live.compose.yaml).

## Локальный контур в Docker Compose

### Разработка

Скопируйте [шаблон](.env.example) в `.env` в корне репозитория и заполните
параметры нужных сервисов. Запускайте команды Compose из корня с `--env-file .env`.

```powershell
docker compose --env-file .env --project-name tradingbot-dev -f deploy/compose.yaml up -d --build --wait
```

Проект `tradingbot-dev` использует собственные образы, сеть и тома. Trading API
доступен на `127.0.0.1:18080`, заглушка Jupiter на `127.0.0.1:18084`.
В dev обращения к Jupiter отключены на уровне Go runtime. Запрос котировки
возвращает HTTP 503. Виртуальные операции идут через paper и собственный
Accounts.

Для разработки worker включите профиль `research`. Укажите локальный архив
в `TRADINGBOT_DEV_ARCHIVE_DIR`, ссылку и SHA-256 реестра в
`TRADINGBOT_DEV_IDENTITY_REGISTRY_REF` и `TRADINGBOT_DEV_IDENTITY_REGISTRY_SHA256`,
а конфигурацию модели в `TRADINGBOT_DEV_PROVIDER_CONFIG_FILE`. Сеть dev worker
ограничена внутренними сервисами.

### Production

#### Подтверждение сделки в Phantom

Команда `jupiter-phantom --manual-build` обслуживает один цикл покупки и продажи
заданного xStock за USDC. Она проверяет точные маршруты, резервы, подпись и
финализацию. Кошелёк Phantom подписывает каждую транзакцию. Серверному
проверяющему нужен отдельный ключ одобрения, например через
`TRADINGBOT_JUPITER_APPROVAL_SEED_B64_FILE`.

Для лимитов ручного режима используйте политику версии 1 и
`jupiter-owner-approval --manual`. В этом режиме политику может подписать тот же
кошелёк, который подписывает сделки. Профили маршрутов привязаны к этому адресу.

Для просмотра из Telegram установите `TRADINGBOT_TELEGRAM_OWNER_USER_ID` и
`TRADINGBOT_TELEGRAM_PHANTOM_REVIEW_URL`. Команда `/trade` в личном чате с ботом
выдаёт кнопку открытия настроенной страницы. На странице пользователь
подключает Phantom, проверяет условия и отдельно запрашивает подпись.

Удалённая страница требует HTTPS-прокси на доверенном домене. Задайте
`TRADINGBOT_JUPITER_PHANTOM_LISTEN` как постоянный адрес `127.0.0.1:порт`,
`TRADINGBOT_JUPITER_PHANTOM_REVIEW_ORIGIN` как точный HTTPS origin и
`TRADINGBOT_JUPITER_PHANTOM_REVIEW_PASSWORD_SHA256` как SHA-256 случайного пароля.
Прокси передаёт исходные `Host` и `Authorization`. Логин страницы `tradingbot`.
Telegram получает только URL страницы. При запросе подписи Phantom сам
применяет разрешение Auto-Confirm, если оно доступно для этой страницы и ещё
действует. [Ограничения Auto-Confirm](https://help.phantom.com/articles/19385761078547)

#### Автоторговля

Проект `tradingbot-prod` использует отдельные образы и базы. Для реальных
сделок Jupiter требуется явный запуск профиля `live` и действующая
подписанная политика владельца версии 3 или 4. Подписант работает под отдельной
учётной записью.

Реестр Solana содержит mint-адреса 16 xStocks, выбранных для live. Конфигурация
версии 2 привязывает каждую бумагу к записи в архиве и к отдельным маршрутам
покупки и продажи за USDC. Автоторговля использует один кошелёк и один журнал.
Она пересматривает открытую позицию, а при свободном портфеле выбирает одну
бумагу по часовому расписанию. Для покрытия 16 бумаг нужны 32 профиля
маршрутов в подписанной политике.

Команда `jupiter-autotrade --inspect-build-route BUY|SELL RAW_AMOUNT ASSET_MINT POOL [MAX_ACCOUNTS]`
проверяет один неподписанный прямой маршрут Raydium CLMM. Она сверяет
роли аккаунтов, адрес пула и его mint с финализированным состоянием
Solana и возвращает черновик профиля с суммами и комиссиями котировки.
Подготовка черновика не резервирует
средства и не отправляет транзакцию.

Заполните [пример окружения prod](deploy/.env.prod.example) и сохраните
как `.prod.env` на хосте деплоя с доступом только для оператора запуска. Запишите
значения паролей БД, токенов, ключей провайдеров и адреса Solana RPC
в отдельные защищённые файлы вне Git. Укажите их абсолютные пути в
параметрах `TRADINGBOT_PROD_*_FILE`. Compose монтирует каждый файл только
в нужные ему сервисы. На Linux файлы приложений должны читаться UID
`65532` или его группой. После смены секрета пересоздайте его потребителей.
`TRADINGBOT_PROD_OPENAI_API_KEY_FILE` можно оставить пустым при использовании
ChatGPT OAuth. Подготовьте
конфигурацию executor, подписанную политику и доступ к независимому
SSH-подписанту. Отдельный процесс публикует свежие данные в подключённый
архив. Используйте утверждённые профили маршрутов BUY и SELL в
[настройках executor](services/venue-quotes/cmd/jupiter-autotrade/config.go).
В этих настройках укажите
`research_url` равным `http://127.0.0.1:8080`, `archive_root` равным
`/archive` и `signer.identity_file` равным `/run/tradingbot/signer-key`.
Для подписания используется [Coinbase CDP](#coinbase-cdp-для-автоторговли-jupiter).

Для первого перехода с прежнего live-запуска остановите его планировщик.
Если кошелёк уже использовался, сначала инициализируйте обе prod-базы
через `jupiter-db-migrate` и `jupiter-journal-migrate`. До запуска
планировщика восстановите данные резервов, отправок и всех
попыток автоторговли, включая незавершённые. Для одного live-кошелька
используйте единственный набор журналов.

`sh` входит в macOS, Linux и Git Bash на Windows. Для сборки prod-образов
без запуска сервисов используйте одну команду на любой из этих систем.

```sh
sh deploy/deploy_prod.sh --build-only
```

Если реестр Go-образа недоступен, задайте `TRADINGBOT_PROD_GO_BUILD_IMAGE`
перед этой командой. Значением может быть доступное зеркало с тем же digest
или уже подготовленный локальный образ Go с кэшем модулей из `go.sum`.
Этот override используется в режиме `--build-only` с автоматически созданным
тестовым окружением.

Утвердите проверенную конфигурацию перед деплоем. Команда `make`
выводит SHA-256 файла блокировки. Храните эту контрольную сумму отдельно
от `.prod.env`, например в защищённой конфигурации запуска.
Проверка связывает точное содержимое окружения, Compose, настроек, политики
и файловых секретов с этим хешем. Для архива проверяется путь, поскольку
его данные пополняются в ходе работы. При изменении утверждённых настроек
утвердите новый хеш.

```sh
python deploy/prod_config_lock.py make --env-file /path/to/.prod.env --out /path/to/production.lock.json
sh deploy/deploy_prod.sh --env-file /path/to/.prod.env \
  --config-lock /path/to/production.lock.json --expected-config-lock-sha256 "$reviewed_lock_sha256"
```

На Windows Git Bash принимает пути вида `C:/TradingBot/.prod.env`.
[Установщик конфигурации](deploy/live/install_prod_config.ps1) переносит
проверенные по манифесту файлы в новую версию в
`C:/ProgramData/TradingBot-ProdConfig`. В установленном комплекте файл окружения
называется `production.env`. Установка требует подтверждения
администратора. Обычная учётная запись запуска получает только чтение.
Обычный деплой останавливает прежний контейнер автоторговли и запускает
prod без профиля `live`.

После подготовки подписанта, подписания политики и сверки открытых попыток
укажите `--enable-live` для запуска автоторговли.

Пайплайн проверяет Compose, загружает отсутствующие базовые образы, собирает все образы
приложения и поднимает prod с миграциями и проверкой готовности. При каждом
деплое заново загружаются настройки worker и исполнителя. Данные хранятся
в именованных томах. `--validate-only` проверяет Compose без сборки и запуска.
После успешной проверки исполнитель оценивает решение на седьмой минуте
каждого открытого часа по календарю базового рынка NYSE Arca. Обычное окно
идёт с воскресенья 21:00 до пятницы 20:00 по `America/New_York` с паузой
20:00–21:00 с понедельника по четверг. Планировщик учитывает праздники,
сокращённые сессии и переход на летнее время. Опубликованные даты в коде
покрывают 2026–2028 годы. [Расширенные часы NYSE Arca](https://www.nyse.com/trade/equities/extended-hours-trading)
· [Праздники NYSE](https://www.nyse.com/trade/hours-calendars).

Перед постановкой research-задания исполнитель фиксирует свежий баланс
кошелька и действующие резервы. Чтение реального кошелька через адаптер и
команда `--research-portfolio` требуют явного `TRADINGBOT_ENV=prod`.
Сверка уже отправленных операций работает каждые пять минут, начиная со
второй минуты часа, включая закрытые сессии.

Тот же пайплайн запускается вручную с основной ветки. По умолчанию выбран
`build_only`. Для запуска продакшена задайте `TRADINGBOT_PROD_ENV_FILE`
в окружении службы self-hosted runner. В защищённой конфигурации
production задайте переменные `PROD_CONFIG_LOCK_PATH` и
`PROD_CONFIG_LOCK_SHA256`, затем снимите `build_only`.
Для автоторговли дополнительно выберите `enable_live`.
Runner с меткой `tradingbot-prod` должен иметь Docker Compose и Bash.
[Deploy production](.github/workflows/deploy-production.yml)
При переносе на отдельную машину перенесите prod-тома и конфигурацию
вместе с ней. Для нового хоста используется тот же workflow.

#### Автозапуск контейнеров

Docker восстанавливает установленные сервисы с политикой `unless-stopped`
при старте движка. Примените актуальные Compose-файлы к существующим проектам,
чтобы политика вступила в силу. Расписание PAPER-анализа поднимается вместе
с Trading API. Ручное восстановление торгового контура описано в разделе
[«Остановка и восстановление Jupiter»](#остановка-и-восстановление-jupiter).

#### Режимы торговли Jupiter в Telegram

Планировщик Jupiter поддерживает три режима. Статус показывает оба
переключателя и действующий режим.

| Manual | Live | Действие |
|---|---|---|
| ON | ON или OFF | Покупки и продажи после подтверждения владельца в Telegram |
| OFF | ON | Автоматические покупки и продажи |
| OFF | OFF | Пауза новых сделок, сверка уже отправленных продолжается |

- `/trade status` показывает статус.
- `/trade manual on` и `/trade manual off` переключают подтверждение.
- `/trade live on` и `/trade live off` переключают автоматический режим.

Покупка проходит по показанной цене или дешевле, продажа — по показанной
цене или дороже. Сообщение фиксирует инструмент, расход и минимальное
получение. Предложение ждёт подтверждения или отклонения владельца.
При подтверждении планировщик запрашивает свежую котировку и отправляет
новую транзакцию Solana, если получение по ней не меньше указанного.
Если цена ухудшилась, бот сообщает об этом, а заявка закрывается без отправки.
Отклонение и смена любого переключателя отменяют ожидающее предложение.

На стороне планировщика переменные
`TRADINGBOT_JUPITER_MANUAL_CONFIRMATION` и
`TRADINGBOT_JUPITER_AUTOTRADE_ENABLED` задают начальные значения для кошелька.
В [prod Compose](deploy/compose.prod.yaml) им соответствуют
`TRADINGBOT_PROD_JUPITER_MANUAL_CONFIRMATION` и
`TRADINGBOT_PROD_JUPITER_AUTOTRADE_ENABLED`. Изменения из Telegram хранятся
в базе резервов и переживают рестарт. Для безопасного первоначального
подключения задайте `true` для manual и `false` для live.

Добавьте [trading.compose.yaml](deploy/notifications/trading.compose.yaml)
к существующему стеку уведомлений. Передайте обоим стекам путь к одному
отдельному файлу `TRADINGBOT_PROD_TRADE_CONTROL_TOKEN_FILE` с bearer-токеном.
Укажите личный чат владельца, где `TRADINGBOT_TELEGRAM_CHAT_ID` совпадает
с `TRADINGBOT_TELEGRAM_OWNER_USER_ID`. Для планировщика по-прежнему требуется
профиль инфраструктуры `live` и действующая подписанная политика владельца.
Bridge, планировщик и уведомления с HTTP v2 обновляются вместе. Миграция
закрывает старые предложения с привязкой к транзакции. Форматы обмена
описаны в [схеме HTTP](contracts/jupiter-trade-control.schema.json).

#### Остановка и восстановление Jupiter

При инциденте остановите планировщик и заблокируйте на хосте подписанта
использование SSH-ключа исполнителя. После остановки сохраните резервные копии
PostgreSQL резервов, отправок и бюджета CDP из одного окна обслуживания.
Сохраните утверждённые настройки и подписанную политику вместе с версиями
артефактов. При восстановлении сначала поднимите базы и примените миграции.

На хосте с утверждённым `.prod.env` выполните:

```sh
docker compose --env-file .prod.env -f deploy/compose.prod.yaml --profile live stop jupiter-autotrade
docker compose --env-file .prod.env -f deploy/compose.prod.yaml --profile live run --rm --no-deps jupiter-autotrade --reconcile
```

Сверка использует журналы и финализированный RPC. Если попытка остаётся
`pending`, проверьте подпись, доступную в журнале, и фактические остатки по
независимому RPC. При неизвестном исходе оставьте планировщик остановленным
и сохраните резерв. Когда судьба заявки установлена, проверьте остаток
конкретного xStock и получите свежую котировку выхода. Ручной выход выполняет
владелец из восстановленного торгового кошелька. Запишите подпись,
финализированные дельты USDC, xStock и SOL, комиссию и отклонение от котировки.
Возобновляйте автоторговлю только после сверки журналов и остатков.

### Дополнительные сценарии research и paper

Для запуска `research-worker` подключите
[конфигурацию провайдера](deploy/research/provider.compose.yaml) и задайте
архив и пин реестра. Задайте два разных 64-символьных токена в lowercase hex
через `TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN` и
`TRADINGBOT_RESEARCH_WORKER_TOKEN`. Для клиентов research API используйте
токен планировщика в заголовке `Authorization: Bearer …`.
Trading API доступен на `127.0.0.1:18080`.

Для paper запустите Accounts. Compose сохраняет задания и счёт в отдельных
томах `jobs-data` и `accounts-data`. [Границы данных](docs/decisions/005-service-databases.md)

```powershell
docker compose --env-file .env -f deploy/research/compose.yaml up -d --build --wait trading-api trading-api-accounts
```

Создайте [виртуальный счёт](#виртуальный-paper-счёт) и задайте его UUID через
`TRADINGBOT_PAPER_ACCOUNT_ID`.
Задайте абсолютные пути в `TRADINGBOT_PAPER_ARCHIVE_DIR` для архива плана,
снимков и ленты и в `TRADINGBOT_PAPER_CONFIG_DIR` для каталога с `policy.json`.
Штатный профиль `paper` использует план `0.2` и ленту `0.3` по устойчивому
`security_id`. Закрепите SHA-256 плана
в `TRADINGBOT_PAPER_ENTRY_PLAN_SHA256`, его путь внутри архива — в
`TRADINGBOT_PAPER_ENTRY_PLAN_REF`. Задайте пины реестра через
`TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF` и
`TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256`, пин ленты — через
`TRADINGBOT_PAPER_QUOTE_TAPE_SHA256`. Для paper используйте один архив во всех
трёх процессах. Если задана `TRADINGBOT_RESEARCH_ARCHIVE_DIR` или
`TRADINGBOT_RESEARCH_IDENTITY_ARCHIVE_DIR`, укажите тот же каталог, что и в
`TRADINGBOT_PAPER_ARCHIVE_DIR`. Укажите `prepared_provider` и один вызов
модели в закреплённом скрининге.

```powershell
docker compose --env-file .env -f deploy/research/compose.yaml -f deploy/research/provider.compose.yaml --profile paper up -d --build
```

Профиль поднимает общий `research-worker`, планировщик входов и диспетчер.
Диспетчер читает закреплённую ленту напрямую, сверяет пины и выбирает котировку,
доступную после завершения исследования. Байты котировки сохраняются вместе
с резервом в Accounts. Для плановых пересмотров запустите
`research-paper-review` с отдельным [планом окон](contracts/paper-review-cycle-plan.schema.json).
[Пример плана](contracts/valid-paper-identity-entry-cycle-plan.json) ·
[Пример ленты](contracts/valid-paper-identity-quote-tape.json).

Для отдельного анализа в Nautilus используйте `docker compose --env-file .env -f
deploy/research/compose.yaml run --rm --build evaluation doctor`.

Журнал входов хранится в `paper-entry-journal`. После последнего окна
планировщик завершается. Для следующего плана обновите ссылку и хеш и
запустите `research-paper-entry`.

Закрепите SHA-256 ленты `0.3` в плане входов и
`TRADINGBOT_PAPER_QUOTE_TAPE_SHA256`. Лента привязана к счёту и реестру
инструментов. Сквозной тест paper BUY → SELL использует закреплённую ленту из
тестовых данных и проверяет исполнение, комиссии и итоговый баланс через Accounts.

Для проверки образов, изоляции PostgreSQL и доставки исполнения через Kafka
запустите `python tests/integration/smoke.py`. Тест использует временный
Compose-проект и удаляет его контейнеры и тома. Запуск paper с исследованием
и тестовой заменой внешнего провайдера описан в разделе
[AI по расписанию](#ai-по-расписанию-с-виртуальным-исполнением).

При обновлении сначала остановите `research-worker`. Активная попытка с
неподтверждённым результатом восстанавливается через истечение lease, а ранее
выданные разрешения на вызовы учитываются. Установите `TRADINGBOT_RESEARCH_IMAGE`
на проверенный тег или digest и выполните `up -d --no-deps --no-build --force-recreate research-worker`
для того же Compose-файла. Для отката используйте идентификатор прежнего образа.
Trading API, оценка и том БД при этом остаются на месте.

### Виртуальный paper-счёт

Для доступа к внешним paper-маршрутам Compose задайте отдельный
64-символьный токен в lowercase hex через `TRADINGBOT_PAPER_API_TOKEN`
и отправляйте его в заголовке `Authorization: Bearer …`. При ручном
запуске можно подключить секрет через `TRADINGBOT_PAPER_API_TOKEN_FILE`.
Опция `--allow-unauthenticated-loopback` разрешена только для ручного
запуска на числовом loopback-адресе вне production.

Trading API передаёт запрос Accounts, который создаёт виртуальный счёт через `POST /v1/paper/accounts`
с `account_id` и `initial_cash_usd` в виде строки. Чтение счёта доступно через
`GET /v1/paper/accounts/{id}`. Резервируйте полную BUY или SELL заявку через
`POST /v1/paper/accounts/{id}/orders`. Она связана с версией счёта, инструментом,
ID решения и котировки, предельной комиссией и сроком. `POST .../orders/{order}/resolve`
пишет виртуальный исход `partially_filled`, `filled`, `unknown` или `cancelled`.
Для частичного исполнения укажите `quantity_raw`. Полное исполнение без
`quantity_raw` закрывает остаток. `unknown` удерживает оставшийся резерв до
сверки. Ответ по ордеру содержит историю `fills` и исполненное и оставшееся
количество. Для журнала используйте
`GET /v1/paper/accounts/{id}/events?after_version=0&limit=25`.
`GET /v1/paper/accounts/{id}/outcomes?as_of=<UTC>` восстанавливает FIFO-результаты
с учётом fees и себестоимости ещё открытых лотов по доступной на тот момент
версии журнала. Для `as_of` передавайте RFC3339, например `2026-11-16T17:00:00Z`.
[JSON Schema](contracts/paper-account.schema.json).

Accounts применяет исполнения виртуального счёта и фиксирует точные суммы
и количества в PostgreSQL. `paper` передаёт исполнение, привязанное к
сохранённому решению и закреплённой котировке.
Котировка 0.2 с `execution: "partial"` указывает `executed_quantity_raw` и
цену всей заявки. Симулятор рассчитывает пропорциональную сумму и комиссию
исполненной части. Неисполненное количество остаётся в резерве до сверки.

Для применения сохранённого research-решения сначала подготовьте policy
владельца и массив наблюдавшихся цен с `at` и `available_at`. Передайте
абсолютные пути к файлам при запуске через `go -C`. Укажите HTTP-адреса
через `TRADINGBOT_ACCOUNTS_URL` и `TRADINGBOT_TRADING_API_URL`, а также файл
внутреннего credential через `TRADINGBOT_PAPER_INTERNAL_TOKEN_FILE`.
Compose передаёт эти настройки своим процессам автоматически.

```powershell
go -C services/trading-api run ./cmd/paper snapshot --account $accountId --policy $policyPath --marks $marksPath
go -C services/trading-api run ./cmd/paper apply --policy $policyPath --request $requestPath --quote $quotePath
```

Первая команда выдаёт `portfolio` для research job и `snapshot_context` для
последующего применения. Во второй команде передайте в запросе `job_id`,
`snapshot_context` и `paper_apply_schema_version: "0.1"`. Go выбирает решение
для точного инструмента из сохранённого результата и использует
paper-котировку, наблюдавшуюся после его записи. При HOLD по всему портфелю
`--quote` можно опустить. Если версия счёта изменилась, следующее новое
исполнение требует свежего снимка и решения. Повтор исходных файлов
возвращает прежний результат по ордеру.
[Пример политики](contracts/valid-paper-policy.json) и [схема команды](contracts/paper-apply.schema.json).

`paper follow` отслеживает результат привязанного задания. Если в
записанном результате все решения HOLD, команда сохраняет квитанцию без
заявки. Для исполнения она читает `<job_id>.json` из явно заданного
`--quote-root`. Этот файл фиксирует путь и SHA-256 локальной котировки.
После резерва PostgreSQL хранит принятые байты. При перезапуске можно
продолжить тот же ордер даже при удалённом исходном файле.

```powershell
go -C services/trading-api run ./cmd/paper follow --request $requestPath --policy $policyPath --quote-root $quoteRoot --poll-interval 5s
```

Файл для `follow` или `orders` может выпустить `paper-quote-pin` из
сохранённой синтетической ленты. Для задания пересмотра контекст читается
из durable записи в PostgreSQL. Используется подходящая котировка,
наблюдавшаяся и полученная после завершения задания и ещё не истёкшая.

```powershell
go -C services/trading-api run ./cmd/paper-quote-pin --job $jobId --tape $tapePath --sha256 $tapeHash --quote-root $quoteRoot
```

Для автоматического выбора котировок используйте архив версии `0.2` с
`account_id`. Производитель читает привязки завершённых заданий из PostgreSQL
и ищет подходящее наблюдение по инструменту, стороне и объёму. Для публикации
котировка должна быть firm, поступить после завершения анализа и оставаться
действительной в момент проверки. В режиме опроса новые задания подхватываются
из того же хешированного файла, пока в нём есть подходящие наблюдения.
[Схема ленты](contracts/paper-quote-tape.schema.json) ·
[Пример ленты счёта](contracts/valid-paper-account-quote-tape.json).

```powershell
go -C services/trading-api run ./cmd/paper-quote-pin --account $accountId --tape $tapePath --sha256 $tapeHash --quote-root $quoteRoot --poll-interval 2s
```

Для сравнения синтетических котировок на одной экспозиции запустите
`paper-quote-compare`. Формат фиксирует chain, mint, программу, decimals,
историю коэффициента shares per token и курс settlement к USD. Команда
исключает устаревшие или indicative котировки и при SELL сверяет held mint.
В расчёте к сумме котировки добавляются только внешние комиссии.

```powershell
go -C services/trading-api run ./cmd/paper-quote-compare --input ../../contracts/valid-paper-quote-comparison.json
```

Для серии наблюдений `paper-quote-study` сверяет два хеша. План задаёт
слоты по инструменту, маршруту, стороне, размеру и сессии. Файл наблюдений
записывает полученный ответ или причину отказа. Отчёт отдельно показывает
пропущенные слоты и ответы, которые удалось оценить.

```powershell
$plan = (Resolve-Path contracts/valid-paper-quote-study-plan.json).Path
$observations = (Resolve-Path contracts/valid-paper-quote-study-observations.json).Path
$planPin = (Get-FileHash $plan).Hash.ToLowerInvariant()
$observationsPin = (Get-FileHash $observations).Hash.ToLowerInvariant()
go -C services/trading-api run ./cmd/paper-quote-study --plan $plan --plan-sha256 $planPin --observations $observations --observations-sha256 $observationsPin
```

Для каждого набора расчёт требует заранее заданного покрытия и
статистического минимума. P50, P95 и P99 требуют соответственно 2, 20
и 100 наблюдений. Отчёт применяет метод ближайшего ранга к стоимости
котировки в одну сторону и задержке. Пример использует синтетические
значения. Сведения о реальных котировках, расходах и доступе потребуют
отдельных подтверждений. [Схема исследования](contracts/paper-quote-study.schema.json).

Для заявки `UNKNOWN` или остатка после частичного исполнения
`paper reconcile` принимает отдельное локальное наблюдение симулятора,
привязанное к исходной заявке и котировке. [Процедура сверки](docs/runbooks/paper.md#сверка-зависшей-виртуальной-заявки).

`paper review --account $accountId --order $openingOrderId` показывает
фактический остаток, резерв, ближайший пересмотр и срок тезиса. Время считается
от первого исполнения, включая частичное. Чтобы проверить катализатор из
готового расписания, добавьте `--schedule`, `--archive-root`,
`--event-provider` и `--event-record-id`. Команда возвращает устойчивый ID
положенного пересмотра. [Схема результата пересмотра](contracts/paper-thesis.schema.json).

`schedule-review` сам строит актуальный снимок для открытой позиции и
создаёт задание по сроку или подтверждённому архивному катализатору. Один
триггер получает один job ID. При повторе команда возвращает уже сохранённый
снимок. Укажите абсолютные пути к конфигу и директории архива.

```powershell
go -C services/trading-api run ./cmd/paper schedule-review --config $reviewConfig --archive-root $archiveRoot --poll-interval 30s
```

С `--poll-interval` конфиг перечитывается перед каждым проходом. Передайте
актуальные наблюдавшиеся цены и хеш архива. Без интервала выполняется один
проход. Воркеры читают созданные задания из обычной очереди.
[Пример конфига](contracts/valid-paper-review-schedule.json).

Для позиции, открытой по устойчивому ID, `review` возвращает `opening_identity`
с исходным `security_id`, инструментом и хешем применения. Подготовьте расписание
`0.2` на один момент среза. Команда `prepare-identity-review` читает `review` и
`snapshot` через локальный `paper`, проверяет архив и вычисляет хеш
проекции. Для нового снимка обновите вход и сохраните принятый конфиг вместе с
хешированными файлами для повтора.

```powershell
$paperCLI = Join-Path ([System.IO.Path]::GetTempPath()) ('tradingbot-paper-' + [Guid]::NewGuid() + '.exe')
go -C services/trading-api build -mod=readonly -o $paperCLI ./cmd/paper
uv --directory services/research run --offline --frozen tradingbot prepare-identity-review --paper-cli $paperCLI --archive-root $archiveRoot --account $accountId --order $openingOrderId --as-of $cutoff --policy $policyPath --marks $marksPath --data-manifest-ref $manifestRef --data-manifest-sha256 $manifestHash --identity-registry-ref $registryRef --identity-registry-sha256 $registryHash --quote-tape-ref $quoteTapeRef --quote-tape-sha256 $quoteTapeHash --max-llm-calls 1 > $reviewConfig
& $paperCLI schedule-review --config $reviewConfig --archive-root $archiveRoot --identity-registry-sha256 $registryHash
```

Передавайте время `$cutoff`, для которого цены и состояние счёта были доступны.
Go возвращает `not_due` до положенного пересмотра. Для подтверждённого
архивного катализатора передайте `event` в конфиге `0.2` по схеме команды.
Закрепите реестр через `TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256`.
Для позиции, открытой в режиме `prepared_provider`, пересмотр создаёт
задание `0.3`. Его получает `research-worker` с тем же пином. Для виртуального
применения с котировкой из архива запустите `trading-api-paper-orders-identity`.

Для автоматического пересмотра подготовьте [план окон](contracts/paper-review-cycle-plan.schema.json).
[Синтетический пример](contracts/valid-paper-identity-review-cycle-plan.json) показывает привязку к открытию и архивному событию.
Каждое окно задаёт ID открытия, срез, срок запуска, хеши архивов и лимит
вызовов. На наступившем окне `research-paper-review` получает состояние счёта,
проверяет проекцию и сохраняет точные байты запроса до передачи в Go.

```powershell
$env:TRADINGBOT_PAPER_REVIEW_PLAN_REF = 'review-plan.json'
$env:TRADINGBOT_PAPER_REVIEW_PLAN_SHA256 = (Get-FileHash (Join-Path $env:TRADINGBOT_PAPER_ARCHIVE_DIR $env:TRADINGBOT_PAPER_REVIEW_PLAN_REF)).Hash.ToLowerInvariant()
docker compose --env-file .env -f deploy/research/compose.yaml -f deploy/research/provider.compose.yaml up -d --build research-worker research-paper-review trading-api-paper-orders-identity
```

Укажите пины реестра `TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF` и
`TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256` из того же архива.
Запуск из одного плана использует том `paper-review-journal`. После рестарта
сохранённый запрос отправляется с прежним снимком. Если следующий срез
приходится на уже принятый триггер, Go возвращает ID из PostgreSQL.
Для нового плана используйте отдельный журнал. При локальном запуске
`python -m tradingbot.review_cycles` путь задаёт `--journal`.
Планировщик использует локально подготовленные цены и события. Диспетчер
`trading-api-paper-orders-identity` продолжает виртуальное исполнение по той же ленте.

Для первого входа `paper schedule-entry` принимает готовый результат
отбора и конфиг владельца со снимком счёта, временем запуска, лимитом
вызовов и SHA-256 точных байтов отбора. Go перепроверяет состояние счёта,
разрешённые бумаги и архив. Одно расписание на один момент создаёт одно
задание и сохраняет контекст применения в той же транзакции.

```powershell
go -C services/trading-api run ./cmd/paper schedule-entry --config $entryConfig --selection $selectionPath --archive-root $archiveRoot
```

[Контракт расписания входа](contracts/paper-apply.schema.json#/$defs/EntryScheduleRequest) · [Пример расписания](contracts/valid-paper-entry-schedule.json).

Для нескольких заранее заданных срезов `tradingbot.entry_cycles` принимает
хешированный план. Он собирает доступный снимок, запускает отбор и сохраняет
точные входы Go в локальном журнале до отправки задания. При повторе
используются записанные байты. Просроченный срез без записи пропускается.

[Профиль на 23 бумаги](services/research/examples/entry-cycles/expanded-screening.json)
показывает широкий отбор с синтетическими ценами базовых бумаг и устойчивыми ID.
При `top_k=3`, бюджете 33 вызова и 16 вызовах на бумагу в исследование
попадают максимум две бумаги за запуск. Для своего paper-плана `0.2`
в `occurrences[].screening` укажите профиль, закрепите реестр в
`identity_registry` и подготовьте рыночный архив, marks и ленту котировок
на нужный срез. В примере пути к архиву и реестру заданы от корня репозитория.
[Состав списка и критерии](docs/planning/plan.md#9-universe-selection)

```powershell
uv --directory services/research run --offline --frozen python -m tradingbot.entry_cycles --root $ownerRoot --plan-ref $cyclePlanRef --plan-sha256 $cyclePlanHash --journal $entryJournal --paper-cli $paperCLI
```

Передайте абсолютные пути к корню, постоянному журналу и собранному
`paper`. План содержит относительные ссылки из этого корня. Чтобы
процесс ожидал очередных окон, добавьте `--poll-interval-seconds 1`.
В примере даты исторические. [Схема плана](contracts/paper-entry-cycle-plan.schema.json) · [Пример плана](contracts/valid-paper-entry-cycle-plan.json).

Новые задания пересмотра получают запись для обработки заявок в той же
транзакции. Диспетчер выбирает завершённые задания заданного счёта,
сопоставляет policy владельца и выполняет `follow`. Подтверждение наступает
после записи результата применения. Если процесс сбился между этими шагами,
следующий проход читает ту же квитанцию. Без готовой котировки заявка
остаётся невыполненной. После смены политики диспетчер может завершить уже
сохранённое применение по его исходной привязке и закреплённой котировке.
Новые резервы проходят по действующей политике.

```powershell
go -C services/trading-api run ./cmd/paper orders --account $accountId --policy $policyPath --quote-root $quoteRoot --poll-interval 5s
```

Прежняя команда `paper dispatch` остаётся совместимым алиасом.

Чтобы передать фактические исходы в следующее исследование, экспортируйте
их из paper ledger к заданному `as_of`. Команда добавит в новый архив
ограниченное число реализованных исходов с ID исполнения и точными суммами.

```powershell
go -C services/trading-api run ./cmd/paper-memory --account $accountId --as-of $snapshotAsOf --policy $policyPath --input $marketArchivePath --input-sha256 $marketArchiveHash --output $newArchivePath
```

Журнал уроков фиксирует результат конкретного виртуального SELL по FIFO
и связывает его с событием исполнения, решением и версией счёта.
`record-lesson` получает суммы из ledger. `correct-lesson` добавляет событие
отзыва или восстановления, сохраняя ранее записанные суммы и даты. Для
повтора передавайте тот же UUID операции. `lessons` показывает ревизию,
доступную к указанному `as_of`. Ключ `--history` выводит до 100 видимых
событий выбранного урока.

```powershell
go -C services/trading-api run ./cmd/paper-memory record-lesson --account $accountId --fill-event $sellFillEventId --event $recordEventId
go -C services/trading-api run ./cmd/paper-memory correct-lesson --account $accountId --lesson $lessonId --event $correctionEventId --expected-revision 1 --action retract
go -C services/trading-api run ./cmd/paper-memory lessons --account $accountId --lesson $lessonId --as-of $snapshotAsOf --history
```

[Контракт события журнала уроков](contracts/paper-memory-lesson.schema.json).

Добавьте `--durable-lessons` к команде экспорта архива, чтобы использовать
уроки из журнала. Архив связывает отражение с активной ревизией на момент
`as_of`. Исторический прогон добавляет его в режиме `factual_reflection`
на том же срезе. После отзыва в новых срезах остаются исходные суммы FIFO.

`paper-thesis-outcome` оценивает конкретное открытие по FIFO. Предел
горизонта считается от первого записанного исполнения по максимальному
сроку из решения. Для открытого остатка нужен полный по размеру,
свежий и ещё действовавший к сроку синтетический SELL. Если
его нет, оценка остатка остаётся неизвестной. Продажи, записанные позже,
меняют фактический результат к `as_of`, сохраняя исход на горизонте.

```powershell
go -C services/trading-api run ./cmd/paper-thesis-outcome --input $outcomeInput --sha256 $outcomeHash
```

[Схема отчёта](contracts/paper-thesis-outcome.schema.json) · [Пример входа](contracts/valid-paper-thesis-outcome-input.json).

Для открытия с устойчивым ID используйте вход `0.2` с пустым `exit_observations`.
При оценке оставшейся позиции передайте `exit_tape` с `ref` и `sha256` ленты
`0.3`, `exit_identity_registry` с пином её реестра и укажите `--archive-root`.
Лента должна относиться к тому же виртуальному счёту. Реестр может обновиться,
если исходная бумага и точный инструмент допущены в момент котировки и на
горизонте. Отчёт сохраняет хеши открытия, ленты, реестра и выбранной котировки.
Для реализованных сумм он проверяет сохранённое применение
каждой отнесённой FIFO продажи. Если продажа не имеет проверяемой привязки к
той же бумаге, команда возвращает ошибку.

Для отклонённого симулятором открытия `paper-shadow-outcome` проверяет
сохранённую квитанцию и событие отмены. Два отдельных файла фиксируют цены,
время получения и комиссии гипотетического BUY и SELL. Записи без цены в
нужном окне остаются без оценки. Отчёт только читает счёт, а результат
помечается как контрфактуальный.

```powershell
go -C services/trading-api run ./cmd/paper-shadow-outcome --input $shadowInput --sha256 $shadowHash --entry $entryObservation --exit $exitObservation
```

[Контракт контрфактуальной оценки](contracts/paper-shadow-outcome.schema.json).

Запишите новый файл в корень архива worker и используйте напечатанный
`{ref,sha256}` как `data_manifest` задания. Paper-исходы идут отдельным
контекстом, в котором учтены зафиксированные комиссии. Бенчмарк и OPEX
в эти исходы не входят. [Схема исхода](contracts/paper-outcome.schema.json).

Для создания заданий по готовому расписанию запустите `go -C services/trading-api run
./cmd/research-scheduler --once --config <schedule.json> --archive-root <путь>`.
Планировщик проверяет хеш архива и вычисляет ID из расписания и времени события.
Повтор того же запуска возвращает существующее задание. Для собственного прогона
укажите актуальные `scheduled_at` и `portfolio.as_of` и вычислите SHA-256 текущих
байтов архива. Формат показан в [примере расписания](contracts/valid-research-schedule.json).
Версия 0.2 также принимает ссылку на событие из архива. Событие должно уже быть
известно и загружено к `portfolio.as_of`. ID задания для события привязан к имени
расписания, источнику и ID записи, даже если время запуска отредактировали.
[Пример событийного расписания](contracts/valid-research-event-schedule.json).

При запуске после пропуска Go сохраняет в PostgreSQL наблюдение о явно
заданном календарном окне, закрытом не более 24 часов назад. Для проверки
возьмите `job_id` из лога планировщика и прочитайте запись через Trading API.

```powershell
Invoke-RestMethod "http://127.0.0.1:18080/v1/research/schedule-occurrences/$researchJobId"
```

Статус `missed` означает отсутствие задания с этим ID на момент чтения.
`job_recorded` возвращает время сохранённого задания с тем же хешем запроса.
`job_conflict` показывает занятой ID с другим хешем. Повтор сохраняет время
первого наблюдения. Это ограниченный журнал календарной конфигурации и
закрытых окон, встреченных планировщиком. Архивные катализаторы в него не входят.
[Схема](contracts/research-calendar-occurrence.schema.json) · [Пример записи](contracts/valid-research-calendar-occurrence.json).

Для просмотра целого календаря сохраните исходный файл расписания и его
SHA-256. `research-schedule-coverage` читает PostgreSQL одним снимком и
группирует заявленные окна по UTC. По каждому окну видны время поступления
задания, число попыток, разрешения и записанные ответы. У закрытого окна
отдельно показаны зарегистрированный пропуск, отсутствие сведений и
конфликт сохранённого запроса. Пустые дни и событийные задания находятся
вне отчёта. [Схема покрытия](contracts/research-schedule-coverage.schema.json).

```powershell
go -C services/trading-api run ./cmd/research-schedule-coverage --config $schedulePath --sha256 $scheduleHash
```

Независимый Nautilus replay читает подготовленные тестовые котировки и заявки.
Денежные дивиденды учитываются по времени права и выплаты. Сплиты и обратные
сплиты меняют количество на границе события, сохраняя исходные цены сделок.
Вычисления требуют точного представления в сетке Nautilus для исходных акций
и центов USD. `benchmarks` на том же горизонте сравнивает cash, buy-and-hold
и равную начальную аллокацию. Дополнительный трендовый бенчмарк использует
прошлые доступные midpoints, деньги счёта и следующую подходящую котировку.
Порог длительности пропуска и длина истории задаются до прогона.

Равновзвешенный бенчмарк с ребалансировкой принимает один или несколько
UTC-моментов через `--rebalance-at`. `--rebalance-phase-seconds` задаёт
длительность окна продаж и следующего окна покупок, а
`--rebalance-max-mark-age-seconds` задаёт допустимый возраст цены.
Размер покупок определяется после окна продаж по фактическому свободному
кэшу симулятора. В отчёте сохраняются время расчёта, состав начального
universe, исполненные заявки, свободный кэш и комиссии.
Для дневной оценки зафиксируйте эталон `kind: "equal_weight_scheduled"`
и объект `rebalance_schedule` с `rebalance_at`, `execution_phase_seconds`
и `max_mark_age_seconds` в протоколе. `freeze-statistics` включает
расписание в хеш протокола. [Схема протокола](contracts/evaluation-protocol.schema.json).

```powershell
uv --directory services/evaluation run --frozen tradingbot-evaluation replay examples/quote-replay.json
uv --directory services/evaluation run --frozen tradingbot-evaluation benchmarks examples/quote-replay.json --start-at 2026-10-02T13:30:10Z --buy-and-hold-symbol TSLA
uv --directory services/evaluation run --frozen tradingbot-evaluation benchmarks examples/quote-replay.json --start-at 2026-10-02T13:30:10Z --buy-and-hold-symbol TSLA --trend-symbol TSLA --trend-lookback-quotes 1 --trend-max-gap-seconds 60
```

Для проверки сессий включите `execution_calendar` в синтетическую ленту
до расчёта её хеша. Для каждого тикера укажите непересекающиеся окна
`open`, `closed` или `halted`, ID записи, начало, исключённую верхнюю
границу и время доступности этой записи. Время наблюдения и поступления
котировки должно попасть в одно открытое окно, уже известное к моменту
поступления. Следующее окно требует нового наблюдения. Просроченная
заявка истекает по своему сроку. Одни и те же окна применяются к
исполнению, оценке позиций и бенчмаркам. Отчёт показывает причины
пропуска котировок и ID окон исполнений и оценок. Доступность реальной
площадки требует отдельной проверки.
[Вход календарного прогона](contracts/valid-evaluation-replay-calendar.json) · [Схема](contracts/evaluation-replay.schema.json).

Для прогона сохранённых решений экспортируйте завершённые research jobs из
PostgreSQL. `research-replay` принимает хеши экспорта и отдельной синтетической
ленты, у которой `orders` пуст. В отчёте видны исходные ID и статусы решений.
Для поддерживаемых заявок симулятор использует целые акции и первую подходящую
котировку после записи результата. Исполнения используют общий синтетический
счёт. Ключ `--require-snapshot-continuity` сверяет все исходные снимки
с состоянием этого счёта к их времени. Проверяются cash, нулевой денежный
резерв, точные инструменты и количества, а также midpoints удерживаемых
бумаг. Проверка использует только котировки и события, доступные к
соответствующему срезу. Если исполнение другой заявки или корпоративное
действие меняет счёт до планируемого исполнения, строгий прогон сообщает
об устаревшем снимке.

```powershell
# Перенаправление байтов stdout поддерживается в PowerShell 7.4+.
go -C services/trading-api run ./cmd/research-replay-export --job $jobId > $exportPath
$exportHash = (Get-FileHash $exportPath).Hash.ToLowerInvariant()
$tapeHash = (Get-FileHash $tapePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation research-replay $exportPath $tapePath --export-sha256 $exportHash --tape-sha256 $tapeHash --require-snapshot-continuity
```

Для дневного сравнения сохраните экспорт, ленту и их хеши вместе с отчётом.
Ключ `--emit-replay-input` выводит производный вход для `replay-evidence`.
Сохраните его отдельно и укажите `normalized_input_sha256` из отчёта
в замороженном протоколе. Для воспроизведения конечного остатка обычным
`replay` передайте значение `evaluated_through` из отчёта через
`--through`. [Схема экспорта](contracts/research-replay-export.schema.json).

Для сохранённых решений `0.2` используйте ленту с реестром и отдельным
ключом Nautilus на каждую бумагу. Передайте дополнительно `--identity-registry`
с путём к файлу и `--identity-registry-sha256` с пином владельца. Сверка
остатков, позиций и отметок включается автоматически. Все задания в таком
прогоне должны ссылаться на те же байты реестра. Ключ `--emit-replay-input`
сохраняет привязки вместе с нативными заявками. [Схема ленты](contracts/evaluation-identity-replay.schema.json).

Для дневного сравнения сохранённых решений используйте `replay_source` в
протоколе `0.2`. Поле `replay_sha256` берётся из `normalized_input_sha256`
отчёта `research-replay`. В `replay_source.identity` укажите
`research_export_sha256`, `tape_sha256`, `identity_registry_sha256` и
`mark_max_age_seconds`. Для эталона из одной бумаги укажите `security_id`.
Стратегия и бенчмарк используют одинаковые даты UTC, начиная с контрольной
даты с начальным капиталом до первой заявки.

```powershell
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation replay-evidence $protocolPath $tapePath --protocol-sha256 $protocolHash --research-export $exportPath --identity-registry $registryPath > $evidencePath
```

Команда заново проверяет все исходные хеши, перестраивает заявки и считает
дневной NAV с учётом спреда и комиссий симулятора. Для статистики передайте
хеш сохранённого отчёта. Издержки на данные, инфраструктуру и модели
остаются неизвестными в синтетическом прогоне.

`walk-forward` формирует снимок из состояния Nautilus к каждому сроку
в плане и запрашивает новое решение у закреплённого офлайн-графа TradingAgents
в отдельном Python-процессе. Архив передаёт только записи, полученные к
срезу. Время окончания анализа задано синтетическим планом. До первого
запуска проверяется общий лимит вызовов всех шагов, а в отчёте сохраняются
снимки, хеши запросов и результатов, расход и исход каждого решения.

```powershell
$walkPlan = (Resolve-Path contracts/valid-walk-forward-plan.json).Path
$walkTape = (Resolve-Path services/evaluation/examples/walk-forward-tape.json).Path
$walkArchive = (Resolve-Path services/research/examples/selection).Path
$walkPython = uv --directory services/research run --offline --frozen python -c "import sys; print(sys.executable)"
$walkPlanHash = (Get-FileHash $walkPlan).Hash.ToLowerInvariant()
$walkTapeHash = (Get-FileHash $walkTape).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation walk-forward $walkPlan $walkTape --research-python $walkPython --archive-root $walkArchive --plan-sha256 $walkPlanHash --tape-sha256 $walkTapeHash
```

Ключ `--include-replay-input` добавляет производный вход для
`replay-evidence`. Офлайн-модель в этом примере проверяет конвейер на
синтетических данных и возвращает HOLD. [Схема плана](contracts/walk-forward-plan.schema.json).

Для прогона с устойчивыми ID возьмите [план 0.2](services/evaluation/examples/identity-walk-plan.json)
и [ленту 0.2](services/evaluation/examples/identity-walk-tape.json). Укажите их пути
в предыдущей команде, пересчитайте хеши и добавьте
`--identity-registry $walkRegistry --identity-registry-sha256 $walkRegistryHash`.
Файл `$walkRegistry` лежит в `$walkArchive` по пути `identity-registry.json`.
Nautilus ведёт позиции по отдельным ключам бумаг. В каждый снимок research
попадают их точные инструменты и доступные цены. Прогон прерывается, если
оставшуюся позицию невозможно однозначно оценить на финальном горизонте.

Чтобы воспроизвести дневной отчёт, используйте `walk-forward-evidence`.
Протокол фиксирует план, ленту, даты и бенчмарки до запуска. Команда
выполняет анализ по каждому срезу, пересчитывает NAV и сохраняет хеш шагов
и производного replay. Список дат должен покрывать все сутки UTC,
а позиции стратегии и бенчмарка требуют отметок в пределах указанного
возраста. `statistics` сверяет происхождение отчёта с протоколом. Для
проверки сохранённого файла передайте независимо записанный хеш через
`--evidence-sha256`. [Пример протокола](services/evaluation/examples/walk-forward-protocol.json).

```powershell
$walkProtocol = (Resolve-Path services/evaluation/examples/walk-forward-protocol.json).Path
$walkProtocolHash = (uv --directory services/evaluation run --offline --frozen tradingbot-evaluation freeze-statistics $walkProtocol | ConvertFrom-Json).protocol_sha256
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation walk-forward-evidence $walkProtocol $walkPlan $walkTape --research-python $walkPython --archive-root $walkArchive --protocol-sha256 $walkProtocolHash > $walkEvidencePath
$walkEvidenceHash = (Get-FileHash $walkEvidencePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation statistics $walkProtocol $walkEvidencePath --protocol-sha256 $walkProtocolHash --evidence-sha256 $walkEvidenceHash
```

С [протоколом для устойчивых ID](services/evaluation/examples/identity-walk-protocol.json)
передайте план и ленту `0.2`, добавив к `walk-forward-evidence`
`--identity-registry $walkRegistry`. Хеш `walk_forward_source.identity_registry_sha256`
должен совпасть с планом и лентой до первого анализа. Для эталона из одной
бумаги протокол задаёт `security_id`. `statistics` сверяет хеш реестра в отчёте.

Для сравнения конфигураций `ablation-evidence` выполняет все варианты
из одного протокола на общих датах, исходном капитале, архиве и ленте.
У каждого варианта свой виртуальный портфель. Общий лимит проверяется
до запуска, а отчёт содержит расход вызовов, хеши шагов и конфигураций.
В примере сравниваются полный граф, граф без памяти, один аналитик
и граф с производной меткой фактического FIFO-исхода.
[Протокол](services/evaluation/examples/ablation-protocol.json) · [План](contracts/valid-ablation-walk-plan.json).

```powershell
$ablationProtocol = (Resolve-Path services/evaluation/examples/ablation-protocol.json).Path
$ablationPlan = (Resolve-Path contracts/valid-ablation-walk-plan.json).Path
$ablationArchive = (Resolve-Path services/research/examples/paper-reflection).Path
$ablationPin = (uv --directory services/evaluation run --offline --frozen tradingbot-evaluation freeze-statistics $ablationProtocol | ConvertFrom-Json).protocol_sha256
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation ablation-evidence $ablationProtocol $ablationPlan $walkTape --research-python $walkPython --archive-root $ablationArchive --protocol-sha256 $ablationPin > $ablationEvidencePath
$ablationEvidenceHash = (Get-FileHash $ablationEvidencePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation statistics $ablationProtocol $ablationEvidencePath --protocol-sha256 $ablationPin --evidence-sha256 $ablationEvidenceHash
```

Для плана и ленты `0.2` добавьте `ablation_source.identity_registry_sha256`
в протокол `0.2` и передайте `--identity-registry $walkRegistry`. Все варианты
используют те же байты реестра, а `statistics` сверяет его хеш в каждом варианте.

Для forward-эксперимента перечислите в плане файлы запуска стратегии и
каждого альтернативного варианта. Первая команда вычисляет
`configuration_sha256` для протокола оценки. После заполнения этого поля
сохраните результат `freeze-forward` и его SHA-256 отдельно от рабочих
файлов. `verify-forward` повторно проверяет содержимое файлов, состав
сравнений и протокол по сохранённому хешу. Время регистрации подтверждается
внешней записью.

```powershell
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation forward-config-sha256 $forwardPlan --root $workspace
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation freeze-forward $forwardPlan $protocolPath --root $workspace > $freezePath
$freezeHash = (Get-FileHash $freezePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation verify-forward $freezePath $protocolPath --root $workspace --freeze-sha256 $freezeHash
```

[Пример локального плана](contracts/valid-forward-plan.json) · [Схема фиксации](contracts/forward-freeze.schema.json).

В forward paper до начала запишите в `paper_forward_source` ID счёта,
стартовый капитал, источник и допустимый возраст цен, контрольные даты UTC,
порог просадки и настройки дополнительного эталона, если он есть. Календарь
охватывает все сутки. Хеши конкретных выгрузок сохраняются отдельно при
подготовке отчёта за контрольный период. Следующий пример использует
синтетический ряд и тот же `valid-forward-plan.json`.

```powershell
$workspace = (Get-Location).Path
$forwardPlan = (Resolve-Path contracts/valid-forward-plan.json).Path
$trialDir = Join-Path ([IO.Path]::GetTempPath()) ('tradingbot-forward-' + [guid]::NewGuid())
[void][IO.Directory]::CreateDirectory($trialDir)
$protocolPath = Join-Path $trialDir 'protocol.json'
$freezePath = Join-Path $trialDir 'freeze.json'
$config = uv --directory services/evaluation run --offline --frozen tradingbot-evaluation forward-config-sha256 $forwardPlan --root $workspace | ConvertFrom-Json
$protocol = Get-Content -Raw services/evaluation/examples/forward-paper-protocol.json | ConvertFrom-Json
$protocol.configuration_sha256 = $config.configuration_sha256
[IO.File]::WriteAllText($protocolPath, ($protocol | ConvertTo-Json -Depth 20))
$freezeJson = uv --directory services/evaluation run --offline --frozen tradingbot-evaluation freeze-forward $forwardPlan $protocolPath --root $workspace
[IO.File]::WriteAllText($freezePath, $freezeJson)
$freezeHash = (Get-FileHash $freezePath).Hash.ToLowerInvariant()

$navPath = (Resolve-Path services/evaluation/examples/paper-cash-nav.json).Path
$navHash = (Get-FileHash $navPath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation forward-paper-report $freezePath $protocolPath --root $workspace --freeze-sha256 $freezeHash --through 2026-10-05 --nav $navPath --nav-sha256 $navHash
```

Для нового отчёта передайте выгрузку `paper-nav` со всеми датами от
пополнения до указанного дня включительно. При регистрации `operating_net`
передайте `--operating-costs` и `--operating-costs-sha256` вместе. Пока
расходы отсутствуют или неполны, для сравнения доступен только `execution_net`.
Для индекса полной доходности передайте `--benchmark` и
`--benchmark-sha256`. Для локального архива используйте `retrospective`
в протоколе, `local_archive` в файле ряда и одинаковый
`archive_source_id` в регистрации индекса и в файле. Укажите
`theoretical_reference` или `unknown` для доступа к индексу. Оценка
сверяет SHA-256, идентичность источника и ряда, покрытие всех
зарегистрированных суток и время доступности значений. Доступность
индекса владельцу, права использования данных и рыночный результат
требуют отдельных подтверждений.
Промежуточный отчёт описывает накопленную выборку. Статус порога доходности
появляется на финальной дате. Просадка сверяется с
порогом от первого дня. Хеши подтверждают содержимое файлов. Для подтверждения
времени регистрации и происхождения наблюдений нужны независимые записи.

Для связанного ряда отчётов до регистрации задайте
`paper_forward_source.checkpoint_history = "require_prior_receipt"`.
Первый контрольный отчёт содержит `checkpoint_receipt`. Сохраните этот
объект в отдельном JSON и отдельно сохраните его SHA-256. Для следующего
отчёта добавьте `--previous-receipt <файл> --previous-receipt-sha256 <хеш>`.
Команда сверит непосредственно предыдущую зарегистрированную дату.
Уже опубликованные строки NAV, значения индекса и записи расходов
должны совпасть. Новые сутки добавляются после старых, а статус покрытия
расходов относится ко всему новому периоду. Если предыдущий отчёт
не содержал файла расходов, у него ещё нет зафиксированного ряда
расходов. [Схема квитанции](contracts/forward-checkpoint-receipt.schema.json).

`execution_cost_diagnostics` показывает дневной NAV до явно проведённых
комиссий исполнений. Расчёт использует проведённые объёмы и цены исполнения,
а также дневные отметки. Полный gross NAV помечен как недоступный. Для его
расчёта нужны независимые ориентиры цены на момент исполнения и согласованная
база дневной оценки.

Поле `paper_forward_source.power_review` фиксирует эффект над минимальным
дневным превышением эталона, предполагаемое стандартное отклонение и
корреляцию соседних дневных доходностей, целевую вероятность обнаружения,
число испытаний и seed симуляции. Команда проверяет проект исследования
до получения NAV.

```powershell
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation forward-paper-power $protocolPath
```

Метод `gaussian_ar1_paired_moving_block_percentile_v1` симулирует правило
нижней границы блочного интервала и показывает долю пересечений при нулевом
эффекте и при заданном эффекте. Интервалы Вильсона отражают погрешность
симуляции. Каждый контрольный отчёт повторяет расчёт для зарегистрированного
финального календаря. В пятидневном примере недостаточно блоков.
[Методология блочного bootstrap](https://doi.org/10.1214/aos/1176347265) · [Дизайн симуляций](https://doi.org/10.1002/sim.8086).

В новой регистрации можно выбрать `gaussian_ar1_paired_mean_v1`. Этот метод
использует нормальный интервал для среднего дневного превышения, точную
конечновыборочную дисперсию стационарной модели AR(1) и поправку Бонферрони.
Волатильность и корреляция взяты из протокола. `forward-paper-power` сверяет
аналитические вероятности с независимыми симуляциями нулевого и заданного
эффектов. `model_conditional_inference` появляется с данными только на финальном
чекпойнте и в зарегистрированной базе NAV. Блочный интервал остаётся в
`comparisons`. Рыночная применимость допущений и прохождение G5 неизвестны.
[Ковариация AR(1)](https://www.stat.cmu.edu/~cshalizi/dst/18/lectures/15/lecture-15.html) · [Поправка Бонферрони](https://doi.org/10.1080/01621459.1961.10482090).

Настройки `paper_forward_source.regime_review` задаются до регистрации
эксперимента, в котором основным эталоном служит индекс полной доходности.

```json
{
  "lookback_utc_days": 10,
  "minimum_distinct_observations": 6,
  "rising_threshold_bps": 100,
  "declining_threshold_bps": 100,
  "minimum_pairs_per_regime": 5
}
```

Для каждой пары дневных доходностей режим рассчитывается по индексным
уровням, доступным к началу этой пары. Повтор отметки в выходные
сохраняет дневную пару и учитывается как одно индексное наблюдение.
Отчёт сохраняет все пары, включая неклассифицированные. По каждой
группе видны число пар и среднее
превышение в доступной базе NAV. Порог покрытия и средние по группам
используются как описательные показатели. Достаточность рыночной
выборки проверяется отдельно.

Для проверки протокола сравнения `freeze-statistics` выводит SHA-256
заранее зарегистрированных периодов, бенчмарков и параметров блочного bootstrap.
Команда `statistics` сверяет этот хеш, даты NAV и доступность входов. Пример
формирует отчёт на синтетическом наборе.

```powershell
uv --directory services/evaluation run --frozen tradingbot-evaluation freeze-statistics examples/statistics-protocol.json
uv --directory services/evaluation run --frozen tradingbot-evaluation statistics examples/statistics-protocol.json examples/statistics-evidence.json --protocol-sha256 b05ddb0e27ed22643300a46ede0df85e33a4d795d3eb9cf95730e8fa1b5f1b39
```

`replay-evidence` строит вход для `statistics` непосредственно из нативного
Nautilus replay. Используйте пару `examples/replay-evidence-protocol.json` и
`examples/replay-evidence-quotes.json` в том же окружении. Передайте хеш из
`freeze-statistics` через `--protocol-sha256` и сохраните JSON-вывод. Дневные
NAV учитывают симулированный спред и комиссии. Внешние расходы неизвестны.

Дневной NAV виртуального счёта экспортирует `paper-nav`. Хеш входного
файла фиксирует точные наблюдавшиеся цены и допустимый возраст. Если
какая-либо позиция не оценена, вывод сохраняет дату и причину, а команда
возвращает код 1. Для сопоставимого ряда `paper-evidence` сверяет хеш отчёта,
полный календарь UTC, cash и оценку позиций и добавляет эталон
`uninvested-cash` с тем же стартовым капиталом.

```powershell
go -C services/trading-api run ./cmd/paper-nav --input $paperNavInput --sha256 $inputHash
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation paper-evidence examples/paper-cash-protocol.json examples/paper-cash-nav.json --protocol-sha256 811c97f1b0d0c36d9473ab8612af964d6e2e8fc1d759728e5d46c89db35e417f
```

Перед использованием сохранённого отчёта его можно воспроизвести по тому
же входному файлу цен и PostgreSQL. Команда читает журнал в одном снимке
и выдаёт пересчитанный NAV только при совпадении. Совпавший отчёт
с пропущенной ценой сохраняет код 1.

```powershell
go -C services/trading-api run ./cmd/paper-nav --input $paperNavInput --sha256 $inputHash --verify-report $navPath --report-sha256 $navHash
```

Для синтетического сравнения с индексом полной доходности передайте
`--benchmark-input`. Протокол фиксирует хеш ряда, а его файл сообщает
время получения каждого значения и модельный расход на вход.
Пропущенная дата, будущая или устаревшая оценка останавливают расчёт.
[Пример протокола](services/evaluation/examples/paper-total-return-protocol.json) · [Схема бенчмарка](contracts/paper-benchmark.schema.json).

Для `operating_net` используйте протокол 0.2 с хешем cost ledger и
передайте `--operating-costs` в `statistics`. Команда учитывает отнесённые
расходы после построения execution-net NAV. Прежние спред и комиссия
Nautilus уже входят в этот ряд. Если часть расходов неизвестна,
доступен только execution-net. Обе панели содержат просадку и риск
за наблюдаемый интервал.
[Пример протокола](services/evaluation/examples/operating-costs-protocol.json) · [Схема затрат](contracts/evaluation-operating-costs.schema.json).

Для локального журнала вызовов добавьте `--usage-output <путь к новому файлу>`
к `historical-step` или `analyze`. В журнал входят ID, роль, начало и результат
каждого вызова, принятого в рамках лимита. Счётчики без данных остаются
`null`. Остановка анализа через обработанную ошибку оставляет `partial`.
При неоднозначном endpoint или тарифе поля модели и провайдера пусты.
Команда ожидает новый файл в существующем каталоге.

```powershell
$archive = (Resolve-Path services/research/examples/selection).Path
$usagePath = Join-Path ([IO.Path]::GetTempPath()) ('tradingbot-usage-' + [guid]::NewGuid() + '.json')
Get-Content -Raw contracts/valid-research-historical-step.json | uv --directory services/research run --offline --frozen tradingbot historical-step --archive-root $archive --usage-output $usagePath
```

Скриптовая модель сохраняет число вызовов. Для примера расчёта ниже
используется синтетический журнал с заданными счётчиками.

```powershell
$ratesPath = (Resolve-Path services/evaluation/examples/research-rate-schedule.json).Path
$usagePath = (Resolve-Path contracts/valid-research-llm-usage.json).Path
$ratesPin = (Get-FileHash $ratesPath).Hash.ToLowerInvariant()
$usagePin = (Get-FileHash $usagePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation research-costs --rates $ratesPath $ratesPin --usage $usagePath $usagePin
```

`research-costs` выбирает ставку по провайдеру, модели и дате UTC.
Токены чтения и записи кеша входят во входной счётчик. Reasoning входит
в выходной. Отчёт применяет отдельные ставки к этим долям и сохраняет
известную часть расходов при неполном журнале. P95 описывает только
переданные архивы, для которых удалось оценить все вызовы. Фактическая
сумма к оплате остаётся неизвестной.

Для расчёта сценарного `operating_net` передайте
`--synthetic-opex-template <файл затрат> <хеш> --series <имя ряда NAV>`.
Исходный файл содержит остальные статьи затрат. Команда добавляет
дневные модельные затраты на LLM, округлённые вверх до восьми знаков.
Перенесите поле `synthetic_operating_costs` в отдельный JSON и используйте
его как журнал затрат. Повторное добавление LLM к тому же ряду приводит
к ошибке. [Схема журнала](contracts/research-llm-usage.schema.json) · [Схема ставок](contracts/research-model-rates.schema.json).

Для заданий worker используется журнал разрешений PostgreSQL. Каждый
допущенный вызов занимает слот. В конце вызова worker сохраняет наблюдение
с тем же ID. После аварии разрешение без ответа остаётся занятым и
отображается как неизвестный расход в отчёте. Чтение включает прежние
попытки, даже если итоговый результат пришёл от нового процесса.
При локальной замене сначала обновите Trading API. Worker проверяет поддержку
записи вызовов до получения задания.

```powershell
# TRADINGBOT_DATABASE_URL указывает на локальную PostgreSQL
go -C services/trading-api run ./cmd/research-usage-export --job $researchJobId > $permitArchivePath
$permitPin = (Get-FileHash $permitArchivePath).Hash.ToLowerInvariant()
uv --directory services/evaluation run --offline --frozen tradingbot-evaluation research-costs --rates $ratesPath $ratesPin --permit-archive $permitArchivePath $permitPin
```

Для расходов из PostgreSQL используется дата выдачи разрешения по часам
базы. Отчёт сохраняет и фактическое время, сообщённое callback, если оно
доступно. Незавершённые задания, пропущенные ответы и попытки, начавшиеся
до появления журнала разрешений, исключают оценку полной суммы и P95 для
такого задания. Полнота относится к переданному набору архивов. Для
расходов за период в набор включают все задания стратегии за этот период.
[Схема выгрузки](contracts/research-permit-archive.schema.json) · [Пример выгрузки](contracts/valid-research-permit-archive.json).

Для проверки копии PostgreSQL и возобновления работы есть отдельное
локальное упражнение. [Порядок восстановления paper-контура](docs/runbooks/paper.md).

## Уведомления о сделках

Accounts записывает подтверждённое виртуальное исполнение и событие outbox
одной транзакцией. Сервис [Trade Events](services/trade-events/) читает события
через внутренний HTTP API Accounts и публикует их в Kafka. Сервис
[Notifications](services/notifications/) отправляет сообщение в Telegram.
[Схема события](services/notifications/internal/fill_event/paper-fill-event.schema.json).

Для подтверждённых **виртуальных** исполнений в новом стеке включите профиль
`paper-notifications-direct` в [research Compose](deploy/research/compose.yaml).
Relay читает outbox Accounts по HTTP и подтверждает его запись после Kafka ACK
в `tradingbot.trade.filled.paper.v1`. Сервис `notifications-paper`
использует отдельную группу и
секреты `TRADINGBOT_PAPER_TELEGRAM_BOT_TOKEN` и
`TRADINGBOT_PAPER_TELEGRAM_CHAT_ID`. Уведомления помечены как симуляция.
`HOLD`, неисполненная заявка и резерв без подтверждённого fill сообщение
о сделке не создают.

```powershell
docker compose --env-file .env -f deploy/research/compose.yaml --profile paper-notifications-direct up -d --build
```

Профиль `paper-notifications` использует pgqueue в PostgreSQL Trade Events
для хранения задач публикации. Перед переключением на прямую доставку
дождитесь публикации накопившихся задач pgqueue.

Для интеграционных тестов задайте URL временной PostgreSQL в
`TRADINGBOT_TEST_DATABASE_URL` и адрес Kafka в `TRADINGBOT_TEST_KAFKA_BROKERS`.

```powershell
go -C services/trade-events test -mod=readonly -count=1 -v ./tests
```

Если Docker Hub недоступен, `TRADINGBOT_GO_BUILD_IMAGE` позволяет задать зеркало
того же образа Go. Локальная сборка проверена с
`mirror.gcr.io/library/golang:1.26.5-bookworm@sha256:53eeac89074db483fdf0ab3be1df32bf6e47562263d2d0d6baa7f26acb4957dd`.

## Команды Telegram-бота

В личном чате владельца `/help` и `/start` показывают команды, доступные в текущей конфигурации бота. Для справки достаточно настроить `TRADINGBOT_TELEGRAM_OWNER_USER_ID` вместе с токеном и ID чата.

| Команда | Действие |
|---|---|
| `/portfolio` | Показать сводку PAPER-портфеля с кнопками позиций и доходности |
| `/portfolio positions` | Показать открытые позиции |
| `/portfolio performance [7d\|30d\|all]` | Показать доходность за выбранный период. По умолчанию `30d` |
| `/research` | Запустить анализ TradingAgents, если настроен ручной запуск. При подключённом архиве без ручного запуска команда открывает сохранённый отчёт |
| `/research report` | Открыть сохранённый отчёт TradingAgents |
| `/papers` | Открыть список наблюдения |
| `/health` | Проверить состояние сервисов |
| `/trade` | Открыть страницу проверки сделки в Phantom |

Прежние команды `/positions`, `/performance [7d|30d|all]` и `/healthcheck` также принимаются.

## Список наблюдения TradingAgents в Telegram

В личном чате владельца нажмите **Список бумаг** после `/help` или используйте команды.

| Команда | Действие |
|---|---|
| `/papers` | Показать текущий список наблюдения |
| `/papers available` или `/papers available AA` | Показать до 30 доступных для добавления бумаг, при необходимости отфильтровать по началу тикера |
| `/papers add AAPL` | Добавить бумагу по тикеру |
| `/papers remove AAPL` | Убрать бумагу из списка наблюдения |

Прежние команды `/paper_add AAPL` и `/paper_remove AAPL` также принимаются.

Добавление требует однозначной активной записи в закреплённом реестре,
свидетельства листинга, свежей цены, отчётности и новостей в текущем архиве.
Возраст цены определяется `max_market_age_hours` в описании архива. Для новых
тикеров сначала опубликуйте эти данные через штатный сборщик. Список и журнал
команд хранятся в PostgreSQL Trading API. Переменная
`TRADINGBOT_TELEGRAM_RESEARCH_WATCHLIST` задаёт начальные пары
`SYMBOL=security-id` только при первой инициализации списка для PAPER-счёта.

Изменения вступают в силу после подтверждения команды. Новый ручной или
плановый анализ берёт актуальный список и открытые позиции PAPER. Если анализ
предыдущего списка уже идёт, он завершится с исходным снимком. После этого
можно снова отправить `/research`. Удаление бумаги с открытой позицией
сохраняет её в анализе портфеля до закрытия позиции. Исторические отчёты
показывают исходный состав исследования. Торговые операции и live-политики
управляются отдельно.

В обоих Compose-проектах задайте `TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_SECRET_FILE`
с абсолютным путём к одному файлу с 64-символьным нижнерегистровым hex-токеном.
На Linux предоставьте чтение файла UID 65532, под которым работают контейнеры.
Укажите
`TRADINGBOT_TELEGRAM_BOT_TOKEN`, `TRADINGBOT_TELEGRAM_CHAT_ID` и
`TRADINGBOT_TELEGRAM_OWNER_USER_ID` для бота. Для Trading API задайте
`TRADINGBOT_TELEGRAM_RESEARCH_ACCOUNT_ID`, корень архива
`TRADINGBOT_RESEARCH_ARCHIVE_DIR`, ссылку
`TRADINGBOT_TELEGRAM_RESEARCH_INPUT_REF`, путь и SHA-256 закреплённого реестра
`TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF` и `TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256`.
Пути к описанию входов и реестру относительны к корню архива.

Для раннего входа в часовом PAPER-анализе задайте
`"strategy_profile": "swing_3d_early_entry_v1"` в описании входов
`TRADINGBOT_TELEGRAM_RESEARCH_INPUT_REF`. Этот профиль разрешает `BUY`
до закрытия сессии или подтверждения внутридневным объёмом, если доступные
данные дают обоснование для входа и условие отмены. Лимит горизонта для `BUY`
и `ADD` составляет 72 часа. Сумму paper-заявки проверяет политика счёта.
Обновите Trading API и research worker перед включением профиля.
`swing_3d_v1` выбирает обычные правила входа.

Чтобы размер PAPER-покупки ограничивался доступным кэшем, опустите
`max_order_usd` и `add_only_cash_reserve_bps`, задайте `min_free_cash_usd`
как `"0"` и выставьте потолки позиции, группы и общей экспозиции в `10000`
базисных пунктов. Потолок в 100% оставляет проверку финансирования по кэшу.
Сумма заявки и комиссия должны поместиться в остаток после действующих резервов.
[Схема политики PAPER](contracts/paper-risk-policy.schema.json).

В production (`TRADINGBOT_ENV=prod`) Trading API ставит анализ в очередь при
старте и затем в начале каждого часа. Запуски в пределах одного часа используют
один UUID. Для отдельного PAPER-контура подключите
[`research-schedule.compose.yaml`](deploy/research/research-schedule.compose.yaml).
Он включает тот же Go-планировщик через
`TRADINGBOT_PAPER_RESEARCH_SCHEDULE_ENABLED=true`. Значение `false` выключает
расписание и сохраняет ручной запуск через `/research`. Для установки нужны
отдельные токены планировщика и worker из
[`provider.compose.yaml`](deploy/research/provider.compose.yaml).

Сначала поднимите стек Notifications, чтобы создать Kafka-тему
`tradingbot.research.portfolio.requested.v1`. Если стек запущен с другим именем
Compose-проекта, укажите его сеть Kafka в `TRADINGBOT_RESEARCH_KAFKA_NETWORK`
для стека Trading API. По умолчанию используется `tradingbot-notifications_events`.

```powershell
docker compose --env-file .env -f deploy/notifications/compose.yaml -f deploy/notifications/research-report.compose.yaml -f deploy/notifications/research-refresh.compose.yaml up -d --build --wait --force-recreate research-report-gateway notifications
docker compose --env-file .env -f deploy/research/compose.yaml -f deploy/research/research-refresh.compose.yaml up -d --build --wait trading-api
```

Для выполнения `/research` также нужен запущенный research worker с настройкой
провайдера. [HTTP-контракт списка бумаг](services/trading-api/internal/contract/portfolio-watchlist-http.schema.json).

Запрос запуска требует UUID в поле `request_id`. При повторе запроса используйте
тот же UUID. Бот привязывает UUID к конкретной команде или нажатию. Trading API
подтверждает постановку после записи задания и события pgqueue в одной
транзакции. Kafka consumer подтверждает получение в PostgreSQL, после чего
worker может взять задание по lease. Повтор доставки возвращает ту же задачу.
[Контракт запуска и сообщения Kafka](contracts/portfolio-research-dispatch.schema.json).

В начале готового отчёта Telegram показывает решения и по одному короткому
обоснованию на русском по каждой бумаге. Кнопка «Полный отчёт» открывает
снимок портфеля, подробные тезисы, данные рынка, отчётность и новости.

Telegram автоматически сообщает о ручном и плановом анализе портфеля и списка
наблюдения. Первое сообщение приходит, когда worker берёт задание. Второе
приходит после сохранения результата и содержит краткий анализ с кнопкой
«Полный отчёт». При ошибке или истечении срока бот сообщает об исходе.
Подтверждение постановки в очередь остаётся ответом на ручную команду.

Trading API сохраняет события в PostgreSQL вместе с переходами состояния задания.
Notifications читает их через research-report-gateway с тем же токеном, который
использует `/research`. После ответа Telegram сервис подтверждает доставку.
Подтверждённое сообщение может повториться при перезапуске до записи подтверждения
или при потере ответа Telegram. Обновляйте Trading API, research-report-gateway и
Notifications вместе. Для новых уведомлений достаточно существующих настроек
ручного запуска. [HTTP-контракт уведомлений](contracts/portfolio-research-notification.schema.json).

Для обновления архива PAPER используйте режим сборщика с Trading API. Он
берёт те же привязки тикеров к `security_id`, что и TradingAgents, включая
открытые позиции, а также путь к описанию входов и хеш реестра. Если во время
сбора изменится состав списка или версия счёта, сборщик прервёт публикацию.

```powershell
uv --directory services/research run --offline --frozen python -m tradingbot.publish_research_market --archive-root $archiveRoot --watchlist-api http://127.0.0.1:18082 --watchlist-token-file $secretFile
```

`$archiveRoot` и `$secretFile` задаются абсолютными путями к архиву и тому же
файлу секрета, который использует Compose. Для постоянной работы подключите
[`market-publisher.compose.yaml`](deploy/research/market-publisher.compose.yaml)
к существующему проекту research поверх `research-refresh.compose.yaml`.
Контейнер обновляет оба архива при старте и в 55-ю минуту каждого часа UTC.
PAPER-список берётся из Trading API через внутреннюю сеть Compose. Изменения
через Telegram подхватываются при следующем сборе.

Помимо архивного каталога `TRADINGBOT_RESEARCH_ARCHIVE_DIR` и секрета
`TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_SECRET_FILE` укажите следующие параметры.

| Переменная | Значение |
|---|---|
| `TRADINGBOT_MARKET_PORTFOLIO_DESCRIPTOR` | Описание production-входов относительно архива |
| `TRADINGBOT_MARKET_PORTFOLIO_REGISTRY_REF` | Реестр относительно каталога production-описания |
| `TRADINGBOT_MARKET_PORTFOLIO_REGISTRY_SHA256` | Закреплённый SHA-256 production-реестра |
| `TRADINGBOT_MARKET_PORTFOLIO_WATCHLIST` | Production-список, пары `SYMBOL=security-id` через запятую |
| `TRADINGBOT_MARKET_SEC_CONTACT_FILE` | Абсолютный путь к файлу SEC User-Agent |

Добавьте `market-publisher` и `research-worker` к сервисам существующей команды
Compose `up -d --build --wait`. Используйте `research-schedule.compose.yaml` для
часовых PAPER-заданий, `provider.compose.yaml` и настроенный провайдер для worker.
Для сборщика выдайте UID 65532 право записи в общий архив и право чтения двух
файлов секретов. Автозапуск Go API, сборщика и worker выполняет Docker.

Чтобы по тому же списку регулярно обновлять отчётность и корпоративные
события SEC EDGAR, добавьте `--sec-capture` с путём к собранному
`research-sec-capture` и `--sec-contact-file` с идентификатором сборщика
и контактным адресом для User-Agent. При каждом запуске проверяется,
каких эмитентов пора обновить. Повторный сбор для того же тикера и CIK
выполняется через сутки, а добавленные бумаги собираются на ближайшем
прогоне. Сборщик сохраняет время публикации и получения раскрытий.

## Диагностика и ошибки в Telegram

`/health` и `/healthcheck` доступны владельцу в личном чате существующего бота.
Ответ содержит `OK` или `НЕ OK` по каждой проверке и код причины при отказе.
Проверки выполняют чтение. Они не вызывают модель, не подписывают транзакции и
не отправляют заявки.

Подключите [Compose для операционных уведомлений](deploy/notifications/operations.compose.yaml)
к основному Compose Notifications. Укажите `TRADINGBOT_TELEGRAM_OWNER_USER_ID`,
обычные Telegram credentials, `TRADINGBOT_OPERATIONS_DB_PASSWORD_FILE` и
`TRADINGBOT_ALERT_TOKEN_FILE`. Пути указывают на файлы с отдельным паролем
PostgreSQL и токеном outbox от 32 символов, доступные сервисным пользователям.

```powershell
docker compose -f deploy/notifications/compose.yaml -f deploy/notifications/operations.compose.yaml up -d --build
```

Этот Compose создаёт внутреннюю сеть `tradingbot-operations`. Подключите к
существующему набору файлов Compose [production Jupiter](deploy/operations.prod.compose.yaml),
[paper и research](deploy/research/operations.compose.yaml) или
[short execution](deploy/operations.short.compose.yaml) в зависимости от
развёрнутых сервисов. Для базового локального Compose используйте
[локальный overlay](deploy/operations.dev.compose.yaml).
Добавляйте эти файлы и при последующих обновлениях Compose.
Бинарник `jupiter-signer` на отдельном хосте нужно обновить для поддержки
readiness-запроса через существующий принудительный SSH command.
Если подписант работает отдельно от торгового планировщика, добавьте
[Compose диагностики подписанта](deploy/notifications/operations.signer.compose.yaml)
к проекту Notifications. Он использует существующие настройки с закреплённым
SSH host key и файл SSH-идентичности из `TRADINGBOT_OPERATIONS_SIGNER_SETTINGS_FILE`
и `TRADINGBOT_OPERATIONS_SIGNER_IDENTITY_FILE`. Добавьте
`http://operations-signer-probe:8087/readyz` с mode `checks` в список бота.
Сервис запускается в режиме диагностики подписанта с HTTP-доступом через
сети Docker без публикации порта на хосте.

`TRADINGBOT_TELEGRAM_HEALTH_TARGETS` задаёт JSON-массив адресов из сети
Notifications. Обязательное поле `name` отображается в отчёте. Поле `mode`
равно `checks` для детализации компонентов, `storage` для API с
`storage_enabled` или отсутствует для простой проверки HTTP 2xx. Для
авторизованной проверки можно указать `token_env` с именем переменной,
доступной внутри процесса Notifications. URL и HTTP body провайдеров в отчёт
не попадают. Kafka, её необходимые темы и доступность Telegram проверяются
самим ботом.

В production Jupiter список `TRADINGBOT_TELEGRAM_HEALTH_TARGETS` может выглядеть так.

```json
[
  {"name":"Trade Events","url":"http://trade-operations-outbox:8086/readyz","mode":"checks"},
  {"name":"Trading API / PostgreSQL","url":"http://prod-trading-api:8080/readyz","mode":"storage"},
  {"name":"Research worker","url":"http://prod-research-worker:8089/readyz","mode":"checks"},
  {"name":"Jupiter reservation bridge","url":"http://prod-jupiter-reservation-bridge:18087/readyz","mode":"checks"},
  {"name":"Jupiter autotrade","url":"http://prod-trading-api:8087/readyz","mode":"checks"}
]
```

Для paper и analytics используются адреса из таблицы. Включайте только
активный вариант relay.

| Компонент | URL | Mode |
| --- | --- | --- |
| Paper Trading API и jobs PostgreSQL | `http://paper-trading-api:8080/readyz` | `storage` |
| Accounts и PostgreSQL | `http://paper-accounts-api:8081/readyz` | `storage` |
| Paper research worker | `http://paper-research-worker:8089/readyz` | `checks` |
| Paper fill relay и PostgreSQL | `http://trade-events-paper-fill-relay:8086/readyz` | `checks` |
| Paper fill relay напрямую в Kafka | `http://trade-events-paper-fill-relay-direct:8086/readyz` | `checks` |
| Paper account relay и PostgreSQL | `http://paper-account-relay:8086/readyz` | `checks` |
| Portfolio Analytics, PostgreSQL и поток событий | `http://portfolio-analytics:8080/readyz` | `checks` |
| Short journal и API-делегация Hyperliquid | `http://short-execution:8085/readyz` | `checks` |
| Research Report Gateway | `http://research-report-gateway:8080/readyz` | `storage` |
| Локальный Trading API и jobs PostgreSQL | `http://dev-trading-api:8080/readyz` | `storage` |
| Локальные Accounts и PostgreSQL | `http://dev-accounts-api:8081/readyz` | `storage` |
| Локальный research worker | `http://dev-research-worker:8089/readyz` | `checks` |
| Локальный Jupiter adapter | `http://jupiter-adapter:8084/healthz` | HTTP |

Проверка Jupiter опрашивает Trading API с токеном планировщика, базы резервов
и отправок, Solana RPC, Price API и индикативную котировку. Через SSH она
проверяет PostgreSQL бюджета подписанта, доступ к закреплённым аккаунтам CDP
и Solana RPC с хоста подписанта. Research проверяет свежесть обмена с Trading
API. В режиме OpenAI он читает метаданные настроенной модели. В режиме
ChatGPT проверяет наличие локального входа и доступность API авторизации.
Работоспособность генерации и право CDP на подпись подтверждаются штатными
операциями. Для независимых API и интерфейсов добавляйте их read-only адреса
в конфигурацию бота.

Операционные события отправляются в тот же личный чат. Например, там появятся
исчерпание бюджета LLM или подписанта, превышение лимита комиссии или полной
стоимости, отказ paper risk policy и неизвестный статус отправки. Сервис
передаёт только код и ссылочный ID по
[контракту операционных событий](contracts/operations-alert.schema.json).
Trade Events подтверждает приём HTTP `202` после записи в pgqueue,
дедуплицирует одинаковые `source + code + reference` и публикует в отдельную
тему `tradingbot.operations.alert.v1`. Notifications подтверждает Kafka offset
после ответа Telegram. Повтор возможен при потере подтверждения доставки.
Сбои передачи в PostgreSQL outbox остаются в журнале источника. Принятые
события повторно публикуются после временного сбоя Kafka. После исчерпания
повторов `/health` показывает `failed_tasks`, а существующий
`trade-events --requeue-task ID` позволяет восстановить задачу.

## Ручной research анализ

Чтобы проанализировать торговый кошелёк Coinbase CDP, передайте свежий снимок
через стандартный ввод. `jupiter-autotrade --research-portfolio` читает
финализированные остатки настроенного Solana-кошелька через RPC, запрашивает
действующие резервы у хранилища и переводит USDC в USD по свежей котировке.
Команда запускается в production с явным `TRADINGBOT_ENV=prod`, настройками
кошелька и доступом к журналу резервов и котировкам.
Она возвращает JSON портфеля для исследования. Анализ использует суммы из
этого снимка и завершится до вызова модели, если снимок отсутствует или устарел.
Обычный часовой Jupiter-анализ обновляет остаток и резервы при подготовке задания.

```powershell
jupiter-autotrade --research-portfolio | uv --directory services/research run --frozen tradingbot analyze --portfolio - --symbols NVDA --output runtime/wallet-analysis
```

Задайте ключ выбранного провайдера в корневом `.env`. С `uv --directory services/research` передайте `--env-file ../../.env` команде `uv run`. [Пример окружения](.env.example). Обновите `snapshot_id` и `as_of` в копии [portfolio-1000.json](services/research/examples/portfolio-1000.json) на действительный snapshot. Цена USDC в примере условно $1.

```powershell
uv --directory services/research run --env-file ../../.env --frozen --extra evaluation tradingbot analyze --portfolio examples/portfolio-1000.json --symbols TSLA NVDA --max-calls 64 --output runtime/research-001
```

`--config my-models.json` задаёт `llm_provider`, `quick_think_llm`, `deep_think_llm` и optional tier provider/endpoints. Ключи задаются в окружении. Для OpenAI-совместимого endpoint используется `TRADINGAGENTS_MODEL_API_KEY`. Модели проекта по умолчанию — `gpt-6-luna` и `gpt-6.2-sol`.

Для локального анализа с подходящим планом ChatGPT выполните
`uv --directory services/research run --offline --frozen tradingbot provider-login`,
откройте ссылку из команды и подтвердите доступ TradingAgents в браузере. Для
`analyze --config` укажите `chatgpt` в `llm_provider`,
`quick_think_provider` и `deep_think_provider`. Обе модели должны быть
доступны по плану. В проверенном запуске использовались `gpt-6-luna` и
`gpt-6-sol`. [Документация OpenAI](https://developers.openai.com/siwc/token-sharing-open-source)

Движок TradingAgents собирает один обзор с источниками на бумагу, затем один
типизированный портфельный вызов формирует проверенный research batch.
Команда сохраняет `intents.json`, `portfolio.json`, `reports.json` и
`metadata.json` в новом каталоге. Суммы передаются в Go десятичными строками.

Для анализа на подготовленных входах передайте локальный архив с записями
`bar`, `filing` и `news` по каждой бумаге. Сборщик
`tradingbot.market_capture.capture_market` сохраняет цену акции с временем
наблюдения и отдельно рассчитывает индикаторы по завершённым дневным барам.
Отчётность и события добавляются в архив с источником и временем получения.
Команда сверяет SHA-256, отбирает записи, полученные к `as_of` портфеля,
и передаёт их напрямую модели принятия решения. Хеши архива и среза
сохраняются в `metadata.json`.

По умолчанию локальная команда сбора передаёт в research 13 компаний из
технологического и платформенного списка. Подмножество задаётся через
`-Symbols`. Команда собирает раскрытия и показатели SEC, а для NVIDIA,
Apple и Microsoft также использует официальные ленты компаний. Затем
добавляются цены и индикаторы. Укажите новый каталог для каждого снимка
и контактный User-Agent SEC через
`TRADINGBOT_SEC_USER_AGENT` или `-SecUserAgent`.

```powershell
$capturePath = Join-Path $PWD 'services/research/runtime/research-batch-001'
./services/research/scripts/collect-research.ps1 -Output $capturePath
$archivePath = Join-Path $capturePath 'snapshot/data-archive.json'
$portfolioPath = Join-Path $capturePath 'snapshot/portfolio.json'
$outputPath = Join-Path $capturePath 'result'
$archiveSha = (Get-FileHash -LiteralPath $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
$symbols = @((Get-Content -Raw -LiteralPath $archivePath | ConvertFrom-Json).records |
    Where-Object kind -eq 'bar' | Select-Object -ExpandProperty symbol -Unique)
uv --directory services/research run --env-file ../../.env --offline --frozen tradingbot analyze --portfolio $portfolioPath --symbols @symbols --data-archive $archivePath --data-sha256 $archiveSha --max-calls 1 --output $outputPath
```

`max-calls` — shared thread-safe ограничение provider calls, не гарантированная сумма USD. SDK retries выключены; tool rounds/output tokens ограничены. Usage сохраняется где provider возвращает metadata; USD cost пока null. Structured output failure/unknown evidence/risk mismatch → error, без BUY по умолчанию и без free-text fallback в наш contract.

### AI по расписанию с виртуальным исполнением

Для периодических отчётов о рекомендациях включите
[почасовое исследование портфеля](docs/runbooks/paper.md#почасовой-анализ-tradingagents).

В identity-профиле входа задайте `"analysis_mode": "prepared_provider"` и
`"max_llm_calls": 1` в закреплённом скрининге `0.3`. Скринер применяет
`top_k` и `remaining_analysis_slots`, затем один портфельный вызов оценивает
все выбранные бумаги. Нужен архив `local_archive` с рыночными барами,
раскрытиями и новостями по каждой выбранной бумаге, активными привязками
реестра, наблюдаемыми marks и отдельной лентой paper-котировок. Котировка
для исполнения должна появиться после сохранения результата модели.
Окна дальнейшего пересмотра открытой позиции наследуют режим её открытия.
В плане пересмотра для этого режима также задаётся один вызов на задание.

Для вызова модели добавьте [конфигурацию провайдера](deploy/research/provider.compose.yaml)
к тому же Compose-проекту. Штатный [конфиг модели](deploy/research/provider-config.json)
задаёт `gpt-6.2-astra` через план ChatGPT с глубиной `max` и таймаутом до 600 секунд
в пределах аренды задания. Для своего конфига без ключей задайте путь в
`TRADINGBOT_RESEARCH_PROVIDER_CONFIG_PATH`. Для провайдера `openai` укажите
модель в конфиге и передайте `OPENAI_API_KEY` в окружении.
Для ChatGPT подтвердите OAuth в отдельном
томе этого воркера. Если браузер не может открыть локальный обратный адрес
контейнера, вставьте адрес последней страницы в терминал, где запущен вход.

```powershell
docker compose --env-file .env -f deploy/research/compose.yaml -f deploy/research/provider.compose.yaml run --rm --build --no-deps research-worker provider-login
docker compose --env-file .env -f deploy/research/compose.yaml -f deploy/research/provider.compose.yaml up -d --build research-worker research-paper-entry trading-api-paper-orders-identity
```

Когда настроен план пересмотра, запустите `research-paper-review`.

Укажите те же пины реестра и данных в настройках Trading API и планов. Планы
содержат конечный набор окон. Данные и котировки публикует владелец плана.
`research-worker` обрабатывает подготовленные задания `0.3` с тем же пином реестра.
Для подготовленного задания он получает durable permit до запроса модели и сохраняет квитанцию
использования. Go принимает результат `0.4` после сверки с сохранённой
квитанцией и привязкой к снимку. `trading-api-paper-orders-identity` применяет
допущенное решение к виртуальному счёту. [Архитектура](docs/architecture.md)

Офлайн-проверка использует временную PostgreSQL и тестовую модель на
границе провайдера. Для проверки доставки тех же исполнений создайте
две пустые схемы PostgreSQL для заданий и Accounts. В URL базы Accounts
укажите `search_path=provider_paper_check` и установите
`TRADINGBOT_TEST_PROVIDER_NOTIFICATIONS=1`. Сценарий проверяет окна
планирования, очередь research, виртуальные исполнения и доставку уведомлений.

```powershell
$env:TRADINGBOT_PROVIDER_TEST_DATABASE_URL = $testJobsDatabaseUrl
$env:TRADINGBOT_PROVIDER_TEST_ACCOUNTS_DATABASE_URL = $testAccountsDatabaseUrl
$env:TRADINGBOT_TEST_KAFKA_BROKERS = $testKafkaBrokers
$env:TRADINGBOT_TEST_PROVIDER_NOTIFICATIONS = '1'
uv --directory services/research run --offline --frozen pytest -v tests/test_provider_postgres.py
```

Для сценариев уведомлений задайте `TRADINGBOT_TEST_KAFKA_BROKERS` с адресом
временного Kafka-брокера. Отправку в Telegram принимает локальная HTTP-заглушка.

## Границы research и paper

- `execution_mode` в research schema принимает только `research`.
  Продакшен-исполнитель Jupiter использует отдельный протокол с одобрением
  и сверяет исполнения по финализированным данным Solana.
- Cash/concentration/holding/action checks не заменяют production Go risk kernel и reservations ledger.
- Upstream data имеет day-level cutoff, не verified intraday PIT. Исторические LLM результаты могут содержать model knowledge leakage.
- Forecast/confidence — оценки модели. Доходность реального исполнения пока неизвестна.
- Native memory/reflection upstream имеет своё fixed-window settlement; это baseline, не наш фактический net position P&L.
- Real paid LLM run ещё не проверен. Интеграционные прогоны используют локальные данные и подмену внешнего провайдера.
- Готовность live execution и фактическую доходность отслеживаем отдельно по [плану](docs/planning/plan.md), [backlog](docs/planning/todo.md) и [результатам проверок](docs/verification.md).

## Coinbase CDP для автоторговли Jupiter

Создайте два отдельных Solana-аккаунта в проекте Coinbase Developer Platform.
Сохраните зашифрованную копию экспортированного приватного ключа торгового
кошелька на внешнем носителе. Сверьте адрес, полученный из резервной копии,
с адресом в CDP до перевода средств. Второй аккаунт подписывает одобрения
подписанта. Владелец может подписать политику личным кошельком Phantom.
[Экспорт ключа Solana](https://github.com/coinbase/cdp-sdk/tree/main/typescript/packages/cdp-sdk#exporting-evm-or-solana-accounts)

Запустите `jupiter-signer` под отдельной сервисной учётной записью на
изолированном хосте. Храните CDP-учётные данные только в окружении подписанта.
Закрепите `/абсолютный/путь/jupiter-signer --sign-cdp-auto`
как единственную SSH-команду для ключа исполнителя и отключите интерактивный
вход, приём клиентских переменных окружения и перенаправление портов.
В настройках исполнителя задайте `signer.backend` равным `coinbase_cdp`,
SSH-адрес, имя пользователя, закреплённый публичный ключ хоста и путь
к отдельному SSH-ключу исполнителя.

Подписанту задайте `CDP_API_KEY_ID`, `CDP_API_KEY_SECRET_FILE`,
`CDP_WALLET_SECRET_FILE`, `TRADINGBOT_JUPITER_WALLET` с торговым адресом и
`TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY` с открытым ключом одобрения в Base64.
Настройте подписанную политику, Solana RPC и доступ к reservation bridge
по [примеру окружения подписанта](deploy/live/cdp_signer.env.example).
`TRADINGBOT_JUPITER_SIGNER_BUDGET_DATABASE_URL` должен указывать
на отдельную PostgreSQL-базу подписанта. Пароль можно подключить через
`TRADINGBOT_JUPITER_SIGNER_BUDGET_DATABASE_PASSWORD_FILE`. Один раз примените
`jupiter-signer --migrate-signer-budget` с правами миграции. Сервисной учётной
записи достаточно читать и добавлять записи бюджета. Сохраните базу при
переносе подписанта, поскольку в ней учтены уже использованные лимиты.

Политика `automation_budget` задаёт лимиты по mint и суммарной комиссии в raw
единицах. Версия 3 требует положительный `maximum_trades`. Версия 4 допускает
`maximum_trades: 0` с `unlimited_trades: true` при действующих денежных лимитах.
Подписант записывает расход в бюджет до выдачи подписи.

При успешном автоподписании CDP получает один запрос на подпись транзакции и
один на подпись одобрения. Подписант проверяет обе подписи по закреплённым
ключам. Проверка готовности по SSH делает только авторизованные чтения двух
аккаунтов.

При настройке на хосте подписанта выполните `jupiter-signer --check-cdp-keys`.
Команда проверяет обе возможности подписания через CDP по закреплённым ключам
без отправки в Solana. Подготовьте профили BUY и SELL на адрес торгового кошелька,
подпишите политику и проверьте SSH, архив и финализированный баланс командой
`jupiter-autotrade --check`. Перед первым циклом сохраните точные суммы
котировок и предусмотрите SOL для комиссий. Для продажи получите свежую
котировку на фактически полученное количество xStock.

## Проверки

```powershell
uv --directory services/research run --frozen --extra evaluation pytest
uv --directory services/research run --frozen --extra evaluation ruff check tradingbot tests scripts
uv --directory services/research build --no-sources
uv --directory services/evaluation run --frozen pytest
go -C services/trading-api test -mod=readonly ./...
go -C services/trade-events test -mod=readonly ./...
go -C services/notifications test -mod=readonly ./...
go -C services/portfolio-analytics test -mod=readonly ./...
go -C services/venue-quotes test -mod=readonly ./...
```

Чтобы включить PostgreSQL-тесты Go, задайте `TRADINGBOT_TEST_DATABASE_URL`
для отдельной тестовой базы. Тесты создают и удаляют в ней собственные схемы.
Для сценариев с Kafka также задайте `TRADINGBOT_TEST_KAFKA_BROKERS` для
выделенного тестового брокера. В CI обе зависимости запускаются для обычного
прогона с покрытием и прогона с `-race`. Чтобы увидеть покрытие локально,
добавьте к команде `go test` флаги `-coverpkg=./... -coverprofile=coverage.out`.

Тесты адаптера запускают закреплённый движок из bootstrap с тестовыми ответами модели.
[Результаты проверок](docs/verification.md).
