package tests

import (
	"context"
	"strconv"
	"testing"
	"time"

	"tradingbot/notifications/internal/notifications"
)

func TestPhantomTradeLinkOnlyForOwner(t *testing.T) {
	const destination = "https://trade.example.net/review/approved-run"
	bot, stub := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", strconv.Itoa(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigurePhantomReview(destination); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go commands.Run(ctx)
	stub.command(1, ownerID+1, "/trade")
	stub.command(2, ownerID, "/trade")
	got := reply(t, ctx, stub)
	rows := got.Keyboard.Rows
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0].URL != destination ||
		rows[0][0].Data != "" || !got.Preview.Disabled || len(stub.replies) != 0 {
		t.Fatalf("unexpected Telegram review response: %+v", got)
	}
}

func TestPhantomTradeLinkRejectsUnsafeTargets(t *testing.T) {
	bot, _ := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", strconv.Itoa(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		"http://trade.example.net/review", "https://localhost/review", "https://127.0.0.1/review",
		"https://name@example.net/review", "https://trade.example.net/?token=value", "https://trade.example.net/#secret",
	} {
		if err := commands.ConfigurePhantomReview(target); err == nil {
			t.Errorf("unsafe review URL accepted: %s", target)
		}
	}
}
