package notifications

import "strings"

const (
	researchSettings = "Настройки исследования"
	researchProvider = "Сбой у провайдера модели"
	researchResponse = "Результат модели отклонён"
	researchService  = "Сбой исследования"
	researchControl  = "Обмен с Trading API"
)

var researchWorkerAlerts = map[string]alertCopy{
	"bridge_failed":                       {researchService, "Процесс TradingAgents завершился без результата и диагностического ответа.", "Проверьте журнал research worker и установленную сборку TradingAgents."},
	"bridge_timeout":                      {researchService, "Процесс TradingAgents не ответил в отведённое время.", "Проверьте время работы worker и доступность провайдера в момент сбоя."},
	"chatgpt_sign_in_required":            {researchSettings, "У research worker нет действующего входа в ChatGPT.", "Выполните tradingbot provider-login в окружении этого worker."},
	"chatgpt_refresh_rejected":            {researchSettings, "ChatGPT отклонил обновление сохранённой сессии.", "Выполните tradingbot provider-login в окружении этого worker."},
	"chatgpt_auth_unavailable":            {researchProvider, "Не удалось проверить или обновить вход в ChatGPT.", "Проверьте доступ worker к службе авторизации ChatGPT."},
	"openai_credentials_invalid":          {researchSettings, "Worker не смог прочитать действующий источник API-ключа OpenAI.", "Проверьте настройку и права чтения файла ключа у research worker."},
	"provider_auth_rejected":              {researchSettings, "Провайдер отклонил авторизацию запроса к модели.", "Для ChatGPT проверьте вход, для OpenAI проверьте ключ и права проекта на модель."},
	"provider_context_limit":              {researchResponse, "Объём данных для анализа превысил окно контекста модели.", "Проверьте размер подборки и число бумаг в анализе."},
	"provider_rate_limit":                 {"Лимит провайдера", "Провайдер ограничил запрос к модели.", "Проверьте лимиты и остаток квоты в аккаунте провайдера перед новым запуском."},
	"provider_model_unavailable":          {researchSettings, "Настроенная модель недоступна с текущими правами провайдера.", "Проверьте идентификатор модели и доступ к ней у аккаунта или проекта."},
	"provider_http_error":                 {researchProvider, "API провайдера вернул ошибку на запрос модели.", "Найдите HTTP-статус в журнале worker по заданию и проверьте состояние провайдера."},
	"provider_bad_request":                {researchProvider, "Провайдер отклонил запрос к модели (HTTP 400).", "Проверьте параметры запроса и совместимость настроенной модели перед новым запуском."},
	"provider_network_error":              {researchProvider, "Не удалось получить ответ от API модели. Статус запроса у провайдера неизвестен.", "Проверьте сеть worker и доступность провайдера."},
	"provider_timeout":                    {researchProvider, "Запрос к модели достиг крайнего срока.", "Проверьте задержки провайдера и объём исследования."},
	"provider_output_limit":               {researchResponse, "Модель достигла лимита длины ответа до завершения результата.", "Проверьте объём задачи и настройки вывода модели."},
	"provider_output_filtered":            {researchResponse, "Провайдер отфильтровал ответ модели.", "Проверьте ограничения провайдера и входные данные исследования."},
	"provider_incomplete_stream":          {researchProvider, "Поток модели завершился без полного ответа.", "Проверьте журнал worker и доступность API провайдера."},
	"provider_response_too_large":         {researchResponse, "Ответ модели превысил допустимый размер.", "Проверьте число бумаг и размер ожидаемого отчёта."},
	"provider_invalid_json":               {researchResponse, "Ответ модели не разобрался как JSON.", "Проверьте поддержку структурированного вывода у настроенной модели."},
	"provider_invalid_schema":             {researchResponse, "Ответ модели не прошёл проверку формата решений.", "Проверьте совместимость модели и версии контракта вывода."},
	"decision_validation_failed":          {researchResponse, "Предложение модели не прошло проверку портфеля, горизонта или источников.", "Проверьте входной снимок и журнал worker по идентификатору задания."},
	"research_job_input_invalid":          {researchService, "Worker отклонил входные данные задания до вызова модели.", "Проверьте версию контракта и совпадение закреплённого реестра у Trading API и worker."},
	"research_archive_unavailable":        {researchService, "Worker не смог подготовить проверенные архивные данные для анализа.", "Проверьте доступ worker к архиву и публикацию свежих данных для запрошенных бумаг."},
	"research_evidence_too_large":         {researchService, "Архивные материалы превысили допустимый размер результата.", "Проверьте размер архивных материалов и состав списка бумаг."},
	"research_runtime_unavailable":        {researchSettings, "Worker не смог подтвердить готовность закреплённой сборки TradingAgents.", "Проверьте установку и версию worker в текущем окружении."},
	"research_provider_config_invalid":    {researchSettings, "В настройках worker указано неподдерживаемое значение reasoning effort.", "Исправьте reasoning effort в конфигурации развёртывания."},
	"research_attempt_ended":              {researchService, "Время обработки этой попытки закончилось или worker потерял право её продолжить.", "Проверьте статус задания. Очередь может выдать следующую попытку."},
	"research_result_invalid":             {researchService, "Worker собрал результат с неожиданной версией или структурой.", "Проверьте совместимость worker и Trading API по контракту результата."},
	"research_authorize_call_refused":     {researchControl, "Trading API отклонил регистрацию вызова модели.", "Проверьте причину в журнале по заданию и этой попытке. Worker останавливает вызов при отказе регистрации."},
	"research_authorize_call_unconfirmed": {researchControl, "Worker не получил подтверждение регистрации вызова модели.", "Проверьте Trading API и его PostgreSQL. Вызов требует подтверждённой регистрации."},
	"research_record_call_refused":        {researchControl, "Trading API отклонил запись использования модели для этой попытки.", "Сверьте идентификатор вызова, статус попытки и журнал Trading API. Провайдер уже мог учесть вызов."},
	"research_record_call_unconfirmed":    {researchControl, "Worker не получил подтверждение записи использования модели.", "Проверьте журнал Trading API по заданию и вызову. Провайдер уже мог учесть вызов."},
	"research_complete_refused":           {researchControl, "Trading API отклонил сохранение результата этой попытки.", "Проверьте статус задания и причину отказа в журнале Trading API."},
	"research_complete_unconfirmed":       {researchControl, "Worker не получил подтверждение сохранения результата.", "Проверьте статус этого задания перед новым запуском. Результат мог сохраниться."},
	"research_heartbeat_refused":          {researchControl, "Trading API отказал в продлении времени обработки попытки.", "Проверьте статус задания и журнал worker по идентификатору попытки."},
	"research_heartbeat_unconfirmed":      {researchControl, "Worker не смог подтвердить продление времени обработки попытки.", "Проверьте связь с Trading API и состояние его PostgreSQL."},
	"research_control_unavailable":        {researchControl, "Worker не подтвердил операцию с Trading API во время попытки.", "Проверьте состояние задания и журналы worker и Trading API."},
	"claim_refused":                       {researchControl, "Trading API отказал worker в получении задания.", "Проверьте токен worker, совпадение реестров и HTTP-статус в журнале."},
	"claim_unavailable":                   {researchControl, "Worker не подтвердил выдачу задания и автоматически повторяет запрос.", "Проверьте Trading API и его PostgreSQL через /readyz."},
	"control_api_unavailable":             {researchControl, "Worker не подтвердил возможности Trading API и автоматически повторяет запрос.", "Проверьте Trading API и его PostgreSQL через /readyz."},
	"research_internal_error":             {researchService, "Попытка завершилась без подтверждённого результата. Точная причина в этом событии отсутствует.", "Найдите задание и номер попытки в журнале research worker."},
}

func describeResearchWorkerAlert(code string) alertCopy {
	reason, legacy := strings.CutPrefix(code, "research_attempt_failed_")
	if copy := researchWorkerAlerts[reason]; copy.detail != "" {
		return copy
	}
	if providerCode, ok := strings.CutPrefix(reason, "provider_bad_request_"); ok {
		copy := researchWorkerAlerts["provider_bad_request"]
		if detail := providerBadRequestDetails[providerCode]; detail != "" {
			copy.detail = detail + " (HTTP 400)."
		}
		copy.action = "Имя параметра и ID запроса провайдера доступны в журнале worker, если провайдер их передал."
		return copy
	}
	if legacy {
		return alertCopy{researchService, "Предыдущая версия worker сообщила о сбое без указания этапа.",
			"Найдите HTTP-статус и этап операции по заданию и попытке в журнале worker."}
	}
	if code == "research_attempt_failed" {
		return researchWorkerAlerts["research_internal_error"]
	}
	return alertCopy{}
}

var providerBadRequestDetails = map[string]string{
	"content_policy_violation":   "Провайдер отклонил запрос из-за ограничений на содержимое",
	"context_length_exceeded":    "Провайдер сообщил, что размер запроса превышает окно контекста модели",
	"invalid_json_schema":        "Провайдер отклонил JSON-схему структурированного ответа",
	"invalid_type":               "Провайдер отклонил тип значения параметра запроса",
	"invalid_value":              "Провайдер отклонил недопустимое значение параметра запроса",
	"missing_required_parameter": "Провайдер сообщил, что в запросе отсутствует обязательный параметр",
	"model_not_found":            "Провайдер не нашёл настроенную модель или у запроса нет доступа к ней",
	"unknown_parameter":          "Провайдер сообщил о неизвестном параметре запроса",
	"unsupported_parameter":      "Провайдер отклонил неподдерживаемый параметр запроса",
	"unsupported_value":          "Провайдер отклонил неподдерживаемое значение параметра запроса",
}
