package notifications

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

const AlertTopic = "tradingbot.operations.alert.v1"

var alertSource = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var alertCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var alertReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,95}$`)

func decodeAlert(raw []byte) (string, string, error) {
	var event struct {
		Version   string `json:"schema_version"`
		Source    string `json:"source"`
		Code      string `json:"code"`
		Reference string `json:"reference"`
	}
	if len(raw) > 1024 {
		return "", "", errors.New("operational alert exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&event); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		event.Version != "1" || !alertSource.MatchString(event.Source) ||
		!alertCode.MatchString(event.Code) || !alertReference.MatchString(event.Reference) {
		return "", "", errors.New("invalid operational alert")
	}
	digest := sha256.Sum256([]byte(event.Source + "\n" + event.Code + "\n" + event.Reference))
	message := fmt.Sprintf("⚠ %s · %s\nОперация %s", event.Source, event.Code, event.Reference)
	if reason := alertReason(event.Code); reason != "" {
		message += "\n" + reason
	}
	return hex.EncodeToString(digest[:]), message, nil
}

func alertReason(code string) string {
	switch code {
	case "execution_fee_limit":
		return "Комиссия превышает лимит политики владельца."
	case "paper_risk_maximum_fee":
		return "Комиссия превышает лимит виртуального счёта."
	case "execution_cost_limit":
		return "Оценка полной стоимости исполнения превышает лимит решения."
	case "signing_budget_exhausted":
		return "Исчерпан бюджет автоматического подписания."
	case "budget_exhausted":
		return "Исчерпан бюджет вызовов модели."
	case "reservation_funds_insufficient":
		return "Недостаточно средств для резервирования сделки и комиссии."
	case "collateral_limit":
		return "Для сделки требуется больше обеспечения, чем доступно или разрешено."
	case "minimum_notional":
		return "Сумма сделки ниже минимума площадки."
	case "execution_cost_unavailable":
		return "Не удалось подтвердить стоимость исполнения по свежим ценам."
	case "submission_unknown":
		return "Статус отправки неизвестен. Требуется сверка."
	default:
		return ""
	}
}
