package trading_api

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var operationalCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type operationResponse struct {
	http.ResponseWriter
	code string
}

func (w *operationResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// ObserveErrors uses the API's public error codes. Request validation, access
// denials and readiness polling are excluded from operational notifications.
func ObserveErrors(next http.Handler, report func(context.Context, string, string)) http.Handler {
	if report == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := &operationResponse{ResponseWriter: w}
		next.ServeHTTP(response, r)
		if response.code == "" || r.URL.Path == "/readyz" || !operationalCode.MatchString(response.code) {
			return
		}
		reference := strings.ToLower(r.PathValue("order"))
		if !jobUUID.MatchString(reference) {
			reference = strings.ToLower(r.PathValue("id"))
		}
		if !jobUUID.MatchString(reference) {
			// A hashed route pattern groups repeated outages without transmitting URLs.
			route := sha256.Sum256([]byte(r.Pattern))
			reference = fmt.Sprintf("%x:%s", route[:8], time.Now().UTC().Truncate(5*time.Minute).Format("20060102T1504Z"))
		}
		report(r.Context(), response.code, reference)
	})
}
