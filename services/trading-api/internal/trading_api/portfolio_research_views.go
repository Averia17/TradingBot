package trading_api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const (
	portfolioResearchViewsHeader   = "X-TradingBot-Research-Views"
	portfolioResearchSourcesHeader = "X-TradingBot-Research-Sources"
	portfolioChangesTitle          = "Что изменилось"
)

type portfolioResearchHistory interface {
	PreviousPortfolioResearch(context.Context, string, string, string) (*jobs.CompletedResearch, error)
}

type portfolioReportViews struct {
	charts, details, sources bool
	previous                 *resultDocument
	comparisonUnavailable    bool
}

func requestedReportViews(headers http.Header) portfolioReportViews {
	return portfolioReportViews{charts: headers.Get(portfolioResearchChartsHeader) == "1",
		details: headers.Get(portfolioResearchViewsHeader) == "1", sources: headers.Get(portfolioResearchSourcesHeader) == "1"}
}

func (v *portfolioReportViews) loadPrevious(ctx context.Context, history portfolioResearchHistory, account, registry, id string) {
	if !v.details {
		return
	}
	receipt, err := history.PreviousPortfolioResearch(ctx, account, registry, id)
	v.usePrevious(id, receipt, err)
}

func (v *portfolioReportViews) usePrevious(id string, receipt *jobs.CompletedResearch, err error) {
	if err == nil && receipt == nil {
		return
	}
	if err == nil {
		var previous resultDocument
		previous, err = decodeArchivedResearchResult(receipt.Job, receipt.Result)
		if err == nil && previous.SchemaVersion == providerResultVersion {
			v.previous = &previous
			return
		}
		if err == nil {
			err = errors.New("previous report is not an archived provider result")
		}
	}
	slog.Warn("portfolio research comparison unavailable", "job_id", id, "error", err)
	v.comparisonUnavailable = true
}

func researchReviewSection(intent contract.Intent) researchSection {
	var text strings.Builder
	if hours := intent.Horizon.ReviewAfterHours; hours != nil {
		fmt.Fprintf(&text, "Горизонт пересмотра по модели — %d ч\n\n", *hours)
	}
	if plan := intent.FollowUp; plan != nil {
		text.WriteString("Дополнительная проверка предложена моделью\n")
		fmt.Fprintln(&text, describeReviewTrigger(*plan))
		fmt.Fprintf(&text, "Первая проверка через %s после завершения анализа, интервал %s, максимум проверок — %d.\n\n",
			reviewInterval(plan.DelaySeconds), reviewInterval(plan.IntervalSeconds), plan.MaxChecks)
	}
	text.WriteString("Условия отмены тезиса\n• ")
	text.WriteString(strings.Join(intent.Invalidation, "\n• "))
	return researchSection{Title: intent.Symbol + " • План пересмотра", Text: text.String()}
}

func describeReviewTrigger(plan contract.FollowUpPlan) string {
	source := "timer"
	if plan.Source != nil {
		source = *plan.Source
	} else if plan.PriceUSD != nil {
		source = "jupiter_bid"
	}
	switch source {
	case "sec_earnings":
		return "Повод — публикация отчётности в SEC (8-K, Item 2.02)."
	case "session_close", "jupiter_bid":
		price := "Цена закрытия регулярной сессии"
		if source == "jupiter_bid" {
			price = "Индикативный bid Jupiter за единицу xStock"
		}
		operator := "≥"
		if *plan.Operator == "at_or_below" {
			operator = "≤"
		}
		return fmt.Sprintf("%s %s %s USD.", price, operator, *plan.PriceUSD)
	default:
		return "Повод — проверка по таймеру."
	}
}

func reviewInterval(seconds int) string {
	var parts []string
	if hours := seconds / 3600; hours > 0 {
		parts = append(parts, fmt.Sprintf("%d ч", hours))
	}
	if minutes := seconds / 60 % 60; minutes > 0 {
		parts = append(parts, fmt.Sprintf("%d мин", minutes))
	}
	if seconds %= 60; seconds > 0 {
		parts = append(parts, fmt.Sprintf("%d с", seconds))
	}
	return strings.Join(parts, " ")
}

func (v portfolioReportViews) changesSection(current resultDocument) researchSection {
	section := researchSection{Title: portfolioChangesTitle}
	switch {
	case v.comparisonUnavailable:
		section.Text = "Предыдущий анализ сейчас недоступен."
	case v.previous == nil:
		section.Text = "В архиве пока нет предыдущего завершённого анализа с тем же профилем."
	default:
		section.Text = describePortfolioChanges(current, *v.previous)
	}
	return section
}

func describePortfolioChanges(current, previous resultDocument) string {
	before := intentsBySecurity(previous)
	after := intentsBySecurity(current)
	var changed, thesisOnly, added, removed []string
	for securityID, now := range after {
		prior, exists := before[securityID]
		if !exists {
			added = append(added, now.Symbol+" · "+now.Action)
			continue
		}
		oldAmount, _ := contract.Amount(prior.Notional)
		newAmount, _ := contract.Amount(now.Notional)
		amountChanged := oldAmount.Cmp(newAmount) != 0
		thesisChanged := normalizedResearchThesis(prior.Thesis) != normalizedResearchThesis(now.Thesis)
		if prior.Action != now.Action || amountChanged || prior.Symbol != now.Symbol {
			symbol, action := now.Symbol, now.Action
			if prior.Symbol != now.Symbol {
				symbol = prior.Symbol + " → " + now.Symbol
			}
			if prior.Action != now.Action {
				action = prior.Action + " → " + now.Action
			}
			line := symbol + " · " + action
			if amountChanged {
				line += fmt.Sprintf(" · %s → %s USD", prior.Notional, now.Notional)
			}
			changed = append(changed, line+"\n  "+researchChangeThesis(now.Thesis))
		} else if thesisChanged {
			thesisOnly = append(thesisOnly, now.Symbol+" · "+now.Action+"\n  "+researchChangeThesis(now.Thesis))
		}
	}
	for securityID, prior := range before {
		if _, exists := after[securityID]; !exists {
			removed = append(removed, prior.Symbol+" · "+prior.Action)
		}
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Данные предыдущего анализа — %s\nДанные текущего анализа — %s",
		previous.checkedBatch.AsOf.UTC().Format(time.RFC3339), current.checkedBatch.AsOf.UTC().Format(time.RFC3339))
	if len(changed)+len(thesisOnly)+len(added)+len(removed) == 0 {
		text.WriteString("\n\nДействия, суммы, тезисы и состав бумаг совпадают.")
	}
	for _, group := range []struct {
		title string
		lines []string
	}{
		{"Изменились решения", changed}, {"Новые бумаги в анализе", added},
		{"Бумаги вне текущего анализа", removed}, {"Обновились тезисы", thesisOnly},
	} {
		if len(group.lines) != 0 {
			slices.Sort(group.lines)
			fmt.Fprintf(&text, "\n\n%s\n• %s", group.title, strings.Join(group.lines, "\n• "))
		}
	}
	return text.String()
}

func intentsBySecurity(document resultDocument) map[string]contract.Intent {
	metadata := document.Metadata.(workerResultMetadata)
	ids := make(map[string]string, len(metadata.Provenance.SecurityBindings))
	for _, binding := range metadata.Provenance.SecurityBindings {
		ids[binding.Symbol] = binding.SecurityID
	}
	intents := make(map[string]contract.Intent, len(document.checkedBatch.Intents))
	for _, intent := range document.checkedBatch.Intents {
		intents[ids[intent.Symbol]] = intent
	}
	return intents
}

func normalizedResearchThesis(thesis []string) string {
	return strings.Join(strings.Fields(strings.Join(thesis, " ")), " ")
}

func researchChangeThesis(thesis []string) string {
	return shortenRussianReason(strings.Join(thesis, " "), 160)
}
