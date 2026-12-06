package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type healthTarget struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Mode     string `json:"mode"`
	TokenEnv string `json:"token_env"`
}

type healthChecks struct {
	targets         []healthTarget
	brokers, topics []string
	client          *http.Client
}

var healthCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
var healthEnv = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,79}$`)

func (c *PortfolioCommands) ConfigureHealth(config string, brokers, topics []string) error {
	var targets []healthTarget
	decoder := json.NewDecoder(strings.NewReader(config))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&targets); err != nil || len(targets) > 24 || targets == nil || !json.Valid([]byte(config)) {
		return errors.New("invalid TRADINGBOT_TELEGRAM_HEALTH_TARGETS")
	}
	names := make(map[string]bool)
	for _, target := range targets {
		u, err := url.Parse(target.URL)
		if target.Name == "" || len([]rune(target.Name)) > 60 || names[target.Name] ||
			strings.IndexFunc(target.Name, unicode.IsControl) >= 0 || err != nil || u.Hostname() == "" ||
			(u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" ||
			(target.TokenEnv != "" && !healthEnv.MatchString(target.TokenEnv)) {
			return errors.New("invalid configured health target")
		}
		switch target.Mode {
		case "", "checks", "storage":
		default:
			return errors.New("invalid health target mode")
		}
		names[target.Name] = true
	}
	c.health = &healthChecks{targets: targets, brokers: brokers, topics: topics, client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	return nil
}

type healthResult struct{ name, code string }

func (c *PortfolioCommands) sendHealth(ctx context.Context) error {
	h := c.health
	if h == nil {
		return c.telegram.Send(ctx, "НЕ OK · проверки /health не настроены")
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make([][]healthResult, len(h.targets)+1)
	var workers sync.WaitGroup
	workers.Go(func() { results[0] = h.kafka(checkCtx) })
	// Each check has a deadline. The bounded configuration caps simultaneous requests.
	for i, target := range h.targets {
		workers.Go(func() { results[i+1] = h.probe(checkCtx, target) })
	}
	workers.Wait()
	lines := []string{"OK · Notifications / Telegram"}
	failed := 0
	for _, group := range results {
		for _, result := range group {
			if result.code == "ok" {
				lines = append(lines, "OK · "+result.name)
			} else {
				lines = append(lines, "НЕ OK · "+result.name+" ("+result.code+")")
				failed++
			}
		}
	}
	if len(h.targets) == 0 {
		lines = append(lines, "НЕ OK · список сервисов и внешних API пуст")
		failed++
	}
	header := fmt.Sprintf("Проверка системы · %d сбоев", failed)
	page := header
	for _, line := range lines {
		// 1500 code points comfortably fit even with UTF-16 surrogate pairs.
		if len([]rune(page))+len([]rune(line))+1 > 1500 {
			if err := c.telegram.Send(ctx, page); err != nil {
				return err
			}
			page = header
		}
		page += "\n" + line
	}
	return c.telegram.Send(ctx, page)
}

func (h *healthChecks) probe(ctx context.Context, target healthTarget) []healthResult {
	single := func(code string) []healthResult { return []healthResult{{target.Name, code}} }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	if err != nil {
		return single("invalid_request")
	}
	if target.TokenEnv != "" {
		token := os.Getenv(target.TokenEnv)
		if token == "" {
			return single("missing_credentials")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			return single("timeout")
		}
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return single("dns_failure")
		}
		return single("connection_failed")
	}
	defer resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	status := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if target.Mode == "" {
		if ok {
			return single("ok")
		}
		return single(status)
	}
	body, err := readBoundedBody(resp.Body, 8<<10)
	if err != nil {
		return single("invalid_readiness_response")
	}
	if target.Mode == "storage" {
		var ready struct {
			Status         string `json:"status"`
			StorageEnabled bool   `json:"storage_enabled"`
			Error          string `json:"error"`
		}
		if json.Unmarshal(body, &ready) == nil {
			if ok && ready.Status == "ok" && ready.StorageEnabled {
				return single("ok")
			}
			if ok && ready.Status == "ok" {
				return single("storage_disabled")
			}
			if ready.Error == "storage_unavailable" || ready.Error == "paper_storage_unavailable" {
				return single(ready.Error)
			}
		}
		if ok {
			return single("invalid_readiness_response")
		}
		return single(status)
	}
	var report struct {
		Checks map[string]string `json:"checks"`
	}
	if json.Unmarshal(body, &report) != nil || len(report.Checks) == 0 || len(report.Checks) > 16 {
		if !ok {
			return single(status)
		}
		return single("invalid_readiness_response")
	}
	results := make([]healthResult, 0, len(report.Checks)+1)
	hasFailure := false
	for _, name := range slices.Sorted(maps.Keys(report.Checks)) {
		code := report.Checks[name]
		if !healthCode.MatchString(name) || !healthCode.MatchString(code) {
			return single("invalid_readiness_response")
		}
		hasFailure = hasFailure || code != "ok"
		results = append(results, healthResult{target.Name + " / " + name, code})
	}
	if !ok && !hasFailure {
		results = append(results, healthResult{target.Name, status})
	}
	return results
}

func (h *healthChecks) kafka(ctx context.Context) []healthResult {
	if len(h.brokers) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	client, err := kgo.NewClient(kgo.SeedBrokers(h.brokers...))
	if err != nil {
		return []healthResult{{"Kafka", "invalid_configuration"}}
	}
	defer client.Close()
	req := kmsg.NewPtrMetadataRequest()
	for _, topic := range h.topics {
		req.Topics = append(req.Topics, kmsg.MetadataRequestTopic{Topic: &topic})
	}
	resp, err := req.RequestWith(ctx, client)
	if err != nil || len(resp.Brokers) == 0 {
		return []healthResult{{"Kafka", "metadata_unavailable"}}
	}
	results := []healthResult{{"Kafka", "ok"}}
	for _, topic := range h.topics {
		code := "topic_unavailable"
		for _, metadata := range resp.Topics {
			if metadata.Topic != nil && *metadata.Topic == topic && metadata.ErrorCode == 0 && len(metadata.Partitions) > 0 {
				code = "ok"
				for _, partition := range metadata.Partitions {
					if partition.ErrorCode != 0 || partition.Leader < 0 {
						code = "partition_unavailable"
						break
					}
				}
			}
		}
		results = append(results, healthResult{"Kafka / " + topic, code})
	}
	return results
}
