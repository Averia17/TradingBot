package outbox

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		event, err := decodeAlert(http.MaxBytesReader(w, r.Body, 1024))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		payload, err := json.Marshal(event)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := o.handoff(ctx, alertQueueName, event.id(), payload); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /readyz", Readiness(o, producer, AlertTopic, nil))
	return mux, nil
}

func (o *Outbox) RelayAlerts(ctx context.Context, producer *kgo.Client) error {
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
