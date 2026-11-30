# ADR-004 — Jupiter Adapter и наблюдение за кошельком

**Статус:** принято 22.11.2026.

Jupiter Adapter — отдельная Go-команда внутри модуля `services/venue-quotes`.
Она использует существующий клиент Jupiter и сохраняет HTTP-контракт котировок.
Для текущей цены в USD используется Jupiter Price v3. Обе стороны обмена
готовятся через Swap v2 `/order` с адресом одного настроенного кошелька,
нативным USDC Solana и точным входным количеством. Для подготовительного
запроса необходимы целочисленный минимум выхода и допустимый slippage в bps.
[Swap v2](https://developers.jup.ag/docs/api-reference/swap/order) ·
[Price v3](https://developers.jup.ag/docs/api-reference/price) ·
[Mint USDC](https://developers.circle.com/stablecoins/usdc-contract-addresses)

Ответ подготовки содержит кандидат транзакции Jupiter, срок по высоте блока
и request ID. Подготовка и отправка включаются независимо. Перед отправкой
адаптер проверяет подпись торгового кошелька, утверждённый хеш политики,
подпись независимого проверяющего и действительность blockhash. Сам
проверяющий подтверждает разрешённый маршрут, резерв и смысл инструкций.
Актуальное решение по допуску записано в [основном плане](../planning/plan.md).

Фактические активы кошелька учитывает Solana. Тот же адаптер читает lamports,
SPL Token и Token-2022 с commitment `finalized` через настроенный Solana RPC.
Публичный Jupiter Portfolio API закрыт. Снимок сохраняет slot каждого
RPC-ответа и содержит наблюдаемые остатки отдельных token accounts. В live-протоколе
Go ledger будет вести резервы и рассчитывать доступный для торговли остаток.
[Jupiter changelog](https://developers.jup.ag/changelog/2026-10) ·
[Solana getBalance](https://solana.com/docs/rpc/http/getbalance) ·
[Solana getTokenAccountsByOwner](https://solana.com/docs/rpc/http/gettokenaccountsbyowner)

Полный снимок живёт пять секунд в памяти процесса. Принудительное чтение
сбрасывает кэш, а при отказе RPC запрос возвращает ошибку. При обновлении
проверяется genesis hash Solana mainnet. Адаптер сбрасывает кэш до и после
вызова Jupiter Execute, а также когда чтение квитанции подтверждает
финализацию в Solana. До сверки Go ledger удерживает резерв. Для live-проверок
нужен контроль слота относительно исполнения и независимое подтверждение.

## Протокол отправки

- Перед отправкой verifier получает от Go ledger действующий резерв,
  проверяет транзакцию согласно политике владельца и подтверждает подписанный
  payload. Адаптер хранит публичный ключ verifier. Для одобрения используется
  отдельный ключ Ed25519.
- Поле `approval` содержит стандартный Base64 от компактного JSON
  `ExecutionApproval`. Порядок полей совпадает с Go-структурой
  [Approval](../../services/venue-quotes/internal/jupiter_execution/approval.go).
  `approval_signature` — стандартный Base64 подписи Ed25519 над UTF-8
  префиксом `TradingBot Jupiter Swap Approval v2\n` и байтами этого JSON.
  Хеш транзакции вычисляется от декодированных байтов
  `signed_transaction_base64` и передаётся в lowercase hex. Подписанный
  документ связывает intent, резерв, кошелёк, активную версию политики,
  request ID Jupiter, срок, точные байты транзакции и ожидание расчёта.
  `settlement` связывает хеш тех же байтов с двумя ATA, mint/decimals,
  точной суммой входа, минимумом выхода и пределом комиссии. Для NVDAx
  одобрение также связывает упорядоченные адреса lookup table и их
  права записи. Перед обновлением адаптера применяется
  [миграция 002](../../services/venue-quotes/internal/jupiter_execution/002_settlement.sql).
  Версия 1 сохраняет прежний подписываемый префикс и поддерживает только
  повтор уже записанной попытки. [Пример v2](../../contracts/valid-jupiter-execution-approval-v2.json)
- PostgreSQL атомарно фиксирует попытку до сетевого вызова. Повтор того же
  одобрения возвращает квитанцию. Повтор intent с другим одобрением, а также
  повтор резерва, подписи или Jupiter request ID в другом intent возвращает
  конфликт. Таймаут и авария между записью и отправкой сохраняют
  `provider_status=unknown` и подпись для дальнейшей сверки.
- `provider_status` отражает только ответ Jupiter. Для наблюдения
  финализации адаптер сверяет два метода одного Solana RPC. Если
  финализированных метаданных нет, состояние остаётся нефинальным.
  `chain_status: null` в квитанции означает, что наблюдение отсутствует.
  `GET /v1/swaps/attempts/{intent_id}/settlement` проверяет статус, slot,
  точные подписанные байты, балансы двух ATA до и после этой транзакции
  и сетевую комиссию. Для NVDAx метаданные подтверждают те же загруженные
  адреса и изменения на классическом SPL Token ATA USDC и Token-2022 ATA
  NVDAx. Запись результата однократная. До финализации
  маршрут отвечает `409 swap_settlement_pending`. Расхождение, ошибка
  исполнения или попытка v1 возвращают отдельные ошибки `422`.
  Account writer освобождает резерв после успешной сверки, когда новый
  финализированный снимок уже включает эффект этой транзакции.
  [Jupiter Execute](https://developers.jup.ag/docs/api-reference/swap/execute) ·
  [Solana getSignatureStatuses](https://solana.com/docs/rpc/http/getsignaturestatuses) ·
  [Solana getTransaction](https://solana.com/docs/rpc/http/gettransaction)

Критерии приёмки среза:

- Котировка сохраняет существующий wire format. Цена сохраняет точное десятичное
  значение и время получения. Ошибка источника не превращается в нулевую цену.
- BUY и SELL корректно разворачивают пару. Подготовка отвергает расхождение
  mint или суммы, слишком низкий заявленный провайдером минимум выхода,
  уже прошедшее время `expireAt`, неподдерживаемый router, спонсируемую оплату
  и ошибки Jupiter.
- Баланс сохраняет точные raw amounts, включая нули, и слоты всех RPC-ответов.
  Проверки покрывают истечение TTL, принудительное чтение, отказ источника
  и конкуренцию. Тесты используют локальные ответы, без реальных операций.

## Профили проверки Metis

Профиль Raydium CPMM принимает один Metis v0 `route` с классическим
SPL Token, закреплёнными счетами и существующими ATA. Допустима только
основная комиссия сети. [Jupiter IDL](https://github.com/jup-ag/jupiter-amm-implementation/blob/cc068c9d1df0060c62f9a8a4fc37ea13ea7b9b39/idls/jupiter_aggregator_v6.json)

Профиль NVDAx принимает BUY и SELL между нативным USDC и каноническим
NVDAx в Raydium CLMM-пуле `49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6`.
Допустимы v0 с одним подписантом, две инструкции ComputeBudget и один
Jupiter `Route` с одним шагом Raydium CLMM `SwapV2`. Обе стороны
используют существующие ATA одного владельца. Точное входное количество
и минимум выхода проверяются в raw units. Комиссии платформы и создания
ATA должны быть нулевыми. Приоритетная комиссия вычисляется из
ComputeBudget и входит в общий лимит комиссии сети.
[Профиль verifier](../../services/venue-quotes/internal/jupiter_verify/nvda_signing.go) ·
[Raydium SwapV2](https://github.com/raydium-io/raydium-clmm/blob/master/programs/amm/src/instructions/swap_v2.rs)

Подписанная политика владельца закрепляет профиль каждого направления,
раскладку сообщения, адреса и права записи из lookup table, хеш данных
Token-2022 mint и пределы ComputeBudget. Verifier независимо разрешает
lookup table, проверяет роли счетов пула и канонических ATA и сверяет
состояние mint. Пауза, активный transfer hook или изменение хеша mint
приводят к отказу. Permanent delegate и полномочия эмитента на
заморозку остаются рисками держателя NVDAx. Перед подписью Solana RPC
подтверждает комиссию точного сообщения и срок действия blockhash.
Сверка после исполнения сопоставляет наблюдавшиеся адреса lookup table
с одобрением v2.
[Политика владельца](../../contracts/jupiter-owner-policy.schema.json)

Интеграционные тесты используют штатный HTTP адаптера, PostgreSQL,
локальную Solana, подмену Jupiter HTTP и временные ключи. Для запуска live
остаются подтверждение допуска владельца к Jupiter и NVDAx, проверка
реальных кандидатов обеих сторон, актуального состояния счетов и версий
программ, развёртывание изолированного signer с KMS и account writer,
независимое подтверждение по live RPC и учёт в live ledger. Освобождение
подписанных резервов после доказанного неисполнения требует отдельной
проверки. [Прогон адаптера](../architecture.md#сквозной-офлайн-прогон-jupiter) ·
[План допуска](../planning/plan.md#16-xstocks-vs-ondo-vs-broker)

Периодический paper-цикл проводит виртуальные операции в paper ledger.
Старый формат `jupiter_fixture` поддерживается для чтения архивов.
Диспетчер отклоняет её до резерва. Старые незавершённые резервы остаются
в ledger для отдельного разбора.
[Периодический прогон](../architecture.md#периодический-paper-цикл)
