package tests

import (
	"bufio"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildCommand(t *testing.T, name string) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", binary, "./cmd/"+name)
	cmd.Dir = ".."
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v: %s", name, err, output)
	}
	return binary
}

func commandEnv(values ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "TRADINGBOT_") {
			env = append(env, entry)
		}
	}
	return append(env, values...)
}

func startTradingAPI(t *testing.T, env ...string) endpoint {
	t.Helper()
	return startTradingAPIWithArgs(t, nil, env...)
}

func startTradingAPIWithArgs(t *testing.T, args []string, env ...string) endpoint {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), buildCommand(t, "trading-api"),
		append([]string{"-listen", "127.0.0.1:0"}, args...)...)
	cmd.Env = commandEnv(env...)
	output, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	address, drained := make(chan string, 1), make(chan struct{})
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-drained
		_ = cmd.Wait()
	})
	go func() {
		defer close(drained)
		defer close(address)
		scanner := bufio.NewScanner(output)
		for scanner.Scan() {
			line := scanner.Text()
			if _, addr, found := strings.Cut(line, " address="); found && strings.Contains(line, "trading API listening") {
				address <- strings.TrimSpace(addr)
			} else {
				t.Log(line)
			}
		}
	}()
	select {
	case addr := <-address:
		if addr != "" {
			return endpoint{url: "http://" + addr, client: &http.Client{Timeout: 10 * time.Second}}
		}
		t.Fatal("Trading API stopped before listening")
	case <-time.After(25 * time.Second):
		t.Fatal("Trading API startup timed out")
	}
	return endpoint{}
}
