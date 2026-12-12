package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

const (
	researchNotificationsPath = researchRefreshPath + "/notifications"
	researchNotificationsPoll = 8 * time.Second
)

type researchNotification struct {
	Version string `json:"schema_version"`
	ID      int64  `json:"event_id"`
	JobID   string `json:"job_id"`
	Status  string `json:"status"`
}

func (c *PortfolioCommands) pollResearchNotifications(ctx context.Context) {
	var sentID int64
	var failed bool
	ticker := time.NewTicker(researchNotificationsPoll)
	defer ticker.Stop()
	for ctx.Err() == nil {
		var err error
		if sentID != 0 {
			// A temporary failure to acknowledge must not resend a confirmed message.
			err = c.research.ackNotification(ctx, sentID)
			if err == nil {
				sentID = 0
				failed = false
				continue
			}
		} else {
			var event researchNotification
			event, err = c.research.nextNotification(ctx)
			if err == nil && event.ID != 0 {
				err = c.sendResearchNotification(ctx, event)
				if err == nil {
					sentID = event.ID
					failed = false
					continue
				}
			}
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

func (c *PortfolioCommands) sendResearchNotification(ctx context.Context, event researchNotification) error {
	if event.Status == "leased" {
		return c.sendRefreshStatus(ctx, event.JobID, "Начался новый анализ TradingAgents.")
	}
	job := researchRefreshJob{ID: event.JobID, Status: event.Status}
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
	return c.sendRefreshJob(ctx, job)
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
	raw, err := readBoundedBody(resp.Body, 1024)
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
