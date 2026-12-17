package outbox

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/goware/pgqueue"
	"github.com/twmb/franz-go/pkg/kgo"
)

const AlertTopic = "tradingbot.operations.alert.v1"
const alertQueueName = "operations-alert-v1"

var publishAlertJob = pgqueue.JobSpec[json.RawMessage]{
	Queue: alertQueueName, PollInterval: time.Second, MaxRetries: 240, RetryDelay: time.Minute,
	LeaseDuration: 45 * time.Second, FinalizeBuffer: 10 * time.Second,
}
var alertSource = regexp.MustCompile(`^[a-z][a-z0-9-]{0,47}$`)
var alertCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
var alertReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,95}$`)

type alert struct {
	Version   string `json:"schema_version"`
	Source    string `json:"source"`
	Code      string `json:"code"`
	Reference string `json:"reference"`
	Detail    string `json:"detail,omitempty"`
}

func decodeAlert(reader io.Reader) (alert, error) {
	var event alert
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&event); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		event.Version != "1" || !alertSource.MatchString(event.Source) ||
		!alertCode.MatchString(event.Code) || !alertReference.MatchString(event.Reference) {
		return alert{}, errors.New("invalid operational alert")
	}
	hasDetail := event.Source == "jupiter-autotrade" && (event.Code == "research_follow_ups" || event.Code == "trade_settled")
	if ((event.Detail != "") != hasDetail) || len(event.Detail) > 3500 ||
		(hasDetail && strings.TrimSpace(event.Detail) != event.Detail) {
		return alert{}, errors.New("invalid operational alert detail")
	}
	return event, nil
}

func (event alert) id() string {
	digest := sha256.Sum256([]byte(event.Source + "\n" + event.Code + "\n" + event.Reference))
	return hex.EncodeToString(digest[:])
}

func (o *Outbox) AlertHandler(token string, producer *kgo.Client) (http.Handler, error) {
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") || producer == nil {
		return nil, errors.New("operations outbox requires a dedicated alert token and Kafka producer")
	}
	mux := http.NewServeMux()
	slots := make(chan struct{}, 4)
	mux.HandleFunc("POST /v1/operations/alerts", func(w http.ResponseWriter, r *http.Request) {
		auth, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(auth), []byte(token)) != 1 {
			writeAlertProblem(w, http.StatusUnauthorized, "alert_unauthorized", "access",
				"Trade Events rejected the producer credentials.", "Check the operations outbox token configured for this producer.")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeAlertProblem(w, http.StatusServiceUnavailable, "alert_ingest_busy", "dependency",
				"The alert outbox has reached its concurrent request limit.", "Retry with the original source, code and reference.")
			return
		}
		event, err := decodeAlert(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil {
			writeAlertProblem(w, http.StatusBadRequest, "invalid_alert", "validation",
				"The operational alert did not match the v1 envelope or exceeded its size limit.", "Check the schema version, source, code and reference.")
			return
		}
		payload, err := json.Marshal(event)
		if err != nil {
			writeAlertProblem(w, http.StatusInternalServerError, "alert_encoding_failed", "server",
				"Trade Events could not encode the validated event.", "Check the Trade Events logs.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := o.handoff(ctx, alertQueueName, event.id(), payload); err != nil {
			if errors.Is(err, ErrConflict) {
				writeAlertProblem(w, http.StatusConflict, "alert_content_conflict", "conflict",
					"This alert identity is already bound to different content.", "Retry using the original alert content or use a new reference for a new event.")
				return
			}
			writeAlertProblem(w, http.StatusServiceUnavailable, "alert_handoff_unconfirmed", "dependency",
				"Trade Events could not confirm durable acceptance of the alert.", "Check the outbox database and retry using the original source, code and reference.")
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /readyz", Readiness(o, producer, AlertTopic, nil))
	return mux, nil
}

func writeAlertProblem(w http.ResponseWriter, status int, code, category, detail, action string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code     string `json:"error"`
		Category string `json:"category"`
		Detail   string `json:"detail"`
		Action   string `json:"action"`
	}{code, category, detail, action})
}

func (o *Outbox) RelayAlerts(ctx context.Context, producer *kgo.Client) error {
	// The engine can restart this container before Kafka has recovered. Keep
	// accepting alerts over HTTP while the relay waits to claim queued work.
	warnAt := time.Now().Add(time.Minute)
	warned := false
	for ctx.Err() == nil {
		status := topicHealth(ctx, producer, AlertTopic)
		if status == "ok" {
			break
		}
		if !warned && ctx.Err() == nil && !time.Now().Before(warnAt) {
			slog.Warn("operations outbox waiting for Kafka", "topic", AlertTopic, "status", status)
			warned = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	worker := pgqueue.NewWorker(o.queue, pgqueue.WithReapInterval(5*time.Second))
	if err := pgqueue.Register(worker, publishAlertJob, &alertRelay{relay{producer: producer, topic: AlertTopic}}); err != nil {
		return err
	}
	return worker.Start(ctx)
}

type alertRelay struct{ relay }

func (r *alertRelay) RunTask(ctx context.Context, job *pgqueue.Job[json.RawMessage]) pgqueue.Result {
	event, err := decodeAlert(strings.NewReader(string(job.Payload)))
	if err != nil {
		return pgqueue.Fail(err)
	}
	return r.publish(ctx, job.Task.ID, event.id(), event.id(), job.Payload)
}
