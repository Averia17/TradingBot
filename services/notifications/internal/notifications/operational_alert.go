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
	"strconv"
	"strings"
)

const AlertTopic = "tradingbot.operations.alert.v1"

var alertSource = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var alertCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var alertReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,95}$`)

func decodeAlert(raw []byte) (string, notificationMessage, error) {
	var event struct {
		Version   string `json:"schema_version"`
		Source    string `json:"source"`
		Code      string `json:"code"`
		Reference string `json:"reference"`
		Detail    string `json:"detail,omitempty"`
	}
	if len(raw) > 16<<10 {
		return "", notificationMessage{}, errors.New("operational alert exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&event); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		event.Version != "1" || !alertSource.MatchString(event.Source) ||
		!alertCode.MatchString(event.Code) || !alertReference.MatchString(event.Reference) {
		return "", notificationMessage{}, errors.New("invalid operational alert")
	}
	digest := sha256.Sum256([]byte(event.Source + "\n" + event.Code + "\n" + event.Reference))
	if event.Source == "jupiter-autotrade" && event.Code == "trade_settled" {
		if !tradeReviewID.MatchString(event.Reference) || event.Detail == "" || len(event.Detail) > 3500 ||
			strings.TrimSpace(event.Detail) != event.Detail {
			return "", notificationMessage{}, errors.New("invalid finalized Jupiter trade notice")
		}
		return hex.EncodeToString(digest[:]), notificationMessage{text: event.Detail + "\n\nЗаявка — " + event.Reference}, nil
	}
	if event.Source == "jupiter-autotrade" && event.Code == "research_follow_ups" {
		if event.Detail == "" || len(event.Detail) > 3500 || strings.TrimSpace(event.Detail) != event.Detail {
			return "", notificationMessage{}, errors.New("invalid research brief")
		}
		// The hourly recap and single-paper follow-ups share the legacy alert code.
		title, _, _ := strings.Cut(event.Detail, "\n")
		message := notificationMessage{
			text:         event.Detail + "\n\nЗадание — " + event.Reference,
			jupiterBrief: title == "Краткий анализ" || title == "Краткий анализ TradingAgents",
		}
		if researchUUID.MatchString(event.Reference) {
			message.jupiterJobID = event.Reference
		}
		return hex.EncodeToString(digest[:]), message, nil
	}
	if event.Detail != "" || len(raw) > 1024 {
		return "", notificationMessage{}, errors.New("invalid operational alert detail")
	}
	if event.Source == "trading-api" && event.Code == "jupiter_research_started" {
		if !researchUUID.MatchString(event.Reference) {
			return "", notificationMessage{}, errors.New("invalid Jupiter research job ID")
		}
		return hex.EncodeToString(digest[:]), notificationMessage{
			text:         "Начался анализ TradingAgents по портфелю Jupiter.\n\nЗадание — " + event.Reference,
			jupiterStart: true,
		}, nil
	}
	copy := describeAlert(event.Source, event.Code)
	reference := "Операция — " + event.Reference
	if event.Source == "research-worker" || event.Source == "trading-api" && event.Code == "research_lease_expired" {
		jobID, attempt, hasAttempt := strings.Cut(event.Reference, ":")
		if researchUUID.MatchString(jobID) {
			number, err := strconv.Atoi(attempt)
			switch {
			case !hasAttempt:
				reference = "Задание — " + jobID
			case err == nil && number > 0 && strconv.Itoa(number) == attempt:
				reference = "Задание — " + jobID + "\nПопытка — " + attempt
			}
		}
	}
	message := fmt.Sprintf("⚠ %s\n\n%s\n%s\n\n%s\nДиагностика — %s · %s",
		copy.category, copy.detail, copy.action, reference, event.Source, event.Code)
	return hex.EncodeToString(digest[:]), notificationMessage{text: message}, nil
}

type alertCopy struct {
	category string
	detail   string
	action   string
}

func describeAlert(source, code string) alertCopy {
	var copy alertCopy
	switch source {
	case "research-worker":
		copy = describeResearchWorkerAlert(code)
	case "trading-api":
		if code == "research_lease_expired" {
			copy = alertCopy{researchService, "Срок аренды попытки истёк без результата или сообщения о сбое от worker.",
				"Очередь проверит срок актуальности данных и возможность следующей попытки."}
		} else {
			copy = tradingAPIAlerts[code]
		}
	case "accounts":
		copy = accountsAlerts[code]
	case "jupiter-autotrade":
		copy = jupiterAlerts[code]
	case "short-execution":
		copy = shortExecutionAlerts[code]
	}
	if copy.detail != "" {
		return copy
	}
	return alertCopy{
		"Операционное событие",
		"В уведомлении нет расшифровки причины.",
		"Найдите операцию по идентификатору в журнале указанного сервиса.",
	}
}
