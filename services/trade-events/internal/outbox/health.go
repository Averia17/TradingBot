package outbox

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/goware/pgqueue"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func Readiness(queue *Outbox, producer *kgo.Client, topic string, source *PaperSource) http.HandlerFunc {
	queueName := alertQueueName
	stream := "fills"
	if topic == PaperAccountTopic {
		queueName, stream = paperAccountQueue, "accounts"
	} else if topic != AlertTopic {
		queueName = paperQueueName
	}
	slots := make(chan struct{}, 2)
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		checks := map[string]string{"kafka_topic": topicHealth(r.Context(), producer, topic)}
		if queue != nil {
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			var failed, delayed bool
			err := queue.db.Conn.QueryRow(ctx, `SELECT
				EXISTS (SELECT 1 FROM pgqueue_tasks WHERE queue=$1 AND status IN ($2, $3)),
				EXISTS (SELECT 1 FROM pgqueue_tasks WHERE queue=$1 AND status IN ($4, $5)
					AND created_at < now() - interval '5 minutes')`,
				queueName, pgqueue.TaskStatusFailed, pgqueue.TaskStatusDisabled,
				pgqueue.TaskStatusPending, pgqueue.TaskStatusRunning).Scan(&failed, &delayed)
			cancel()
			switch {
			case err != nil:
				checks["outbox_db"] = "database_unavailable"
			case failed:
				checks["outbox_db"], checks["queue"] = "ok", "failed_tasks"
			case delayed:
				checks["outbox_db"], checks["queue"] = "ok", "backlog_older_than_five_minutes"
			default:
				checks["outbox_db"], checks["queue"] = "ok", "ok"
			}
		}
		if source != nil {
			ctx, cancel := context.WithTimeout(r.Context(), time.Second)
			_, err := source.next(ctx, stream)
			cancel()
			checks["accounts_outbox_auth"] = "ok"
			if err != nil {
				checks["accounts_outbox_auth"] = "authenticated_read_failed"
			}
		}
		status := http.StatusOK
		for _, code := range checks {
			if code != "ok" {
				status = http.StatusServiceUnavailable
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"checks": checks})
	}
}

func topicHealth(ctx context.Context, producer *kgo.Client, topic string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{{Topic: &topic}}
	response, err := req.RequestWith(ctx, producer)
	if err != nil || len(response.Topics) != 1 || response.Topics[0].ErrorCode != 0 || len(response.Topics[0].Partitions) == 0 {
		return "topic_unavailable"
	}
	for _, partition := range response.Topics[0].Partitions {
		if partition.ErrorCode != 0 || partition.Leader < 0 {
			return "partition_unavailable"
		}
	}
	return "ok"
}
