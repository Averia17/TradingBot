package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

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
	refreshToken, err := loadRefreshToken()
	if err != nil {
		return err
	}
	if refreshToken != "" && researchURL == "" {
		return errors.New("Telegram research refresh requires TRADINGBOT_TELEGRAM_RESEARCH_URL")
	}
	if analyticsURL != "" || researchURL != "" {
		owner := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_OWNER_USER_ID"))
		commands, err := notifications.NewPortfolioCommands(telegram, analyticsURL, owner)
		if err != nil {
			return err
		}
		if researchURL != "" {
			if err := commands.ConfigureResearch(researchURL); err != nil {
				return err
			}
		}
		if refreshToken != "" {
			if err := commands.ConfigureResearchRefresh(refreshToken); err != nil {
				return err
			}
		}
		workerContext, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan struct{})
		go func() {
			defer close(done)
			commands.Run(workerContext)
		}()
		err = notifications.Consume(workerContext, kafkaConfig.Brokers, kafkaConfig.Topic, group, telegram.Send)
		stop()
		<-done
		return err
	}
	return notifications.Consume(ctx, kafkaConfig.Brokers, kafkaConfig.Topic, group, telegram.Send)
}

func loadRefreshToken() (string, error) {
	path := strings.TrimSpace(os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN_FILE"))
	token := os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN")
	if path == "" {
		return token, nil
	}
	if token != "" {
		return "", errors.New("configure only one Telegram research refresh token source")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open Telegram research refresh token file")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 67))
	if err != nil || len(raw) > 66 || strings.TrimSpace(string(raw)) == "" {
		return "", errors.New("invalid Telegram research refresh token file")
	}
	return strings.TrimSpace(string(raw)), nil
}
