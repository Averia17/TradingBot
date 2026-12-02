package tests

import (
	"bytes"
	"net/http"
	"os/exec"
	"strings"
	"testing"
)

func TestResearchAccess(t *testing.T) {
	scheduler, worker := strings.Repeat("a", 64), strings.Repeat("b", 64)
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
		"TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN="+scheduler,
		"TRADINGBOT_RESEARCH_WORKER_TOKEN="+worker)
	t.Run("success", func(t *testing.T) {
		client := api
		client.token = scheduler
		client.request(t, http.MethodGet, jobsPath+"/access", nil, http.StatusOK)
	})
	t.Run("wrong_role", func(t *testing.T) {
		client := api
		client.token = worker
		client.request(t, http.MethodGet, jobsPath+"/access", nil, http.StatusUnauthorized)
	})
}

func TestOfflineCommandsSuccess(t *testing.T) {
	for _, tc := range []struct {
		command string
		input   string
		args    []string
		want    string
	}{
		{"paper-quote-compare", "", []string{"--input", "testdata/valid-paper-quote-comparison.json"}, `"effective_usd":"100.25"`},
		{"perp-screen", "valid-perp-research-study", nil, `"scenario_headroom_usd":"431.88"`},
		{"equity-route", "", []string{"--study", "testdata/valid-equity-route-study.json", "--theses", "testdata/valid-equity-route-theses.json"}, `"candidates":`},
	} {
		t.Run(tc.command, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), buildCommand(t, tc.command), tc.args...)
			if tc.input != "" {
				cmd.Stdin = bytes.NewReader(fixture(t, tc.input))
			}
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte(tc.want)) {
				t.Fatalf("%s = %s (%v), want %s", tc.command, out, err, tc.want)
			}
		})
	}
}
