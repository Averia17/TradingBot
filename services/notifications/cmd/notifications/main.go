package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"tradingbot/notifications/internal/kafka"
	"tradingbot/notifications/internal/notifications"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("notifications stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	telegram, err := notifications.NewTelegram(os.Getenv("TRADINGBOT_TELEGRAM_BOT_TOKEN"), os.Getenv("TRADINGBOT_TELEGRAM_CHAT_ID"))
	if err != nil {
		return err
	}
	kafkaConfig, err := kafka.ReadConfig()
	if err != nil {
		return err
	}
	group := strings.TrimSpace(os.Getenv("TRADINGBOT_NOTIFICATION_GROUP"))
	if group == "" {
		group = "tradingbot-telegram-v1"
	}
	analyticsURL := strings.TrimSpace(os.Getenv("TRADINGBOT_ANALYTICS_URL"))
	researchURL := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_URL"))
	phantomReview := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_PHANTOM_REVIEW_URL"))
	tradingURL := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_TRADE_CONTROL_URL"))
	tradingToken, err := loadCommandToken("TRADINGBOT_JUPITER_TRADE_CONTROL_TOKEN", 258)
	if err != nil {
		return err
	}
	if (tradingToken != "") != (tradingURL != "") {
		return errors.New("Telegram trading control requires both its URL and a dedicated token")
	}
	healthTargets := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_HEALTH_TARGETS"))
	enableAlerts := os.Getenv("TRADINGBOT_OPERATIONAL_ALERTS") == "true"
	refreshToken, err := loadCommandToken("TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN", 66)
	if err != nil {
		return err
	}
	if refreshToken != "" && researchURL == "" {
		return errors.New("Telegram research refresh requires TRADINGBOT_TELEGRAM_RESEARCH_URL")
	}
	jupiterReportURL := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_JUPITER_REPORT_URL"))
	var jupiterPrimary bool
	switch os.Getenv("TRADINGBOT_TELEGRAM_PORTFOLIO_SOURCE") {
	case "", "paper":
	case "jupiter":
		jupiterPrimary = true
	default:
		return errors.New("TRADINGBOT_TELEGRAM_PORTFOLIO_SOURCE must be paper or jupiter")
	}
	hideJupiterBriefs := os.Getenv("TRADINGBOT_TELEGRAM_HIDE_JUPITER_BRIEFS") == "true"
	jupiterReportToken, err := loadCommandToken("TRADINGBOT_TELEGRAM_JUPITER_REPORT_TOKEN", 66)
	if err != nil {
		return err
	}
	if (jupiterReportURL != "") != (jupiterReportToken != "") {
		return errors.New("Telegram Jupiter research reports require both the Trading API origin and a dedicated token")
	}
	if jupiterPrimary && !enableAlerts && kafkaConfig.Topic != notifications.AlertTopic {
		return errors.New("Telegram Jupiter portfolio delivery requires the operational alerts topic")
	}
	owner := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_OWNER_USER_ID"))
	enableCommands := owner != "" || analyticsURL != "" || researchURL != "" || phantomReview != "" || healthTargets != "" || tradingURL != "" || jupiterReportURL != ""
	receipts, err := notifications.OpenDeliveryReceipts(ctx, os.Getenv("TRADINGBOT_NOTIFICATION_DATABASE_URL"), telegram)
	if err != nil {
		return err
	}
	defer receipts.Close()
	consumers := []string{kafkaConfig.Topic}
	if enableAlerts && kafkaConfig.Topic != notifications.AlertTopic {
		consumers = append(consumers, notifications.AlertTopic)
	}
	var workers sync.WaitGroup
	if enableCommands {
		commands, err := notifications.NewPortfolioCommands(telegram, analyticsURL, owner)
		if err != nil {
			return err
		}
		if err := commands.ConfigureChatCleanup(receipts); err != nil {
			return err
		}
		if jupiterPrimary {
			commands.UseJupiterPortfolio()
		}
		if phantomReview != "" {
			if err := commands.ConfigurePhantomReview(phantomReview); err != nil {
				return err
			}
		}
		if researchURL != "" {
			if err := commands.ConfigureResearch(researchURL); err != nil {
				return err
			}
		}
		if refreshToken != "" {
			if err := commands.ConfigureResearchRefresh(refreshToken, receipts); err != nil {
				return err
			}
		}
		if jupiterReportURL != "" {
			if err := commands.ConfigureJupiterResearch(jupiterReportURL, jupiterReportToken); err != nil {
				return err
			}
		}
		if healthTargets != "" {
			if err := commands.ConfigureHealth(healthTargets, kafkaConfig.Brokers, consumers); err != nil {
				return err
			}
		}
		if tradingURL != "" {
			if err := commands.ConfigureTradingControl(tradingURL, tradingToken); err != nil {
				return err
			}
		}
		workers.Go(func() { commands.Run(ctx) })
	}
	for _, topic := range consumers {
		consumerGroup := group
		if topic == notifications.AlertTopic && (enableCommands || enableAlerts) {
			consumerGroup += "-alerts"
		}
		workers.Go(func() {
			for ctx.Err() == nil {
				err := telegram.Consume(ctx, kafkaConfig.Brokers, topic, consumerGroup, receipts, notifications.ConsumerOptions{
					JupiterReports: jupiterReportURL != "", JupiterPrimary: jupiterPrimary, HideJupiterBriefs: hideJupiterBriefs,
				})
				if ctx.Err() != nil {
					return
				}
				slog.Warn("notification consumer disconnected", "topic", topic, "error", err)
				timer := time.NewTimer(5 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
				case <-timer.C:
				}
			}
		})
	}
	workers.Wait()
	return nil
}

func loadCommandToken(env string, maxBytes int64) (string, error) {
	path := strings.TrimSpace(os.Getenv(env + "_FILE"))
	token := os.Getenv(env)
	if path == "" {
		return token, nil
	}
	if token != "" {
		return "", errors.New("configure only one token source for " + env)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open token file for " + env)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes || strings.TrimSpace(string(raw)) == "" {
		return "", errors.New("invalid token file for " + env)
	}
	return strings.TrimSpace(string(raw)), nil
}
