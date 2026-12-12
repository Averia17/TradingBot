package trading_api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"tradingbot/trading-api/internal/contract"
)

const briefTitle = "Краткий анализ"

var actionInRussian = map[string]string{
	"HOLD": "Без изменений", "BUY": "Купить", "ADD": "Докупить", "SELL": "Продать", "REDUCE": "Сократить",
}

func portfolioBrief(intents []contract.Intent, archivedReasons map[string]string) researchSection {
	if len(intents) == 0 {
		return researchSection{Title: briefTitle, Text: "В этом снимке нет решений по бумагам."}
	}
	var body strings.Builder
	reasonLimit := max(55, min(200, 2900/len(intents)-30))
	for _, intent := range intents {
		fmt.Fprintf(&body, "%s · %s (%s)\n", intent.Symbol, intent.Action, actionInRussian[intent.Action])
		var reason string
		if len(intent.Thesis) > 0 && isRussianThesis(intent.Thesis[0]) {
			reason = intent.Thesis[0]
		} else if localized := archivedReasons[intent.Symbol]; isRussianThesis(localized) {
			reason = localized
		}
		if reason == "" {
			reason = "Обоснование сохранено в полном отчёте на языке оригинала."
		}
		body.WriteString(shortenRussianReason(reason, reasonLimit))
		body.WriteString("\n\n")
	}
	return researchSection{Title: briefTitle, Text: strings.TrimSpace(body.String())}
}

func isRussianThesis(text string) bool {
	cyrillic, latin := 0, 0
	for _, char := range text {
		switch {
		case unicode.Is(unicode.Cyrillic, char):
			cyrillic++
		case unicode.Is(unicode.Latin, char):
			latin++
		}
	}
	return cyrillic >= 4 && cyrillic >= latin
}

func shortenRussianReason(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	short := string(runes[:limit-1])
	if i := strings.LastIndex(short, " "); i >= len(short)/2 {
		short = short[:i]
	}
	return strings.TrimRight(short, " ,.;:") + "…"
}

// A presentation-only translation for an older result belongs to that exact
// archived job and result payload. It cannot change any recorded decision.
func readArchivedBrief(archiveRoot, jobID string, result []byte) map[string]string {
	if archiveRoot == "" || !jobUUID.MatchString(jobID) {
		return nil
	}
	root, err := os.OpenRoot(archiveRoot)
	if err != nil {
		return nil
	}
	defer root.Close()
	file, err := root.Open("report-summaries/" + jobID + ".json")
	if err != nil {
		return nil
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	var data struct {
		ResultSHA256 string            `json:"result_sha256"`
		Reasons      map[string]string `json:"reasons"`
	}
	decoder := json.NewDecoder(io.LimitReader(file, 8193))
	decoder.DisallowUnknownFields()
	if info.Size() > 8192 || decoder.Decode(&data) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	hash := sha256.Sum256(result)
	if data.ResultSHA256 != hex.EncodeToString(hash[:]) {
		return nil
	}
	return data.Reasons
}
