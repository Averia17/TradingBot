package notifications

const (
	alertLimit        = "Сработал лимит"
	alertPrecondition = "Условия операции изменились"
	alertDependency   = "Сервис недоступен"
	alertReconcile    = "Требуется сверка сделки"
	alertExecution    = "Сбой исполнения"
)

var tradingAPIAlerts = map[string]alertCopy{
	"research_account_unavailable":    {alertDependency, "Trading API не подтвердил текущее состояние счёта PAPER.", "Проверьте Accounts и его PostgreSQL через /health."},
	"research_market_unavailable":     {alertDependency, "Trading API не подтвердил актуальные рыночные данные для списка бумаг.", "Проверьте публикацию рыночного архива и данные по выбранным бумагам."},
	"research_admission_stale":        {alertPrecondition, "Снимок счёта устарел до сохранения задания.", "Запустите анализ на свежем снимке."},
	"storage_unavailable":             {alertDependency, "Trading API не подтвердил операцию с хранилищем исследований.", "Проверьте Trading API и его PostgreSQL через /health. Для записи проверьте состояние исходной операции."},
	"paper_storage_unavailable":       {alertDependency, "Trading API не подтвердил операцию по счёту PAPER.", "Проверьте Accounts через /health и прочитайте состояние счёта или ордера перед повтором."},
	"research_input_unavailable":      {alertDependency, "Trading API не получил актуальный снимок счёта или рынка для анализа.", "Проверьте Accounts и публикацию архива рыночных данных."},
	"report_unavailable":              {alertDependency, "Trading API не смог собрать отчёт из сохранённого результата.", "Проверьте доступность результата и архива отчётов для этого задания."},
	"job_api_busy":                    {alertDependency, "Trading API занят обработкой других исследовательских запросов.", "Проверьте состояние исходного запроса перед повтором."},
	"paper_api_busy":                  {alertDependency, "Trading API занят обработкой операций PAPER.", "Проверьте состояние исходной операции перед повтором."},
	"validator_busy":                  {alertDependency, "Проверка решений перегружена.", "Повторите проверку, когда завершатся текущие запросы."},
	"report_busy":                     {alertDependency, "Trading API занят формированием отчётов.", "Повторите чтение отчёта после завершения текущих запросов."},
	"watchlist_busy":                  {alertDependency, "Trading API занят операциями со списком бумаг.", "Проверьте список через /papers перед повтором изменения."},
	"watchlist_unavailable":           {alertDependency, "Trading API не подтвердил операцию со списком бумаг.", "Проверьте Trading API, Accounts и доступность архива. Текущий список доступен через /papers."},
	"lease_conflict":                  {alertPrecondition, "Trading API отклонил действие worker, потому что у него нет активного права на эту попытку.", "Проверьте состояние задания. Просроченная попытка прекращается, следующую выдаёт очередь."},
	"call_conflict":                   {alertPrecondition, "Регистрация или учёт вызова модели конфликтует с сохранённой записью.", "Сверьте ID вызова, номер попытки и журнал Trading API."},
	"research_result_expired":         {alertPrecondition, "Результат исследования устарел до сохранения.", "Запустите новый анализ на свежем снимке."},
	"research_result_usage_mismatch":  {alertPrecondition, "Учёт вызовов модели в результате расходится с сохранёнными разрешениями.", "Сверьте попытку и квитанции вызовов в журналах worker и Trading API."},
	"paper_insufficient_funds":        {alertLimit, "На счёте PAPER недостаточно доступных средств или бумаг для резерва.", "Проверьте свободный остаток и открытые резервы."},
	"paper_insufficient_cash":         {alertLimit, "Свободных средств PAPER недостаточно для покупки и комиссии.", "Проверьте свободный остаток и активные резервы."},
	"paper_insufficient_quantity":     {alertLimit, "Доступное количество бумаг PAPER меньше объёма продажи.", "Проверьте позицию и активные резервы по этому инструменту."},
	"paper_snapshot_stale":            {alertPrecondition, "Счёт PAPER изменился после формирования снимка ордера.", "Обновите снимок перед пересчётом ордера."},
	"paper_quote_expired":             {alertPrecondition, "Срок действия котировки PAPER истёк до резервирования.", "Получите свежую котировку перед повторной оценкой ордера."},
	"paper_conflict":                  {alertPrecondition, "Запрос PAPER конфликтует с сохранённым состоянием операции.", "Проверьте состояние ордера и исходный запрос."},
	"research_job_budget_exhausted":   {alertLimit, "Исчерпан лимит вызовов модели для этого задания.", "Проверьте предыдущие попытки по идентификатору задания."},
	"research_daily_budget_exhausted": {alertLimit, "Исчерпан общий лимит вызовов модели на сутки UTC.", "Проверьте действовавший лимит и журнал вызовов за эти сутки."},
	"research_daily_limit_missing":    {"Настройки исследования", "На сутки UTC не задан лимит вызовов модели. Вызов заблокирован.", "Проверьте настройки лимита в окружении, отправившем уведомление."},
	"research_legacy_budget_unknown":  {alertPrecondition, "Не удалось подтвердить остаток вызовов для старого задания. Вызов заблокирован.", "Проверьте сохранённые разрешения и состояние задания."},
	"budget_exhausted":                {alertLimit, "TradingBot заблокировал вызов модели. Причина в этом событии не уточнена.", "Проверьте журнал Trading API по заданию."},
}

var accountsAlerts = map[string]alertCopy{
	"paper_storage_unavailable":           {alertDependency, "Accounts не подтвердил операцию по счёту PAPER.", "Проверьте PostgreSQL сервиса Accounts и состояние исходной операции."},
	"paper_api_busy":                      {alertDependency, "Accounts обрабатывает предельное число запросов.", "Проверьте состояние исходной операции перед повтором."},
	"paper_insufficient_cash":             {alertLimit, "Accounts не смог зарезервировать деньги PAPER на покупку и комиссию.", "Проверьте свободный остаток и активные резервы."},
	"paper_insufficient_quantity":         {alertLimit, "Accounts не смог зарезервировать бумаги PAPER на продажу.", "Проверьте позицию и открытые резервы."},
	"paper_insufficient_funds":            {alertLimit, "Accounts не смог зарезервировать средства или бумаги PAPER.", "Проверьте остатки и открытые резервы."},
	"paper_snapshot_stale":                {alertPrecondition, "Состояние счёта PAPER изменилось после формирования заявки.", "Проверьте текущий снимок счёта."},
	"paper_quote_expired":                 {alertPrecondition, "Котировка PAPER утратила силу до резервирования.", "Получите свежую котировку перед повторной оценкой заявки."},
	"paper_conflict":                      {alertPrecondition, "Запрос конфликтует с записью Accounts.", "Прочитайте состояние ордера и проверьте исходный запрос."},
	"paper_risk_instrument_not_allowed":   {alertLimit, "Инструмент отсутствует в списке разрешённых политикой PAPER.", "Проверьте идентификатор инструмента и действующую политику счёта."},
	"paper_risk_order_notional":           {alertLimit, "Сумма заявки выходит за пределы политики PAPER.", "Сравните сумму заявки с допустимым диапазоном политики."},
	"paper_risk_maximum_fee":              {alertLimit, "Комиссия превышает лимит виртуального счёта.", "Сравните оценку комиссии с действующим лимитом PAPER."},
	"paper_risk_maximum_execution_cost":   {alertLimit, "Полная оценка исполнения превышает лимит PAPER.", "Проверьте свежую котировку и компоненты стоимости исполнения."},
	"paper_risk_held_quantity":            {alertLimit, "Объём заявки превышает допустимую к продаже часть позиции PAPER.", "Проверьте текущую позицию и зарезервированное количество."},
	"paper_risk_unresolved_order":         {alertPrecondition, "По инструменту уже есть незавершённая операция PAPER.", "Проверьте статус предыдущего ордера."},
	"paper_risk_daily_turnover":           {alertLimit, "Заявка превышает разрешённый дневной оборот PAPER.", "Проверьте исполненные сделки и активные резервы за торговый день."},
	"paper_risk_minimum_free_cash":        {alertLimit, "После резерва свободный остаток PAPER будет ниже минимума политики.", "Проверьте свободные средства и активные резервы."},
	"paper_risk_instrument_concentration": {alertLimit, "Доля инструмента после сделки превысит лимит PAPER.", "Проверьте размер существующей позиции и лимит на инструмент."},
	"paper_risk_group_concentration":      {alertLimit, "Доля группы инструментов после сделки превысит лимит PAPER.", "Проверьте позиции группы и её лимит."},
	"paper_risk_gross_exposure":           {alertLimit, "Общий размер позиций после сделки превысит лимит PAPER.", "Проверьте позиции, резервы и лимит общей экспозиции."},
}

var jupiterAlerts = map[string]alertCopy{
	"mint_state_changed":             {alertPrecondition, "Jupiter остановил подготовку заявки: состояние токена отличается от подписанного профиля.", "Проверьте параметры токена и подпись политики владельца."},
	"action_unsupported":             {alertPrecondition, "Jupiter не смог подготовить заявку по торговому решению в рамках разрешённых маршрутов.", "Сверьте допуск бумаги к исполнению."},
	"execution_fee_limit":            {alertLimit, "Комиссия превышает лимит политики владельца.", "Проверьте свежую котировку и предел комиссии."},
	"execution_cost_limit":           {alertLimit, "Оценка полной стоимости исполнения превышает лимит решения.", "Сверьте котировку и действующий предел стоимости."},
	"signing_budget_exhausted":       {alertLimit, "Исчерпан бюджет автоматического подписания.", "Проверьте счётчики и действующую политику подписанта."},
	"reservation_funds_insufficient": {alertLimit, "Недостаточно средств для резервирования сделки и комиссии.", "Проверьте доступные остатки и активные резервы."},
	"execution_cost_unavailable":     {alertDependency, "Не удалось подтвердить стоимость исполнения по свежим ценам.", "Проверьте доступность источников котировок Jupiter и оценки комиссий."},
	"candidate_rejected":             {alertPrecondition, "Подготовленная операция Jupiter отклонена проверкой.", "Найдите операцию в журнале Jupiter и проверьте условие отказа."},
	"attempt_close_failed":           {alertReconcile, "Jupiter не подтвердил закрытие попытки исполнения.", "Проверьте журнал операции и резерв до любых повторных действий."},
	"candidate_preparation_failed":   {alertExecution, "Jupiter не смог подготовить операцию к исполнению.", "Проверьте запись операции и зависимости Jupiter через /health."},
	"invalid_signed_candidate":       {alertExecution, "Ответ подписанта не прошёл проверку операции Jupiter.", "Сверьте запись операции с журналом подписанта."},
	"signature_journal_unavailable":  {alertReconcile, "Jupiter не подтвердил сохранение подписи в журнале.", "Проверьте запись операции и состояние резерва до повторных действий."},
	"submission_unknown":             {alertReconcile, "Статус отправки операции Jupiter неизвестен.", "Сверьте запись операции и статус транзакции перед любым повтором."},
	"execution_failed":               {alertExecution, "Сверка Jupiter подтвердила сбой исполнения операции.", "Проверьте результат транзакции и состояние резерва."},
	"reconciliation_failed":          {alertReconcile, "Jupiter не смог подтвердить результат уже начатого исполнения.", "Проверьте статус транзакции и журнал сверки."},
}

var shortExecutionAlerts = map[string]alertCopy{
	"execution_fee_limit":                   {alertLimit, "Комиссия Hyperliquid превышает предел для шорта.", "Сравните оценку комиссии с действующей политикой исполнения."},
	"collateral_limit":                      {alertLimit, "Для сделки требуется больше обеспечения, чем доступно или разрешено.", "Проверьте свободное обеспечение и лимит Hyperliquid."},
	"minimum_notional":                      {alertLimit, "Сумма сделки ниже минимума площадки.", "Сверьте размер заявки с действующим минимумом Hyperliquid."},
	"venue_preparation_refused":             {alertExecution, "Сервис шортов не смог подготовить заявку Hyperliquid.", "Проверьте журнал операции, настройки инструмента и доступность Hyperliquid."},
	"venue_preflight_refused":               {alertPrecondition, "Заявка на шорт не прошла последнюю проверку перед отправкой.", "Проверьте исходную заявку и текущие условия Hyperliquid."},
	"venue_delegation_inactive":             {"Настройки исполнения", "Hyperliquid не подтвердил права API-кошелька на исполнение.", "Проверьте статус делегирования настроенного кошелька."},
	"venue_timeout":                         {alertDependency, "Проверка Hyperliquid не завершилась в отведённое время.", "Проверьте доступность площадки и состояние заявки в журнале."},
	"journal_write_failed_after_submission": {alertReconcile, "После отправки шорта сервис не подтвердил запись результата в журнал.", "Сверьте состояние заявки на Hyperliquid и в журнале перед любым повтором."},
	"submission_unknown":                    {alertReconcile, "Hyperliquid не подтвердил статус отправленной заявки.", "Проверьте её через сверку сервиса шортов перед любым повтором."},
	"execution_failed":                      {alertExecution, "Hyperliquid подтвердил отказ по заявке на шорт.", "Проверьте результат заявки и журнал сверки."},
	"venue_reconciliation_unavailable":      {alertReconcile, "Сервис шортов не получил подтверждение состояния заявки от Hyperliquid.", "Проверьте доступность Hyperliquid и продолжите сверку исходной заявки."},
}
