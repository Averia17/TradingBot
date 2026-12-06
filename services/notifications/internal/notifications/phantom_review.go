package notifications

import (
	"context"
	"errors"
	"net"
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

func (c *PortfolioCommands) sendPhantomReview(ctx context.Context) error {
	keyboard := &telegramKeyboard{Rows: [][]telegramButton{{{Text: "Открыть сделку в Phantom", URL: c.phantomReview}}}}
	return c.telegram.sendMessageWithPreview(ctx, "Открой сделку и проверь условия в браузере с Phantom.", keyboard, true)
}
