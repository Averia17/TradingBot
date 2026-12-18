package jupiter_autotrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	researchJobsPath    = "/v1/research/jobs"
	maxJobResponse      = 64 << 10
	maxResearchResponse = (8 << 20) + (64 << 10)
)

var (
	ErrResearchJobNotFound   = errors.New("research job not found")
	ErrResearchResultInvalid = errors.New("durable research result is stale, unbound or invalid")
	errResearchUnavailable   = errors.New("Trading API research endpoint unavailable")
)

// ResearchSource reads durable prepared-provider research over the Trading API.
// Neither its network credentials nor its results authorize live execution.
type ResearchSource struct {
	base  *url.URL
	token string
	http  *http.Client
}

type ResearchPoll struct {
	Status             string
	Action             string
	DecisionID         string
	StartedAt          time.Time
	CompletedAt        time.Time
	Signal             *Signal
	RunID              string
	ExpiresAt          time.Time
	BatchExpiresAt     time.Time
	ExecutionWalletSHA string
	Usage              *ShadowModelUsage
	OutcomeAmountRaw   string
	Decisions          []ResearchDecision
}

// ResearchDecision carries evidence for observation. Only Signal is consumed by the runner.
type ResearchDecision struct {
	Symbol            string        `json:"symbol"`
	ID                string        `json:"decision_id"`
	Action            string        `json:"action"`
	ExpectedReturnPct string        `json:"expected_return_pct,omitempty"`
	MinHours          int           `json:"min_hours"`
	MaxHours          int           `json:"max_hours"`
	BuyUSDC           uint64        `json:"buy_usdc_raw,omitempty,string"`
	NotionalUSD       string        `json:"-"`
	Confidence        string        `json:"confidence,omitempty"`
	RouteUnavailable  bool          `json:"route_unavailable,omitempty"`
	Summary           string        `json:"-"`
	Invalidation      []string      `json:"-"`
	FollowUp          *FollowUpPlan `json:"-"`
	HoldWatch         *HoldWatch    `json:"-"`
}

type HoldWatch struct {
	Rank                int    `json:"rank"`
	ExpiresAfterSeconds int    `json:"expires_after_seconds"`
	Confirmation        string `json:"confirmation"`
}

type ShadowModelUsage struct {
	InputTokens  uint64 `json:"input_tokens"`
	OutputTokens uint64 `json:"output_tokens"`
	MissingUsage uint64 `json:"missing_usage_calls"`
}

type researchJobReceipt struct {
	ID        string             `json:"job_id"`
	Status    string             `json:"status"`
	CreatedAt time.Time          `json:"created_at"`
	Request   researchJobRequest `json:"request"`
}

func NewResearchSource(baseURL, token string) (*ResearchSource, error) {
	return newResearchSource(baseURL, token, false)
}

// NewInternalResearchSource uses an operator-configured origin on a private service network.
func NewInternalResearchSource(baseURL, token string) (*ResearchSource, error) {
	return newResearchSource(baseURL, token, true)
}

func newResearchSource(baseURL, token string, internal bool) (*ResearchSource, error) {
	base, err := url.Parse(baseURL)
	if err != nil || base.Hostname() == "" || base.User != nil ||
		base.RawPath != "" || (base.Path != "" && base.Path != "/") ||
		base.RawQuery != "" || base.ForceQuery || base.Fragment != "" ||
		(base.Scheme != "https" && !(base.Scheme == "http" && (internal || net.ParseIP(base.Hostname()).IsLoopback()))) ||
		strings.ContainsAny(token, " \t\r\n") || len(token) > 1024 {
		return nil, errors.New("invalid Trading API research source")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if internal {
		transport.Proxy = nil
	}
	transport.MaxResponseHeaderBytes = 16 << 10
	return &ResearchSource{
		base: base, token: token,
		http: &http.Client{Transport: transport, Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (source *ResearchSource) CloseIdleConnections() { source.http.CloseIdleConnections() }

// CheckAccess verifies the Trading API actually separates scheduler and worker
// credentials. An unprotected dev server cannot satisfy this check.
func (source *ResearchSource) CheckAccess(ctx context.Context) error {
	if !researchHashPattern.MatchString(source.token) {
		return errors.New("dedicated Trading API scheduler token is required")
	}
	var response struct {
		Version string `json:"schema_version"`
		Role    string `json:"role"`
	}
	_, err := source.exchange(ctx, http.MethodGet, researchJobsPath+"/access", nil, maxJobResponse, &response)
	if err != nil || response.Version != "1" || response.Role != "scheduler" {
		return errors.New("protected Trading API scheduler access is unavailable")
	}
	return nil
}

func (source *ResearchSource) Start(ctx context.Context, job ResearchJob) error {
	if !job.valid() {
		return errResearchInput
	}
	request, err := json.Marshal(job.Request)
	if err != nil {
		return errResearchInput
	}
	var response researchJobReceipt
	_, err = source.exchange(ctx, http.MethodPost, researchJobsPath, request, maxJobResponse, &response)
	if err != nil {
		return err
	}
	return matchResearchReceipt(job, response)
}

func (source *ResearchSource) Result(ctx context.Context, job ResearchJob, now time.Time, maxAge time.Duration) (ResearchPoll, error) {
	if !job.valid() || now.IsZero() || maxAge <= 0 {
		return ResearchPoll{}, errResearchInput
	}
	if now.Before(job.Request.Portfolio.AsOf) || !now.Before(job.ValidUntil) ||
		!now.Before(job.Request.Portfolio.AsOf.Add(maxAge)) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	return source.readResult(ctx, job, now, maxAge, false)
}

// FollowUpResult validates a historical completion at its recorded receipt
// time. It is read-only and does not expose a signal to an executor.
func (source *ResearchSource) FollowUpResult(ctx context.Context, job ResearchJob) (ResearchPoll, error) {
	if !job.valid() || job.Request.FollowUpObservation == nil {
		return ResearchPoll{}, errResearchInput
	}
	return source.readResult(ctx, job, time.Now().UTC(), job.ValidUntil.Sub(job.Request.Portfolio.AsOf), true)
}

func (source *ResearchSource) readResult(ctx context.Context, job ResearchJob, now time.Time, maxAge time.Duration, historical bool) (ResearchPoll, error) {
	path := researchJobsPath + "/" + job.ID
	var response researchJobReceipt
	if _, err := source.exchange(ctx, http.MethodGet, path, nil, maxJobResponse, &response); err != nil {
		return ResearchPoll{}, err
	}
	if err := matchResearchReceipt(job, response); err != nil {
		return ResearchPoll{}, err
	}
	if response.CreatedAt.After(now) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	if response.Status != "completed" {
		return ResearchPoll{Status: response.Status}, nil
	}
	var result researchResultReceipt
	headers, err := source.exchange(ctx, http.MethodGet, path+"/result", nil, maxResearchResponse, &result)
	if err != nil {
		return ResearchPoll{}, err
	}
	at := now.UTC()
	if historical && !result.CompletedAt.After(now) {
		at = result.CompletedAt.UTC()
	}
	poll, err := checkResearchResult(job, response.CreatedAt, result, at, maxAge)
	if startedAt, parseErr := time.Parse(time.RFC3339Nano, headers.Get("X-TradingBot-Research-Started-At")); err == nil &&
		parseErr == nil && !startedAt.Before(response.CreatedAt) && !startedAt.After(poll.CompletedAt) {
		poll.StartedAt = startedAt.UTC()
	}
	if historical {
		if poll.Signal != nil {
			poll.OutcomeAmountRaw = poll.Signal.RawAmount
		}
		poll.Signal = nil
	}
	return poll, err
}

func (source *ResearchSource) exchange(ctx context.Context, method, path string, body []byte, maxBody int64, decode any) (http.Header, error) {
	endpoint := *source.base
	endpoint.Path = path
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, errResearchUnavailable
	}
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if source.token != "" {
		req.Header.Set("Authorization", "Bearer "+source.token)
	}
	res, err := source.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errResearchUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotFound:
		return nil, ErrResearchJobNotFound
	case http.StatusConflict:
		return nil, ErrResearchJobConflict
	case http.StatusCreated:
		if method != http.MethodPost {
			return nil, errResearchUnavailable
		}
	case http.StatusOK:
	default:
		return nil, errResearchUnavailable
	}
	contentType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return nil, errResearchUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || int64(len(raw)) > maxBody {
		return nil, errResearchUnavailable
	}
	if err := decodeResearchJSON(raw, decode); err != nil {
		return nil, ErrResearchResultInvalid
	}
	return res.Header, nil
}

func (job ResearchJob) valid() bool {
	request := job.Request
	portfolio := request.Portfolio
	available, availableValid := solana_balance.UnreservedAmount(job.USDC, job.ReservedUSDC)
	if !solana_balance.ValidAddress(job.Owner) || !researchHashPattern.MatchString(job.SnapshotSHA256) ||
		!researchUUIDPattern.MatchString(job.ID) || job.ID != request.ID || job.Slot.IsZero() ||
		!researchHashPattern.MatchString(job.BindingSHA256) ||
		portfolio.AsOf.IsZero() || portfolio.AsOf.Before(job.Slot) || !job.ValidUntil.After(portfolio.AsOf) ||
		!researchUUIDPattern.MatchString(portfolio.ID) || portfolio.Currency != "USD" || portfolio.CashAsset != "USDC" ||
		!availableValid || request.Version != researchJobVersion || request.AnalysisMode != "prepared_provider" ||
		!job.validTradeScope() || !job.validFollowUp() || len(request.RequestedSymbols) != len(request.Bindings) ||
		!validResearchBindings(request.Bindings) ||
		!researchIDPattern.MatchString(request.PolicyVersion) || request.MaxLLMCalls != 1 ||
		!request.DataManifest.valid() || !request.IdentityRegistry.valid() || request.DataManifest.Ref == request.IdentityRegistry.Ref {
		return false
	}
	for i, binding := range request.Bindings {
		if binding.Symbol != request.RequestedSymbols[i] {
			return false
		}
	}
	selected, ok := job.executionBinding()
	if !ok || (len(portfolio.Positions) > 0 &&
		(len(portfolio.Positions) != 1 || portfolio.Positions[0].Symbol != selected.Symbol)) {
		return false
	}
	rate, ok := parseResearchPrice(job.USDCUSD)
	if !ok {
		return false
	}
	cash, reserved := researchCash(job.USDC, available, rate)
	if cash != portfolio.Cash || reserved != portfolio.ReservedCash {
		return false
	}
	return job.ID == job.occurrenceID() && portfolio.ID == job.snapshotID() && job.BindingSHA256 == job.bindingSHA()
}

func matchResearchReceipt(job ResearchJob, receipt researchJobReceipt) error {
	if receipt.ID != job.ID || receipt.CreatedAt.IsZero() || receipt.CreatedAt.Before(job.Request.Portfolio.AsOf) ||
		!reflect.DeepEqual(receipt.Request, job.Request) {
		return ErrResearchJobConflict
	}
	switch receipt.Status {
	case "queued", "leased", "completed", "failed", "expired":
		return nil
	default:
		return ErrResearchResultInvalid
	}
}

func decodeResearchJSON(raw []byte, destination any) error {
	if !utf8.Valid(raw) {
		return ErrResearchResultInvalid
	}
	walker := json.NewDecoder(bytes.NewReader(raw))
	walker.UseNumber()
	if err := walkResearchJSON(walker, 0); err != nil {
		return err
	}
	if _, err := walker.Token(); err != io.EOF {
		return ErrResearchResultInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(destination)
}

func walkResearchJSON(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return ErrResearchResultInvalid
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, composite := token.(json.Delim)
	if !composite {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return ErrResearchResultInvalid
			}
			seen[name] = true
		}
		if err := walkResearchJSON(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}
