package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

const (
	researchSchedulerTokenEnv = "TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN"
	researchWorkerTokenEnv    = "TRADINGBOT_RESEARCH_WORKER_TOKEN"
	researchJobsEndpoint      = "/v1/research/jobs"
)

var (
	researchTokenPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	researchJobID        = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

type researchAccess struct {
	enabled   bool
	scheduler [sha256.Size]byte
	worker    [sha256.Size]byte
}

func researchAccessFrom(getenv func(string) string, required bool) (researchAccess, error) {
	scheduler, err := readCredential(getenv, researchSchedulerTokenEnv)
	if err != nil {
		return researchAccess{}, err
	}
	worker, err := readCredential(getenv, researchWorkerTokenEnv)
	if err != nil {
		return researchAccess{}, err
	}
	if !required && scheduler == "" && worker == "" {
		return researchAccess{}, nil
	}
	if !researchTokenPattern.MatchString(scheduler) || !researchTokenPattern.MatchString(worker) || scheduler == worker {
		return researchAccess{}, errors.New("research access requires distinct 64-character hexadecimal scheduler and worker tokens")
	}
	return researchAccess{
		enabled:   true,
		scheduler: researchCredentialDigest(scheduler),
		worker:    researchCredentialDigest(worker),
	}, nil
}

func researchCredentialDigest(token string) [sha256.Size]byte {
	return sha256.Sum256([]byte("Bearer " + token))
}

func (access researchAccess) wrap(next http.Handler) http.Handler {
	if !access.enabled {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != researchJobsEndpoint && !strings.HasPrefix(r.URL.Path, researchJobsEndpoint+"/") {
			next.ServeHTTP(w, r)
			return
		}
		expected := access.roleCredential(r.Method, strings.TrimPrefix(r.URL.Path, researchJobsEndpoint))
		if expected == nil {
			http.NotFound(w, r)
			return
		}
		if !authorized(r, *expected) {
			rejectCredential(w, "invalid research credentials")
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == researchJobsEndpoint+"/access" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte("{\"schema_version\":\"1\",\"role\":\"scheduler\"}\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func authorized(r *http.Request, expected [sha256.Size]byte) bool {
	headers := r.Header.Values("Authorization")
	provided := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	return len(headers) == 1 && subtle.ConstantTimeCompare(provided[:], expected[:]) == 1
}

func rejectCredential(w http.ResponseWriter, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, message, http.StatusUnauthorized)
}

func (access researchAccess) roleCredential(method, suffix string) *[sha256.Size]byte {
	switch {
	case method == http.MethodPost && suffix == "":
		return &access.scheduler
	case method == http.MethodGet && suffix == "/access":
		return &access.scheduler
	case method == http.MethodPost && suffix == "/claim":
		return &access.worker
	}
	id, operation, _ := strings.Cut(strings.TrimPrefix(suffix, "/"), "/")
	if !researchJobID.MatchString(id) {
		return nil
	}
	if method == http.MethodGet && (operation == "" || operation == "result") {
		return &access.scheduler
	}
	if method == http.MethodPost {
		switch operation {
		case "heartbeat", "authorize-call", "record-call", "complete", "fail-attempt":
			return &access.worker
		}
	}
	return nil
}
