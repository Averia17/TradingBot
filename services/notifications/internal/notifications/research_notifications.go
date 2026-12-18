package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	researchNotificationsPath = researchRefreshPath + "/notifications"
	researchNotificationsPoll = 8 * time.Second
)

type researchNotification struct {
	Version    string                   `json:"schema_version"`
	ID         int64                    `json:"event_id"`
	JobID      string                   `json:"job_id"`
	Status     string                   `json:"status"`
	Details    *researchAnalysisDetails `json:"details"`
	StopReason string                   `json:"stop_reason"`
}

type researchAnalysisDetails struct {
	StartedAt             time.Time `json:"started_at"`
	SnapshotAt            time.Time `json:"snapshot_at"`
	MarketAsOf            time.Time `json:"market_as_of"`
	Symbols               []string  `json:"symbols"`
	PolicyVersion         string    `json:"policy_version"`
	StrategyProfile       string    `json:"strategy_profile"`
	LegacyMaxLLMCalls     int       `json:"max_llm_calls"`
	AddOnlyCashReserveBPS int       `json:"add_only_cash_reserve_bps"`
}

func (d *researchAnalysisDetails) startMessage() string {
	const heading = "Начался новый анализ TradingAgents."
	if d == nil {
		return heading
	}
	var message strings.Builder
	fmt.Fprintf(&message, "%s\n\nПортфельный анализ PAPER по списку наблюдения и открытым позициям.\nБумаги (%d) — %s\nСтарт — %s\n\nСнимок портфеля — %s\nПоследние ценовые бары по всем бумагам не старше %s\n",
		heading, len(d.Symbols), strings.Join(d.Symbols, ", "), timestamp(&d.StartedAt),
		timestamp(&d.SnapshotAt), timestamp(&d.MarketAsOf))
	profile := d.StrategyProfile
	if profile == "" {
		profile = "стандартный"
	}
	fmt.Fprintf(&message, "Профиль стратегии — %s\nВерсия политики — %s", profile, d.PolicyVersion)
	if d.AddOnlyCashReserveBPS > 0 {
		fmt.Fprintf(&message, "\nРезерв кэша для ADD — %d.%02d%%", d.AddOnlyCashReserveBPS/100, d.AddOnlyCashReserveBPS%100)
	}
	return message.String()
}

func (c *PortfolioCommands) pollResearchNotifications(ctx context.Context) {
	var failed bool
	ticker := time.NewTicker(researchNotificationsPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		moved, err := c.deliverResearchNotification(ctx)
		if moved {
			failed = false
			continue
		}
		if err != nil && !failed && ctx.Err() == nil {
			slog.Warn("TradingAgents notifications unavailable", "error", err)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (c *PortfolioCommands) deliverResearchNotification(ctx context.Context) (bool, error) {
	event, err := c.research.nextNotification(ctx)
	if err != nil || event.ID == 0 {
		return false, err
	}
	if c.jupiterPrimary {
		err := c.research.ackNotification(ctx, event.ID)
		return err == nil, err
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return false, err
	}
	id := fmt.Sprintf("%s:%d", event.JobID, event.ID)
	if _, err := c.research.receipts.deliver(ctx, researchNotificationsPath, id, payload, func(ctx context.Context) error {
		return c.sendResearchNotification(ctx, event)
	}); err != nil {
		return false, err
	}
	if err := c.research.ackNotification(ctx, event.ID); err != nil {
		return false, err
	}
	return true, nil
}

func (c *PortfolioCommands) sendResearchNotification(ctx context.Context, event researchNotification) error {
	if event.Status == "leased" {
		return c.sendRefreshStatus(ctx, 0, event.JobID, event.Details.startMessage())
	}
	job := researchRefreshJob{ID: event.JobID, Status: event.Status, StopReason: event.StopReason}
	if event.Status == "completed" {
		var err error
		job, err = c.research.requestRefresh(ctx, http.MethodGet, event.JobID, "")
		if err != nil {
			return err
		}
		if job.Status != event.Status {
			return errInvalidResearchRefresh
		}
	}
	return c.sendRefreshJob(ctx, 0, job)
}

// UseJupiterPortfolio selects the real-wallet summary for automatic delivery.
func (c *PortfolioCommands) UseJupiterPortfolio() {
	c.jupiterPrimary = true
}

func (c *researchClient) nextNotification(ctx context.Context) (researchNotification, error) {
	resp, err := c.refreshRequest(ctx, http.MethodGet, researchNotificationsPath, nil)
	if err != nil {
		return researchNotification{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return researchNotification{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return researchNotification{}, fmt.Errorf("TradingAgents notifications returned HTTP %d", resp.StatusCode)
	}
	raw, err := readBoundedBody(resp.Body, 2048)
	var event researchNotification
	if err != nil || !decodeResearchJSON(raw, &event) || event.Version != "1.0" ||
		event.ID <= 0 || !researchUUID.MatchString(event.JobID) {
		return researchNotification{}, errors.New("invalid TradingAgents notification")
	}
	switch event.Status {
	case "leased", "completed", "failed", "expired":
		return event, nil
	default:
		return researchNotification{}, errors.New("unknown TradingAgents notification state")
	}
}

func (c *researchClient) ackNotification(ctx context.Context, id int64) error {
	path := fmt.Sprintf("%s/%d/ack", researchNotificationsPath, id)
	resp, err := c.refreshRequest(ctx, http.MethodPost, path, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("TradingAgents notification acknowledgment returned HTTP %d", resp.StatusCode)
	}
	return nil
}
