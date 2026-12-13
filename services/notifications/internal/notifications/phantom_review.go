package notifications

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// ConfigurePhantomReview pins the destination before the bot begins polling.
// Telegram only links to the review. The signing session stays in the wallet.
func (c *PortfolioCommands) ConfigurePhantomReview(link string) error {
	target, err := url.Parse(link)
	if err != nil {
		return errors.New("invalid Phantom review URL")
	}
	host := strings.ToLower(strings.TrimSuffix(target.Hostname(), "."))
	if target.Scheme != "https" || !strings.Contains(host, ".") || strings.HasSuffix(host, ".localhost") ||
		net.ParseIP(host) != nil || target.User != nil || target.RawQuery != "" || target.ForceQuery ||
		strings.Contains(link, "#") {
		return errors.New("Phantom review requires a named HTTPS review page without URL credentials or query parameters")
	}
	c.phantomReview = target.String()
	return nil
}

func (c *PortfolioCommands) sendTradingScreen(ctx context.Context, messageID int64) error {
	var rows [][]telegramButton
	text := "Торговля Jupiter"
	if c.phantomReview != "" {
		rows = append(rows, []telegramButton{{Text: "Проверить сделку в Phantom", URL: c.phantomReview, Style: "primary"}})
		text += "\nУсловия сделки и подпись доступны в браузере с Phantom."
	}
	if c.trading != nil {
		var mode tradingMode
		err := c.trading.request(ctx, http.MethodGet, "mode", nil, &mode)
		if err == nil && mode.Revision > 0 {
			text = tradingModeText(mode)
		} else {
			text += "\nРежим торговли сейчас недоступен."
		}
		rows = append(rows, []telegramButton{menuButton("Обновить режим", "trade")})
	}
	return c.showScreen(ctx, messageID, text, rows)
}
